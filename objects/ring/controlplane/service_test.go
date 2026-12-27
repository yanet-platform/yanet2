package ring_test

import (
	"fmt"
	"net"
	"sync"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	ring "github.com/yanet-platform/yanet2/objects/ring/controlplane"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// ringFixture is a ring service on a fresh single-worker dataplane, with
// pdump's capture to write records into its rings.
//
// Tests reach it through a real gRPC server that runs the validate
// interceptors of a gateway, on unary calls and on streams.
type ringFixture struct {
	service *ring.RingService
	client  *ringfb.RingServiceClient
	capture *pdumptest.Capture
	owner   *agent.Agent
}

// newRingFixture builds a fixture with the ring object, pdump and any extra
// modules loaded.
//
// Everything is torn down when the test ends.
func newRingFixture(t *testing.T, extraModules ...string) *ringFixture {
	t.Helper()

	capture := pdumptest.NewCapture(t, nativetest.Config{Modules: extraModules})
	owner, err := agent.Attach(capture.Instance(), "ring-service-test", uint64(16*datasize.MB))
	require.NoError(t, err)

	service := ring.NewRingService(owner, ring.WithLog(zap.NewNop()), ring.WithUpdateOptions(capture.Delivery()))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(xgrpc.ValidateUnaryInterceptor()),
		grpc.ChainStreamInterceptor(xgrpc.ValidateStreamInterceptor()),
	)
	service.Register(server)
	var group errgroup.Group
	group.Go(func() error { return server.Serve(listener) })
	t.Cleanup(func() {
		server.Stop()
		_ = group.Wait()
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return &ringFixture{
		service: service,
		client:  ringfb.NewRingServiceClient(conn),
		capture: capture,
		owner:   owner,
	}
}

// create registers a ring with the default publish batch.
//
// It fails the test if the service refuses the ring.
func (m *ringFixture) create(t *testing.T, name string, capacity uint64) {
	t.Helper()
	m.createBatch(t, name, capacity, 0)
}

// createBatch registers a ring with the given publish batch.
//
// A batch of 0 means the default. It fails the test if the service refuses
// the ring.
func (m *ringFixture) createBatch(t *testing.T, name string, capacity uint64, publishBatch uint32) {
	t.Helper()

	_, err := m.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name:         name,
		Capacity:     capacity,
		PublishBatch: publishBatch,
	}))
	require.NoError(t, err)
}

// delete removes a ring and returns the service's error.
func (m *ringFixture) delete(t *testing.T, name string) error {
	_, err := m.client.DeleteRing(t.Context(), ringfb.NewDeleteRingRequest(name))
	return err
}

// list returns the listed rings in list order.
//
// Each ring is a "name/capacity/publish batch" string.
func (m *ringFixture) list(t *testing.T) []string {
	t.Helper()

	response, err := m.client.ListRings(t.Context(), ringfb.NewListRingsRequest())
	require.NoError(t, err)
	var rings []string
	for idx := range response.RingsLength() {
		var info ringfb.RingInfo
		require.True(t, response.Rings(&info, idx))
		rings = append(rings, fmt.Sprintf("%s/%d/%d", info.Name(), info.Capacity(), info.PublishBatch()))
	}
	return rings
}

// free returns the free bytes of the service's agent.
func (m *ringFixture) free() uintptr {
	return shmalloc.FreeSize(&m.owner.Agent.BlockAllocator)
}

// exists reports whether the published generation holds the ring.
func (m *ringFixture) exists(t *testing.T, name string) bool {
	t.Helper()
	exists, err := ringshm.Exists(m.owner.Instance, name)
	require.NoError(t, err)
	return exists
}

// published returns the ring object the published generation holds under
// the name, or nil.
func (m *ringFixture) published(t *testing.T, name string) *layout.CpObject {
	t.Helper()
	generation, err := m.owner.Instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	return generation.LookupObject(ringshm.ObjectType, name)
}

// hold pins the published generation, so the rings it holds stay
// referenced until the returned function releases it.
func (m *ringFixture) hold(t *testing.T) func() {
	t.Helper()
	generation, err := m.owner.Instance.Pin()
	require.NoError(t, err)
	return generation.Release
}

// publishExternal builds a ring of the name on the service's agent and
// publishes it past the service, deleting and freeing it when the test
// ends unless the service replaced it.
func (m *ringFixture) publishExternal(t *testing.T, name string, capacity uint32) *ringshm.Ring {
	t.Helper()
	external, err := ringshm.NewRing(m.owner, name, capacity, ringshm.DefaultPublishBatch)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(m.owner.Instance, []*layout.CpObject{external.Object()}, m.capture.Delivery()))
	t.Cleanup(func() {
		if m.published(t, name) == external.Object() {
			require.NoError(t, cpconfig.DeleteObject(m.owner.Instance, ringshm.ObjectType, name, m.capture.Delivery()))
		}
		require.NoError(t, external.Free())
	})
	return external
}

// write captures one frame of the fill into the named ring through pdump
// and returns the bytes its record carries.
//
// The capture keeps linking the ring until it is unlinked.
func (m *ringFixture) write(t *testing.T, name string, fill byte) []byte {
	t.Helper()
	m.capture.Link(name, 16)
	frame := pdumptest.Frame(t, pdumptest.MinFrameSize, fill)
	m.capture.Write(0, frame)
	return frame[:16]
}

// requireRingUsable checks that a record captured into the named ring of
// the given capacity reads back intact.
//
// It assumes nothing was written to the ring before, and leaves the ring
// linked by no capture.
func requireRingUsable(t *testing.T, f *ringFixture, name string, capacity uint32) {
	t.Helper()

	packet := f.write(t, name, 'u')
	f.capture.Unlink()

	sources, err := ringshm.Sources(f.published(t, name))
	require.NoError(t, err)
	reader, err := ringshm.NewReader(0, capacity, sources[0])
	require.NoError(t, err)
	records := reader.Read(1024)
	require.Len(t, records, 1)
	require.Equal(t, uint32(0), records[0].Seqno)
	require.Equal(t, packet, pdumptest.Packet(t, records[0].Bytes))
}

// Test_RingService_CreateRing_ShowAndListSortedByName checks list and show.
//
// Every created ring appears once in the list, sorted by name. Show returns
// its capacity and publish batch. The test creates sixteen rings in reverse
// order, so the list cannot be sorted by chance.
func Test_RingService_CreateRing_ShowAndListSortedByName(t *testing.T) {
	f := newRingFixture(t)

	const ringCount = 16
	want := make([]string, ringCount)
	for idx := ringCount - 1; idx >= 0; idx-- {
		name := fmt.Sprintf("ring-%02d", idx)
		capacity := uint64(64) << (idx % 4)
		publishBatch := uint32(idx + 1)
		f.createBatch(t, name, capacity, publishBatch)
		want[idx] = fmt.Sprintf("%s/%d/%d", name, capacity, publishBatch)
	}

	require.Equal(t, want, f.list(t))

	show, err := f.client.ShowRing(t.Context(), ringfb.NewShowRingRequest("ring-03"))
	require.NoError(t, err)
	require.Equal(t, uint64(512), show.Ring(nil).Capacity())
	require.Equal(t, uint32(4), show.Ring(nil).PublishBatch())
}

// Test_RingService_UnknownName_NotFound checks that show and delete of an
// unregistered name return NotFound.
func Test_RingService_UnknownName_NotFound(t *testing.T) {
	f := newRingFixture(t)

	_, err := f.client.ShowRing(t.Context(), ringfb.NewShowRingRequest("missing"))
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Equal(t, codes.NotFound, status.Code(f.delete(t, "missing")))
}

// Test_RingService_CreateRing_RejectedCreateMutatesNothing verifies that
// backend and state rejections leave existing rings unchanged.
//
// Each validated request returns the expected status. The direct calls
// exercise backend and state defenses independently of the gRPC interceptor.
func Test_RingService_CreateRing_RejectedCreateMutatesNothing(t *testing.T) {
	f := newRingFixture(t)
	// Created with no publish batch, so the list shows the default 8.
	f.create(t, "dup", 64)

	cases := []struct {
		name     string
		ringName string
		capacity uint64
		exhaust  bool
		code     codes.Code
	}{
		// A valid request, but larger than the allocator's largest block in
		// any build.
		{name: "above allocator maximum", ringName: "too-big", capacity: 1 << 27, code: codes.InvalidArgument},
		{name: "exhausted agent", ringName: "starved", capacity: 64, exhaust: true, code: codes.ResourceExhausted},
		{name: "registered name", ringName: "dup", capacity: 128, code: codes.AlreadyExists},
		{name: "registered name with matching parameters", ringName: "dup", capacity: 64, code: codes.AlreadyExists},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.exhaust {
				restore := nativetest.LeaveOnly(t, &f.owner.Agent.BlockAllocator)
				defer restore()
			}
			_, err := f.service.CreateRing(t.Context(), fbtest.Receive(ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
				Name:     tc.ringName,
				Capacity: tc.capacity,
			})))
			require.Equal(t, tc.code, status.Code(err))
			require.Equal(t, []string{"dup/64/8"}, f.list(t))
		})
	}
}

// Test_RingService_CreateRing_WorkerCountRefusalIsInternal verifies that a
// create on a dataplane of more workers than a ring holds fails as Internal
// and registers nothing.
//
// The count is set in the dataplane's view while its workers are idle, and
// restored before the test goes on.
func Test_RingService_CreateRing_WorkerCountRefusalIsInternal(t *testing.T) {
	f := newRingFixture(t)
	dp := f.owner.Instance.Dp
	workers := dp.WorkerCount
	dp.WorkerCount = 1<<16 - 1

	_, err := f.service.CreateRing(t.Context(), fbtest.Receive(ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name: "wide", Capacity: 64,
	})))
	dp.WorkerCount = workers

	require.Equal(t, codes.Internal, status.Code(err))
	require.Empty(t, f.list(t))
}

// Test_RingService_CreateRing_PublishFailureReleasesObject checks a create
// whose publish finds no controlplane memory.
//
// The create returns ResourceExhausted and registers nothing. The ring's
// memory goes back to the agent arena.
func Test_RingService_CreateRing_PublishFailureReleasesObject(t *testing.T) {
	f := newRingFixture(t)

	// Set aside every free block of the controlplane pool.
	//
	// Then a publish finds no block for its new generation. The service's
	// own arena stays intact.
	restore := nativetest.LeaveOnly(t, &f.owner.Instance.Cp.BlockAllocator)
	defer restore()
	baseline := f.free()

	_, err := f.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name: "unpublished", Capacity: 64,
	}))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.ErrorContains(t, err, "failed to publish ring")
	require.Empty(t, f.list(t))
	require.False(t, f.exists(t, "unpublished"))
	require.Equal(t, baseline, f.free())
}

// Test_RingService_DeleteRing_PinnedRingStaysUsable checks delete of a held
// ring.
//
// A lease or a published module link holds the ring. The delete returns
// FailedPrecondition. The ring stays registered and usable. Once the hold is
// removed, the delete succeeds.
func Test_RingService_DeleteRing_PinnedRingStaysUsable(t *testing.T) {
	cases := []struct {
		name string
		// pin holds the named ring and returns a function that removes the
		// hold.
		pin func(t *testing.T, f *ringFixture, name string) func()
	}{
		{
			name: "lease",
			pin: func(t *testing.T, f *ringFixture, name string) func() {
				handle, ok := f.service.LookupHandle(name)
				require.True(t, ok)
				lease, err := f.service.Acquire(name, handle)
				require.NoError(t, err)
				return lease.Release
			},
		},
		{
			name: "module link",
			pin: func(t *testing.T, f *ringFixture, name string) func() {
				config, err := forwardshm.NewConfig(
					f.owner, "ring-linker", []forwardshm.ForwardRule{{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "ring-linker", Counter: "ring-linker"}},
				)
				require.NoError(t, err)
				_, err = cpconfig.LinkObject(config, ringshm.ObjectType, name)
				require.NoError(t, err)
				require.NoError(t, cpconfig.UpdateModules(
					f.owner.Instance,
					[]*layout.CpModule{config},
					f.capture.Delivery(),
				))
				return func() {
					require.NoError(t, cpconfig.DeleteModule(f.owner.Instance, "forward", "ring-linker", f.capture.Delivery()))
					require.NoError(t, forwardshm.FreeConfig(config))
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRingFixture(t, "forward")
			f.create(t, "pinned", 64)
			unpin := tc.pin(t, f, "pinned")

			require.Equal(t, codes.FailedPrecondition, status.Code(f.delete(t, "pinned")))
			require.Equal(t, []string{"pinned/64/8"}, f.list(t))
			requireRingUsable(t, f, "pinned", 64)

			unpin()
			require.NoError(t, f.delete(t, "pinned"))
			require.False(t, f.exists(t, "pinned"))
		})
	}
}

// Test_RingService_DeleteRing_AlreadyUnpublishedDropsEntry checks delete of
// a ring the dataplane no longer publishes.
//
// The delete still removes the ring from the registry and frees it.
func Test_RingService_DeleteRing_AlreadyUnpublishedDropsEntry(t *testing.T) {
	f := newRingFixture(t)
	baseline := f.free()

	f.create(t, "vanished", 64)
	require.NoError(t, cpconfig.DeleteObject(f.owner.Instance, ringshm.ObjectType, "vanished", f.capture.Delivery()))

	require.NoError(t, f.delete(t, "vanished"))
	require.Empty(t, f.list(t))
	require.Equal(t, baseline, f.free())
}

// Test_RingService_DeleteRing_RefusedFreeRetried checks a delete whose free
// is refused.
//
// A live generation still references the ring, so the free is refused. The
// delete still unregisters the name. The name is then created again with a
// new handle, and the old handle cannot take a lease on it. The old memory
// stays allocated. After the reference is released, the next delete frees
// it.
func Test_RingService_DeleteRing_RefusedFreeRetried(t *testing.T) {
	f := newRingFixture(t)
	baseline := f.free()

	f.create(t, "deferred", 64)
	oldHandle, ok := f.service.LookupHandle("deferred")
	require.True(t, ok)
	release := f.hold(t)

	require.NoError(t, f.delete(t, "deferred"))
	require.Empty(t, f.list(t))
	require.Less(t, f.free(), baseline, "a referenced ring must stay allocated")

	f.create(t, "deferred", 64)
	newHandle, ok := f.service.LookupHandle("deferred")
	require.True(t, ok)
	require.NotEqual(t, oldHandle, newHandle)
	_, err := f.service.Acquire("deferred", oldHandle)
	require.ErrorIs(t, err, ring.ErrHandleGone, "the old handle must not admit a lease against the recreated ring")
	require.NoError(t, f.delete(t, "deferred"))

	f.create(t, "other", 64)
	release()
	beforeRead := f.free()
	f.list(t)
	require.Equal(t, beforeRead, f.free(), "a read must not retry deferred frees")

	require.NoError(t, f.delete(t, "other"))
	require.Equal(t, baseline, f.free())
}

// Test_RingService_CreateRing_ReclaimsDeferredBeforeAllocating verifies
// that a create first frees a deferred ring whose generation has drained.
//
// A create that needs that memory then succeeds instead of failing for
// lack of it.
func Test_RingService_CreateRing_ReclaimsDeferredBeforeAllocating(t *testing.T) {
	f := newRingFixture(t)

	f.create(t, "deferred", 64)
	release := f.hold(t)
	require.NoError(t, f.delete(t, "deferred"))
	release()

	// Only the deferred ring's memory is left for the next create.
	restore := nativetest.LeaveOnly(t, &f.owner.Agent.BlockAllocator)
	defer restore()

	f.create(t, "next", 64)
}

// Test_RingService_CreateRing_ReclaimsDeferredWithoutAllocating verifies
// that create outcomes which allocate nothing still free deleted rings
// after their references drain, a create refused for an existing name
// included.
func Test_RingService_CreateRing_ReclaimsDeferredWithoutAllocating(t *testing.T) {
	for _, tc := range []struct {
		name          string
		allowExisting bool
		capacity      uint64
		code          codes.Code
	}{
		{name: "matching managed ring", allowExisting: true, capacity: 64, code: codes.OK},
		{name: "managed parameter conflict", allowExisting: true, capacity: 128, code: codes.AlreadyExists},
		{name: "managed ring with existing rings not allowed", capacity: 64, code: codes.AlreadyExists},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newRingFixture(t)
			fixture.create(t, "target", 64)
			baseline := fixture.free()

			fixture.create(t, "deferred", 64)
			release := fixture.hold(t)
			require.NoError(t, fixture.delete(t, "deferred"))
			require.Less(t, fixture.free(), baseline)
			release()

			_, err := fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
				Name: "target", Capacity: tc.capacity, AllowExisting: tc.allowExisting,
			}))
			require.Equal(t, tc.code, status.Code(err))
			require.Equal(t, baseline, fixture.free())
		})
	}
}

// Test_RingService_LeaseVsDeleteRace runs deletes against concurrent
// acquires.
//
// A delete never succeeds while a lease is held. After a delete, the old
// handle never gets a lease again.
func Test_RingService_LeaseVsDeleteRace(t *testing.T) {
	f := newRingFixture(t)
	f.create(t, "race", 64)
	handle, ok := f.service.LookupHandle("race")
	require.True(t, ok)

	var mu sync.Mutex
	var leases []*ring.Lease
	var group errgroup.Group
	for range 64 {
		group.Go(func() error {
			if lease, err := f.service.Acquire("race", handle); err == nil {
				mu.Lock()
				leases = append(leases, lease)
				mu.Unlock()
			}
			return nil
		})
	}
	var raceErr error
	group.Go(func() error {
		raceErr = f.delete(t, "race")
		return nil
	})
	require.NoError(t, group.Wait())

	for _, lease := range leases {
		lease.Release()
	}

	if raceErr == nil {
		require.Empty(t, leases, "a delete must never succeed while a lease is admitted")
	} else {
		require.Equal(t, codes.FailedPrecondition, status.Code(raceErr))
		require.NoError(t, f.delete(t, "race"))
	}

	_, err := f.service.Acquire("race", handle)
	require.ErrorIs(t, err, ring.ErrHandleGone, "a deleted handle must never admit a lease")
}

// Test_Lease_Object_ReachesTheRing verifies that a lease reaches the same
// ring it was acquired for, usable through its own accessors and to open
// a reader, while the lease is held.
func Test_Lease_Object_ReachesTheRing(t *testing.T) {
	f := newRingFixture(t)
	f.create(t, "leased", 64)

	handle, ok := f.service.LookupHandle("leased")
	require.True(t, ok)
	lease, err := f.service.Acquire("leased", handle)
	require.NoError(t, err)
	defer lease.Release()

	object := lease.Object()
	require.NotNil(t, object)
	require.Equal(t, uint32(64), object.Capacity())

	readers, err := object.OpenReaders()
	require.NoError(t, err)
	require.NotEmpty(t, readers)
}

// Test_RingService_CreateRing_AllowExistingCreatesAbsent verifies that an
// absent name publishes a usable ring with the requested immutable parameters.
func Test_RingService_CreateRing_AllowExistingCreatesAbsent(t *testing.T) {
	fixture := newRingFixture(t)
	_, err := fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name: "ensured", Capacity: 128, PublishBatch: 16, AllowExisting: true,
	}))
	require.NoError(t, err)
	require.Equal(t, []string{"ensured/128/16"}, fixture.list(t))
	requireRingUsable(t, fixture, "ensured", 128)
}

// Test_RingService_CreateRing_AllowExistingMatchPreservesState verifies that
// matching creates preserve a leased ring, pending records and reader progress.
func Test_RingService_CreateRing_AllowExistingMatchPreservesState(t *testing.T) {
	for _, batch := range []uint32{0, 16} {
		t.Run(fmt.Sprintf("initial batch %d", batch), func(t *testing.T) {
			fixture := newRingFixture(t)
			fixture.createBatch(t, "stable", 128, batch)
			handle, ok := fixture.service.LookupHandle("stable")
			require.True(t, ok)
			lease, err := fixture.service.Acquire("stable", handle)
			require.NoError(t, err)
			defer lease.Release()
			readers, err := lease.Object().OpenReaders()
			require.NoError(t, err)
			fixture.write(t, "stable", 'c')
			require.Len(t, readers[0].Read(1024), 1)
			sequence := lease.Object().Workers()[0].Local.NextSeqno
			pending := fixture.write(t, "stable", 'p')
			sources, err := lease.Object().Sources()
			require.NoError(t, err)
			source := sources[0]
			write, readable := source.Indices()
			baseline := fixture.free()

			batches := []uint32{batch, batch}
			if batch == 0 {
				batches = []uint32{0, ringfb.DefaultPublishBatch, 0}
			}
			for _, requestedBatch := range batches {
				_, err := fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
					Name: "stable", Capacity: 128, PublishBatch: requestedBatch, AllowExisting: true,
				}))
				require.NoError(t, err)
			}

			currentHandle, ok := fixture.service.LookupHandle("stable")
			require.True(t, ok)
			require.Equal(t, handle, currentHandle)
			require.Equal(t, baseline, fixture.free())
			require.Equal(t, lease.Object().Object(), fixture.published(t, "stable"))
			currentWrite, currentReadable := source.Indices()
			require.Equal(t, write, currentWrite)
			require.Equal(t, readable, currentReadable)
			records := readers[0].Read(1024)
			require.Len(t, records, 1)
			require.Equal(t, sequence, records[0].Seqno)
			require.Equal(t, pending, pdumptest.Packet(t, records[0].Bytes))
			fixture.capture.Unlink()
			require.Equal(t, codes.FailedPrecondition, status.Code(fixture.delete(t, "stable")))
			lease.Release()
			require.NoError(t, fixture.delete(t, "stable"))
		})
	}
}

// Test_RingService_CreateRing_AllowExistingConflictPreservesRing verifies that
// immutable conflicts leave the original handle and buffered records intact.
func Test_RingService_CreateRing_AllowExistingConflictPreservesRing(t *testing.T) {
	for _, tc := range []struct {
		name     string
		capacity uint64
		batch    uint32
	}{
		{name: "capacity differs", capacity: 256, batch: 8},
		{name: "batch differs", capacity: 128, batch: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newRingFixture(t)
			fixture.create(t, "conflict", 128)
			handle, ok := fixture.service.LookupHandle("conflict")
			require.True(t, ok)
			lease, err := fixture.service.Acquire("conflict", handle)
			require.NoError(t, err)
			defer lease.Release()
			preserved := fixture.write(t, "conflict", 'p')
			baseline := fixture.free()

			_, err = fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
				Name: "conflict", Capacity: tc.capacity, PublishBatch: tc.batch, AllowExisting: true,
			}))
			require.Equal(t, codes.AlreadyExists, status.Code(err))
			require.ErrorContains(t, err, "capacity 128 and publish_batch 8")
			require.ErrorContains(t, err, fmt.Sprintf("requested capacity %d and publish_batch %d", tc.capacity, tc.batch))
			currentHandle, ok := fixture.service.LookupHandle("conflict")
			require.True(t, ok)
			require.Equal(t, handle, currentHandle)
			require.Equal(t, baseline, fixture.free())
			require.Equal(t, lease.Object().Object(), fixture.published(t, "conflict"))
			readers, err := lease.Object().OpenReaders()
			require.NoError(t, err)
			records := readers[0].Read(1024)
			require.Len(t, records, 1)
			require.Equal(t, preserved, pdumptest.Packet(t, records[0].Bytes))
		})
	}
}

// Test_RingService_CreateRing_ReplacesUnmanagedRing verifies that a create
// registers a fresh empty ring in place of one the service did not create,
// whether or not the request allows an existing ring.
//
// A ring an earlier control plane left published can be neither listed nor
// deleted, so without the replacement its name would stay taken for the life
// of the dataplane. The records of the replaced ring are not adopted.
func Test_RingService_CreateRing_ReplacesUnmanagedRing(t *testing.T) {
	for _, tc := range []struct {
		name          string
		allowExisting bool
	}{
		{name: "existing ring not allowed", allowExisting: false},
		{name: "existing ring allowed", allowExisting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newRingFixture(t)
			external := fixture.publishExternal(t, "external", 128)
			fixture.write(t, "external", 'o')

			_, err := fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
				Name: "external", Capacity: 128, AllowExisting: tc.allowExisting,
			}))
			require.NoError(t, err)
			require.Equal(t, []string{"external/128/8"}, fixture.list(t))
			handle, ok := fixture.service.LookupHandle("external")
			require.True(t, ok)
			lease, err := fixture.service.Acquire("external", handle)
			require.NoError(t, err)
			defer lease.Release()
			require.NotEqual(t, external.Object(), fixture.published(t, "external"))
			require.Equal(t, lease.Object().Object(), fixture.published(t, "external"))
			readers, err := lease.Object().OpenReaders()
			require.NoError(t, err)
			require.Empty(t, readers[0].Read(1024))
			requireRingUsable(t, fixture, "external", 128)
		})
	}
}

// Test_RingService_CreateRing_UnmanagedReplacementFailurePreservesRing
// verifies that a create over a ring the service did not create leaves that
// ring published and intact when its allocation or publication fails,
// whether or not the request allows an existing ring.
func Test_RingService_CreateRing_UnmanagedReplacementFailurePreservesRing(t *testing.T) {
	for _, tc := range []struct {
		name          string
		exhaustPool   bool
		allowExisting bool
		capacity      uint64
	}{
		{name: "allocation failure", capacity: 32 << 20},
		{name: "allocation failure with existing ring allowed", allowExisting: true, capacity: 32 << 20},
		{name: "publication failure", exhaustPool: true, capacity: 128},
		{name: "publication failure with existing ring allowed", allowExisting: true, exhaustPool: true, capacity: 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newRingFixture(t)
			external := fixture.publishExternal(t, "external", 128)
			restore := func() {}
			if tc.exhaustPool {
				restore = nativetest.LeaveOnly(t, &fixture.owner.Instance.Cp.BlockAllocator)
			}
			baseline := fixture.free()

			_, err := fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
				Name: "external", Capacity: tc.capacity, AllowExisting: tc.allowExisting,
			}))
			restore()
			require.Equal(t, codes.ResourceExhausted, status.Code(err))
			if tc.exhaustPool {
				require.ErrorContains(t, err, "failed to publish ring")
			} else {
				require.ErrorContains(t, err, "failed to create ring")
			}
			require.Empty(t, fixture.list(t))
			require.Equal(t, baseline, fixture.free())
			require.Equal(t, external.Object(), fixture.published(t, "external"))
			requireRingUsable(t, fixture, "external", 128)
		})
	}
}

// Test_RingService_CreateRing_AllowExistingConcurrentShareHandle verifies that
// concurrent creates all acquire the same single usable ring.
func Test_RingService_CreateRing_AllowExistingConcurrentShareHandle(t *testing.T) {
	fixture := newRingFixture(t)
	handles := make([]ring.Handle, 32)
	var group errgroup.Group
	for idx := range handles {
		group.Go(func() error {
			_, err := fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
				Name: "concurrent", Capacity: 128, AllowExisting: true,
			}))
			if err != nil {
				return err
			}
			handle, ok := fixture.service.LookupHandle("concurrent")
			if !ok {
				return fmt.Errorf("ensured ring has no handle")
			}
			lease, err := fixture.service.Acquire("concurrent", handle)
			if err != nil {
				return err
			}
			defer lease.Release()
			handles[idx] = lease.Handle()
			return nil
		})
	}
	require.NoError(t, group.Wait())
	for _, handle := range handles {
		require.Equal(t, handles[0], handle)
	}
	require.Equal(t, []string{"concurrent/128/8"}, fixture.list(t))
	requireRingUsable(t, fixture, "concurrent", 128)
}

// Test_RingService_CreateRing_AllowExistingMatchNeedsNoPublication verifies that
// a matching ring succeeds even with no memory left for a new generation.
func Test_RingService_CreateRing_AllowExistingMatchNeedsNoPublication(t *testing.T) {
	fixture := newRingFixture(t)
	fixture.create(t, "stable", 128)
	restore := nativetest.LeaveOnly(t, &fixture.owner.Instance.Cp.BlockAllocator)
	defer restore()
	baseline := fixture.free()

	_, err := fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name: "stable", Capacity: 128, AllowExisting: true,
	}))
	require.NoError(t, err)
	require.Equal(t, baseline, fixture.free())

	_, err = fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name: "absent", Capacity: 128, AllowExisting: true,
	}))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.ErrorContains(t, err, "failed to publish ring")
}

// Test_RingService_CreateRing_AllowExistingRecreatesDeletedName verifies that
// a fresh create after deletion gets a new handle with the new parameters.
func Test_RingService_CreateRing_AllowExistingRecreatesDeletedName(t *testing.T) {
	fixture := newRingFixture(t)
	_, err := fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name: "recreated", Capacity: 128, AllowExisting: true,
	}))
	require.NoError(t, err)
	oldHandle, ok := fixture.service.LookupHandle("recreated")
	require.True(t, ok)
	require.NoError(t, fixture.delete(t, "recreated"))

	_, err = fixture.client.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name: "recreated", Capacity: 256, PublishBatch: 16, AllowExisting: true,
	}))
	require.NoError(t, err)
	newHandle, ok := fixture.service.LookupHandle("recreated")
	require.True(t, ok)
	require.NotEqual(t, oldHandle, newHandle)
	_, err = fixture.service.Acquire("recreated", oldHandle)
	require.ErrorIs(t, err, ring.ErrHandleGone)
	require.Equal(t, []string{"recreated/256/16"}, fixture.list(t))
	requireRingUsable(t, fixture, "recreated", 256)
}
