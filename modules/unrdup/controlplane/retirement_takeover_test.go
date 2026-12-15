//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
)

// Test_Unrdup_RetirementAfterTakeover verifies that deletion hides the module
// but preserves all retired identities across a change of publisher.
func Test_Unrdup_RetirementAfterTakeover(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    64 << 20,
		Modules:     []string{"unrdup"},
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
	})
	instance := dataplane.Instance()
	attach := func() *unrdup.UnrdupService {
		t.Helper()
		owner, err := agent.Attach(instance, "unrdup", 16<<20)
		require.NoError(t, err)
		return unrdup.NewUnrdupService(unrdup.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	}
	const name = "reverse"
	service := attach()
	initial := budgetConfig(1, 2)
	created, err := service.UpdateConfig(t.Context(), &pb.UpdateConfigRequest{Name: name, Config: initial})
	require.NoError(t, err)
	// Retire one identity during replacement and the other during deletion.
	replaced, err := service.UpdateConfig(t.Context(), &pb.UpdateConfigRequest{
		Name:             name,
		Config:           budgetConfig(2),
		ExpectedRevision: created.Revision,
		Retire:           [][]byte{initial.Services[0].Incarnation},
	})
	require.NoError(t, err)
	remove := &pb.DeleteConfigRequest{
		Name:             name,
		ExpectedRevision: replaced.Revision,
		Retire:           [][]byte{initial.Services[1].Incarnation},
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
	_, err = service.DeleteConfig(t.Context(), remove)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.NoError(t, chain(nil))
	_, err = service.DeleteConfig(t.Context(), remove)
	require.NoError(t, err)

	// No old generation pin or previous publisher is needed for recovery.
	service = attach()
	show := &pb.ShowConfigRequest{Name: name}
	checkAbsent := func() {
		t.Helper()
		_, err := service.ShowConfig(t.Context(), show)
		require.Equal(t, codes.NotFound, status.Code(err))
		list, err := service.ListConfigs(t.Context(), &pb.ListConfigsRequest{})
		require.NoError(t, err)
		require.Empty(t, list.Configs)
	}
	checkAbsent()
	before := instance.Cp.CpConfigGen.Load()
	require.ErrorIs(t, chain(modules), cpconfig.ErrPrecondition)
	require.Same(t, before, instance.Cp.CpConfigGen.Load())
	for _, retired := range initial.Services {
		replay := &pb.UpdateConfigRequest{Name: name, Config: &pb.Config{
			SourceV4: initial.SourceV4,
			Services: []*pb.Service{retired},
		}}
		require.NoError(t, replay.Validate())
		response, err := service.UpdateConfig(t.Context(), replay)
		require.Error(t, err, "retired incarnation %x", retired.Incarnation)
		require.Nil(t, response)
		require.Same(t, before, instance.Cp.CpConfigGen.Load())
		checkAbsent()
	}

	// Changing only the projected identity permits reuse of the name and VIP.
	fresh := budgetConfig(2)
	fresh.Services[0].Incarnation[31] = 1
	next, err := service.UpdateConfig(t.Context(), &pb.UpdateConfigRequest{Name: name, Config: fresh})
	require.NoError(t, err)
	require.NotEqual(t, replaced.Revision, next.Revision)
	require.NoError(t, chain(modules))
	_, err = service.DeleteConfig(t.Context(), remove)
	require.Equal(t, codes.Aborted, status.Code(err))
	visible, err := service.ShowConfig(t.Context(), show)
	require.NoError(t, err)
	require.Equal(t, next.Revision, visible.Revision)
	require.True(t, proto.Equal(fresh, visible.Config))
	require.Len(t, visible.GetObserved().GetBudgets(), 1)
	budget := visible.Observed.Budgets[0]
	require.Equal(t, fresh.Services[0].Incarnation, budget.Incarnation)
	require.True(t, budget.Available)
	require.EqualValues(t, 4000, budget.GetCreditMilli())
}
