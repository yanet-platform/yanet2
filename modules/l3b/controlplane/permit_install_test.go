//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// Test_ModulePublisher_PermitInstall verifies that expiry or cancellation
// after generation preparation leaves the target absent and frees its candidate.
func Test_ModulePublisher_PermitInstall(t *testing.T) {
	for _, kind := range []pb.Kind{pb.KindService, pb.KindVirtualService, pb.KindModuleConfig} {
		for _, reason := range []codes.Code{codes.Aborted, codes.Canceled} {
			t.Run(kind.String()+"/"+reason.String(), func(t *testing.T) {
				dataplane := nativeDataplane(t)
				instance := dataplane.Instance()
				delivery := cpconfig.WithDelivery(dataplane.Deliver)
				require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
				owner, err := agent.Attach(instance, "l3b", 16<<20)
				require.NoError(t, err)
				synctest.Test(t, func(t *testing.T) {
					checkPermitInstall(t, owner, delivery, kind, reason)
				})
			})
		}
	}
}

// checkPermitInstall advances only the publisher's Go clock in a single-goroutine bubble.
func checkPermitInstall(t *testing.T, owner *agent.Agent, delivery cpconfig.UpdateOption, kind pb.Kind, reason codes.Code) {
	t.Helper()
	const name = "candidate"
	ctx := t.Context()
	control := owner.Instance.Cp
	var boundary func()
	var refusal error
	var built, checked, installs, published int
	var atBuild, atCheck, afterCheck time.Time
	publisher, inventoryStore := l3b.NewStandalonePublisher(owner, delivery,
		cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
			built++
			atBuild = time.Now()
			return refusal
		}),
		cpconfig.WithInstallCheck(func() error {
			checked++
			atCheck = time.Now()
			if boundary != nil {
				boundary()
			}
			afterCheck = time.Now()
			return nil
		}),
		cpconfig.WithInstall(func() { installs++ }),
		cpconfig.WithPublished(func() { published++ }),
	)
	prepare := func(kind pb.Kind, target string) *pb.PrepareCreateResponseT {
		t.Helper()
		response, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: target})
		require.NoError(t, err)
		require.NotEmpty(t, response.Permit)
		require.Len(t, response.PlannedIncarnation, 32)
		require.NotEqual(t, response.Permit, response.PlannedIncarnation)
		require.EqualValues(t, 300000, response.ValidForMs)
		return response
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "existing", Permit: prepare(pb.KindService, "existing").Permit})
	require.NoError(t, err)
	group := &pb.ObjectRefT{Name: "existing", Incarnation: parent.Accepted.Incarnation}
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Name, service.Parent, service.MaxSessionSlots = name, group, new(uint32(1024))
	create := func(ctx context.Context, permit []byte) (*pb.AcceptedVersionT, error) {
		switch kind {
		case pb.KindService:
			result, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: permit})
			if err != nil {
				return nil, err
			}
			return result.Accepted, err
		case pb.KindVirtualService:
			result, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{Vs: service, Permit: permit, InitialSessionSlots: new(uint32(64))})
			if err != nil {
				return nil, err
			}
			return result.Accepted, err
		default:
			config := &pb.ModuleConfigT{Name: name, Services: &pb.ServiceListT{}}
			result, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{Config: config, Permit: permit})
			if err != nil {
				return nil, err
			}
			return result.Accepted, err
		}
	}
	read := func(source *l3b.ModulePublisher, target string, kind pb.Kind) (*pb.SnapshotPageT, error) {
		switch kind {
		case pb.KindService:
			result, err := source.GetService(ctx, &pb.GetServiceRequestT{Name: target})
			if err != nil {
				return nil, err
			}
			return result.Page, err
		case pb.KindVirtualService:
			result, err := source.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: target})
			if err != nil {
				return nil, err
			}
			return result.Page, err
		default:
			result, err := source.GetModuleConfig(ctx, &pb.GetModuleConfigRequestT{Name: target})
			if err != nil {
				return nil, err
			}
			return result.Page, err
		}
	}
	inventory := func() []*pb.InventoryPageT {
		t.Helper()
		groups, err := publisher.ListServices(ctx, &pb.ListServicesRequestT{})
		require.NoError(t, err)
		all, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{})
		require.NoError(t, err)
		filtered, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequestT{Parent: group})
		require.NoError(t, err)
		modules, err := publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequestT{})
		require.NoError(t, err)
		return []*pb.InventoryPageT{groups.Page, all.Page, filtered.Page, modules.Page}
	}
	resources := func() []uint64 {
		live := []uint64{uint64(owner.FreeSize()), uint64(shmalloc.FreeSize(&control.BlockAllocator)), owner.Agent.LoadedEntityCount}
		for _, memory := range []*layout.MemoryContext{&owner.Agent.MemoryContext, &control.MemoryContext, &control.EctxMemoryContext, &control.CounterStorageMemoryContext} {
			live = append(live, memory.BallocCount-memory.BfreeCount, memory.BallocSize-memory.BfreeSize)
		}
		return live
	}
	prior, err := read(publisher, group.Name, pb.KindService)
	require.NoError(t, err)
	before := inventory()
	previous := control.CpConfigGen.Load()
	number := previous.Gen
	exports := func() map[any]string {
		items := map[any]string{}
		inventoryStore.Bodies.Range(func(key, value any) bool {
			items[key] = string(value.([]byte))
			return true
		})
		return items
	}
	retained, charged := exports(), inventoryStore.Bytes
	free := resources()
	unchanged := func() {
		t.Helper()
		require.Same(t, previous, control.CpConfigGen.Load())
		require.Equal(t, number, previous.Gen)
		require.Zero(t, installs)
		require.Zero(t, published)
		require.Equal(t, free, resources())
		require.Equal(t, retained, exports())
		require.Equal(t, charged, inventoryStore.Bytes)
		missing, err := read(publisher, name, kind)
		require.Equal(t, codes.NotFound, status.Code(err))
		require.Nil(t, missing)
		still, err := read(publisher, group.Name, pb.KindService)
		require.NoError(t, err)
		require.True(t, pb.Equal(prior, still))
		for idx, page := range inventory() {
			require.True(t, pb.Equal(before[idx], page), "inventory %d", idx)
		}
	}
	built, checked, installs, published = 0, 0, 0, 0
	issued := time.Now()
	grant := prepare(kind, name)
	refusal = status.Error(codes.Unavailable, "external generation check refused")
	denied, err := create(ctx, grant.Permit)
	require.Nil(t, denied)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.ErrorContains(t, err, "external generation check refused")
	require.Equal(t, 1, built)
	require.Zero(t, checked)
	unchanged()
	built, refusal = 0, nil
	lifetime := time.Duration(grant.ValidForMs) * time.Millisecond
	deadline := issued.Add(lifetime)
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	time.Sleep(lifetime - time.Millisecond)
	boundary = cancel
	if reason == codes.Aborted {
		boundary = func() { time.Sleep(time.Millisecond) }
	}
	result, err := create(attempt, grant.Permit)
	boundary = nil
	require.Equal(t, 1, built)
	require.Equal(t, 1, checked)
	require.Equal(t, deadline.Add(-time.Millisecond), atBuild)
	require.Equal(t, atBuild, atCheck)
	if reason == codes.Aborted {
		require.Equal(t, deadline, afterCheck)
		require.NoError(t, attempt.Err())
	} else {
		require.ErrorIs(t, attempt.Err(), context.Canceled)
		require.Equal(t, atCheck, afterCheck)
	}
	require.Equal(t, reason, status.Code(err), "accepted=%v installs=%d published=%d error=%v", result != nil, installs, published, err)
	require.Nil(t, result)
	unchanged()
	if reason == codes.Aborted {
		result, err = create(ctx, grant.Permit)
		require.Equal(t, codes.Aborted, status.Code(err))
		require.Nil(t, result)
		require.Equal(t, 1, built)
		unchanged()
		grant = prepare(kind, name)
	}
	resolve := func(source *l3b.ModulePublisher, planned, current []byte) {
		t.Helper()
		result, err := source.PrepareCreate(ctx, &pb.PrepareCreateRequestT{
			Kind: new(kind), Name: name, ResolveIncarnation: planned,
		})
		require.NoError(t, err)
		require.Equal(t, planned, result.ResolvedIncarnation)
		require.Equal(t, current, result.CurrentIncarnation)
		require.Empty(t, result.Permit)
		require.Empty(t, result.PlannedIncarnation)
		require.Zero(t, result.ValidForMs)
	}
	late := prepare(kind, name)
	other := pb.KindService
	if kind == other {
		other = pb.KindModuleConfig
	}
	for _, wrong := range []*pb.PrepareCreateRequestT{
		{Kind: new(kind), Name: "other", ResolveIncarnation: grant.PlannedIncarnation},
		{Kind: new(other), Name: name, ResolveIncarnation: grant.PlannedIncarnation},
	} {
		response, err := publisher.PrepareCreate(ctx, wrong)
		require.Equal(t, codes.Aborted, status.Code(err))
		require.Nil(t, response)
	}
	_, err = publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name, ResolveIncarnation: []byte{}})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	for range 2 {
		resolve(publisher, late.PlannedIncarnation, nil)
	}
	result, err = create(ctx, late.Permit)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Nil(t, result)
	unchanged()
	accepted, err := create(ctx, grant.Permit)
	require.NoError(t, err)
	require.Equal(t, grant.PlannedIncarnation, accepted.Incarnation)
	resolve(publisher, late.PlannedIncarnation, accepted.Incarnation)
	require.Equal(t, 1, installs)
	require.Equal(t, 1, published)
	require.Equal(t, number+1, control.CpConfigGen.Load().Gen)
	time.Sleep(lifetime)
	page, err := read(publisher, name, kind)
	require.NoError(t, err)
	require.True(t, pb.Equal(accepted, page.Accepted))
	saved := pb.Clone(page, pb.GetRootAsSnapshotPage)
	second, err := agent.Attach(owner.Instance, "l3b", 16<<20)
	require.NoError(t, err)
	stale, err := read(publisher, name, kind)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, stale)
	require.True(t, pb.Equal(saved, page))
	require.Error(t, l3b.NewModulePublisher(second, delivery).AvailabilityError())
}

// Test_ModulePublisher_PermitCapacity verifies that a full registry retains
// every live grant and releases expired records at the issuance boundary.
func Test_ModulePublisher_PermitCapacity(t *testing.T) {
	dataplane := nativeDataplane(t)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		publisher := l3b.NewModulePublisher(owner, delivery)
		request := &pb.PrepareCreateRequestT{Name: "full", Kind: new(pb.KindService)}
		first, err := publisher.PrepareCreate(t.Context(), request)
		require.NoError(t, err)
		kinds := []pb.Kind{pb.KindService, pb.KindVirtualService, pb.KindModuleConfig}
		for idx := range 16383 {
			request.Kind = new(kinds[idx%len(kinds)])
			_, err := publisher.PrepareCreate(t.Context(), request)
			require.NoError(t, err)
		}
		time.Sleep(time.Duration(first.ValidForMs-1) * time.Millisecond)
		_, err = publisher.PrepareCreate(t.Context(), request)
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
		time.Sleep(time.Millisecond)
		_, err = publisher.PrepareCreate(t.Context(), request)
		require.NoError(t, err)
		_, err = publisher.CreateService(t.Context(), &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: request.Name, Permit: first.Permit})
		require.Equal(t, codes.Aborted, status.Code(err))
	})
}
