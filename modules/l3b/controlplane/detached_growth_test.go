//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3BModule_DetachedGrowth verifies that startup preserves a detached
// layer for old readers and finishes the next accepted growth exactly once.
func Test_L3BModule_DetachedGrowth(t *testing.T) {
	ctx := t.Context()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	deliveries := 0
	var beforeDelivery func(*layout.CpConfigGen)
	delivery := cpconfig.WithDelivery(dataplane.BeforeSwitch(func(_ *layout.DpConfig, generation *layout.CpConfigGen) {
		deliveries++
		if beforeDelivery != nil {
			beforeDelivery(generation)
		}
	}))
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	attach := func() (*agent.Agent, *l3b.ModulePublisher) {
		t.Helper()
		owner, err := agent.Attach(instance, "l3b", 16<<20)
		require.NoError(t, err)
		return owner, l3b.NewModulePublisher(owner, delivery)
	}
	owner, previous := attach()
	const name = "retained"
	permit := func(kind pb.Kind) []byte {
		t.Helper()
		grant, err := previous.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := previous.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: permit(pb.Kind_KIND_SERVICE)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_WRR)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Name = name
	service.Parent = &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}
	service.MaxSessionSlots = new(uint32(1024))
	created, err := previous.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	request := &pb.ResizeVirtualServiceSessionsRequest{Name: name, ExpectedToken: created.Accepted.Token, NewSlots: new(uint32(256))}
	grown, err := previous.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	reader, err := instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	var key string
	for _, entry := range reader.Objects() {
		if entry.Type == objectshm.SessionTableObjectType {
			key = entry.Name
		}
	}
	table := (*layout.L3bSessionTableObject)(unsafe.Pointer(reader.LookupObject(objectshm.SessionTableObjectType, key)))
	require.NotNil(t, table)
	front := table.Table.Head.Load()
	back := front.Next.Load()
	require.NotNil(t, back)
	require.EqualValues(t, 64, back.IndexSize)
	require.EqualValues(t, 256, front.IndexSize)
	require.EqualValues(t, 2, table.WorkerCount)
	cursors := unsafe.Slice(table.WorkerCursors.Get(), 2)
	want := []uint64{1<<40 + 1, math.MaxUint64}
	copy(cursors, want)
	restart := func() {
		t.Helper()
		config := l3b.DefaultConfig()
		config.MemoryPath = xcfg.MustNonEmptyString(files[0])
		config.InstanceID = xcfg.NewRequired(uint32(0))
		config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
		before := instance.Cp.CpConfigGen.Load()
		serial := before.Gen
		module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(cpconfig.WithDelivery(func(*layout.DpConfig, *layout.CpConfigGen) error {
			t.Error("startup republished the accepted state")
			return nil
		})))
		require.NoError(t, err)
		require.NoError(t, module.Close())
		require.Same(t, before, instance.Cp.CpConfigGen.Load())
		require.Equal(t, serial, instance.Cp.CpConfigGen.Load().Gen)
		require.Same(t, &cursors[0], table.WorkerCursors.Get())
		require.Equal(t, want, cursors)
	}
	// This reader predates the last generation that could see the back.
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	require.NotSame(t, reader.Gen, instance.Cp.CpConfigGen.Load())
	for idx := range 2 {
		require.NoError(t, dataplane.BeginRound(idx))
	}
	// Manual worker assignment leaves the helper's previous generation live until Reassign.
	committed, err := instance.Pin()
	require.NoError(t, err)
	defer committed.Release()
	checkDetachRounds(t, dataplane, previous, table)
	require.NoError(t, dataplane.Reassign())
	committed.Release()
	require.Equal(t, objectshm.LayerDetached, table.Retirement)
	require.Nil(t, front.Next.Load())
	require.Same(t, back, table.Table.Stale.Load())
	restart()
	require.EqualValues(t, 1, atomic.LoadUint32(&owner.Agent.Superseded))
	require.Equal(t, objectshm.LayerDetached, table.Retirement)
	require.Same(t, back, table.Table.Stale.Load())
	_, current := attach()
	detached, err := instance.Pin()
	require.NoError(t, err)
	defer detached.Release()
	require.Same(t, &table.CpObject, detached.LookupObject(objectshm.SessionTableObjectType, key))
	read := func(publisher *l3b.ModulePublisher) *pb.SnapshotPage {
		t.Helper()
		result, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		return result.Page
	}
	accepted := read(current)
	require.Equal(t, grown.Accepted.Incarnation, accepted.Accepted.Incarnation)
	require.NotEqual(t, grown.Accepted.Token, accepted.Accepted.Token)
	request.ExpectedToken, request.NewSlots = accepted.Accepted.Token, new(uint32(1024))
	_, err = current.ResizeVirtualServiceSessions(ctx, request)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	retained := owner.FreeSize()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Same(t, back, table.Table.Stale.Load())
	require.Equal(t, retained, owner.FreeSize())
	require.EqualValues(t, 64, back.IndexSize)
	reader.Release()
	before := owner.FreeSize()
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Nil(t, table.Table.Stale.Load())
	require.Equal(t, objectshm.LayerLive, table.Retirement)
	after := owner.FreeSize()
	require.Greater(t, after, before)
	t.Logf("old reader held back across intermediate publication and takeover; released %d bytes", after-before)
	require.NoError(t, current.ReclaimSessions(ctx))
	require.Equal(t, after, owner.FreeSize())
	count := deliveries
	second, err := current.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	require.Equal(t, count+1, deliveries)
	published, err := instance.Pin()
	require.NoError(t, err)
	defer published.Release()
	descriptor := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(published.LookupObject(objectshm.VirtualServiceObjectType, key)))
	require.NotNil(t, descriptor)
	pending := descriptor.GrowthFront.Get()
	require.NotNil(t, pending)
	require.Same(t, pending, table.Table.Head.Load())
	require.Same(t, front, pending.Next.Load())
	require.EqualValues(t, 1024, pending.IndexSize)
	// Recreate the interval between publication and the head switch while idle.
	table.Table.Head.Store(front)
	restart()
	require.Same(t, pending, table.Table.Head.Load())
	require.Same(t, front, pending.Next.Load())
	require.Nil(t, front.Next.Load())
	require.Nil(t, table.Table.Stale.Load())
	workers := unsafe.Slice(instance.Dp.Workers.Get(), 2)
	for idx := range workers {
		require.EqualValues(t, 1, atomic.LoadUint32(&workers[idx].Get().GrowthFence))
	}
	_, resumed := attach()
	page := read(resumed)
	require.Equal(t, second.Accepted.Incarnation, page.Accepted.Incarnation)
	require.NotEqual(t, second.Accepted.Token, page.Accepted.Token)
	request.ExpectedToken = page.Accepted.Token
	unchanged, err := resumed.ResizeVirtualServiceSessions(ctx, request)
	require.NoError(t, err)
	require.Equal(t, page.Accepted.Token, unchanged.Accepted.Token)
	require.NoError(t, dataplane.BeginRound(0))
	require.NoError(t, resumed.ReclaimSessions(ctx))
	require.Same(t, front, pending.Next.Load())
	require.Same(t, published.Gen, instance.Cp.CpConfigGen.Load())
	require.Equal(t, count+1, deliveries)
	require.NoError(t, dataplane.BeginRound(1))
	oldGeneration := published.Gen.Gen
	detached.Release()
	published.Release()
	// External rounds still use the old contexts between unlink and delivery.
	beforeDelivery = func(generation *layout.CpConfigGen) {
		require.Nil(t, pending.Next.Load())
		require.Same(t, front, table.Table.Stale.Load())
		require.NotEqual(t, oldGeneration, generation.Gen)
		for idx := range workers {
			require.Equal(t, oldGeneration, workers[idx].Get().ConfigGenEctx.Load().CpConfigGen.Get().Gen)
		}
	}
	require.NoError(t, resumed.ReclaimSessions(ctx))
	beforeDelivery = nil
	require.Equal(t, count+2, deliveries)
	require.Nil(t, pending.Next.Load())
	require.Equal(t, objectshm.LayerDetached, table.Retirement)
	require.Same(t, front, table.Table.Stale.Load())
	require.Equal(t, want, cursors)
	installed := instance.Cp.CpConfigGen.Load()
	roots := unsafe.Slice(installed.ConfigGenEctxs.Get(), 2)
	for idx := range workers {
		require.Same(t, roots[idx].Get(), workers[idx].Get().ConfigGenEctx.Load())
	}
	require.NoError(t, dataplane.BeginRound(0))
	require.Equal(t, installed.Gen, atomic.LoadUint64(&workers[0].Get().Gen))
	require.Equal(t, oldGeneration, atomic.LoadUint64(&workers[1].Get().Gen))
	// Simulate missing adoption evidence with no remaining pre-detachment readers.
	require.EqualValues(t, 1, atomic.LoadUint64(&table.CpObject.Entity.ConfigItem.Refcnt))
	worker := workers[1].Get()
	worker.ConfigGenEctx.Store(nil)
	before = owner.FreeSize()
	err = resumed.ReclaimSessions(ctx)
	worker.ConfigGenEctx.Store(roots[1].Get())
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Same(t, front, table.Table.Stale.Load())
	require.Equal(t, before, owner.FreeSize())
	require.NoError(t, dataplane.BeginRound(1))
	require.Equal(t, installed.Gen, atomic.LoadUint64(&worker.Gen))
	require.NoError(t, resumed.ReclaimSessions(ctx))
	require.Nil(t, table.Table.Stale.Load())
	after = owner.FreeSize()
	require.Greater(t, after, before)
	require.NoError(t, resumed.ReclaimSessions(ctx))
	require.Equal(t, after, owner.FreeSize())
	t.Logf("missing worker context blocked reclamation after readers drained; released %d bytes once", after-before)
}

// checkDetachRounds exercises the normal publication barrier with separately scheduled C rounds.
func checkDetachRounds(t *testing.T, dataplane *nativetest.Dataplane, publisher *l3b.ModulePublisher, table *layout.L3bSessionTableObject) {
	t.Helper()
	instance := dataplane.Instance()
	old := instance.Cp.CpConfigGen.Load().Gen
	front := table.Table.Head.Load()
	back := front.Next.Load()
	workers := unsafe.Slice(instance.Dp.Workers.Get(), 2)
	instance.Dp.ExternalWorkerRounds = false
	done := make(chan error, 1)
	go func() { done <- publisher.ReclaimSessions(t.Context()) }()
	finished := false
	defer func() {
		if !finished {
			dataplane.Abandon()
			return
		}
		instance.Dp.ExternalWorkerRounds = true
	}()
	require.Eventually(t, func() bool {
		return instance.Cp.Proposal.Load() != nil
	}, 3*time.Second, time.Millisecond)
	proposal := instance.Cp.Proposal.Load()
	require.NoError(t, dataplane.Deliver(instance.Dp, proposal))
	require.Eventually(t, func() bool {
		return atomic.LoadUint32(&table.Retirement) == objectshm.LayerDetached
	}, 3*time.Second, time.Millisecond)
	installed := instance.Cp.CpConfigGen.Load()
	require.Same(t, proposal, installed)
	require.NotEqual(t, old, installed.Gen)
	require.Nil(t, front.Next.Load())
	// This idle fixture has no commit handlers. Only the C rounds acknowledge the roots.
	roots := unsafe.Slice(installed.ConfigGenEctxs.Get(), 2)
	require.NoError(t, dataplane.Deliver(instance.Dp, installed))
	for idx := range workers {
		worker := workers[idx].Get()
		require.Same(t, roots[idx].Get(), worker.ConfigGenEctx.Load())
		require.Equal(t, old, atomic.LoadUint64(&worker.Gen))
		select {
		case err := <-done:
			finished = true
			t.Fatalf("publication returned before worker %d began its round: %v", idx, err)
		case <-time.After(5 * time.Millisecond):
		}
		require.Same(t, back, table.Table.Stale.Load())
		require.NoError(t, dataplane.BeginRound(idx))
		require.Equal(t, installed.Gen, atomic.LoadUint64(&worker.Gen))
	}
	select {
	case err := <-done:
		finished = true
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("publication stalled after both workers acknowledged")
	}
	t.Logf("unlink %d -> %d waited for both C rounds after context delivery", old, installed.Gen)
}
