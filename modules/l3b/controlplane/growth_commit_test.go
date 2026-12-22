//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_GrowthCommit models an interruption after the
// generation store. Worker adoption can precede settlement of the head.
func Test_ModulePublisher_GrowthCommit(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	var table *layout.L3bSessionTableObject
	var observed *layout.Fwmap
	var published *layout.CpConfigGen
	var failure error
	previous := l3b.NewModulePublisher(owner, delivery, cpconfig.WithInstallCheck(func() error {
		return failure
	}), cpconfig.WithPublished(func() {
		if table != nil {
			published = instance.Cp.CpConfigGen.Load()
			observed = table.Table.Head.Load()
		}
	}))
	const name = "growth"
	permit := func(kind pb.Kind) []byte {
		t.Helper()
		grant, err := previous.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := previous.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: permit(pb.Kind_KIND_SERVICE)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Name = name
	service.Parent = &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}
	service.MaxSessionSlots = new(uint32(1024))
	created, err := previous.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	old, err := instance.Pin()
	require.NoError(t, err)
	defer old.Release()
	var key string
	for _, entry := range old.Objects() {
		if entry.Type == objectshm.SessionTableObjectType {
			key = entry.Name
			table = (*layout.L3bSessionTableObject)(unsafe.Pointer(old.LookupObject(entry.Type, key)))
		}
	}
	require.NotNil(t, table)
	descriptor := func(pin *zone.Generation) *layout.L3bVirtualServiceObject {
		t.Helper()
		vs := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(pin.LookupObject(objectshm.VirtualServiceObjectType, key)))
		require.NotNil(t, vs)
		require.NotNil(t, vs.VirtualService.SessionTable.Get())
		require.Same(t, pin.LookupObject(objectshm.SessionTableObjectType, key), &vs.VirtualService.SessionTable.Get().CpObject)
		return vs
	}
	require.Nil(t, descriptor(old).GrowthFront.Get())
	back := table.Table.Head.Load()
	cursors := table.WorkerCursors.Get()
	require.NotNil(t, cursors)
	*cursors = 17
	request := &pb.ResizeVirtualServiceSessionsRequest{
		Name:          name,
		ExpectedToken: created.Accepted.Token,
		NewSlots:      new(uint32(128)),
	}
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	failure = status.Error(codes.Unavailable, "installation refused")
	_, err = previous.ResizeVirtualServiceSessions(ctx, request)
	require.Error(t, err)
	require.Nil(t, published)
	require.Same(t, old.Gen, instance.Cp.CpConfigGen.Load())
	require.Same(t, back, table.Table.Head.Load())
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
	failure = nil
	grown, err := previous.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	require.Same(t, published, instance.Cp.CpConfigGen.Load())
	require.Same(t, back, observed)
	front := table.Table.Head.Load()
	require.Same(t, back, front.Next.Load())
	require.EqualValues(t, 128, front.IndexSize)
	// Restore only the observed link in this quiescent fixture.
	table.Table.Head.Store(observed)
	workers := unsafe.Slice(instance.Dp.Workers.Get(), 2)
	roots := unsafe.Slice(published.ConfigGenEctxs.Get(), 2)
	for idx := range workers {
		require.NoError(t, dataplane.BeginRound(idx))
		worker := workers[idx].Get()
		require.Equal(t, published.Gen, atomic.LoadUint64(&worker.Gen))
		require.Same(t, roots[idx].Get(), worker.ConfigGenEctx.Load())
		require.Zero(t, atomic.LoadUint32(&worker.GrowthFence))
	}
	checked := false
	successor, err := agent.AttachChecked(instance, "l3b", 16<<20, func(generation *zone.Generation) error {
		checked = generation.Gen == published && table.Table.Head.Load() == back
		return nil
	})
	require.NoError(t, err)
	require.True(t, checked)
	require.Same(t, back, table.Table.Head.Load())
	var deliveries int
	counted := cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		deliveries++
	}))
	current := l3b.NewModulePublisher(successor, counted)
	require.Zero(t, deliveries)
	require.Same(t, published, instance.Cp.CpConfigGen.Load())
	read, err := current.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
	require.NoError(t, err)
	require.Equal(t, grown.Accepted.Incarnation, read.GetPage().Accepted.Incarnation)
	require.Same(t, front, table.Table.Head.Load())
	require.Same(t, back, front.Next.Load())
	require.Same(t, cursors, table.WorkerCursors.Get())
	require.EqualValues(t, 17, *cursors)
	latest, err := instance.Pin()
	require.NoError(t, err)
	defer latest.Release()
	require.Same(t, old.LookupObject(objectshm.SessionTableObjectType, key), latest.LookupObject(objectshm.SessionTableObjectType, key))
	require.Same(t, front, descriptor(latest).GrowthFront.Get())
	request.ExpectedToken = read.GetPage().Accepted.Token
	unchanged, err := current.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	require.Equal(t, request.ExpectedToken, unchanged.Accepted.Token)
	require.Same(t, latest.Gen, instance.Cp.CpConfigGen.Load())
	retained := func() {
		t.Helper()
		require.NoError(t, current.ReclaimSessions(ctx))
		require.Same(t, published, instance.Cp.CpConfigGen.Load())
		require.Same(t, back, front.Next.Load())
		require.Nil(t, table.Table.Stale.Load())
		require.Zero(t, deliveries)
	}
	fence := func(idx int) uint32 { return atomic.LoadUint32(&workers[idx].Get().GrowthFence) }
	require.EqualValues(t, 1, fence(0))
	require.EqualValues(t, 1, fence(1))
	retained()
	require.NoError(t, dataplane.BeginRound(0))
	require.Zero(t, fence(0))
	require.EqualValues(t, 1, fence(1))
	retained()

	// Model a second interruption after only the first request was issued.
	atomic.StoreUint32(&workers[1].Get().GrowthFence, 2)
	require.NoError(t, dataplane.BeginRound(1))
	require.EqualValues(t, 2, fence(1))
	successor, err = agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	current = l3b.NewModulePublisher(successor, counted)
	require.Equal(t, codes.Unavailable, status.Code(previous.ReclaimSessions(ctx)))
	require.EqualValues(t, 2, fence(1))
	func() {
		// A missing worker cannot be treated as an acknowledgement.
		worker := workers[1].Get()
		workers[1].Set(nil)
		defer workers[1].Set(worker)
		observation, err := current.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
		require.NoError(t, err)
		var publication *pb.ReadinessGroup
		for _, group := range observation.Page.VsState.Readiness {
			if group.Scope == pb.ReadinessScope_READINESS_SCOPE_PUBLICATION {
				publication = group
			}
		}
		require.NotNil(t, publication)
		require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, publication.Availability)
		require.Nil(t, publication.Ready)
		require.Equal(t, codes.Unavailable, status.Code(current.ReclaimSessions(ctx)))
		require.Same(t, back, front.Next.Load())
	}()
	retained()
	require.EqualValues(t, 1, fence(1))
	retained()

	// The last old writer can still extend the back's historical maximum.
	back.Counters(2)[1].MaxDeadline = math.MaxUint64
	require.NoError(t, dataplane.BeginRound(1))
	require.Zero(t, fence(1))
	retained()
	beforeUnlink, err := current.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
	require.NoError(t, err)
	chain, err := current.ListSessions(ctx, &pb.ListSessionsRequest{Name: name})
	require.NoError(t, err)
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	back.Counters(2)[1].MaxDeadline = now
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Equal(t, 1, deliveries)
	require.Nil(t, front.Next.Load())
	require.Same(t, back, table.Table.Stale.Load())
	old.Release()
	observation, err := current.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
	require.NoError(t, err)
	require.Nil(t, observation.Page.VsState.BackSlots)
	require.Equal(t, pb.CleanupPhase_CLEANUP_PHASE_READER_SAFETY, observation.Page.VsState.Cleanup.Phase)
	require.Equal(t, observation.Page.VsState.Publication, observation.Page.VsState.Cleanup.Provenance)
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Same(t, back, table.Table.Stale.Load())
	require.Same(t, front, descriptor(latest).GrowthFront.Get())
	page, err := current.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
	require.NoError(t, err)
	require.Equal(t, beforeUnlink.Page.Accepted.Token, page.Page.Accepted.Token)
	unlinked, err := current.ListSessions(ctx, &pb.ListSessionsRequest{Name: name})
	require.NoError(t, err)
	require.NotEqual(t, chain.Page.Batches[0].ChainId, unlinked.Page.Batches[0].ChainId)
	request.ExpectedToken, request.NewSlots = page.GetPage().Accepted.Token, new(uint32(256))
	_, err = current.ResizeVirtualServiceSessions(ctx, request)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	latest.Release()
	observation, err = current.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
	require.NoError(t, err)
	require.Equal(t, pb.CleanupPhase_CLEANUP_PHASE_RECLAMATION, observation.Page.VsState.Cleanup.Phase)

	// A post-detachment pin keeps this descriptor through the next growth.
	detached, err := instance.Pin()
	require.NoError(t, err)
	defer detached.Release()
	before, other := owner.FreeSize(), successor.FreeSize()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Nil(t, table.Table.Stale.Load())
	after := owner.FreeSize()
	require.Same(t, cursors, table.WorkerCursors.Get())
	require.EqualValues(t, 17, *cursors)
	require.Greater(t, after, before)
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Equal(t, after, owner.FreeSize())
	require.Equal(t, other, successor.FreeSize())

	service.Metadata = new("updated after growth")
	updated, err := current.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: request.ExpectedToken})
	require.NoError(t, err)
	replacement, err := instance.Pin()
	require.NoError(t, err)
	defer replacement.Release()
	require.Nil(t, descriptor(replacement).GrowthFront.Get())
	require.Same(t, table, descriptor(replacement).VirtualService.SessionTable.Get())
	request.ExpectedToken = updated.Accepted.Token
	second, err := current.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	resized, err := instance.Pin()
	require.NoError(t, err)
	defer resized.Release()
	next := descriptor(resized).GrowthFront.Get()
	require.NotNil(t, next)
	require.Same(t, next, table.Table.Head.Load())
	require.EqualValues(t, 256, next.IndexSize)
	require.Same(t, front, next.Next.Load())
	require.Same(t, front, descriptor(detached).GrowthFront.Get())
	require.EqualValues(t, 17, *table.WorkerCursors.Get())
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Same(t, front, table.Table.Stale.Load())
	replacement.Release()
	resized.Release()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Same(t, front, table.Table.Stale.Load())
	require.EqualValues(t, 128, descriptor(detached).GrowthFront.Get().IndexSize)
	detached.Release()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Nil(t, table.Table.Stale.Load())

	last, err := instance.Pin()
	require.NoError(t, err)
	defer last.Release()
	_, err = current.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: name, ExpectedToken: second.Accepted.Token})
	require.NoError(t, err)
	grant, err := current.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: name})
	require.NoError(t, err)
	recreated, err := current.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              grant.Permit,
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	require.NotEqual(t, second.Accepted.Incarnation, recreated.Accepted.Incarnation)
	fresh, err := instance.Pin()
	require.NoError(t, err)
	defer fresh.Release()
	newVS := descriptor(fresh)
	require.Nil(t, newVS.GrowthFront.Get())
	newTable := newVS.VirtualService.SessionTable.Get()
	require.NotSame(t, table, newTable)
	require.EqualValues(t, 64, newTable.Table.Head.Load().IndexSize)
	require.Nil(t, newTable.Table.Head.Load().Next.Load())
	require.Nil(t, newTable.Table.Stale.Load())
	require.Zero(t, *newTable.WorkerCursors.Get())
	require.Same(t, next, descriptor(last).GrowthFront.Get())
	require.Same(t, next, descriptor(last).VirtualService.SessionTable.Get().Table.Head.Load())
	last.Release()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Nil(t, newVS.GrowthFront.Get())
	require.EqualValues(t, 64, newTable.Table.Head.Load().IndexSize)
}
