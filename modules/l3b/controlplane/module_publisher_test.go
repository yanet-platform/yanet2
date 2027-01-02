package l3b_test

import (
	"context"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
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
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: "cancel"})
		require.NoError(t, err)
		return grant.Permit
	}
	parent := &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "cancel", Permit: prepare(pb.KindService)}
	check(func(ctx context.Context) error {
		_, err := publisher.CreateService(ctx, parent)
		return err
	})
	config := &pb.ModuleConfigT{Name: "cancel", Services: &pb.ServiceListT{}}
	module := &pb.CreateModuleConfigRequestT{Config: config, Permit: prepare(pb.KindModuleConfig)}
	check(func(ctx context.Context) error {
		_, err := publisher.CreateModuleConfig(ctx, module)
		return err
	})
	current, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequestT{Name: config.Name})
	require.NoError(t, err)
	config.Metadata = "change"
	update := &pb.UpdateModuleConfigRequestT{Config: config, ExpectedToken: current.Page.Accepted.Token}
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
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "test"})
	require.NoError(t, err)
	config := &pb.ModuleConfigT{Name: "test", Services: &pb.ServiceListT{}, Metadata: "first"}
	memory := &owner.Agent.MemoryContext
	used := func() uint64 { return memory.BallocSize - memory.BfreeSize }
	empty := used()
	created, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{Config: config, Permit: grant.Permit})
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
	config.Metadata = "second"
	bodyBefore, ok := inventoryStore.Bodies.Load(&old.CpModule.Entity)
	require.True(t, ok)
	// Either version fits alone, but publication must retain both.
	limit := atomic.SwapUint64(&owner.Agent.MemoryLimit, uint64(len(bodyBefore.([]byte))+1))
	_, err = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{Config: config, ExpectedToken: created.Accepted.Token})
	atomic.StoreUint64(&owner.Agent.MemoryLimit, limit)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Same(t, reader.Gen, instance.Cp.CpConfigGen.Load())
	require.Equal(t, one, used())
	changed, err := publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{Config: config, ExpectedToken: created.Accepted.Token})
	require.NoError(t, err)
	require.Greater(t, used(), one)
	published, err := instance.Pin()
	require.NoError(t, err)
	require.Same(t, ownership, published.LookupObject("l3b_ownership", "reverse"))
	published.Release()
	body, ok := inventoryStore.Bodies.Load(&old.CpModule.Entity)
	require.True(t, ok)
	view, err := pb.DecodeModuleConfigExport(body.([]byte))
	require.NoError(t, err)
	previous := view.UnPack()
	require.Equal(t, "first", previous.Metadata)

	// Two versions fit, but the reader still pins the first.
	current := instance.Cp.CpConfigGen.Load()
	config.Metadata = "third!"
	atomic.StoreUint64(&owner.Agent.MemoryLimit, inventoryStore.Bytes+1)
	_, err = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{Config: config, ExpectedToken: changed.Accepted.Token})
	atomic.StoreUint64(&owner.Agent.MemoryLimit, limit)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Same(t, current, instance.Cp.CpConfigGen.Load())
	reader.Release()
	_, err = publisher.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequestT{Name: "test", ExpectedToken: changed.Accepted.Token})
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
		Workers: 2, CPMemory: 128 << 20, Devices: []string{"port0"},
		Modules: []string{"l3b"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	ctx := t.Context()
	request := &pb.GetServiceStatusRequestT{Name: "status", Limit: 1}
	var publisher *l3b.ModulePublisher
	var pending *pb.GetServiceStatusResponseT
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
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: request.Name})
	require.NoError(t, err)
	created, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: request.Name, Permit: grant.Permit})
	require.NoError(t, err)
	require.NoError(t, pendingErr)
	first := pending.Page
	require.Equal(t, pb.AdoptionPending, first.Adoption)
	require.Equal(t, created.Accepted.Token, first.AcceptedToken)
	require.Equal(t, created.Accepted.Incarnation, first.Object.Incarnation)
	require.NotEmpty(t, first.TargetPublication)
	require.NotEmpty(t, first.Cohort)
	require.Len(t, first.Workers, 1)
	require.Equal(t, pb.AdoptionPending, first.Workers[0].Adoption)
	require.Empty(t, first.Workers[0].Publication)
	require.False(t, first.End.Complete)
	request.Cursor = first.End.NextCursor
	require.NotEmpty(t, request.Cursor)
	second, err := publisher.GetServiceStatus(ctx, request)
	require.NoError(t, err)
	page := second.Page
	require.True(t, page.End.Complete)
	require.Empty(t, page.End.NextCursor)
	require.Empty(t, page.Groups)
	require.Equal(t, first.Cohort, page.Cohort)
	require.Equal(t, first.TargetPublication, page.TargetPublication)
	require.Equal(t, pb.AdoptionAdopted, page.Adoption)
	require.Len(t, page.Workers, 1)
	require.NotEqual(t, first.Workers[0].WorkerId, page.Workers[0].WorkerId)
	require.Equal(t, page.TargetPublication, page.Workers[0].Publication)
	// Simulate one idle external worker that has yet to install its context.
	workers := unsafe.Slice(instance.Dp.Workers.Get(), instance.Dp.WorkerCount)
	last := workers[1].Get()
	installed := last.ConfigGenEctx.Load()
	last.ConfigGenEctx.Store(nil)
	partial, err := publisher.GetServiceStatus(ctx, &pb.GetServiceStatusRequestT{Name: request.Name, Limit: 1})
	last.ConfigGenEctx.Store(installed)
	require.NoError(t, err)
	require.Len(t, partial.Page.Workers, 1)
	require.Equal(t, pb.AdoptionAdopted, partial.Page.Workers[0].Adoption)
	require.Equal(t, pb.AdoptionPending, partial.Page.Adoption)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	later, err := publisher.GetServiceStatus(ctx, request)
	require.NoError(t, err)
	require.NotEqual(t, page.TargetPublication, later.Page.TargetPublication)
	require.Equal(t, page.Cohort, later.Page.Cohort)
	require.Equal(t, page.Workers[0].WorkerId, later.Page.Workers[0].WorkerId)
	require.Equal(t, page.AcceptedToken, later.Page.AcceptedToken)
	_, err = publisher.GetService(ctx, &pb.GetServiceRequestT{Name: request.Name, Cursor: request.Cursor})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	apply := &pb.ApplyServicePolicyRequestT{
		Service: page.Object, ExpectedToken: page.AcceptedToken,
		Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", DenyAll: new(true)},
	}
	installed = last.ConfigGenEctx.Load()
	last.ConfigGenEctx.Store(nil)
	resume = func() { last.ConfigGenEctx.Store(installed) }
	listed, err := publisher.ListServices(ctx, &pb.ListServicesRequestT{})
	require.NoError(t, err)
	require.Len(t, listed.Page.Members, 1)
	require.True(t, pb.Equal(page.Object, listed.Page.Members[0].Ref))
	require.Equal(t, page.AcceptedToken, listed.Page.Members[0].Token)
	_, err = publisher.ApplyServicePolicy(ctx, apply)
	require.Equal(t, codes.Unavailable, status.Code(err))
	apply.Policy.Revision = "missing:1"
	denied, err := publisher.ApplyServicePolicy(ctx, apply)
	resume = nil
	require.NoError(t, err)
	require.NotEmpty(t, denied.PolicyToken)
	_, err = publisher.DeleteService(ctx, &pb.DeleteServiceRequestT{Name: request.Name, ExpectedToken: page.AcceptedToken})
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
	next := &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "next"}
	config := &pb.ModuleConfigT{Name: "next", Services: &pb.ServiceListT{}}
	var permit []byte
	delivery := cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		_, pending = publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequestT{})
		_, prepare = publisher.PrepareCreate(ctx, next)
		_, create = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{
			Config: &pb.ModuleConfigT{Name: "next", Services: &pb.ServiceListT{}}, Permit: permit,
		})
		_, update = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequestT{
			Config: &pb.ModuleConfigT{Name: "empty", Services: &pb.ServiceListT{}}, ExpectedToken: permit,
		})
	}))
	publisher = l3b.NewModulePublisher(owner, delivery)
	_, err = publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequestT{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "early"})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, cpconfig.WithDelivery(dataplane.Deliver)))
	worker := dataplane.Instance().Dp.Workers.Get().Get()
	installed := worker.ConfigGenEctx.Load()
	require.NotNil(t, installed)
	func() {
		worker.ConfigGenEctx.Store(nil)
		defer worker.ConfigGenEctx.Store(installed)
		_, err = publisher.PrepareCreate(ctx, next)
		require.Equal(t, codes.Unavailable, status.Code(err))
	}()
	reserved, err := publisher.PrepareCreate(ctx, next)
	require.NoError(t, err)
	permit = reserved.Permit
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "empty"})
	require.NoError(t, err)
	created, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "empty", Services: &pb.ServiceListT{}}, Permit: grant.Permit,
	})
	require.NoError(t, err)
	require.Equal(t, codes.Unavailable, status.Code(pending))
	require.Equal(t, codes.Unavailable, status.Code(prepare))
	require.Equal(t, codes.Unavailable, status.Code(create))
	require.Equal(t, codes.Unavailable, status.Code(update))
	list, err := publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequestT{})
	require.NoError(t, err)
	require.Len(t, list.Page.Members, 1)
	require.Equal(t, created.Accepted.Incarnation, list.Page.Members[0].Ref.Incarnation)
	_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{Config: config, Permit: permit})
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
	prepare := func(name string) *pb.CreateModuleConfigRequestT {
		grant, err := first.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: name})
		require.NoError(t, err)
		return &pb.CreateModuleConfigRequestT{Config: &pb.ModuleConfigT{Name: name, Services: &pb.ServiceListT{}}, Permit: grant.Permit}
	}
	stale := prepare("unused")
	request := prepare("empty")
	_, err := first.CreateModuleConfig(ctx, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = first.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequestT{Permit: request.Permit})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	result, err := first.CreateModuleConfig(ctx, request)
	require.NoError(t, err)
	require.NotEmpty(t, result.Accepted.Incarnation)
	next := attach()
	before, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	update := &pb.UpdateModuleConfigRequestT{Config: request.Config, ExpectedToken: result.Accepted.Token}
	_, err = first.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = next.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Unavailable, status.Code(err))
	after, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = first.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "late"})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = first.CreateModuleConfig(ctx, stale)
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = first.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequestT{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = next.CreateModuleConfig(ctx, stale)
	require.Equal(t, codes.Unavailable, status.Code(err))
}
