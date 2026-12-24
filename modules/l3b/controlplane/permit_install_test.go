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
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_ModulePublisher_PermitInstall verifies that expiry or cancellation
// after generation preparation leaves the target absent and frees its candidate.
func Test_ModulePublisher_PermitInstall(t *testing.T) {
	for _, kind := range []pb.Kind{pb.Kind_KIND_SERVICE, pb.Kind_KIND_VIRTUAL_SERVICE, pb.Kind_KIND_MODULE_CONFIG} {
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
	prepare := func(kind pb.Kind, target string) *pb.PrepareCreateResponse {
		t.Helper()
		response, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: target})
		require.NoError(t, err)
		require.NotEmpty(t, response.Permit)
		require.Len(t, response.PlannedIncarnation, 32)
		require.NotEqual(t, response.Permit, response.PlannedIncarnation)
		require.EqualValues(t, 300000, response.ValidForMs)
		return response
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "existing", Permit: prepare(pb.Kind_KIND_SERVICE, "existing").Permit})
	require.NoError(t, err)
	group := &pb.ObjectRef{Name: "existing", Incarnation: parent.Accepted.Incarnation}
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Name, service.Parent, service.MaxSessionSlots = name, group, new(uint32(1024))
	create := func(ctx context.Context, permit []byte) (*pb.AcceptedVersion, error) {
		switch kind {
		case pb.Kind_KIND_SERVICE:
			result, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: name, Permit: permit})
			return result.GetAccepted(), err
		case pb.Kind_KIND_VIRTUAL_SERVICE:
			result, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: permit, InitialSessionSlots: new(uint32(64))})
			return result.GetAccepted(), err
		default:
			config := &pb.ModuleConfig{Name: name, Services: pb.NewServiceList(nil)}
			result, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: permit})
			return result.GetAccepted(), err
		}
	}
	read := func(source *l3b.ModulePublisher, target string, kind pb.Kind) (*pb.SnapshotPage, error) {
		switch kind {
		case pb.Kind_KIND_SERVICE:
			result, err := source.GetService(ctx, &pb.GetServiceRequest{Name: target})
			return result.GetPage(), err
		case pb.Kind_KIND_VIRTUAL_SERVICE:
			result, err := source.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: target})
			return result.GetPage(), err
		default:
			result, err := source.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: target})
			return result.GetPage(), err
		}
	}
	inventory := func() []*pb.InventoryPage {
		t.Helper()
		groups, err := publisher.ListServices(ctx, &pb.ListServicesRequest{})
		require.NoError(t, err)
		all, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{})
		require.NoError(t, err)
		filtered, err := publisher.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: group})
		require.NoError(t, err)
		modules, err := publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
		require.NoError(t, err)
		return []*pb.InventoryPage{groups.Page, all.Page, filtered.Page, modules.Page}
	}
	resources := func() []uint64 {
		live := []uint64{uint64(owner.FreeSize()), uint64(shmalloc.FreeSize(&control.BlockAllocator)), owner.Agent.LoadedEntityCount}
		for _, memory := range []*layout.MemoryContext{&owner.Agent.MemoryContext, &control.MemoryContext, &control.EctxMemoryContext, &control.CounterStorageMemoryContext} {
			live = append(live, memory.BallocCount-memory.BfreeCount, memory.BallocSize-memory.BfreeSize)
		}
		return live
	}
	prior, err := read(publisher, group.Name, pb.Kind_KIND_SERVICE)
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
		still, err := read(publisher, group.Name, pb.Kind_KIND_SERVICE)
		require.NoError(t, err)
		require.True(t, proto.Equal(prior, still))
		for idx, page := range inventory() {
			require.True(t, proto.Equal(before[idx], page), "inventory %d", idx)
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
		result, err := source.PrepareCreate(ctx, &pb.PrepareCreateRequest{
			Kind: kind.Enum(), Name: name, ResolveIncarnation: planned,
		})
		require.NoError(t, err)
		require.Equal(t, planned, result.ResolvedIncarnation)
		require.Equal(t, current, result.CurrentIncarnation)
		require.Empty(t, result.Permit)
		require.Empty(t, result.PlannedIncarnation)
		require.Zero(t, result.ValidForMs)
	}
	late := prepare(kind, name)
	other := pb.Kind_KIND_SERVICE
	if kind == other {
		other = pb.Kind_KIND_MODULE_CONFIG
	}
	for _, wrong := range []*pb.PrepareCreateRequest{
		{Kind: kind.Enum(), Name: "other", ResolveIncarnation: grant.PlannedIncarnation},
		{Kind: other.Enum(), Name: name, ResolveIncarnation: grant.PlannedIncarnation},
	} {
		response, err := publisher.PrepareCreate(ctx, wrong)
		require.Equal(t, codes.Aborted, status.Code(err))
		require.Nil(t, response)
	}
	_, err = publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name, ResolveIncarnation: []byte{}})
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
	require.True(t, proto.Equal(accepted, page.Accepted))
	saved := proto.CloneOf(page)
	second, err := agent.Attach(owner.Instance, "l3b", 16<<20)
	require.NoError(t, err)
	stale, err := read(publisher, name, kind)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, stale)
	require.True(t, proto.Equal(saved, page))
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
		request := &pb.PrepareCreateRequest{Name: "full", Kind: pb.Kind_KIND_SERVICE.Enum()}
		first, err := publisher.PrepareCreate(t.Context(), request)
		require.NoError(t, err)
		kinds := []pb.Kind{pb.Kind_KIND_SERVICE, pb.Kind_KIND_VIRTUAL_SERVICE, pb.Kind_KIND_MODULE_CONFIG}
		for idx := range 16383 {
			request.Kind = kinds[idx%len(kinds)].Enum()
			_, err := publisher.PrepareCreate(t.Context(), request)
			require.NoError(t, err)
		}
		time.Sleep(time.Duration(first.ValidForMs-1) * time.Millisecond)
		_, err = publisher.PrepareCreate(t.Context(), request)
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
		time.Sleep(time.Millisecond)
		_, err = publisher.PrepareCreate(t.Context(), request)
		require.NoError(t, err)
		_, err = publisher.CreateService(t.Context(), &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: request.Name, Permit: first.Permit})
		require.Equal(t, codes.Aborted, status.Code(err))
	})
}
