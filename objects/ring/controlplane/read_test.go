package ring_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
)

// recordsTimeout bounds how long a test waits for the records of a stream;
// the waker polls an idle ring no later than ten milliseconds after a write.
const recordsTimeout = 30 * time.Second

// openRecords starts a stream of the named ring's records and waits until
// the service opened its readers, which the stream's response headers
// announce.
//
// Whatever is written into the ring after it returns reaches the stream. It
// fails the test when the service refuses the stream.
func openRecords(
	t *testing.T,
	ctx context.Context,
	client ringpb.RingServiceClient,
	name string,
) ringpb.RingService_ReadRecordsClient {
	t.Helper()

	stream, err := client.ReadRecords(ctx, &ringpb.ReadRecordsRequest{Name: name})
	require.NoError(t, err)
	_, err = stream.Header()
	require.NoError(t, err)
	return stream
}

// recvRecord waits for the stream's next record, failing the test when the
// stream ends or its context expires first.
func recvRecord(t *testing.T, stream ringpb.RingService_ReadRecordsClient) *ringpb.Record {
	t.Helper()

	record, err := stream.Recv()
	require.NoError(t, err, "no record arrived before the stream ended")
	return record
}

// requireRecord fails unless the record is the packet a capture kept of the
// frame the fixture wrote: the bytes, their number, the whole frame's
// length and the worker that captured it, with nothing lost before it.
func requireRecord(t *testing.T, record *ringpb.Record, packet []byte) {
	t.Helper()

	require.Equal(t, packet, record.GetData())
	require.Equal(t, uint32(len(packet)), record.GetMeta().GetDataSize())
	require.Equal(t, uint32(pdumptest.MinFrameSize), record.GetMeta().GetPacketLen())
	require.Equal(t, uint32(0), record.GetMeta().GetWorkerIdx())
	require.Equal(t, pdumpshm.DefaultMode, record.GetMeta().GetQueue())
	require.Equal(t, uint64(0), record.GetLostBefore())
	require.Positive(t, record.GetMeta().GetTimestamp())
}

// requireQuiet fails when a fresh stream of the named ring delivers a
// record within the wait, which spans several of the waker's longest poll
// intervals.
func (m *ringFixture) requireQuiet(t *testing.T, name string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	stream := openRecords(t, ctx, m.client, name)

	record, err := stream.Recv()
	require.Nil(t, record, "a record arrived although nothing was written after the stream opened")
	require.Equal(t, codes.DeadlineExceeded, status.Code(err), "the quiet stream must end on its own deadline")
}

// heldStream is a server stream whose first send holds its record until the
// test lets it go, as the stream of a client that takes no record does.
//
// The held send succeeds once it goes, as if the client had caught up.
// Every later send fails, as if the client had gone.
type heldStream struct {
	grpc.ServerStream

	ctx     context.Context
	opened  chan struct{}
	sending chan struct{}
	goOn    chan struct{}
	// first marks the send still to hold.
	first bool
}

// newHeldStream returns a stream of the context that holds its first send.
func newHeldStream(ctx context.Context) *heldStream {
	return &heldStream{
		ctx:     ctx,
		opened:  make(chan struct{}),
		sending: make(chan struct{}),
		goOn:    make(chan struct{}),
		first:   true,
	}
}

func (m *heldStream) Context() context.Context {
	return m.ctx
}

func (m *heldStream) SendHeader(metadata.MD) error {
	close(m.opened)
	return nil
}

// requireOpened fails the test unless the service opened the stream.
func (m *heldStream) requireOpened(t *testing.T) {
	t.Helper()

	select {
	case <-m.opened:
	case <-time.After(5 * time.Second):
		t.Fatal("the service did not open the stream")
	}
}

// Send holds the first record. The stream's handler is the only caller, so
// the flag needs no lock.
func (m *heldStream) Send(*ringpb.Record) error {
	if !m.first {
		return errors.New("the client is gone")
	}
	m.first = false
	close(m.sending)
	<-m.goOn
	return nil
}

// requireSending fails the test unless a send of the stream was called.
func (m *heldStream) requireSending(t *testing.T) {
	t.Helper()

	select {
	case <-m.sending:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream was not given a record to send")
	}
}

// letGo ends the hold on the stream's first send.
func (m *heldStream) letGo() {
	close(m.goOn)
}

// unopenedStream is a server stream whose response headers cannot be sent,
// as that of a client that is gone before its read opened.
type unopenedStream struct {
	heldStream
}

// newUnopenedStream returns a stream of the context that cannot be opened.
func newUnopenedStream(ctx context.Context) *unopenedStream {
	return &unopenedStream{heldStream: *newHeldStream(ctx)}
}

// SendHeader fails: the client is gone.
func (m *unopenedStream) SendHeader(metadata.MD) error {
	return errors.New("the client is gone")
}

// Test_RingService_ReadRecords_StreamsCapturedPackets verifies that a
// stream of a ring delivers the packets the capture writes into it, each
// with the bytes it kept, their number and the capturing worker.
func Test_RingService_ReadRecords_StreamsCapturedPackets(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)
	ctx, cancel := context.WithTimeout(t.Context(), recordsTimeout)
	t.Cleanup(cancel)
	stream := openRecords(t, ctx, fixture.client, "captures")

	first := fixture.write(t, "captures", 1)
	second := fixture.write(t, "captures", 2)
	fixture.capture.Unlink()

	requireRecord(t, recvRecord(t, stream), first)
	requireRecord(t, recvRecord(t, stream), second)
}

// Test_RingService_ReadRecords_UnknownName_NotFound verifies that reading a
// name no ring is registered under ends the stream with NotFound.
func Test_RingService_ReadRecords_UnknownName_NotFound(t *testing.T) {
	fixture := newRingFixture(t)

	stream, err := fixture.client.ReadRecords(t.Context(), &ringpb.ReadRecordsRequest{Name: "missing"})
	require.NoError(t, err)
	_, err = stream.Recv()

	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_RingService_ReadRecords_RejectsInvalidRequest verifies that a request
// the validation refuses ends its stream with InvalidArgument, as on a
// gateway that validates every message a handler receives.
func Test_RingService_ReadRecords_RejectsInvalidRequest(t *testing.T) {
	fixture := newRingFixture(t)

	stream, err := fixture.client.ReadRecords(t.Context(), &ringpb.ReadRecordsRequest{Name: "a\x00b"})
	require.NoError(t, err)
	_, err = stream.Recv()

	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// Test_RingService_ReadRecords_StartsAtWritePosition verifies that a stream
// opens at the ring's write position: once its headers arrived it replays
// nothing written before and carries what is written after.
func Test_RingService_ReadRecords_StartsAtWritePosition(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)
	fixture.write(t, "captures", 1)
	ctx, cancel := context.WithTimeout(t.Context(), recordsTimeout)
	t.Cleanup(cancel)
	stream := openRecords(t, ctx, fixture.client, "captures")

	after := fixture.write(t, "captures", 2)
	fixture.capture.Unlink()

	requireRecord(t, recvRecord(t, stream), after)
	fixture.requireQuiet(t, "captures")
}

// Test_RingService_ReadRecords_StreamsAreIndependent verifies that two
// streams of one ring each carry every record written into it, so a reader
// never takes what another one is to read.
func Test_RingService_ReadRecords_StreamsAreIndependent(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)
	ctx, cancel := context.WithTimeout(t.Context(), recordsTimeout)
	t.Cleanup(cancel)
	first := openRecords(t, ctx, fixture.client, "captures")
	second := openRecords(t, ctx, fixture.client, "captures")

	one := fixture.write(t, "captures", 1)
	two := fixture.write(t, "captures", 2)
	fixture.capture.Unlink()

	requireRecord(t, recvRecord(t, first), one)
	requireRecord(t, recvRecord(t, first), two)
	requireRecord(t, recvRecord(t, second), one)
	requireRecord(t, recvRecord(t, second), two)
}

// Test_RingService_ReadRecords_DeleteRingEndsStreamWithNotFound verifies
// that a stream holds no lease: the ring it reads is deleted without a
// refusal, the delete returns on its own, and the stream ends with NotFound.
func Test_RingService_ReadRecords_DeleteRingEndsStreamWithNotFound(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)
	stream := openRecords(t, t.Context(), fixture.client, "captures")
	packet := fixture.write(t, "captures", 1)
	requireRecord(t, recvRecord(t, stream), packet)
	fixture.capture.Unlink()

	require.NoError(t, fixture.delete(t, "captures"), "a stream must not hold its ring from a delete")
	require.Empty(t, fixture.list(t))
	require.False(t, fixture.exists(t, "captures"))

	_, err := stream.Recv()
	require.Equal(t, codes.NotFound, status.Code(err), "the stream of a deleted ring must end as one of an unknown ring")
}

// Test_RingService_ReadRecords_ReadsTheRingUnderTheNameAfterADelete verifies
// that a client restarts a read the same way after its ring was deleted and
// created again: the old stream is ended, and a new one reads the new ring.
func Test_RingService_ReadRecords_ReadsTheRingUnderTheNameAfterADelete(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)
	old := openRecords(t, t.Context(), fixture.client, "captures")
	packet := fixture.write(t, "captures", 1)
	requireRecord(t, recvRecord(t, old), packet)
	fixture.capture.Unlink()

	require.NoError(t, fixture.delete(t, "captures"))
	fixture.create(t, "captures", 4096)

	_, err := old.Recv()
	require.Equal(t, codes.NotFound, status.Code(err))

	reopened := openRecords(t, t.Context(), fixture.client, "captures")
	packet = fixture.write(t, "captures", 2)
	fixture.capture.Unlink()
	requireRecord(t, recvRecord(t, reopened), packet)
}

// Test_RingService_ReadRecords_SlowReaderDoesNotDelayDelete verifies that a
// client that takes no record off its stream does not hold up the delete of
// the ring it reads.
//
// The delete ends the stream's read and returns once the read stopped
// reading the ring. The record the stream is still sending is a copy and
// keeps no ring memory, so the delete does not wait for the client to take
// it.
func Test_RingService_ReadRecords_SlowReaderDoesNotDelayDelete(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)

	held := newHeldStream(t.Context())
	ended := make(chan error, 1)
	go func() {
		ended <- fixture.service.ReadRecords(&ringpb.ReadRecordsRequest{Name: "captures"}, held)
	}()
	// A stream opens at the ring's write position, so the record must come
	// after the stream did.
	held.requireOpened(t)
	fixture.write(t, "captures", 1)
	fixture.capture.Unlink()
	held.requireSending(t)

	// The delete is bounded: one that waited for the held send would never
	// return.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := fixture.client.DeleteRing(ctx, &ringpb.DeleteRingRequest{Name: "captures"})
	require.NoError(t, err, "the delete must not wait for a client that takes no record")
	require.Empty(t, fixture.list(t))

	held.letGo()
	select {
	case err := <-ended:
		require.Equal(t, codes.NotFound, status.Code(err), "the read must end as deleted once its send returned")
	case <-time.After(5 * time.Second):
		t.Fatal("the read did not end once the held send returned")
	}
}

// Test_RingService_ReadRecords_UnopenedStreamLeavesRingDeletable verifies
// that a read whose stream cannot be opened leaves the ring's readers: a
// read that stayed would hold every later delete of the ring forever.
func Test_RingService_ReadRecords_UnopenedStreamLeavesRingDeletable(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)

	err := fixture.service.ReadRecords(
		&ringpb.ReadRecordsRequest{Name: "captures"}, newUnopenedStream(t.Context()),
	)
	require.Error(t, err, "a stream that cannot be opened fails its read")

	// The delete is bounded: one that waited for a read that never left
	// would never return.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = fixture.client.DeleteRing(ctx, &ringpb.DeleteRingRequest{Name: "captures"})
	require.NoError(t, err, "the delete must not wait for a read that could not be run")
	require.Empty(t, fixture.list(t))
}

// Test_RingService_ReadRecords_ShutdownEndsStreamsWithoutError verifies
// that a shutdown ends a stream as a complete one, and that the rings stay
// deletable after it.
func Test_RingService_ReadRecords_ShutdownEndsStreamsWithoutError(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)
	// Bounded, so that a shutdown that leaves the stream open ends the test
	// on a failed assertion rather than on a blocked receive.
	ctx, cancel := context.WithTimeout(t.Context(), recordsTimeout)
	t.Cleanup(cancel)
	stream := openRecords(t, ctx, fixture.client, "captures")
	packet := fixture.write(t, "captures", 1)
	requireRecord(t, recvRecord(t, stream), packet)
	fixture.capture.Unlink()

	fixture.service.Shutdown()

	_, err := stream.Recv()
	require.ErrorIs(t, err, io.EOF, "a shutdown must end the stream without an error")
	require.NoError(t, fixture.delete(t, "captures"), "a ring must stay deletable after a shutdown")
}

// Test_RingService_ReadRecords_AbandonedStreamLeavesRingToANewOne verifies
// that a stream opened after a client abandoned the ring's stream reads
// what is written into the ring.
func Test_RingService_ReadRecords_AbandonedStreamLeavesRingToANewOne(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)
	ctx, cancel := context.WithCancel(t.Context())
	abandoned := openRecords(t, ctx, fixture.client, "captures")
	packet := fixture.write(t, "captures", 1)
	requireRecord(t, recvRecord(t, abandoned), packet)

	cancel()

	reopened := openRecords(t, t.Context(), fixture.client, "captures")
	packet = fixture.write(t, "captures", 2)
	fixture.capture.Unlink()
	requireRecord(t, recvRecord(t, reopened), packet)
}

// Test_RingService_ReadRecords_ClientCancellationEndsRead verifies that a
// stream its client abandons ends its read: the service's side of the
// stream returns once the client's context ends.
//
// A read that outlived its client would read the ring until the ring is
// deleted, and the web page abandons a stream each time it switches away
// from a capture.
func Test_RingService_ReadRecords_ClientCancellationEndsRead(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "captures", 4096)

	ctx, cancel := context.WithCancel(t.Context())
	stream := newHeldStream(ctx)
	ended := make(chan error, 1)
	go func() {
		ended <- fixture.service.ReadRecords(&ringpb.ReadRecordsRequest{Name: "captures"}, stream)
	}()
	stream.requireOpened(t)

	cancel()

	select {
	case err := <-ended:
		require.ErrorIs(t, err, context.Canceled, "the read must end as its client did")
	case <-time.After(5 * time.Second):
		t.Fatal("the read went on without its client")
	}
}
