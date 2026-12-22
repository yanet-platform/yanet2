package l3b_test

import (
	"context"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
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
	parent := &pb.CreateServiceRequest{Name: "cancel", Permit: prepare(pb.Kind_KIND_SERVICE)}
	check(func(ctx context.Context) error {
		_, err := publisher.CreateService(ctx, parent)
		return err
	})
	config := &pb.ModuleConfig{Name: "cancel", Bindings: &pb.BindingList{}}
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

// Test_ModulePublisher_SupersededBeforeInstall verifies that a successor
// attaching after preparation prevents both replacement and deletion.
func Test_ModulePublisher_SupersededBeforeInstall(t *testing.T) {
	for _, operation := range []string{"replace", "delete"} {
		t.Run(operation, func(t *testing.T) {
			dataplane := nativeDataplane(t)
			instance := dataplane.Instance()
			delivery := cpconfig.WithDelivery(dataplane.Deliver)
			require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
			owner, err := agent.Attach(instance, "l3b", 16<<20)
			require.NoError(t, err)
			var successor *agent.Agent
			switchOwner := false
			check := cpconfig.WithGenerationCheck(func(old, next *layout.CpConfigGen) error {
				if switchOwner {
					var attachErr error
					successor, attachErr = agent.Attach(instance, "l3b", 16<<20)
					return attachErr
				}
				return nil
			})
			publisher := l3b.NewModulePublisher(owner, delivery, check)
			ctx := t.Context()
			grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "test"})
			require.NoError(t, err)
			config := &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{}}
			created, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: grant.GetPermit()})
			require.NoError(t, err)
			initial, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
			require.NoError(t, err)
			before, err := instance.PublishedGeneration()
			require.NoError(t, err)
			token := created.GetAccepted().GetToken()
			switchOwner = true
			if operation == "replace" {
				config.Metadata = new("late")
				_, err = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: token})
			} else {
				_, err = publisher.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: "test", ExpectedToken: token})
			}
			require.NotNil(t, successor)
			require.Equal(t, codes.Unavailable, status.Code(err))
			after, err := instance.PublishedGeneration()
			require.NoError(t, err)
			require.Equal(t, before, after)
			current, err := l3b.NewModulePublisher(successor, delivery).GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
			require.NoError(t, err)
			require.NotEqual(t, token, current.GetPage().GetAccepted().GetToken())
			require.Equal(t, created.GetAccepted().GetIncarnation(), current.GetPage().GetAccepted().GetIncarnation())
			require.Equal(t, initial.GetPage().GetChunk(), current.GetPage().GetChunk())
		})
	}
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
	publisher := l3b.NewModulePublisher(owner, delivery)
	ctx := t.Context()
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "test"})
	require.NoError(t, err)
	config := &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{}, Metadata: new("first")}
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
	config.Metadata = new("second")
	changed, err := publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: created.GetAccepted().GetToken()})
	require.NoError(t, err)
	require.Greater(t, used(), one)
	require.Equal(t, "first", shm.String(old.Metadata[:]))
	require.NotEqual(t, created.GetAccepted().GetToken(), changed.GetAccepted().GetToken())
	list, err := publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, list.Page.Members, 1)
	require.Equal(t, changed.Accepted.Token, list.Page.Members[0].AcceptedToken)
	reader.Release()
	_, err = publisher.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: "test", ExpectedToken: changed.GetAccepted().GetToken()})
	require.NoError(t, err)
	require.Equal(t, empty, used())
}

// Test_ModulePublisher_ServiceStatus observes the whole cohort on each page,
// including idle workers before delivery and after adoption.
func Test_ModulePublisher_ServiceStatus(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers: 2, CPMemory: 128 << 20, Devices: []string{"port0"}, DeviceTypes: []string{"plain"},
		Modules: []string{"l3b"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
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
	publisher = l3b.NewModulePublisher(owner, cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		pending, pendingErr = publisher.GetServiceStatus(ctx, request)
	})))
	_, err = publisher.GetServiceStatus(ctx, request)
	require.Equal(t, codes.NotFound, status.Code(err))
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: request.Name})
	require.NoError(t, err)
	created, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: request.Name, Permit: grant.GetPermit()})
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
	config := &pb.ModuleConfig{Name: "next", Bindings: &pb.BindingList{}}
	var permit []byte
	delivery := cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		_, pending = publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
		_, prepare = publisher.PrepareCreate(ctx, next)
		_, create = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: "next", Bindings: &pb.BindingList{}}, Permit: permit,
		})
		_, update = publisher.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: "empty", Bindings: &pb.BindingList{}}, ExpectedToken: permit,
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
		Config: &pb.ModuleConfig{Name: "empty", Bindings: &pb.BindingList{}}, Permit: grant.GetPermit(),
	})
	require.NoError(t, err)
	require.Equal(t, codes.Unavailable, status.Code(pending))
	require.Equal(t, codes.Unavailable, status.Code(prepare))
	require.Equal(t, codes.Unavailable, status.Code(create))
	require.Equal(t, codes.Unavailable, status.Code(update))
	list, err := publisher.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, list.GetPage().GetMembers(), 1)
	require.Equal(t, created.GetAccepted().GetIncarnation(), list.GetPage().GetMembers()[0].GetIncarnation())
	_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: permit})
	require.NoError(t, err)
}

func Test_ModulePublisher_RetainsIdentityAcrossAttachments(t *testing.T) {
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
		return &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: name, Bindings: &pb.BindingList{}}, Permit: grant.GetPermit()}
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
	require.Equal(t, codes.Aborted, status.Code(err))
	stored, err := next.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "empty"})
	require.NoError(t, err)
	update.ExpectedToken = stored.GetPage().GetAccepted().GetToken()
	repeated, err := next.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.Equal(t, update.ExpectedToken, repeated.GetAccepted().GetToken())
	require.Equal(t, result.GetAccepted().GetIncarnation(), repeated.GetAccepted().GetIncarnation())
	update.ExpectedToken = stale.GetPermit()
	_, err = next.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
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
	require.Equal(t, codes.Aborted, status.Code(err))
	_, err = next.CreateModuleConfig(ctx, request)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	list, err := next.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, list.GetPage().GetMembers(), 1)
	require.Equal(t, result.GetAccepted().GetIncarnation(), list.GetPage().GetMembers()[0].GetIncarnation())
}
