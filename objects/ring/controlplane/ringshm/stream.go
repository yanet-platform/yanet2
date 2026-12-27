//go:build linux && (amd64 || arm64)

package ringshm

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// captureHeaderSize is the size of the capture header in front of the
// packet bytes of a record.
const captureHeaderSize = uint32(unsafe.Sizeof(layout.PdumpRecordHdr{}))

// captureMagic is the value the capture header of a record opens with.
const captureMagic = uint32(layout.PdumpRecordMagic)

// readChunkBytes bounds the work of one read from a busy worker.
//
// The budget scales with the configured packet buffer size.
const readChunkBytes = 32 * uint32(layout.MbufMaxSize)

// wakerStartInterval is the waker's poll interval right after any poll found
// data, and what a poll that finds data resets it to.
const wakerStartInterval = 100 * time.Microsecond

// wakerMaxInterval caps the exponential backoff an empty poll grows the
// waker's interval to, so an idle ring polls at most this often.
const wakerMaxInterval = 10 * time.Millisecond

// MaxBatchRecords bounds the number of captures in one worker's batch.
//
// A read may finish a packet started by the previous read. That packet
// can add up to 65535 bytes of data beyond the current read's byte limit.
const MaxBatchRecords = 1024

// CaptureRecord is one captured packet read from a worker's ring.
type CaptureRecord struct {
	// Timestamp is when the dataplane captured the packet, on its clock.
	Timestamp uint64
	// PacketLen is the length of the whole packet, kept bytes or not.
	PacketLen uint32
	// WorkerIdx is the worker that captured the packet.
	WorkerIdx uint32
	// PipelineIdx is the pipeline the packet was captured on.
	PipelineIdx uint32
	// DeviceId is the device whose pipeline the packet was captured on.
	DeviceId uint16
	// Queue is the packet list the packet was taken from, a mode bitmap.
	Queue uint8
	// Lost is the number of records the worker's ring lost since the
	// previous record handed on from it.
	//
	// The losses pile up across the records dropped for a missing or broken
	// capture header, until the next record handed on. The first record
	// handed on reports none: it has no predecessor to lose records after.
	Lost uint64
	// Data is the bytes the capture kept of the packet.
	Data []byte
}

// parseCapture rejects invalid headers and captures longer than the
// pdump writer's 16-bit length field permits.
func parseCapture(payload []byte) (capture CaptureRecord, ok bool) {
	if len(payload) < int(captureHeaderSize) || len(payload) > int(captureHeaderSize)+math.MaxUint16 {
		return CaptureRecord{}, false
	}
	if binary.LittleEndian.Uint32(payload[0:4]) != captureMagic {
		return CaptureRecord{}, false
	}

	capture.PacketLen = binary.LittleEndian.Uint32(payload[4:8])
	capture.Timestamp = binary.LittleEndian.Uint64(payload[8:16])
	capture.WorkerIdx = binary.LittleEndian.Uint32(payload[16:20])
	capture.PipelineIdx = binary.LittleEndian.Uint32(payload[20:24])
	capture.DeviceId = binary.LittleEndian.Uint16(payload[26:28])
	capture.Queue = payload[28]
	capture.Data = payload[captureHeaderSize:]
	return capture, true
}

// Stream is one read session over the worker rings of one ring object.
//
// Every worker ring is read through its own reader from the position the
// stream opened at, so a stream carries what is written after it opened and
// none of the ring's history, and two streams never disturb each other. Its
// readers read the ring's memory, so the ring must stay allocated until the
// stream ran to its end.
type Stream struct {
	readers []*Reader
	batches chan []CaptureRecord
	log     *zap.Logger
}

// StreamOption configures a Stream.
type StreamOption func(*streamOptions)

type streamOptions struct {
	Log *zap.Logger
}

func newStreamOptions() *streamOptions {
	return &streamOptions{
		Log: zap.NewNop(),
	}
}

// WithStreamLog sets the stream's logger.
func WithStreamLog(log *zap.Logger) StreamOption {
	return func(o *streamOptions) {
		o.Log = log
	}
}

// NewStream opens a reader on every source, each from the source's current
// write position.
//
// The sources are one ring's worker rings in worker order and the capacity
// is that ring's. A capacity below the record frame size is refused: no
// record fits such a ring, so every length would look corrupt.
func NewStream(sources []RecordSource, capacity uint32, options ...StreamOption) (*Stream, error) {
	opts := newStreamOptions()
	for _, option := range options {
		option(opts)
	}

	readers := make([]*Reader, 0, len(sources))
	for idx, source := range sources {
		reader, err := NewReaderFromTail(uint16(idx), capacity, source)
		if err != nil {
			return nil, err
		}
		readers = append(readers, reader)
	}

	return &Stream{
		readers: readers,
		batches: make(chan []CaptureRecord, 1),
		log:     opts.Log,
	}, nil
}

// Batches preserves capture order within each worker.
//
// The receiver owns each batch. Batches from different workers can
// interleave. The channel closes when all readers have stopped.
func (m *Stream) Batches() <-chan []CaptureRecord {
	return m.batches
}

// Run reads the worker rings until the context ends.
//
// The reader skips malformed captures and logs the first drop and the
// final count per worker. Once the stream returns, all readers and the
// poller have stopped and the caller can release the ring's memory.
func (m *Stream) Run(ctx context.Context) {
	wakers := newWakers(len(m.readers))
	var group errgroup.Group
	// The waker reads the rings too, so it runs in the same group and the
	// stream does not return before it stops.
	group.Go(func() error {
		m.runWaker(ctx, wakers)
		return nil
	})
	for idx, reader := range m.readers {
		group.Go(func() error {
			m.readWorker(ctx, idx, reader, wakers[idx])
			return nil
		})
	}
	_ = group.Wait()
	close(m.batches)
}

// readWorker hands one worker's records to the stream until the context
// ends.
//
// It sleeps on its wake-up channel whenever its ring holds nothing unread,
// so an idle ring costs no polling but the waker's.
func (m *Stream) readWorker(ctx context.Context, idx int, reader *Reader, waker <-chan struct{}) {
	var malformed int
	defer func() {
		if malformed > 0 {
			m.log.Warn("dropped malformed ring records in this stream",
				zap.Int("worker", idx),
				zap.Int("count", malformed),
			)
		}
	}()

	var lost uint64
	var delivered bool
	for {
		// Forward partial batches immediately. Splitting large reads gives
		// other workers a chance to send between batches.
		for chunk := range slices.Chunk(reader.Read(readChunkBytes), MaxBatchRecords) {
			var batch []CaptureRecord
			for pos, record := range chunk {
				if delivered {
					lost += uint64(record.Lost)
				}
				capture, ok := parseCapture(record.Bytes)
				if !ok {
					if malformed == 0 {
						m.log.Warn("dropped the first malformed ring record in this stream",
							zap.Int("worker", idx),
							zap.Int("len", len(record.Bytes)),
						)
					}
					malformed++
					continue
				}
				if batch == nil {
					batch = make([]CaptureRecord, 0, len(chunk)-pos)
				}
				capture.Lost = lost
				batch = append(batch, capture)
				delivered = true
				lost = 0
			}
			if len(batch) == 0 {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case m.batches <- batch:
			}
		}
		if reader.HasMore() {
			// A ring that keeps offering records must not keep the reader
			// from seeing the end of its context: a delete of the ring waits
			// for the reader to leave.
			select {
			case <-ctx.Done():
				return
			default:
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-waker:
		}
	}
}

// newWakers returns one wake-up channel per reader, each holding at most one
// pending wake-up.
func newWakers(count int) []chan struct{} {
	wakers := make([]chan struct{}, count)
	for idx := range wakers {
		wakers[idx] = make(chan struct{}, 1)
	}
	return wakers
}

// runWaker polls every reader's source for new data and notifies the
// matching channel until the context ends.
//
// It polls at the start interval right after a poll actually woke an idle
// reader, and doubles its interval otherwise, up to the max interval. A
// reader that already has an unconsumed wake-up pending does not reset the
// interval: it is busy, not idle, and unread data sitting behind a slow
// consumer must not keep the waker spinning at its fastest rate forever. One
// timer serves every poll, so a busy ring does not allocate a timer per
// poll.
func (m *Stream) runWaker(ctx context.Context, wakers []chan struct{}) {
	interval := wakerStartInterval
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		woke := false
		for idx, reader := range m.readers {
			if !reader.HasMore() {
				continue
			}
			select {
			case wakers[idx] <- struct{}{}:
				woke = true
			default: // the reader has not drained the last wake-up yet
			}
		}

		if woke {
			interval = wakerStartInterval
		} else {
			interval *= 2
			if interval > wakerMaxInterval {
				interval = wakerMaxInterval
			}
		}

		timer.Reset(interval)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}
