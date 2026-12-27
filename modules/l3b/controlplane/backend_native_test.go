package l3b_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	controlplane "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v1"
)

// Test_Backend_DeleteService_RetriesOnlyTableAfterPartialDeletion verifies that
// a linked table holds the name and blocks writes and new bindings until retry.
func Test_Backend_DeleteService_RetriesOnlyTableAfterPartialDeletion(t *testing.T) {
	backend, owner, dataplane := newTestBackendFixture(t)
	request := serviceWithRealServer("svc")
	require.NoError(t, backend.CreateService(serviceView(request)))
	module, err := cpconfig.NewBlackhole(owner.Agent, "table-holder")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, "l3b_session_table", "svc")
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module}, options...))
	previous, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer previous.Release()
	serviceObject := previous.LookupObject("l3b_virtual_service", "svc")
	tableObject := previous.LookupObject("l3b_session_table", "svc")
	require.Equal(t, codes.FailedPrecondition, status.Code(backend.DeleteService("svc")))
	current, err := owner.Instance.Pin()
	require.NoError(t, err)
	require.Nil(t, current.LookupObject("l3b_virtual_service", "svc"))
	require.Same(t, tableObject, current.LookupObject("l3b_session_table", "svc"))
	current.Release()
	require.Equal(t, []string{"svc"}, backend.ListServices())
	before, err := inspectService(backend, "svc")
	require.NoError(t, err)
	require.Equal(t, codes.FailedPrecondition, status.Code(backend.UpdateRealServerState("svc", 0, true)))
	require.Equal(t, codes.FailedPrecondition, status.Code(backend.UpdateRealServerWeight("svc", 0, 7)))
	after, err := inspectService(backend, "svc")
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.ErrorContains(t, backend.UpdateService(serviceView(request)), "incomplete deletion")
	require.Equal(t, codes.FailedPrecondition, status.Code(backend.UpdateService(serviceView(request))))
	require.Equal(t, codes.AlreadyExists, status.Code(backend.CreateService(serviceView(request))))
	config := &l3bfb.ModuleConfigT{
		Name:                   "test",
		DestinationFilterRules: []*l3bfb.DestinationFilterRuleT{{Service: "svc"}},
	}
	generation := dataplane.PublishedGeneration()
	err = backend.UpdateModuleConfig(moduleView(config))
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "incomplete deletion")
	config.DestinationFilterRules[0].Service = "unknown"
	require.Equal(t, codes.NotFound, status.Code(backend.UpdateModuleConfig(moduleView(config))))
	require.Equal(t, generation, dataplane.PublishedGeneration())
	require.Empty(t, backend.ListModuleConfigs())
	require.NoError(t, cpconfig.DeleteModule(owner.Instance, "blackhole", "table-holder", options...))
	require.NoError(t, backend.DeleteService("svc"))
	require.Empty(t, backend.ListServices())
	require.Equal(t, codes.NotFound, status.Code(backend.DeleteService("svc")))
	require.Same(t, serviceObject, previous.LookupObject("l3b_virtual_service", "svc"))
	require.Same(t, tableObject, previous.LookupObject("l3b_session_table", "svc"))
	previous.Release()
	require.NoError(t, cpconfig.FreeBlackhole(module))
	require.NoError(t, backend.CreateService(serviceView(request)))
	require.NoError(t, backend.DeleteService("svc"))
}

// Test_Backend_CreateSessionTable_RefusesDuringIncompleteDeletion verifies that
// the shared-memory operations refuse a second table under a name whose
// earlier deletion is midway, and admit it once that deletion completes.
func Test_Backend_CreateSessionTable_RefusesDuringIncompleteDeletion(t *testing.T) {
	_, owner, dataplane := newTestBackendFixture(t)
	ops := controlplane.NewSharedMemoryOps(owner.Agent, cpconfig.WithDelivery(dataplane.Deliver))
	backend := controlplane.NewBackendWithSharedMemory(ops)
	request := serviceWithRealServer("svc")
	require.NoError(t, backend.CreateService(serviceView(request)))
	module, err := cpconfig.NewBlackhole(owner.Agent, "table-holder")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, "l3b_session_table", "svc")
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module}, options...))
	require.Equal(t, codes.FailedPrecondition, status.Code(backend.DeleteService("svc")))
	_, err = ops.CreateSessionTable("svc", 1, 16)
	require.ErrorContains(t, err, "incomplete deletion")
	require.NoError(t, cpconfig.DeleteModule(owner.Instance, "blackhole", "table-holder", options...))
	require.NoError(t, backend.DeleteService("svc"))
	table, err := ops.CreateSessionTable("svc", 1, 16)
	require.NoError(t, err)
	require.NoError(t, table.Free())
	require.NoError(t, cpconfig.FreeBlackhole(module))
}

// Test_Backend_DeleteService_CompletesWhenTableIsAlreadyAbsent verifies that
// deletion releases the service name even when another publisher removes the table.
func Test_Backend_DeleteService_CompletesWhenTableIsAlreadyAbsent(t *testing.T) {
	backend, owner, dataplane := newTestBackendFixture(t)
	request := serviceWithRealServer("svc")
	require.NoError(t, backend.CreateService(serviceView(request)))
	module, err := cpconfig.NewBlackhole(owner.Agent, "table-holder")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, "l3b_session_table", "svc")
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module}, options...))
	require.Equal(t, codes.FailedPrecondition, status.Code(backend.DeleteService("svc")))
	require.NoError(t, cpconfig.DeleteModule(owner.Instance, "blackhole", "table-holder", options...))
	require.NoError(t, cpconfig.FreeBlackhole(module))
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, "l3b_session_table", "svc", options...))
	require.NoError(t, backend.DeleteService("svc"))
	require.Empty(t, backend.ListServices())
	require.NoError(t, backend.CreateService(serviceView(request)))
	require.NoError(t, backend.DeleteService("svc"))
}
