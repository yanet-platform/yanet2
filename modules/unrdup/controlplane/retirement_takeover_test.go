//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

// Test_Unrdup_RetirementAfterReconnect verifies that deletion hides the module
// but preserves all retired identities when a client reconnects.
func Test_Unrdup_RetirementAfterReconnect(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: 64 << 20,
		Modules:  []string{"unrdup"}, ObjectTypes: []string{"l3b_ownership"},
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
	})
	instance := dataplane.Instance()
	owner, err := agent.Attach(instance, "unrdup", 16<<20)
	require.NoError(t, err)
	backend := unrdup.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver))
	const name = "reverse"
	service := unrdup.NewUnrdupService(backend)
	initial := budgetConfig(1, 2)
	created, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: name, Config: initial})
	require.NoError(t, err)
	// Retire one identity during replacement and the other during deletion.
	replaced, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{
		Name:             name,
		Config:           budgetConfig(2),
		ExpectedRevision: created.Revision,
	})
	require.NoError(t, err)
	remove := &pb.DeleteConfigRequestT{
		Name:             name,
		ExpectedRevision: replaced.Revision,
	}
	topology, err := agent.Attach(instance, "topology", 4<<20)
	require.NoError(t, err)
	modules := []cpconfig.ChainModuleConfig{{Type: "unrdup", Name: name}}
	dataplane.WireInput(t, topology, "port0", "test", modules)
	chain := func(members []cpconfig.ChainModuleConfig) error {
		return dataplane.UpdateFunction(cpconfig.FunctionConfig{
			Name: "test",
			Chains: []cpconfig.FunctionChainConfig{{
				Chain:  cpconfig.ChainConfig{Name: "test_chain", Modules: members},
				Weight: 1,
			}},
		})
	}
	_, err = deleteConfig(service, t.Context(), remove)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.NoError(t, chain(nil))
	_, err = deleteConfig(service, t.Context(), remove)
	require.NoError(t, err)

	service = unrdup.NewUnrdupService(backend)
	show := &pb.ShowConfigRequestT{Name: name}
	checkAbsent := func() {
		t.Helper()
		_, err := showConfig(service, t.Context(), show)
		require.Equal(t, codes.NotFound, status.Code(err))
		list, err := listConfigs(service, t.Context())
		require.NoError(t, err)
		require.Empty(t, list.Configs)
	}
	checkAbsent()
	before := instance.Cp.CpConfigGen.Load()
	require.ErrorIs(t, chain(modules), cpconfig.ErrPrecondition)
	require.Same(t, before, instance.Cp.CpConfigGen.Load())
	fresh := budgetConfig(2)
	fresh.Services[0].Endpoints[0].VsIncarnation[31] = 1
	next, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: name, Config: fresh})
	require.NoError(t, err)
	require.NotEqual(t, replaced.Revision, next.Revision)
	require.NoError(t, chain(modules))
	_, err = deleteConfig(service, t.Context(), remove)
	require.Equal(t, codes.Aborted, status.Code(err))
	visible, err := showConfig(service, t.Context(), show)
	require.NoError(t, err)
	require.Equal(t, next.Revision, visible.Revision)
	require.Equal(t, fresh, visible.Config)
	require.Len(t, visible.Observed.Budgets, 1)
	budget := visible.Observed.Budgets[0]
	require.Equal(t, fresh.Services[0].Vip, budget.Vip)
	require.True(t, budget.Available)
	require.EqualValues(t, 4000, *budget.CreditMilli)
}
