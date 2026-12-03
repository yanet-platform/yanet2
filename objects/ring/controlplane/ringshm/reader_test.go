//go:build linux && (amd64 || arm64)

package ringshm_test

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// ringWriter writes records into one ring through the pdump capture,
// which runs the dataplane's own ring writer.
//
// It links the capture again whenever a record needs another snapshot
// length.
type ringWriter struct {
	capture *pdumptest.Capture
	ring    string
	snaplen uint32
}

// newRing starts a capture dataplane of the workers and returns its
// published ring of the capacity and the default publish batch, with a
// writer into it.
func newRing(t testing.TB, workers int, name string, capacity uint32) (*ringshm.Ring, *ringWriter) {
	t.Helper()
	capture := pdumptest.NewCapture(t, nativetest.Config{Workers: workers})
	ring := capture.NewRing(name, capacity, ringshm.DefaultPublishBatch)
	return ring, &ringWriter{capture: capture, ring: name}
}

// write writes a record of the total length, at least the record overhead
// and a captured byte, into the worker's ring, and returns its captured
// bytes, which all hold the fill.
//
// The writer publishes the record at once, as a round's end publishes
// what it wrote.
func (m *ringWriter) write(t testing.TB, worker int, length uint32, fill byte) []byte {
	t.Helper()
	captured := length - pdumptest.RecordOverhead
	if captured != m.snaplen {
		m.capture.Link(m.ring, captured)
		m.snaplen = captured
	}
	frame := pdumptest.Frame(t, max(int(captured), pdumptest.MinFrameSize), fill)
	m.capture.Write(worker, frame)
	return frame[:captured]
}

// writeWords writes a record like write, whose captured bytes behind the
// frame's Ethernet header all hold the record frame size as little-endian
// words.
//
// If an evicting write with these bytes lets stale or torn bytes into a
// result, they parse as a valid empty record, not as a corrupt length. So a
// test can tell a missed recheck from a caught corruption.
func (m *ringWriter) writeWords(t testing.TB, worker int, length uint32) []byte {
	t.Helper()
	captured := length - pdumptest.RecordOverhead
	if captured != m.snaplen {
		m.capture.Link(m.ring, captured)
		m.snaplen = captured
	}
	frame := pdumptest.Frame(t, max(int(captured), pdumptest.MinFrameSize), 0)
	for idx := ethernetHeaderSize; idx+4 <= len(frame); idx += 4 {
		binary.LittleEndian.PutUint32(frame[idx:], ringshm.RecordFrameSize)
	}
	m.capture.Write(worker, frame)
	return frame[:captured]
}

// ethernetHeaderSize is where an Ethernet frame's payload starts, rounded
// up to the record alignment.
const ethernetHeaderSize = 16

// requirePackets fails unless the records carry the captured bytes, in
// order.
func requirePackets(t *testing.T, records []ringshm.Record, packets ...[]byte) {
	t.Helper()
	require.Len(t, records, len(packets))
	for idx, record := range records {
		require.Equal(t, packets[idx], pdumptest.Packet(t, record.Bytes), "record %d", idx)
	}
}

// corrupt overwrites the length in the frame of the record at a logical
// position of the worker's ring, as a writer gone wrong would leave it.
func corrupt(ring *ringshm.Ring, worker int, position uint64, length uint32) {
	local := &ring.Workers()[worker].Local
	data := local.Data.Get()
	binary.LittleEndian.PutUint32(unsafe.Slice(data, local.Size)[position&uint64(local.Mask):], length)
}

// withhold moves the worker's published write position back to a record
// boundary, as if the writer had committed the records past it without
// publishing them, and returns the function publishing them again.
func withhold(ring *ringshm.Ring, worker int, position uint64) func() {
	metadata := &ring.Workers()[worker]
	atomic.StoreUint64(&metadata.Published.WriteIdx, position)
	return func() {
		atomic.StoreUint64(&metadata.Published.WriteIdx, metadata.Local.WriteIdx)
	}
}

// source returns the real record source of one worker's ring.
func source(t testing.TB, ring *ringshm.Ring, workerIdx uint16) ringshm.RecordSource {
	t.Helper()

	sources, err := ring.Sources()
	require.NoError(t, err)
	require.Less(t, int(workerIdx), len(sources))
	return sources[workerIdx]
}

// openReader opens a fresh reader over one worker's ring.
func openReader(t testing.TB, ring *ringshm.Ring, workerIdx uint16) *ringshm.Reader {
	t.Helper()

	readers, err := ring.OpenReaders()
	require.NoError(t, err)
	require.Less(t, int(workerIdx), len(readers))
	return readers[workerIdx]
}

// Test_Reader_Read_RoundTripAcrossPhysicalWrap verifies that a record that
// crosses the ring's physical end is read back unchanged, whether its
// payload or its frame crosses it.
//
// The third record evicts the first; the reader starts at the second.
func Test_Reader_Read_RoundTripAcrossPhysicalWrap(t *testing.T) {
	cases := []struct {
		name    string
		lengths []uint32
	}{
		// The third record's frame and metadata end at the physical end of
		// the 128-byte ring, at 128, and its captured bytes wrap.
		{name: "payload crosses the end", lengths: []uint32{44, 44, 44}},
		// The third record starts at 124, so its frame wraps.
		{name: "frame crosses the end", lengths: []uint32{80, 44, 44}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ring, writer := newRing(t, 1, "wrap", 128)
			var packets [][]byte
			for idx, length := range tc.lengths {
				packets = append(packets, writer.write(t, 0, length, byte(idx+1)))
			}

			reader := openReader(t, ring, 0)

			records := reader.Read(1024)
			requirePackets(t, records, packets[1:]...)
			require.Equal(t, uint16(0), records[1].Worker)
			require.Equal(t, uint32(2), records[1].Seqno)
		})
	}
}

// Test_Reader_Read_RoundTripAcrossWorkers verifies that the object keeps its
// capacity and that each worker gets its own reader.
//
// Each reader sees only the records of its own worker.
func Test_Reader_Read_RoundTripAcrossWorkers(t *testing.T) {
	const workerCount = 3

	ring, writer := newRing(t, workerCount, "workers", 64)
	require.Equal(t, uint32(64), ring.Capacity())

	packets := make([][]byte, workerCount)
	for workerIdx := range workerCount {
		packets[workerIdx] = writer.write(t, workerIdx, 44, byte(workerIdx+1))
	}

	readers, err := ring.OpenReaders()
	require.NoError(t, err)
	require.Len(t, readers, workerCount)

	for workerIdx, reader := range readers {
		records := reader.Read(1024)
		requirePackets(t, records, packets[workerIdx])
		require.Equal(t, uint16(workerIdx), records[0].Worker)
	}
}

// Test_Reader_Read_CorruptFrameResyncsToWriteBoundary verifies that after a
// corrupt frame the reader resumes at the write position it loaded.
//
// So a later read never parses payload bytes as a frame.
func Test_Reader_Read_CorruptFrameResyncsToWriteBoundary(t *testing.T) {
	ring, writer := newRing(t, 1, "corrupt-frame", 256)

	// The first record starts the empty ring, at offset 0.
	writer.write(t, 0, 44, 'A')
	corrupt(ring, 0, 0, 0xffffffff)
	writer.write(t, 0, 44, 'B')

	reader := openReader(t, ring, 0)

	// A small read stops inside the first payload, far before the write
	// position. So the read position could end in the middle of a record.
	require.Empty(t, reader.Read(12))

	packet := writer.write(t, 0, 44, 'C')

	requirePackets(t, reader.Read(1024), packet)
}

// Test_Reader_Read_CorruptFrameReturnsEarlierRecords verifies that a read
// returns the records before a corrupt frame and drops the rest.
//
// The corrupt length is either above the capacity or below the frame size.
func Test_Reader_Read_CorruptFrameReturnsEarlierRecords(t *testing.T) {
	for _, totalLen := range []uint32{0xffffffff, 4, 0} {
		t.Run(fmt.Sprintf("length=%d", totalLen), func(t *testing.T) {
			ring, writer := newRing(t, 1, "corrupt-after-good", 256)

			// Each record takes 44 bytes, so the second one starts at
			// offset 44.
			good := writer.write(t, 0, 44, 'G')
			writer.write(t, 0, 44, 'B')
			corrupt(ring, 0, 44, totalLen)
			writer.write(t, 0, 44, 'D')

			reader := openReader(t, ring, 0)

			requirePackets(t, reader.Read(1024), good)
		})
	}
}

// Test_Reader_Read_TwoIndependentReadersSeeSameStream verifies that two
// readers of one worker each see every record.
//
// Each reader has its own read position.
func Test_Reader_Read_TwoIndependentReadersSeeSameStream(t *testing.T) {
	ring, writer := newRing(t, 1, "two-readers", 256)

	first := writer.write(t, 0, 44, 'a')

	readerOne := openReader(t, ring, 0)
	readerTwo := openReader(t, ring, 0)

	requirePackets(t, readerOne.Read(1024), first)

	// The second reader has its own position, so it still sees the record
	// the first reader already read.
	requirePackets(t, readerTwo.Read(1024), first)

	second := writer.write(t, 0, 44, 'b')

	requirePackets(t, readerOne.Read(1024), second)
	requirePackets(t, readerTwo.Read(1024), second)
}

// Test_Reader_Read_SeesNothingUntilPublish verifies that readers do not see
// committed records until the writer publishes them.
//
// It also checks that sequence numbers stay consecutive across
// publications. A round publishes what it wrote when it ends, so the
// records of the first round are held back by moving the published write
// position back to where the round started.
func Test_Reader_Read_SeesNothingUntilPublish(t *testing.T) {
	ring, writer := newRing(t, 1, "publish", 256)
	reader := openReader(t, ring, 0)

	writer.write(t, 0, 44, 1)
	writer.write(t, 0, 44, 2)
	publish := withhold(ring, 0, 0)
	require.False(t, reader.HasMore(), "a committed batch must stay invisible")
	require.Empty(t, reader.Read(1024))

	publish()
	records := reader.Read(1024)
	require.Len(t, records, 2)
	first := records[0].Seqno
	require.Equal(t, first+1, records[1].Seqno)

	three := writer.write(t, 0, 44, 3)
	records = reader.Read(1024)
	requirePackets(t, records, three)
	require.Equal(t, first+2, records[0].Seqno, "sequence numbers must continue across publications")
}

// hookedSource wraps a real RecordSource and runs test actions at chosen
// points of a read.
//
// The position hook runs on every load with its 1-based number, counted
// across all reads, so a test can target the recheck of any read. The copy
// hook runs before the first copy only.
type hookedSource struct {
	real      ringshm.RecordSource
	onIndices func(call int)
	onCopy    func()
	calls     int
	copied    bool
}

func (m *hookedSource) Indices() (uint64, uint64) {
	m.calls++
	if m.onIndices != nil {
		m.onIndices(m.calls)
	}
	return m.real.Indices()
}

func (m *hookedSource) CopyRange(dst []byte, start, size uint64) {
	if m.onCopy != nil && !m.copied {
		m.copied = true
		m.onCopy()
	}
	m.real.CopyRange(dst, start, size)
}

// Test_Reader_Read_DeterministicOverwrite verifies that a record evicted
// during a read is never returned and that the reader recovers afterwards.
//
// The eviction happens either between the first position load and the copy,
// or between the copy and the recheck.
func Test_Reader_Read_DeterministicOverwrite(t *testing.T) {
	cases := []struct {
		name string
		arm  func(src *hookedSource, evict func())
	}{
		{
			name: "invalidates between snapshot and copy",
			arm:  func(src *hookedSource, evict func()) { src.onCopy = evict },
		},
		{
			name: "invalidates between copy and recheck",
			arm: func(src *hookedSource, evict func()) {
				// Load 2 is the recheck of the first read.
				src.onIndices = func(call int) {
					if call == 2 {
						evict()
					}
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ring, writer := newRing(t, 1, "overwrite", 128)

			writer.write(t, 0, 44, 's')

			evict := func() {
				// The 88-byte write does not fit beside the 44-byte stale
				// record in the 128-byte ring, so it evicts it, and its
				// captured bytes wrap over the stale record's frame.
				//
				// They are frame-size words, so torn bytes never fail the
				// length check. Only the recheck can reject them, and that is
				// what this test checks.
				writer.writeWords(t, 0, 88)
			}

			hooked := &hookedSource{real: source(t, ring, 0)}
			tc.arm(hooked, evict)

			reader, err := ringshm.NewReader(0, ring.Capacity(), hooked)
			require.NoError(t, err)
			records := reader.Read(1024)
			require.Empty(t, records, "an invalidated record must never be returned")

			fresh := writer.write(t, 0, 44, 'f')

			requirePackets(t, reader.Read(1024), fresh)
		})
	}
}

// Test_Reader_Read_PartialPrefixDropKeepsSurvivingRecord verifies that
// evicting the older of two buffered records keeps the younger one intact.
func Test_Reader_Read_PartialPrefixDropKeepsSurvivingRecord(t *testing.T) {
	ring, writer := newRing(t, 1, "partial-drop", 256)

	writer.write(t, 0, 44, 's')             // stale: occupies [0,44)
	survivor := writer.write(t, 0, 48, 'v') // occupies [44,92)

	hooked := &hookedSource{real: source(t, ring, 0)}
	hooked.onIndices = func(call int) {
		// Load 2 is the recheck of the read below.
		if call != 2 {
			return
		}
		// 168 bytes do not fit in the 164 free bytes, so the write evicts
		// exactly the stale record.
		//
		// The new bytes overwrite only the stale record's start, not the
		// surviving record, and the reader does not drop it.
		writer.writeWords(t, 0, 168)
	}

	reader, err := ringshm.NewReader(0, ring.Capacity(), hooked)
	require.NoError(t, err)
	records := reader.Read(1024)
	requirePackets(t, records, survivor)
}

// Test_Reader_Read_InvalidatesCarriedPartialRecord verifies that the recheck
// also drops the bytes of a record partly buffered by an earlier read.
func Test_Reader_Read_InvalidatesCarriedPartialRecord(t *testing.T) {
	ring, writer := newRing(t, 1, "carried-partial", 128)

	writer.write(t, 0, 60, 's')

	var evictor []byte
	hooked := &hookedSource{real: source(t, ring, 0)}
	hooked.onIndices = func(call int) {
		// Load 4 is the recheck of the second read.
		//
		// Loads 1 and 2 are the first load and the recheck of the first
		// read below, where the recheck finds nothing.
		if call != 4 {
			return
		}
		// 72 bytes do not fit in the 68 free bytes while the 60-byte
		// record is still in the ring. So the write evicts that record.
		evictor = writer.writeWords(t, 0, 72)
	}

	reader, err := ringshm.NewReader(0, ring.Capacity(), hooked)
	require.NoError(t, err)

	// The read copies only the frame and the first metadata word, 12 of
	// the 60 bytes. The reader keeps them for the next call.
	require.Empty(t, reader.Read(12))

	records := reader.Read(1024)
	require.Empty(t, records, "the carried prefix plus the newly copied bytes must both be dropped")

	fresh := writer.write(t, 0, 44, 'f')

	// The evicting write committed a real record after the dropped one.
	// It comes before the fresh one. Only the partly read record must be
	// gone.
	requirePackets(t, reader.Read(1024), evictor, fresh)
}

// Test_Reader_Read_DropExceedsBufferDiscardsEverything verifies that an
// eviction past the copied bytes clears the reader's whole buffer.
func Test_Reader_Read_DropExceedsBufferDiscardsEverything(t *testing.T) {
	ring, writer := newRing(t, 1, "exceeds-buffer", 128)

	writer.write(t, 0, 44, 'a') // occupies [0,44)
	writer.write(t, 0, 44, 'b') // occupies [44,88)

	hooked := &hookedSource{real: source(t, ring, 0)}
	hooked.onCopy = func() {
		// 44 bytes do not fit in the 40 free bytes, so the write evicts
		// exactly the first record.
		//
		// The readable position moves past the 10 copied bytes.
		writer.write(t, 0, 44, 'e')
	}

	reader, err := ringshm.NewReader(0, ring.Capacity(), hooked)
	require.NoError(t, err)
	records := reader.Read(10)
	require.Empty(t, records, "a drop past the copied range must clear the whole buffer, not slice past it")
}

// Test_Reader_Read_RecordBytesAppendDoesNotCorruptLaterRecords verifies
// that records come back in order with consecutive sequence numbers, and
// that an append to one payload never overwrites the next payload.
func Test_Reader_Read_RecordBytesAppendDoesNotCorruptLaterRecords(t *testing.T) {
	ring, writer := newRing(t, 1, "bytes-append", 256)

	first := writer.write(t, 0, 44, 'f')
	second := writer.write(t, 0, 48, 's')

	reader := openReader(t, ring, 0)

	records := reader.Read(1024)
	requirePackets(t, records, first, second)
	require.Equal(t, records[0].Seqno+1, records[1].Seqno)
	for _, rec := range records {
		require.Equal(t, len(rec.Bytes), cap(rec.Bytes), "a payload must have no spare capacity")
	}
	secondPayload := slices.Clone(records[1].Bytes)

	// Both payloads share one block. This append would fit in the space of
	// the second payload if the first one had spare capacity, so it would
	// overwrite the second payload in place.
	_ = append(records[0].Bytes, []byte("XXXXXX")...)

	require.Equal(t, first, pdumptest.Packet(t, records[0].Bytes))
	require.Equal(t, secondPayload, records[1].Bytes)
}

// Test_Reader_Read_EvictionBetweenReadsDropsCarriedPartial verifies that an
// eviction between two reads drops the partly read record.
func Test_Reader_Read_EvictionBetweenReadsDropsCarriedPartial(t *testing.T) {
	ring, writer := newRing(t, 1, "evict-between", 128)

	writer.write(t, 0, 60, 's')

	reader := openReader(t, ring, 0)
	require.Empty(t, reader.Read(12), "a partial record must stay buffered")

	// 72 bytes do not fit in the 68 free bytes. So this write evicts the
	// partly read record before the next read.
	packet := writer.write(t, 0, 72, 'e')

	records := reader.Read(1024)
	require.Len(t, records, 1, "only the record written after the eviction may be returned")
	require.Equal(t, uint32(1), records[0].Seqno)
	requirePackets(t, records, packet)
}

// Test_Reader_Read_ConsecutiveRecordsReportNoLoss verifies that records read
// without any eviction, whole or carried over between reads, all report no
// lost records.
func Test_Reader_Read_ConsecutiveRecordsReportNoLoss(t *testing.T) {
	ring, writer := newRing(t, 1, "no-loss", 256)
	reader := openReader(t, ring, 0)

	var records []ringshm.Record
	for fill := range byte(3) {
		writer.write(t, 0, 44, fill)
	}
	// Small reads split records across calls.
	for reader.HasMore() {
		records = append(records, reader.Read(6)...)
	}
	for fill := range byte(2) {
		writer.write(t, 0, 44, fill)
	}
	records = append(records, reader.Read(1024)...)

	require.Len(t, records, 5)
	for _, rec := range records {
		require.Zero(t, rec.Lost, "record %d", rec.Seqno)
	}
}

// Test_Reader_Read_FirstRecordReportsNoLoss verifies that the first record a
// reader returns reports no loss, even when the writer numbered records
// before it that the reader never saw.
func Test_Reader_Read_FirstRecordReportsNoLoss(t *testing.T) {
	ring, writer := newRing(t, 1, "first-record", 256)

	for range 3 {
		writer.write(t, 0, 44, 'h')
	}
	reader, err := ringshm.NewReaderFromTail(0, ring.Capacity(), source(t, ring, 0))
	require.NoError(t, err)

	writer.write(t, 0, 44, 'f')

	records := reader.Read(1024)
	require.Len(t, records, 1)
	require.Equal(t, uint32(3), records[0].Seqno)
	require.Zero(t, records[0].Lost)
}

// Test_Reader_Read_OverwriteCountsEvictedRecords verifies that records the
// writer evicts before the reader reads them are counted on the next
// returned record.
//
// Every record written after the last read is either returned or counted
// as lost, never both, and at least one is lost.
func Test_Reader_Read_OverwriteCountsEvictedRecords(t *testing.T) {
	ring, writer := newRing(t, 1, "overwrite-loss", 128)
	reader := openReader(t, ring, 0)

	writer.write(t, 0, 44, 'a')
	require.Len(t, reader.Read(1024), 1)

	// Each record takes 44 bytes, so the 128-byte ring holds at most two
	// of the six written here.
	const written = 6
	for range written {
		writer.write(t, 0, 44, 'b')
	}

	records := reader.Read(1024)
	require.NotEmpty(t, records)
	require.Positive(t, records[0].Lost, "the eviction must be reported")
	for _, rec := range records[1:] {
		require.Zero(t, rec.Lost, "record %d follows a returned record", rec.Seqno)
	}
	require.Equal(t, written, int(records[0].Lost)+len(records))
}

// Test_Reader_Read_CorruptFrameCountsSkippedRecords verifies that the
// records a corrupt frame makes the reader skip are counted on the next
// returned record.
func Test_Reader_Read_CorruptFrameCountsSkippedRecords(t *testing.T) {
	ring, writer := newRing(t, 1, "corrupt-loss", 256)
	reader := openReader(t, ring, 0)

	// Each record takes 44 bytes, so the second one starts at offset 44.
	writer.write(t, 0, 44, 'g')
	require.Len(t, reader.Read(1024), 1)

	writer.write(t, 0, 44, 'b')
	corrupt(ring, 0, 44, 0xffffffff)
	writer.write(t, 0, 44, 's')
	require.Empty(t, reader.Read(1024))

	after := writer.write(t, 0, 44, 'a')

	records := reader.Read(1024)
	requirePackets(t, records, after)
	require.Equal(t, uint32(2), records[0].Lost, "the corrupt record and the one behind it are lost")
}

// mallocs returns the heap allocations the function made, counted as the
// testing package counts them: on one processor, from the runtime's
// statistics.
func mallocs(fn func()) uint64 {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.Mallocs - before.Mallocs
}

// Test_Reader_Read_SteadyStateAllocatesOnlyReturnedRecords verifies that a
// read after warm-up allocates only for the records it returns.
//
// Each cycle writes one 64-byte record, then reads it in four 16-byte
// reads, and only the last one completes it. The writes go through the
// dataplane helper, so only the reads are counted.
func Test_Reader_Read_SteadyStateAllocatesOnlyReturnedRecords(t *testing.T) {
	ring, writer := newRing(t, 1, "allocs", 4096)

	reader := openReader(t, ring, 0)

	reads := func() int {
		returned := 0
		for range 4 {
			returned += len(reader.Read(16))
		}
		return returned
	}
	writer.write(t, 0, 64, 'w')
	require.Equal(t, 1, reads(), "warm-up must return the record")

	const cycles = 100
	returned := 0
	var allocs uint64
	for range cycles {
		writer.write(t, 0, 64, 'w')
		allocs += mallocs(func() { returned += reads() })
	}
	require.Equal(t, cycles, returned, "every cycle must return exactly one record")
	// The call that completes the record allocates one record slice and
	// one payload block.
	require.LessOrEqual(t, float64(allocs)/cycles, 2.0)

	writer.write(t, 0, 64, 'w')
	partialReturned := 0
	partial := mallocs(func() { partialReturned += len(reader.Read(8)) })
	require.Zero(t, partialReturned, "a partial read must not return a record")
	require.Zero(t, partial, "a call completing no record must not allocate")
}

// Test_Reader_NewReader_RejectsCapacityBelowFrame verifies that a reader is
// refused when the capacity cannot hold even one record frame.
func Test_Reader_NewReader_RejectsCapacityBelowFrame(t *testing.T) {
	_, err := ringshm.NewReader(0, ringshm.RecordFrameSize-1, nil)
	require.Error(t, err)

	_, err = ringshm.NewReader(0, ringshm.RecordFrameSize, nil)
	require.NoError(t, err)
}

// Test_Reader_NewReaderFromTail_SkipsRecordsWrittenBeforeIt verifies that
// a tail reader never sees a record committed before it was created, but
// does see one committed after, while NewReader keeps seeing the whole
// history.
func Test_Reader_NewReaderFromTail_SkipsRecordsWrittenBeforeIt(t *testing.T) {
	ring, writer := newRing(t, 1, "from-tail", 128)

	writer.write(t, 0, 44, 'b')

	src := source(t, ring, 0)
	tailReader, err := ringshm.NewReaderFromTail(0, ring.Capacity(), src)
	require.NoError(t, err)
	fromStartReader, err := ringshm.NewReader(0, ring.Capacity(), src)
	require.NoError(t, err)

	require.Empty(t, tailReader.Read(1024), "a tail reader must not see a record written before it")
	require.Len(t, fromStartReader.Read(1024), 1, "NewReader must still see the ring's history")

	after := writer.write(t, 0, 44, 'a')

	requirePackets(t, tailReader.Read(1024), after)
}

// stressFrames is how many frames each round of the stress writer captures.
const stressFrames = 32

// stressFrame returns the stress writer's frame of the id: its size and
// the bytes behind its header follow from the id, which the frame carries
// first.
func stressFrame(t testing.TB, id uint32) []byte {
	frame := pdumptest.Frame(t, pdumptest.MinFrameSize+int(id%241), 0)
	binary.LittleEndian.PutUint32(frame[14:], id)
	for idx := 18; idx < len(frame); idx++ {
		frame[idx] = byte(id*7 + uint32(idx))
	}
	return frame
}

// stressRecordValid reports whether a record's payload is a whole stress
// frame, captured whole, as stressFrame builds it.
func stressRecordValid(payload []byte) bool {
	if len(payload) < int(pdumpshm.RecordHdrSize)+18 || binary.LittleEndian.Uint32(payload) != pdumpshm.RecordMagic {
		return false
	}
	packet := payload[pdumpshm.RecordHdrSize:]
	if binary.LittleEndian.Uint32(payload[4:8]) != uint32(len(packet)) {
		return false
	}
	id := binary.LittleEndian.Uint32(packet[14:])
	if len(packet) != pdumptest.MinFrameSize+int(id%241) {
		return false
	}
	for idx := 18; idx < len(packet); idx++ {
		if packet[idx] != byte(id*7+uint32(idx)) {
			return false
		}
	}
	return true
}

// Test_Reader_Stress_ConcurrentWriterNeverTears verifies that the reader
// never returns a torn record while the dataplane's writer overwrites the
// ring in another process.
//
// The ring is small, so it stays full and the writer evicts all the time.
// Every record from the first one returned on is either returned or
// counted as lost, so the loss count is exact under the race too.
func Test_Reader_Stress_ConcurrentWriterNeverTears(t *testing.T) {
	if testing.Short() {
		t.Skip("the concurrent stress is skipped in short mode")
	}
	const (
		rounds   = 8192
		capacity = 4096
	)

	ring, writer := newRing(t, 1, "stress", capacity)
	writer.capture.Link("stress", pdumpshm.DefaultSnaplen)
	reader := openReader(t, ring, 0)
	batches := make([][][]byte, rounds)
	for round := range batches {
		for idx := range stressFrames {
			batches[round] = append(batches[round], stressFrame(t, uint32(round*stressFrames+idx)))
		}
	}

	var done atomic.Bool
	var group errgroup.Group
	group.Go(func() error {
		defer done.Store(true)
		for _, frames := range batches {
			if _, err := writer.capture.Round(0, 0, frames...); err != nil {
				return err
			}
		}
		return nil
	})

	var returned, torn, lost uint64
	var firstSeqno uint32
	check := func(records []ringshm.Record) {
		for _, rec := range records {
			if returned == 0 {
				firstSeqno = rec.Seqno
			}
			returned++
			lost += uint64(rec.Lost)
			if !stressRecordValid(rec.Bytes) {
				torn++
				if torn <= 10 {
					t.Logf("torn record: seqno=%d len=%d", rec.Seqno, len(rec.Bytes))
				}
			}
		}
	}
	for {
		finished := done.Load()
		check(reader.Read(capacity))
		if finished && !reader.HasMore() {
			break
		}
	}
	require.NoError(t, group.Wait())
	written := uint64(ring.Workers()[0].Local.NextSeqno)

	t.Logf("written=%d returned=%d lost=%d torn=%d", written, returned, lost, torn)
	require.Equal(t, uint64(rounds*stressFrames), written, "the writer must commit every record")
	require.NotZero(t, returned, "the reader must keep up with some records")
	require.Zero(t, torn, "no torn record may ever be returned")
	require.Equal(t, written-uint64(firstSeqno), returned+lost,
		"every record from the first returned one on must be returned or counted as lost",
	)
}

// benchReadBudget is the byte limit of one read in the benchmarks.
//
// It matches pdump's default read chunk.
const benchReadBudget = 512 << 10

// benchRingCapacity is the ring size in the benchmarks, pdump's minimum.
const benchRingCapacity = 1 << 20

// benchRoundFrames is how many frames one round of a pass captures, well
// within the helper's packet buffers.
const benchRoundFrames = 256

// benchRecordSizes are the record lengths in the benchmarks, frame
// included.
var benchRecordSizes = []uint32{64, 1500}

// readerBenchStats accumulates what a benchmarked reader returned.
type readerBenchStats struct {
	records uint64
	bytes   uint64
}

func (m *readerBenchStats) add(records []ringshm.Record) {
	m.records += uint64(len(records))
	for _, rec := range records {
		m.bytes += uint64(ringshm.RecordFrameSize) + uint64(len(rec.Bytes))
	}
}

// report reports the cost per record and the throughput over the timed
// part of the run.
func (m *readerBenchStats) report(b *testing.B) {
	b.Helper()
	if m.records == 0 {
		b.Fatal("the reader returned no records")
	}
	secs := b.Elapsed().Seconds()
	b.ReportMetric(secs*1e9/float64(m.records), "ns/record")
	b.ReportMetric(float64(m.records)/secs, "records/s")
	b.ReportMetric(float64(m.bytes)/secs/1e6, "MB/s")
}

// Benchmark_Reader_Read_Prefilled measures the reader's own cost while no
// writer runs.
//
// The cost covers the copy out of the shared-memory ring, the recheck and
// the parsing, per record and per byte. Each pass fills the ring with the
// timer stopped. Then it reads the ring until empty, with reads of the
// size pdump uses.
func Benchmark_Reader_Read_Prefilled(b *testing.B) {
	for _, size := range benchRecordSizes {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) {
			ring, writer := newRing(b, 1, "bench", benchRingCapacity)
			reader := openReader(b, ring, 0)

			captured := size - pdumptest.RecordOverhead
			writer.capture.Link("bench", captured)
			frame := pdumptest.Frame(b, max(int(captured), pdumptest.MinFrameSize), 'b')
			perPass := benchRingCapacity / ((size + 3) &^ 3)
			frames := slices.Repeat([][]byte{frame}, benchRoundFrames)

			var stats readerBenchStats
			for b.Loop() {
				b.StopTimer()
				for written := uint32(0); written < perPass; written += benchRoundFrames {
					writer.capture.Write(0, frames[:min(benchRoundFrames, perPass-written)]...)
				}
				b.StartTimer()

				for reader.HasMore() {
					stats.add(reader.Read(benchReadBudget))
				}
			}
			b.StopTimer()
			if want := uint64(b.N) * uint64(perPass); stats.records != want {
				b.Fatalf("read %d records, want %d", stats.records, want)
			}
			stats.report(b)
		})
	}
}

// memSource is an in-memory record source whose positions a test sets
// directly.
//
// It records the start and size of every copy, so a test can see where the
// reader reads.
type memSource struct {
	data            []byte
	write, readable uint64
	copies          [][2]uint64
}

func (m *memSource) Indices() (uint64, uint64) {
	return m.write, m.readable
}

func (m *memSource) CopyRange(dst []byte, start, size uint64) {
	if uint64(len(dst)) != size {
		panic(fmt.Sprintf("copy of %d bytes into %d", size, len(dst)))
	}
	m.copies = append(m.copies, [2]uint64{start, size})
	mask := uint64(len(m.data) - 1)
	for idx := range dst {
		dst[idx] = m.data[(start+uint64(idx))&mask]
	}
}

// emptyRecords returns a source holding one empty record per given sequence
// number, laid out from offset 0 and all published.
func emptyRecords(seqnos ...uint32) *memSource {
	src := &memSource{data: make([]byte, 64)}
	for idx, seqno := range seqnos {
		offset := idx * int(ringshm.RecordFrameSize)
		binary.LittleEndian.PutUint32(src.data[offset:], ringshm.RecordFrameSize)
		binary.LittleEndian.PutUint32(src.data[offset+4:], seqno)
	}
	src.write = uint64(len(seqnos)) * uint64(ringshm.RecordFrameSize)
	return src
}

// Test_Reader_Read_LostAcrossSeqnoWrap verifies that the loss count wraps
// with the writer's 32-bit sequence number.
func Test_Reader_Read_LostAcrossSeqnoWrap(t *testing.T) {
	cases := []struct {
		name   string
		seqnos []uint32
		lost   []uint32
	}{
		{
			name:   "consecutive across the wrap report no loss",
			seqnos: []uint32{0xfffffffe, 0xffffffff, 0, 1},
			lost:   []uint32{0, 0, 0, 0},
		},
		{
			name:   "gap across the wrap counts only the skipped numbers",
			seqnos: []uint32{0xfffffffe, 2},
			lost:   []uint32{0, 3},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := ringshm.NewReader(0, 64, emptyRecords(tc.seqnos...))
			require.NoError(t, err)

			records := reader.Read(1024)
			lost := make([]uint32, 0, len(records))
			for _, rec := range records {
				lost = append(lost, rec.Lost)
			}
			require.Equal(t, tc.lost, lost)
		})
	}
}

// fuzzStep is the encoded size of one fuzz step: the write and readable
// positions as 32-bit words and the read budget as a 16-bit word.
const fuzzStep = 10

// fuzzFrames returns a ring of the given capacity with frames of the given
// lengths laid out from a logical offset, each at the next 4-byte boundary.
func fuzzFrames(capacity, offset uint32, lengths ...uint32) []byte {
	ring := make([]byte, capacity)
	for seqno, length := range lengths {
		frame := binary.LittleEndian.AppendUint32(nil, length)
		frame = binary.LittleEndian.AppendUint32(frame, uint32(seqno))
		for idx, b := range frame {
			ring[(offset+uint32(idx))&(capacity-1)] = b
		}
		offset += (max(length, ringshm.RecordFrameSize) + 3) &^ 3
	}
	return ring
}

// fuzzSteps encodes steps given as write, readable and budget triples.
func fuzzSteps(triples ...uint32) []byte {
	var steps []byte
	for idx := 0; idx+2 < len(triples); idx += 3 {
		steps = binary.LittleEndian.AppendUint32(steps, triples[idx])
		steps = binary.LittleEndian.AppendUint32(steps, triples[idx+1])
		steps = binary.LittleEndian.AppendUint16(steps, uint16(triples[idx+2]))
	}
	return steps
}

// Fuzz_Reader_Read verifies that the reader stays sound for any ring bytes
// and any positions a corrupt or racing writer may publish.
//
// Every read must return without a panic. With a nonzero budget it makes
// progress while data is pending. Its copies never move behind earlier ones,
// and records never claim more bytes than were copied. Each record fits the
// ring, owns its payload capacity and carries the reader's worker.
func Fuzz_Reader_Read(f *testing.F) {
	// Capacity 64 is shift 3. Valid records, read whole and then in pieces
	// that carry a partial record over, also across the physical end.
	f.Add(byte(3), fuzzFrames(64, 0, 8, 12, 17), fuzzSteps(40, 0, 1024))
	f.Add(byte(3), fuzzFrames(64, 0, 8, 12, 17), fuzzSteps(40, 0, 5, 40, 0, 13, 40, 0, 1024))
	f.Add(byte(3), fuzzFrames(64, 52, 8, 12, 17), fuzzSteps(92, 52, 7, 92, 52, 1024))
	for _, length := range []uint32{0, 4, 7, 8, 64, 65, 0xffffffff} {
		f.Add(byte(3), fuzzFrames(64, 0, length), fuzzSteps(64, 0, 1024, 128, 64, 1024))
	}
	// Readable ahead of write, write far ahead of readable, an empty ring.
	f.Add(byte(3), fuzzFrames(64, 0, 8), fuzzSteps(8, 100, 1024, 8, 0, 1024))
	f.Add(byte(3), fuzzFrames(64, 0, 8, 8), fuzzSteps(640, 0, 1024, 640, 600, 1024))
	f.Add(byte(0), []byte(nil), fuzzSteps(0, 0, 1024))

	f.Fuzz(func(t *testing.T, capShift byte, ring []byte, steps []byte) {
		const worker = 7

		capacity := uint32(8) << (capShift % 10)
		src := &memSource{data: make([]byte, capacity)}
		copy(src.data, ring)
		reader, err := ringshm.NewReader(worker, capacity, src)
		require.NoError(t, err)

		// The step cap bounds the run; each read is linear in its budget.
		var cursor, copied, returned uint64
		for n := 0; n < 64 && len(steps) >= fuzzStep; n++ {
			src.write = uint64(binary.LittleEndian.Uint32(steps[0:4]))
			src.readable = uint64(binary.LittleEndian.Uint32(steps[4:8]))
			maxBytes := uint32(binary.LittleEndian.Uint16(steps[8:10])) % (4*capacity + 1)
			steps = steps[fuzzStep:]

			hadMore := reader.HasMore()
			src.copies = src.copies[:0]
			records := reader.Read(maxBytes)

			for _, c := range src.copies {
				require.GreaterOrEqual(t, c[0], cursor, "copy moved behind an earlier one")
				cursor = c[0] + c[1]
				copied += c[1]
			}
			if hadMore && maxBytes > 0 {
				require.True(t, len(src.copies) > 0 || !reader.HasMore(), "read made no progress")
			}
			for _, rec := range records {
				require.Equal(t, uint16(worker), rec.Worker)
				require.LessOrEqual(t, uint64(len(rec.Bytes))+uint64(ringshm.RecordFrameSize), uint64(capacity))
				require.Equal(t, len(rec.Bytes), cap(rec.Bytes))
				returned += uint64(len(rec.Bytes)) + uint64(ringshm.RecordFrameSize)
			}
			require.LessOrEqual(t, returned, copied, "records claim more bytes than were copied")
		}
	})
}
