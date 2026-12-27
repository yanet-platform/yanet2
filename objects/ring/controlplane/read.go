package ring

import (
	"context"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// openReading starts a read of the named ring and joins it to the ring's
// readers.
//
// The read has a reader on every worker ring of the ring, each at the
// ring's write position. A read holds no lease, so it keeps nobody from
// deleting its ring: it joins the readers while the service lock keeps a
// delete of the ring out, and a delete from then on ends the read and waits
// for it to leave. Whoever takes the read leaves the readers once the read
// ended, or at once when the read cannot be run. An unknown ring reports
// NotFound and a ring that cannot be read Internal.
func (m *RingService) openReading(name string) (*ringEntry, *ringshm.Stream, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.rings[name]
	if !ok {
		return nil, nil, status.Errorf(codes.NotFound, "ring %q not found", name)
	}
	reading, err := m.newReading(entry)
	if err != nil {
		return nil, nil, status.Errorf(codes.Internal, "ring %q is not readable: %v", name, err)
	}
	// The read joins the readers once nothing can fail any more: a read
	// that never started has nobody to leave them.
	entry.JoinReaders()

	return entry, reading, nil
}

// newReading positions a reader on every worker ring of the entry's ring,
// at the ring's write position.
//
// It reads the ring's memory, so the caller holds the service lock, which
// keeps a delete of the ring out until the read joined the readers.
func (m *RingService) newReading(entry *ringEntry) (*ringshm.Stream, error) {
	sources, err := entry.Object.Sources()
	if err != nil {
		return nil, err
	}
	return ringshm.NewStream(sources, entry.Object.Capacity(), ringshm.WithStreamLog(m.log))
}

// runReading releases the ring as soon as its readers stop, even if a
// slow client is still receiving a batch.
//
// A batch owns its bytes. Cancellation, deletion, shutdown or a failed
// send stops the readers. A send failure takes precedence over NotFound
// when the ring was deleted during the send.
func (m *RingService) runReading(
	ctx context.Context,
	entry *ringEntry,
	reading *ringshm.Stream,
	send func(*xgrpc.FlatBuffer[ringfb.RecordBatch]) error,
) error {
	ctx, cancel := entry.Reading(ctx)
	defer cancel()

	var group errgroup.Group
	group.Go(func() error {
		// The read is a reader of the ring exactly as long as it reads it.
		defer entry.LeaveReaders()
		reading.Run(ctx)
		return nil
	})

	sendErr := sendBatches(reading.Batches(), send)
	if sendErr != nil {
		cancel()
	}
	group.Wait()
	if sendErr != nil {
		return sendErr
	}
	// The ring may have been deleted under the read. A shutdown ends a
	// read the same way, so the two are told apart by what ended the ring's
	// life.
	if entry.Deleted() {
		return status.Errorf(codes.NotFound, "ring %q was deleted while being read", entry.Name)
	}
	return nil
}

// ReadRecords streams batches of new captures from the named ring.
//
// The response headers signal that independent readers are in position
// at each worker's current write position. A missing ring or deletion
// during a read ends the stream with NotFound.
func (m *RingService) ReadRecords(
	req *ringfb.ReadRecordsRequest,
	stream grpc.ServerStreamingServer[xgrpc.FlatBuffer[ringfb.RecordBatch]],
) error {
	entry, reading, err := m.openReading(string(req.Name()))
	if err != nil {
		return err
	}
	if err := stream.SendHeader(nil); err != nil {
		// The read never started, so it reads nothing.
		entry.LeaveReaders()
		return err
	}

	err = m.runReading(stream.Context(), entry, reading, stream.Send)
	if err != nil {
		return err
	}
	// A client that abandoned the stream gets its own error, while a
	// shutdown ends it without one.
	return stream.Context().Err()
}

// Shutdown ends every stream reading a ring.
//
// Each read returns only after its readers stopped, so the shared memory may
// be released once the callers have drained.
func (m *RingService) Shutdown() {
	m.stop()
}
