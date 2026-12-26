package l3b_test

import (
	"context"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_ModulePublisher_CancelDuringPreparation checks cancellation at the
// last build check, before either a permit or a mutation token is consumed.
func Test_ModulePublisher_CancelDuringPreparation(t *testing.T) {
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	ctx := t.Context()
	var cancel context.CancelFunc
	publisher := l3b.NewModulePublisher(owner, delivery, cpconfig.WithGenerationCheck(func(old, next *layout.CpConfigGen) error {
		if cancel != nil {
			cancel()
		}
		return nil
	}))
	check := func(write func(context.Context) error) {
		t.Helper()
		before, err := instance.PublishedGeneration()
		require.NoError(t, err)
		free := owner.FreeSize()
		attempt, stop := context.WithCancel(ctx)
		defer stop()
		cancel = stop
		err = write(attempt)
		cancel = nil
		require.Equal(t, codes.Canceled, status.Code(err))
		after, err := instance.PublishedGeneration()
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.Equal(t, free, owner.FreeSize())
		require.NoError(t, write(ctx))
	}
	prepare := func(kind pb.Kind) []byte {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: "cancel"})
		require.NoError(t, err)
		return grant.GetPermit()
	}
	parent := &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "cancel", Permit: prepare(pb.Kind_KIND_SERVICE)}
	check(func(ctx context.Context) error {
		_, err := publisher.CreateService(ctx, parent)
		return err
	})
	config := &pb.ModuleConfig{Name: "cancel", Services: &pb.ServiceList{}}
	module := &pb.CreateModuleConfigRequest{Config: config, Permit: prepare(pb.Kind_KIND_MODULE_CONFIG)}
	check(func(ctx context.Context) error {
		_, err := publisher.CreateModuleConfig(ctx, module)
		return err
	})
	current, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: config.Name})
	require.NoError(t, err)
	config.Metadata = new("change")
	update := &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: current.GetPage().GetAccepted().GetToken()}
	check(func(ctx context.Context) error {
		_, err := publisher.UpdateModuleConfig(ctx, update)
		return err
	})
}

// Test_ModulePublisher_RetiresModuleAfterReader verifies that the pinned
// version survives replacement and the next write recovers its storage.
func Test_ModulePublisher_RetiresModuleAfterReader(t *testing.T) {
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher, inventoryStore := l3b.NewStandalonePublisher(owner, delivery)
	ctx := t.Context()
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "test"})
	require.NoError(t, err)
	config := &pb.ModuleConfig{Name: "test", Services: &pb.ServiceList{}, Metadata: new("first")}
	memory := &owner.Agent.MemoryContext
	used := func() uint64 { return memory.BallocSize - memory.BfreeSize }
	empty := used()
	created, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: grant.GetPermit()})
	require.NoError(t, err)
	one := used()
	require.Greater(t, one, empty)
	reader, err := instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	old := (*layout.ModuleConfig)(unsafe.Pointer(reader.LookupModule("l3b", "test")))
	require.NotNil(t, old)
	ownership := reader.LookupObject("l3b_ownership", "reverse")
	require.NotNil(t, ownership)
	require.EqualValues(t, 1, old.CpModule.ObjectCount)
	config.Metadata = new("second")
	bodyBefore, ok := inventoryStore.Bodies.Load(&old.CpModule.Entity)
	require.True(t, ok)
	// Either version fits alone, but publication must retain both.
	limit := atomic.SwapUint64(&owner.Agent.MemoryLimit, uint64(len(bodyBefore.([]byte))+1))
	_, err = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: created.GetAccepted().GetToken()})
	atomic.StoreUint64(&owner.Agent.MemoryLimit, limit)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Same(t, reader.Gen, instance.Cp.CpConfigGen.Load())
	require.Equal(t, one, used())
	changed, err := publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: created.GetAccepted().GetToken()})
	require.NoError(t, err)
	require.Greater(t, used(), one)
	published, err := instance.Pin()
	require.NoError(t, err)
	require.Same(t, ownership, published.LookupObject("l3b_ownership", "reverse"))
	published.Release()
	body, ok := inventoryStore.Bodies.Load(&old.CpModule.Entity)
	require.True(t, ok)
	var previous pb.ModuleConfig
	require.NoError(t, proto.Unmarshal(body.([]byte), &previous))
	require.Equal(t, "first", previous.GetMetadata())

	// Two versions fit, but the reader still pins the first.
	current := instance.Cp.CpConfigGen.Load()
	config.Metadata = new("third!")
	atomic.StoreUint64(&owner.Agent.MemoryLimit, inventoryStore.Bytes+1)
	_, err = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: changed.GetAccepted().GetToken()})
	atomic.StoreUint64(&owner.Agent.MemoryLimit, limit)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Same(t, current, instance.Cp.CpConfigGen.Load())
	reader.Release()
	_, err = publisher.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: "test", ExpectedToken: changed.GetAccepted().GetToken()})
	require.NoError(t, err)
	require.Equal(t, empty, used())
	require.Zero(t, inventoryStore.Bytes)
	inventoryStore.Bodies.Range(func(key, value any) bool {
		t.Error("module export retained after reclamation")
		return false
	})
}

// Test_ModulePublisher_ServiceStatus observes the whole cohort on each page,
// including idle workers before delivery and after adoption.
func Test_ModulePublisher_ServiceStatus(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers: 2, CPMemory: 128 << 20, Devices: []string{"port0"}, DeviceTypes: []string{"plain"},
		Modules: []string{"l3b"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	ctx := t.Context()
	request := &pb.GetServiceStatusRequest{Name: "status", Limit: 1}
	var publisher *l3b.ModulePublisher
	var pending *pb.GetServiceStatusResponse
	var pendingErr error
	var resume func()
	publisher = l3b.NewModulePublisher(owner, cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		pending, pendingErr = publisher.GetServiceStatus(ctx, request)
		if resume != nil {
			resume()
		}
	})))
	_, err = publisher.GetServiceStatus(ctx, request)
	require.Equal(t, codes.NotFound, status.Code(err))
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: request.Name})
	require.NoError(t, err)
	created, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: request.Name, Permit: grant.GetPermit()})
	require.NoError(t, err)
	require.NoError(t, pendingErr)
	first := pending.GetPage()
	require.Equal(t, pb.Adoption_ADOPTION_PENDING, first.GetAdoption())
	require.Equal(t, created.GetAccepted().GetToken(), first.GetAcceptedToken())
	require.Equal(t, created.GetAccepted().GetIncarnation(), first.GetObject().GetIncarnation())
	require.NotEmpty(t, first.GetTargetPublication())
	require.NotEmpty(t, first.GetCohort())
	require.Len(t, first.GetWorkers(), 1)
	require.Equal(t, pb.Adoption_ADOPTION_PENDING, first.Workers[0].GetAdoption())
	require.Empty(t, first.Workers[0].GetPublication())
	require.False(t, first.GetEnd().GetComplete())
	request.Cursor = first.GetEnd().GetNextCursor()
	require.NotEmpty(t, request.Cursor)
	second, err := publisher.GetServiceStatus(ctx, request)
	require.NoError(t, err)
	page := second.GetPage()
	require.True(t, page.GetEnd().GetComplete())
	require.Empty(t, page.GetEnd().GetNextCursor())
	require.Empty(t, page.GetGroups())
	require.Equal(t, first.GetCohort(), page.GetCohort())
	require.Equal(t, first.GetTargetPublication(), page.GetTargetPublication())
	require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.GetAdoption())
	require.Len(t, page.GetWorkers(), 1)
	require.NotEqual(t, first.Workers[0].GetWorkerId(), page.Workers[0].GetWorkerId())
	require.Equal(t, page.GetTargetPublication(), page.Workers[0].GetPublication())
	// Simulate one idle external worker that has yet to install its context.
	workers := unsafe.Slice(instance.Dp.Workers.Get(), instance.Dp.WorkerCount)
	last := workers[1].Get()
	installed := last.ConfigGenEctx.Load()
	last.ConfigGenEctx.Store(nil)
	partial, err := publisher.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: request.Name, Limit: 1})
	last.ConfigGenEctx.Store(installed)
	require.NoError(t, err)
	require.Len(t, partial.GetPage().GetWorkers(), 1)
	require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, partial.GetPage().Workers[0].GetAdoption())
	require.Equal(t, pb.Adoption_ADOPTION_PENDING, partial.GetPage().GetAdoption())
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	later, err := publisher.GetServiceStatus(ctx, request)
	require.NoError(t, err)
	require.NotEqual(t, page.GetTargetPublication(), later.GetPage().GetTargetPublication())
	require.Equal(t, page.Cohort, later.Page.Cohort)
	require.Equal(t, page.Workers[0].WorkerId, later.Page.Workers[0].WorkerId)
	require.Equal(t, page.GetAcceptedToken(), later.GetPage().GetAcceptedToken())
	_, err = publisher.GetService(ctx, &pb.GetServiceRequest{Name: request.Name, Cursor: request.Cursor})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	apply := &pb.ApplyServicePolicyRequest{
		Service: page.Object, ExpectedToken: page.AcceptedToken,
		Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", DenyAll: new(true)},
	}
	installed = last.ConfigGenEctx.Load()
	last.ConfigGenEctx.Store(nil)
	resume = func() { last.ConfigGenEctx.Store(installed) }
	_, err = publisher.ApplyServicePolicy(ctx, apply)
	require.Equal(t, codes.Unavailable, status.Code(err))
	apply.Policy.Revision = "missing:1"
	denied, err := publisher.ApplyServicePolicy(ctx, apply)
	resume = nil
	require.NoError(t, err)
	require.NotEmpty(t, denied.PolicyToken)
	_, err = publisher.DeleteService(ctx, &pb.DeleteServiceRequest{Name: request.Name, ExpectedToken: page.GetAcceptedToken()})
	require.NoError(t, err)
	_, err = publisher.GetServiceStatus(ctx, request)
	require.Equal(t, codes.Aborted, status.Code(err))
}

func Test_ModulePublisher_WaitsForWorkerAdoption(t *testing.T) {
	dataplane := nativeDataplane(t)
	owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
	require.NoError(t, err)
	ctx := t.Context()
	var publisher *l3b.ModulePublisher
	var pending, prepare, create, update error
	next := &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "next"}
	config := &pb.ModuleConfig{Name: "next", Services: &pb.ServiceList{}}
	var permit []byte
	delivery := cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		_, pending = publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
		_, prepare = publisher.PrepareCreate(ctx, next)
		_, create = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: "next", Services: &pb.ServiceList{}}, Permit: permit,
		})
		_, update = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: "empty", Services: &pb.ServiceList{}}, ExpectedToken: permit,
		})
	}))
	publisher = l3b.NewModulePublisher(owner, delivery)
	_, err = publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "early"})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, cpconfig.WithDelivery(dataplane.Deliver)))
	reserved, err := publisher.PrepareCreate(ctx, next)
	require.NoError(t, err)
	permit = reserved.GetPermit()
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "empty"})
	require.NoError(t, err)
	created, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "empty", Services: &pb.ServiceList{}}, Permit: grant.GetPermit(),
	})
	require.NoError(t, err)
	require.Equal(t, codes.Unavailable, status.Code(pending))
	require.Equal(t, codes.Unavailable, status.Code(prepare))
	require.Equal(t, codes.Unavailable, status.Code(create))
	require.Equal(t, codes.Unavailable, status.Code(update))
	list, err := publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, list.GetPage().GetMembers(), 1)
	require.Equal(t, created.GetAccepted().GetIncarnation(), list.GetPage().GetMembers()[0].GetRef().GetIncarnation())
	_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: permit})
	require.NoError(t, err)
}

func Test_ModulePublisher_RejectsRetainedModule(t *testing.T) {
	dataplane := nativeDataplane(t)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, cpconfig.WithDelivery(dataplane.Deliver)))
	attach := func() *l3b.ModulePublisher {
		owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
		require.NoError(t, err)
		return l3b.NewModulePublisher(owner, cpconfig.WithDelivery(dataplane.Deliver))
	}
	ctx := t.Context()
	first := attach()
	prepare := func(name string) *pb.CreateModuleConfigRequest {
		grant, err := first.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: name})
		require.NoError(t, err)
		return &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: name, Services: &pb.ServiceList{}}, Permit: grant.GetPermit()}
	}
	stale := prepare("unused")
	request := prepare("empty")
	result, err := first.CreateModuleConfig(ctx, request)
	require.NoError(t, err)
	require.NotEmpty(t, result.GetAccepted().GetIncarnation())
	next := attach()
	before, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	update := &pb.UpdateModuleConfigRequest{Config: request.GetConfig(), ExpectedToken: result.GetAccepted().GetToken()}
	_, err = first.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = next.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Unavailable, status.Code(err))
	after, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = first.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "late"})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = first.CreateModuleConfig(ctx, stale)
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = first.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = next.CreateModuleConfig(ctx, stale)
	require.Equal(t, codes.Unavailable, status.Code(err))
}
