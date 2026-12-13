package ring

import (
	"context"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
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

// runReading hands every record read from the ring to the receiver until
// the read ends, then leaves the ring's readers.
//
// The read ends when the context ends, when the ring is deleted, when the
// service shuts down, or when a record cannot be sent. It returns once
// nothing reads the ring any more, so a delete waiting for the read goes on
// as soon as it does, whether or not the receiver is still taking its last
// record: a record is a copy and holds no ring memory. A record that could
// not be sent is the result, a deleted ring reports NotFound, and any other
// end reports nothing.
func (m *RingService) runReading(
	ctx context.Context,
	entry *ringEntry,
	reading *ringshm.Stream,
	send func(*ringpb.Record) error,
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

	var sendErr error
	for capture := range reading.Records() {
		err := send(recordProto(capture))
		if err == nil {
			continue
		}
		// A receiver that takes no more records ends the read.
		sendErr = err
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

// ReadRecords streams the captured packets written into the named ring.
//
// The read starts at the ring's write position and every stream reads
// through its own positions, so streams do not disturb one another. The
// response headers arrive once the stream is open: whatever is written into
// the ring from then on reaches the client. The stream continues until the
// client disconnects, the service shuts down, the ring is deleted or a
// record cannot be sent. A deleted ring ends it with NotFound, as a read of
// an unknown ring starts, so a client restarts the same way after either.
func (m *RingService) ReadRecords(
	req *ringpb.ReadRecordsRequest,
	stream grpc.ServerStreamingServer[ringpb.Record],
) error {
	entry, reading, err := m.openReading(req.GetName())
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

// recordProto is the record a stream hands a client for one captured
// packet.
func recordProto(capture ringshm.CaptureRecord) *ringpb.Record {
	return &ringpb.Record{
		Meta: &ringpb.RecordMeta{
			Timestamp:   capture.Timestamp,
			DataSize:    uint32(len(capture.Data)),
			PacketLen:   capture.PacketLen,
			WorkerIdx:   capture.WorkerIdx,
			PipelineIdx: capture.PipelineIdx,
			Queue:       uint32(capture.Queue),
			DeviceId:    uint32(capture.DeviceId),
		},
		Data:       capture.Data,
		LostBefore: capture.Lost,
	}
}
