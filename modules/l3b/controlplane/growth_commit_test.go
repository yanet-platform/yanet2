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
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_GrowthCommit models an interruption after the
// generation store. Worker adoption can precede settlement of the head.
func Test_ModulePublisher_GrowthCommit(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	var deliveries int
	delivery := cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) { deliveries++ }))
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	var table *layout.L3bSessionTableObject
	var observed *layout.Fwmap
	var published *layout.CpConfigGen
	var failure error
	current := l3b.NewModulePublisher(owner, delivery, cpconfig.WithInstallCheck(func() error {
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
		grant, err := current.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := current.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: permit(pb.KindService)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Name = name
	service.Parent = &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation}
	service.MaxSessionSlots = new(uint32(1024))
	created, err := current.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
		Vs:                  service,
		Permit:              permit(pb.KindVirtualService),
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
	require.Nil(t, descriptor(old).VirtualService.SessionTable.Get().Table.Head.Load().Next.Load())
	back := table.Table.Head.Load()
	cursors := table.WorkerCursors.Get()
	require.NotNil(t, cursors)
	*cursors = 17
	request := &pb.ResizeVirtualServiceSessionsRequestT{
		Name:          name,
		ExpectedToken: created.Accepted.Token,
		NewSlots:      new(uint32(128)),
	}
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	failure = status.Error(codes.Unavailable, "installation refused")
	_, err = current.ResizeVirtualServiceSessions(ctx, request)
	require.Error(t, err)
	require.Nil(t, published)
	require.Same(t, old.Gen, instance.Cp.CpConfigGen.Load())
	require.Same(t, back, table.Table.Head.Load())
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
	failure = nil
	grown, err := current.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	require.Same(t, published, instance.Cp.CpConfigGen.Load())
	require.Same(t, back, observed)
	front := table.Table.Head.Load()
	require.Same(t, back, front.Next.Load())
	require.EqualValues(t, 128, front.IndexSize)
	workers := unsafe.Slice(instance.Dp.Workers.Get(), 2)
	roots := unsafe.Slice(published.ConfigGenEctxs.Get(), 2)
	for idx := range workers {
		require.Same(t, roots[idx].Get(), workers[idx].Get().ConfigGenEctx.Load())
	}
	deliveries = 0
	require.Same(t, published, instance.Cp.CpConfigGen.Load())
	read, err := current.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
	require.NoError(t, err)
	require.Equal(t, grown.Accepted.Incarnation, read.Page.Accepted.Incarnation)
	require.Same(t, front, table.Table.Head.Load())
	require.Same(t, back, front.Next.Load())
	require.Same(t, cursors, table.WorkerCursors.Get())
	require.EqualValues(t, 17, *cursors)
	latest, err := instance.Pin()
	require.NoError(t, err)
	defer latest.Release()
	require.Same(t, old.LookupObject(objectshm.SessionTableObjectType, key), latest.LookupObject(objectshm.SessionTableObjectType, key))
	require.Same(t, front, descriptor(latest).VirtualService.SessionTable.Get().Table.Head.Load())
	request.ExpectedToken = read.Page.Accepted.Token
	unchanged, err := current.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	require.Equal(t, request.ExpectedToken, unchanged.Accepted.Token)
	require.Same(t, latest.Gen, instance.Cp.CpConfigGen.Load())
	// Exercise production acknowledgement with the harness workers paused.
	pending := func() {
		t.Helper()
		instance.Dp.ExternalWorkerRounds = false
		defer func() { instance.Dp.ExternalWorkerRounds = true }()
		require.Equal(t, codes.Unavailable, status.Code(current.ReclaimSessions(ctx)))
		require.Same(t, published, instance.Cp.CpConfigGen.Load())
		require.Same(t, back, front.Next.Load())
		require.Nil(t, table.Table.Stale.Load())
		require.Zero(t, deliveries)
	}
	ack := func(idx int) uint64 { return atomic.LoadUint64(&workers[idx].Get().Gen) }
	require.NotEqual(t, published.Gen, ack(0))
	require.NotEqual(t, published.Gen, ack(1))
	pending()
	require.NoError(t, dataplane.BeginRound(0))
	require.Equal(t, published.Gen, ack(0))
	require.NotEqual(t, published.Gen, ack(1))
	pending()

	func() {
		// A missing worker cannot be treated as an acknowledgement.
		worker := workers[1].Get()
		workers[1].Set(nil)
		defer workers[1].Set(worker)
		observation, err := current.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
		require.NoError(t, err)
		var publication *pb.ReadinessGroupT
		for _, group := range observation.Page.VsState.Readiness {
			if group.Scope == pb.ReadinessScopePublication {
				publication = group
			}
		}
		require.NotNil(t, publication)
		require.Equal(t, pb.AvailabilityUnavailable, publication.Availability)
		require.Nil(t, publication.Ready)
		require.Equal(t, codes.Unavailable, status.Code(current.ReclaimSessions(ctx)))
		require.Same(t, back, front.Next.Load())
	}()
	pending()

	// The last old writer can still extend the back's historical maximum.
	back.Counters(2)[1].MaxDeadline = math.MaxUint64
	require.NoError(t, dataplane.BeginRound(1))
	require.Equal(t, published.Gen, ack(1))
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Same(t, published, instance.Cp.CpConfigGen.Load())
	require.Same(t, back, front.Next.Load())
	require.Nil(t, table.Table.Stale.Load())
	require.Zero(t, deliveries)
	beforeUnlink, err := current.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
	require.NoError(t, err)
	chain, err := current.ListSessions(ctx, &pb.ListSessionsRequestT{Name: name})
	require.NoError(t, err)
	back.Counters(2)[1].MaxDeadline = 9000
	setWorkerMillis(t, dataplane, 0)
	require.Equal(t, codes.Unavailable, status.Code(current.ReclaimSessions(ctx)))
	_, err = current.ListSessions(ctx, &pb.ListSessionsRequestT{Name: name})
	require.Equal(t, codes.Unavailable, status.Code(err))
	missing, err := current.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
	require.NoError(t, err)
	require.Equal(t, pb.AvailabilityUnavailable, missing.Page.VsState.Cleanup.Availability)
	require.Same(t, back, front.Next.Load())
	require.Zero(t, deliveries)
	setWorkerMillis(t, dataplane, 8999)
	waiting, err := current.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
	require.NoError(t, err)
	require.Equal(t, pb.CleanupPhaseExpiry, waiting.Page.VsState.Cleanup.Phase)
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Same(t, back, front.Next.Load())
	require.Zero(t, deliveries)
	setWorkerMillis(t, dataplane, 9000)
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Equal(t, 1, deliveries)
	require.Nil(t, front.Next.Load())
	require.Same(t, back, table.Table.Stale.Load())
	old.Release()
	observation, err := current.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
	require.NoError(t, err)
	require.Nil(t, observation.Page.VsState.BackSlots)
	require.Equal(t, pb.CleanupPhaseReaderSafety, observation.Page.VsState.Cleanup.Phase)
	require.Equal(t, observation.Page.VsState.Publication, observation.Page.VsState.Cleanup.Provenance)
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Same(t, back, table.Table.Stale.Load())
	require.Same(t, front, descriptor(latest).VirtualService.SessionTable.Get().Table.Head.Load())
	page, err := current.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
	require.NoError(t, err)
	require.Equal(t, beforeUnlink.Page.Accepted.Token, page.Page.Accepted.Token)
	unlinked, err := current.ListSessions(ctx, &pb.ListSessionsRequestT{Name: name})
	require.NoError(t, err)
	require.NotEqual(t, chain.Page.ChainId, unlinked.Page.ChainId)
	request.ExpectedToken, request.NewSlots = page.Page.Accepted.Token, new(uint32(256))
	_, err = current.ResizeVirtualServiceSessions(ctx, request)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	latest.Release()
	observation, err = current.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: name})
	require.NoError(t, err)
	require.Equal(t, pb.CleanupPhaseReclamation, observation.Page.VsState.Cleanup.Phase)

	// A post-detachment pin keeps this descriptor through the next growth.
	detached, err := instance.Pin()
	require.NoError(t, err)
	defer detached.Release()
	before := owner.FreeSize()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Nil(t, table.Table.Stale.Load())
	after := owner.FreeSize()
	require.Same(t, cursors, table.WorkerCursors.Get())
	require.EqualValues(t, 17, *cursors)
	require.Greater(t, after, before)
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Equal(t, after, owner.FreeSize())

	service.Metadata = "updated after growth"
	updated, err := current.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: request.ExpectedToken})
	require.NoError(t, err)
	replacement, err := instance.Pin()
	require.NoError(t, err)
	defer replacement.Release()
	require.Same(t, front, descriptor(replacement).VirtualService.SessionTable.Get().Table.Head.Load())
	require.Same(t, table, descriptor(replacement).VirtualService.SessionTable.Get())
	request.ExpectedToken = updated.Accepted.Token
	second, err := current.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	resized, err := instance.Pin()
	require.NoError(t, err)
	defer resized.Release()
	next := descriptor(resized).VirtualService.SessionTable.Get().Table.Head.Load()
	require.NotNil(t, next)
	require.Same(t, next, table.Table.Head.Load())
	require.EqualValues(t, 256, next.IndexSize)
	require.Same(t, front, next.Next.Load())
	require.Same(t, front, descriptor(detached).VirtualService.SessionTable.Get().Table.Head.Load().Next.Load())
	require.EqualValues(t, 17, *table.WorkerCursors.Get())
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Same(t, front, table.Table.Stale.Load())
	replacement.Release()
	resized.Release()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Same(t, front, table.Table.Stale.Load())
	require.EqualValues(t, 128, descriptor(detached).VirtualService.SessionTable.Get().Table.Stale.Load().IndexSize)
	detached.Release()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Nil(t, table.Table.Stale.Load())

	last, err := instance.Pin()
	require.NoError(t, err)
	defer last.Release()
	retiredsecond, err := current.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: name, ExpectedToken: second.Accepted.Token})
	require.NoError(t, err)
	_, err = current.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequestT{Name: name, ExpectedToken: retiredsecond.Accepted.Token})
	require.NoError(t, err)
	grant, err := current.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindVirtualService), Name: name})
	require.NoError(t, err)
	recreated, err := current.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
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
	newTable := newVS.VirtualService.SessionTable.Get()
	require.NotSame(t, table, newTable)
	require.EqualValues(t, 64, newTable.Table.Head.Load().IndexSize)
	require.Nil(t, newTable.Table.Head.Load().Next.Load())
	require.Nil(t, newTable.Table.Stale.Load())
	require.Zero(t, *newTable.WorkerCursors.Get())
	require.Same(t, table, descriptor(last).VirtualService.SessionTable.Get())
	require.Same(t, next, descriptor(last).VirtualService.SessionTable.Get().Table.Head.Load())
	last.Release()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Nil(t, newTable.Table.Stale.Load())
	require.EqualValues(t, 64, newTable.Table.Head.Load().IndexSize)
}
