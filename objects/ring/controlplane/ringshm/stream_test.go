//go:build linux && (amd64 || arm64)

package ringshm_test

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// wakerStartInterval and wakerMaxInterval are the waker's first poll
// interval and the cap of its back-off, as the stream promises them.
const (
	wakerStartInterval = 100 * time.Microsecond
	wakerMaxInterval   = 10 * time.Millisecond
)

// stubSourceCapacity comfortably fits every test's small, non-wrapping
// pushes into a stubSource.
const stubSourceCapacity = 65536

// captureHeaderSize is the size of the capture header in front of a
// record's packet bytes.
const captureHeaderSize = 32

// stubSource is a minimal fake ring source whose write position a test
// advances directly, into a fixed backing array, with no wraparound and no
// real ring frame behind it.
//
// The backing array is allocated once, on the first push, and never
// reassigned again: a concurrent read of it then never races with a later
// push growing or replacing it. Its readable position never moves: readable
// marks the oldest position a record was evicted up to, and this stub never
// evicts. The real framing and wraparound rules are covered by the reader
// tests.
type stubSource struct {
	data  []byte
	write atomic.Uint64
}

func (m *stubSource) Indices() (write, readable uint64) {
	return m.write.Load(), 0
}

func (m *stubSource) CopyRange(dst []byte, start, size uint64) {
	copy(dst, m.data[start:start+size])
}

// push appends a frame-aligned chunk at the current write position and
// publishes it.
//
// Only the test goroutine ever calls it, so the lazy allocation below never
// races with itself.
func (m *stubSource) push(chunk []byte) {
	if m.data == nil {
		m.data = make([]byte, stubSourceCapacity)
	}

	start := m.write.Load()
	if start+uint64(len(chunk)) > uint64(len(m.data)) {
		panic("stubSource: push exceeded stubSourceCapacity; this stub does not wrap")
	}
	copy(m.data[start:], chunk)
	m.write.Add(uint64(len(chunk)))
}

// raceSource is a fake ring source whose write position is a plain,
// unsynchronized field: a stand-in for memory a caller may reuse or free
// the moment a stream returns.
//
// It never copies any data, since no test using it reads a whole record; it
// exists only to let the waker poll its position.
type raceSource struct {
	write uint64
}

func (m *raceSource) Indices() (write, readable uint64) {
	return m.write, 0
}

func (m *raceSource) CopyRange(dst []byte, start, size uint64) {}

// heldSource is a raceSource that holds records of its own, for a reader to
// take before it blocks handing them on.
type heldSource struct {
	raceSource
	records []byte
}

func (m *heldSource) CopyRange(dst []byte, start, size uint64) {
	copy(dst, m.records[start:start+size])
}

// endlessSource is a source that always offers one more record that is no
// capture, whatever a reader takes from it.
//
// The reader is never evicted and never runs dry: the write position stays
// one frame ahead of the end of the latest copy.
type endlessSource struct {
	frame []byte
	// end is the position after the latest copy.
	end atomic.Uint64
}

func (m *endlessSource) Indices() (write, readable uint64) {
	return m.end.Load() + uint64(len(m.frame)), 0
}

func (m *endlessSource) CopyRange(dst []byte, start, size uint64) {
	offset := start % uint64(len(m.frame))
	n := copy(dst, m.frame[offset:])
	copy(dst[n:], m.frame[:])
	m.end.Store(start + size)
}

// pollClock is a fake ring source that records the time of every poll.
//
// A reader and the waker both poll a source, and whatever a reader does
// follows the wake-up of the poll that saw its data, at the same instant.
// So the distinct poll times are the waker's own, and inside a synctest
// bubble they give the waker's exact intervals in virtual time.
type pollClock struct {
	stubSource
	mu      sync.Mutex
	polls   []time.Time
	sawData []bool
}

func (m *pollClock) Indices() (write, readable uint64) {
	write, readable = m.stubSource.Indices()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.polls = append(m.polls, time.Now())
	m.sawData = append(m.sawData, write > 0)
	return write, readable
}

// wakerPolls returns the distinct poll times, the time between consecutive
// ones, interval idx running from poll idx to poll idx+1, and per poll
// whether a poll at that time saw data.
func (m *pollClock) wakerPolls() (times []time.Time, intervals []time.Duration, sawData []bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	times = make([]time.Time, 0, len(m.polls))
	intervals = make([]time.Duration, 0, len(m.polls))
	sawData = make([]bool, 0, len(m.polls))
	for idx, poll := range m.polls {
		if idx == 0 || !poll.Equal(m.polls[idx-1]) {
			if idx > 0 {
				intervals = append(intervals, poll.Sub(m.polls[idx-1]))
			}
			times = append(times, poll)
			sawData = append(sawData, m.sawData[idx])
			continue
		}
		sawData[len(sawData)-1] = sawData[len(sawData)-1] || m.sawData[idx]
	}
	return times, intervals, sawData
}

// newRecordFrame builds the ring's own 8-byte frame around the given
// payload, aligned to 4 bytes like the real writer.
func newRecordFrame(payload []byte, seqno uint32) []byte {
	totalLen := ringshm.RecordFrameSize + uint32(len(payload))
	aligned := (totalLen + 3) &^ 3
	frame := make([]byte, aligned)
	binary.LittleEndian.PutUint32(frame[0:4], totalLen)
	binary.LittleEndian.PutUint32(frame[4:8], seqno)
	copy(frame[8:], payload)
	return frame
}

// captureHeaderBytes returns the bytes of the capture header as the capture
// lays it out in a record, a copy a test may append its packet bytes to.
func captureHeaderBytes(header layout.PdumpRecordHdr) []byte {
	return slices.Clone(unsafe.Slice((*byte)(unsafe.Pointer(&header)), unsafe.Sizeof(header)))
}

// newCaptureRecord builds a record's payload as the capture writes it: its
// header for the packet length and the capturing worker, in front of the
// packet bytes.
func newCaptureRecord(packetLen, workerIdx uint32, data []byte) []byte {
	return append(captureHeaderBytes(layout.PdumpRecordHdr{
		Magic:     uint32(layout.PdumpRecordMagic),
		PacketLen: packetLen,
		WorkerIdx: workerIdx,
	}), data...)
}

// runStream runs the stream until the test ends.
//
// The test's cleanup cancels the run first and then waits for it to return,
// so no reader outlives the test.
func runStream(t *testing.T, stream *ringshm.Stream) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error {
		stream.Run(ctx)
		return nil
	})
	t.Cleanup(func() {
		cancel()
		_ = group.Wait()
	})
}

// recvBatch waits for one nonempty delivery.
func recvBatch(t *testing.T, stream *ringshm.Stream) []ringshm.CaptureRecord {
	t.Helper()

	select {
	case batch, ok := <-stream.Batches():
		require.True(t, ok, "the stream ended before its batch arrived")
		require.NotEmpty(t, batch)
		return batch
	case <-time.After(5 * time.Second):
		t.Fatal("no batch arrived in time")
		return nil
	}
}

// recv expects one capture from a worker with no other data ready.
func recv(t *testing.T, stream *ringshm.Stream) ringshm.CaptureRecord {
	t.Helper()

	batch := recvBatch(t, stream)
	require.Len(t, batch, 1)
	return batch[0]
}

// taken returns every record the stream holds so far, without waiting for
// more.
func taken(stream *ringshm.Stream) []ringshm.CaptureRecord {
	var records []ringshm.CaptureRecord
	for {
		select {
		case batch, ok := <-stream.Batches():
			if !ok {
				return records
			}
			records = append(records, batch...)
		default:
			return records
		}
	}
}

// Test_Stream_DecodesCaptureHeaderFields verifies that a record's capture
// header is read from the offsets the capture writes its fields at, whatever
// a compiler lays out for the Go view of the header.
func Test_Stream_DecodesCaptureHeaderFields(t *testing.T) {
	header := layout.PdumpRecordHdr{
		Magic:       uint32(layout.PdumpRecordMagic),
		PacketLen:   1501,
		Timestamp:   1_700_000_000_123_456_789,
		WorkerIdx:   7,
		PipelineIdx: 11,
		RxDeviceId:  13,
		DeviceId:    17,
		Queue:       2,
	}
	payload := append(captureHeaderBytes(header), 0xaa)
	source := &stubSource{}
	stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
	require.NoError(t, err)
	source.push(newRecordFrame(payload, 0))
	runStream(t, stream)

	capture := recv(t, stream)

	require.Equal(t, uint64(1_700_000_000_123_456_789), capture.Timestamp)
	require.Equal(t, uint32(1501), capture.PacketLen)
	require.Equal(t, uint32(7), capture.WorkerIdx)
	require.Equal(t, uint32(11), capture.PipelineIdx)
	require.Equal(t, uint16(17), capture.DeviceId)
	require.Equal(t, uint8(2), capture.Queue)
	require.Equal(t, uint64(0), capture.Lost)
	require.Equal(t, []byte{0xaa}, capture.Data)
}

// Test_Stream_Batches verifies that a single read preserves order and
// splits captures at the batch limit.
func Test_Stream_Batches(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
	}{
		{"single", 1},
		{"full", 1024},
		{"full and tail", 1025},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &stubSource{}
			stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
			require.NoError(t, err)
			for idx := range tc.count {
				payload := newCaptureRecord(2, 0, binary.LittleEndian.AppendUint16(nil, uint16(idx)))
				source.push(newRecordFrame(payload, uint32(idx)))
			}
			runStream(t, stream)

			for start := 0; start < tc.count; start += 1024 {
				batch := recvBatch(t, stream)
				require.Len(t, batch, min(tc.count-start, 1024))
				for idx, capture := range batch {
					require.Equal(t, uint16(start+idx), binary.LittleEndian.Uint16(capture.Data))
					require.Zero(t, capture.Lost)
				}
			}
		})
	}
}

// Test_Stream_Batches_CaptureLength verifies that a maximum-size capture
// can span two reads.
//
// An oversized capture must leave the following valid packet readable.
func Test_Stream_Batches_CaptureLength(t *testing.T) {
	const readSize = 32 * int(layout.MbufMaxSize)
	source := &stubSource{data: make([]byte, readSize+256*1024)}
	stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, uint32(len(source.data)))
	require.NoError(t, err)

	maximum := newCaptureRecord(math.MaxUint16, 0, make([]byte, math.MaxUint16))
	var count uint32
	for source.write.Load() <= uint64(readSize) {
		source.push(newRecordFrame(maximum, count))
		count++
	}
	source.push(newRecordFrame(append(maximum, 1), count))
	source.push(newRecordFrame(newCaptureRecord(1, 0, []byte{7}), count+1))
	runStream(t, stream)

	var received uint32
	for received <= count {
		size := 0
		for _, capture := range recvBatch(t, stream) {
			if received < count {
				require.Len(t, capture.Data, math.MaxUint16)
			} else {
				require.Equal(t, []byte{7}, capture.Data)
			}
			require.Zero(t, capture.Lost)
			size += len(capture.Data)
			received++
		}
		require.LessOrEqual(t, size, readSize+math.MaxUint16)
	}
	require.Equal(t, count+1, received)
}

// Test_Stream_Batches_LossAcrossBoundary verifies that a malformed record
// at the end of one chunk carries both adjacent gaps into the next batch.
func Test_Stream_Batches_LossAcrossBoundary(t *testing.T) {
	source := &stubSource{}
	stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
	require.NoError(t, err)
	for idx := range ringshm.MaxBatchRecords - 1 {
		source.push(newRecordFrame(newCaptureRecord(0, 0, nil), uint32(idx)))
	}
	source.push(newRecordFrame(brokenCaptureRecord(), ringshm.MaxBatchRecords+3))
	source.push(newRecordFrame(newCaptureRecord(0, 0, nil), ringshm.MaxBatchRecords+7))
	runStream(t, stream)

	require.Len(t, recvBatch(t, stream), ringshm.MaxBatchRecords-1)
	require.Equal(t, uint64(7), recv(t, stream).Lost)
}

// Test_Stream_NewStream_RefusesCapacityBelowRecordFrame verifies that a
// ring too small for one record frame gets no stream.
func Test_Stream_NewStream_RefusesCapacityBelowRecordFrame(t *testing.T) {
	_, err := ringshm.NewStream([]ringshm.RecordSource{&stubSource{}}, ringshm.RecordFrameSize-1)

	require.Error(t, err)
}

// Test_Stream_StartsAtWritePositionSkipsHistory verifies that a stream
// starts at each ring's current write position: a record committed before
// the stream opened is never delivered, while one committed after it is.
func Test_Stream_StartsAtWritePositionSkipsHistory(t *testing.T) {
	source := &stubSource{}
	source.push(newRecordFrame(newCaptureRecord(6, 0, []byte("before")), 0))
	stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
	require.NoError(t, err)

	source.push(newRecordFrame(newCaptureRecord(5, 0, []byte("after")), 1))
	runStream(t, stream)

	capture := recv(t, stream)
	require.Equal(t, []byte("after"), capture.Data,
		"a record written before the stream opened must never arrive")

	select {
	case batch, ok := <-stream.Batches():
		t.Fatalf("the stream delivered %d more records (ended %t)", len(batch), !ok)
	case <-time.After(5 * wakerMaxInterval):
	}
}

// Test_Stream_ReadsEveryWorkersRing verifies that a stream over a real ring
// reads every worker's ring: the records two workers captured both arrive,
// each carrying the worker that captured it and that worker's bytes.
func Test_Stream_ReadsEveryWorkersRing(t *testing.T) {
	ring, writer := newRing(t, 2, "stream-workers", 256)
	sources, err := ring.Sources()
	require.NoError(t, err)
	stream, err := ringshm.NewStream(sources, ring.Capacity())
	require.NoError(t, err)
	runStream(t, stream)

	first := writer.write(t, 0, 44, 1)
	second := writer.write(t, 1, 44, 2)

	got := map[uint32][]byte{}
	for range 2 {
		capture := recv(t, stream)
		got[capture.WorkerIdx] = capture.Data
	}
	require.Equal(t, map[uint32][]byte{0: first, 1: second}, got)
}

// Test_Stream_DropsRecordWithoutCaptureHeader verifies that a record whose
// payload is not a capture is dropped without ending the stream, and the
// valid record after it still arrives.
func Test_Stream_DropsRecordWithoutCaptureHeader(t *testing.T) {
	cases := []struct {
		name   string
		record []byte
	}{
		{name: "payload shorter than the capture header", record: make([]byte, captureHeaderSize-1)},
		{name: "capture header of another magic", record: brokenCaptureRecord()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := &stubSource{}
			stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
			require.NoError(t, err)

			source.push(newRecordFrame(tc.record, 0))
			source.push(newRecordFrame(newCaptureRecord(2, 0, []byte("ok")), 1))
			runStream(t, stream)

			capture := recv(t, stream)
			require.Equal(t, []byte("ok"), capture.Data,
				"the valid record after the dropped one must still arrive")
		})
	}
}

// brokenCaptureRecord returns the payload of a record whose capture header
// lost its magic, as a writer gone wrong could leave it.
func brokenCaptureRecord() []byte {
	record := newCaptureRecord(1, 0, nil)
	record[0] ^= 0xFF
	return record
}

// Test_Stream_DropsBrokenRecordsAndLogsOnce verifies that dropping broken
// records logs the first drop and one total once the reader stops, not one
// line per record.
func Test_Stream_DropsBrokenRecordsAndLogsOnce(t *testing.T) {
	source := &stubSource{}
	core, logs := observer.New(zapcore.WarnLevel)
	stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity,
		ringshm.WithStreamLog(zap.New(core)),
	)
	require.NoError(t, err)
	for seqno := range 3 {
		source.push(newRecordFrame(brokenCaptureRecord(), uint32(seqno)))
	}
	source.push(newRecordFrame(newCaptureRecord(1, 0, []byte("ok")), 3))

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error {
		stream.Run(ctx)
		return nil
	})

	capture := recv(t, stream)
	require.Equal(t, []byte("ok"), capture.Data)

	cancel()
	_ = group.Wait()

	require.Equal(t, 1, logs.FilterMessage("dropped the first malformed ring record in this stream").Len(),
		"three broken records must log the first drop only once")
	require.Equal(t, 1, logs.FilterMessage("dropped malformed ring records in this stream").Len(),
		"the reader must log its total once, when it stops")
}

// Test_Stream_ReportsLostRecords verifies that each delivered record
// carries the number of records its ring lost since the previous delivered
// one, including the gaps around a dropped broken record.
func Test_Stream_ReportsLostRecords(t *testing.T) {
	cases := []struct {
		name   string
		frames [][]byte
		lost   []uint64
	}{
		{
			name: "consecutive records lose nothing",
			frames: [][]byte{
				newRecordFrame(newCaptureRecord(1, 0, []byte("a")), 7),
				newRecordFrame(newCaptureRecord(1, 0, []byte("b")), 8),
			},
			lost: []uint64{0, 0},
		},
		{
			name: "sequence gap counts the skipped records",
			frames: [][]byte{
				newRecordFrame(newCaptureRecord(1, 0, []byte("a")), 7),
				newRecordFrame(newCaptureRecord(1, 0, []byte("b")), 10),
			},
			lost: []uint64{0, 2},
		},
		{
			name: "a gap before a leading broken record is outside the count",
			frames: [][]byte{
				newRecordFrame(brokenCaptureRecord(), 7),
				newRecordFrame(newCaptureRecord(1, 0, []byte("a")), 10),
				newRecordFrame(newCaptureRecord(1, 0, []byte("b")), 13),
			},
			lost: []uint64{0, 2},
		},
		{
			name: "gap before a broken record moves to the next delivered one",
			frames: [][]byte{
				newRecordFrame(newCaptureRecord(1, 0, []byte("a")), 7),
				newRecordFrame(brokenCaptureRecord(), 9),
				newRecordFrame(newCaptureRecord(1, 0, []byte("b")), 12),
			},
			lost: []uint64{0, 3},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := &stubSource{}
			stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
			require.NoError(t, err)
			for _, frame := range tc.frames {
				source.push(frame)
			}
			runStream(t, stream)

			var lost []uint64
			for _, capture := range recvBatch(t, stream) {
				lost = append(lost, capture.Lost)
			}
			require.Equal(t, tc.lost, lost)
		})
	}
}

// Test_Stream_Run_ClosesRecordsAndStopsPolling verifies that a stopped
// stream closes the batch channel and releases its sources.
//
// The caller may reuse the ring's memory as soon as the stream returns.
// Writing the position without synchronization exposes any lingering
// poll to the race detector.
func Test_Stream_Run_ClosesRecordsAndStopsPolling(t *testing.T) {
	source := &raceSource{}
	stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, ringshm.RecordFrameSize)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error {
		stream.Run(ctx)
		return nil
	})
	cancel()
	_ = group.Wait()

	source.write = 1

	capture, ok := <-stream.Batches()
	require.False(t, ok, "the records channel must be closed, got %v", capture)
}

// Test_Stream_Run_ReturnsUnderABlockedReader verifies that cancellation
// releases a reader blocked on a full batch queue.
//
// Ring deletion must be able to reclaim memory while a client is slow.
func Test_Stream_Run_ReturnsUnderABlockedReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &heldSource{}
		stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
		require.NoError(t, err)

		// The first batch fills the queue and the last record blocks.
		for idx := range ringshm.MaxBatchRecords + 1 {
			source.records = append(source.records,
				newRecordFrame(newCaptureRecord(1, 0, []byte{byte(idx)}), uint32(idx))...)
		}
		source.write = uint64(len(source.records))

		ctx, cancel := context.WithCancel(t.Context())
		var group errgroup.Group
		group.Go(func() error {
			stream.Run(ctx)
			return nil
		})
		time.Sleep(5 * wakerMaxInterval)

		cancel()
		_ = group.Wait()

		require.Len(t, taken(stream), ringshm.MaxBatchRecords, "the reader must leave the record it was blocked on")
	})
}

// Test_Stream_Run_ReturnsFromASourceThatNeverRunsDry verifies that Run
// returns on the end of its context while its source keeps offering records
// that are not captures.
//
// Such records are dropped without a look at the context, so a reader that
// went straight back to them would read for good. A delete of the ring
// waits for the reader, and holds the service's lock while it waits.
func Test_Stream_Run_ReturnsFromASourceThatNeverRunsDry(t *testing.T) {
	source := &endlessSource{frame: newRecordFrame([]byte("no capture"), 0)}
	stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
	require.NoError(t, err)
	// The reader opened at the position the source published, one frame
	// ahead of a source nothing was copied from yet. A frame behind that
	// position, the source has a record waiting from the first read on.
	source.end.Store(uint64(len(source.frame)))

	ctx, cancel := context.WithCancel(t.Context())
	returned := make(chan struct{})
	go func() {
		stream.Run(ctx)
		close(returned)
	}()
	// A reader with data always waiting never sleeps, so it is reading now.
	time.Sleep(10 * wakerMaxInterval)
	cancel()

	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader went on past the end of its context")
	}
	require.Empty(t, taken(stream), "a record that is no capture is never handed on")
}

// Test_Stream_Waker_BusyReaderBacksOff verifies that polling backs off
// while a full batch queue blocks the reader.
//
// Only a fresh wake-up resets the interval. While the pending wake-up
// stays unread, successive polls double the interval up to its cap.
func Test_Stream_Waker_BusyReaderBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &pollClock{}
		stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
		require.NoError(t, err)

		// One full batch fills the queue. The next one must wait for it.
		for idx := range ringshm.MaxBatchRecords + 1 {
			source.push(newRecordFrame(newCaptureRecord(1, 0, []byte{byte(idx)}), uint32(idx)))
		}

		ctx, cancel := context.WithCancel(t.Context())
		var group errgroup.Group
		group.Go(func() error {
			stream.Run(ctx)
			return nil
		})

		time.Sleep(5 * wakerMaxInterval)
		late := time.Now()
		source.push(newRecordFrame(newCaptureRecord(1, 0, []byte("late")), ringshm.MaxBatchRecords+1))
		time.Sleep(8 * wakerMaxInterval)
		cancel()
		_ = group.Wait()

		times, intervals, _ := source.wakerPolls()
		starts := 0
		for idx, at := range times {
			// A reader polls at the instant of the wake-up that moved it, so
			// only polls past the record count, never the opening ones.
			if idx == 0 || at.Before(late) {
				continue
			}
			if intervals[idx-1] == wakerStartInterval {
				starts++
			}
		}
		require.LessOrEqual(t, starts, 1,
			"only the poll that first finds the record may poll at the start interval")
		require.Equal(t, wakerMaxInterval, intervals[len(intervals)-1],
			"the waker must back off to its cap while the record stays unread")
		require.Len(t, taken(stream), ringshm.MaxBatchRecords, "the reader must stop on the record after the buffered ones")
	})
}

// Test_Stream_Waker_ResetsToStartIntervalAfterData verifies that the
// interval returns to its starting value as soon as a poll wakes an idle
// reader, after a stretch of backing off while there was nothing to report.
func Test_Stream_Waker_ResetsToStartIntervalAfterData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &pollClock{}
		stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		var group errgroup.Group
		group.Go(func() error {
			stream.Run(ctx)
			return nil
		})

		time.Sleep(5 * wakerMaxInterval)
		written := time.Now()
		source.push(newRecordFrame(newCaptureRecord(1, 0, []byte("wake")), 0))
		time.Sleep(2 * wakerMaxInterval)
		cancel()
		_ = group.Wait()

		times, intervals, sawData := source.wakerPolls()
		first := slices.Index(sawData, true)
		require.Positive(t, first, "the record must arrive after some idle polls")
		require.False(t, times[first].Before(written), "the first data poll must be the record's")
		require.Equal(t, wakerMaxInterval, intervals[first-1],
			"the idle waker must have backed off to the cap")
		require.Equal(t, wakerStartInterval, intervals[first],
			"a poll that wakes an idle reader must reset the interval")
		require.Len(t, taken(stream), 1, "the record must arrive exactly once")
	})
}

// Test_Stream_Waker_QuietUntilDataArrives verifies that a stream over an
// idle ring delivers nothing, delivers a record once one is written, and
// stops when its context ends.
func Test_Stream_Waker_QuietUntilDataArrives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &pollClock{}
		stream, err := ringshm.NewStream([]ringshm.RecordSource{source}, stubSourceCapacity)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		var group errgroup.Group
		group.Go(func() error {
			stream.Run(ctx)
			return nil
		})

		time.Sleep(5 * wakerMaxInterval)
		require.Empty(t, taken(stream), "an idle ring must deliver nothing")

		source.push(newRecordFrame(newCaptureRecord(1, 0, []byte("wake")), 0))
		time.Sleep(wakerMaxInterval)
		records := taken(stream)
		require.Len(t, records, 1, "the record must arrive once written")
		require.Equal(t, []byte("wake"), records[0].Data)

		cancel()
		_ = group.Wait()
		require.Empty(t, taken(stream), "an ended stream must deliver nothing more")
	})
}
