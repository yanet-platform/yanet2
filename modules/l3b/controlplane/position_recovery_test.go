//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_ModulePublisher_PositionRecovery verifies that a lost collision tail
// cannot make an active module appear detached after ownership changes.
func Test_ModulePublisher_PositionRecovery(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	attach := func() *l3b.ModulePublisher {
		t.Helper()
		owner, err := agent.Attach(instance, "l3b", 16<<20)
		require.NoError(t, err)
		return l3b.NewModulePublisher(owner, delivery)
	}
	previous := attach()
	names := []string{"72782d05", "aed38bfd"}
	var modules []cpconfig.ChainModuleConfig
	for _, name := range names {
		grant, err := previous.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: name})
		require.NoError(t, err)
		_, err = previous.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: name, Bindings: &pb.BindingList{}},
			Permit: grant.Permit,
		})
		require.NoError(t, err)
		modules = append(modules, cpconfig.ChainModuleConfig{Type: "l3b", Name: name})
	}
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "both", Chains: []cpconfig.FunctionChainConfig{{
			Chain: cpconfig.ChainConfig{Name: "path", Modules: modules}, Weight: 1,
		}},
	}}, delivery))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "in", Functions: []string{"both"}}, {Name: "out"},
	}, delivery))
	topology, err := agent.Attach(instance, "topology", 16<<20)
	require.NoError(t, err)
	dataplane.UpdatePlainDevices(t, topology, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	})
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	registry := generation.Gen.ConfigGenEctxs.Get().Get().CounterStorageRegistry.Get()
	items := unsafe.Slice(registry.Items.Get(), registry.Count)
	var head uint32
	var bucket *uint32
	for idx := range items {
		if link := items[idx].PositionBucket; link != 0 {
			require.Zero(t, head)
			bucket = &items[idx].PositionBucket
			head = link
		}
	}
	require.NotZero(t, head)
	require.LessOrEqual(t, int(head), len(items))
	link := &items[head-1].PositionNext
	tail := *link
	require.NotZero(t, tail)
	require.LessOrEqual(t, int(tail), len(items))
	require.Zero(t, items[tail-1].PositionNext)
	visible := shm.String(items[head-1].Tags[4].Value[:])
	hidden := shm.String(items[tail-1].Tags[4].Value[:])
	require.ElementsMatch(t, names, []string{visible, hidden})

	t.Run("collision probe boundary", func(t *testing.T) {
		for _, firstOnly := range []bool{false, true} {
			short, known := cpconfig.BoundedModulePositions(generation, "l3b", hidden, 1, firstOnly)
			require.False(t, known)
			require.Empty(t, short)
			exact, known := cpconfig.BoundedModulePositions(generation, "l3b", hidden, 2, firstOnly)
			require.True(t, known)
			require.Len(t, exact, 1)
			require.Equal(t, hidden, exact[0].ModuleName)
		}
		partial, known := cpconfig.BoundedModulePositions(generation, "l3b", visible, 1, false)
		require.False(t, known)
		require.Empty(t, partial)
		first, known := cpconfig.BoundedModulePositions(generation, "l3b", visible, 1, true)
		require.True(t, known)
		require.Len(t, first, 1)
	})
	request := &pb.GetModuleConfigStatusRequest{Name: hidden, Limit: 1}
	baseline, err := previous.GetModuleConfigStatus(ctx, request)
	require.NoError(t, err)
	require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, baseline.Page.Adoption)
	require.Len(t, baseline.Page.Workers, 1)
	require.NotEmpty(t, baseline.Page.End.NextCursor)
	require.Len(t, baseline.Page.Groups, 2)
	for _, group := range baseline.Page.Groups {
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
	}

	// The topology and both workers' counter storages stay intact.
	for _, tc := range []struct {
		name string
		lost *uint32
	}{
		{"lost bucket", bucket},
		{"lost tail", link},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := *tc.lost
			defer func() { *tc.lost = original }()
			*tc.lost = 0
			for _, firstOnly := range []bool{false, true} {
				positions, known := cpconfig.BoundedModulePositions(generation, "l3b", hidden, registry.Count+1, firstOnly)
				require.False(t, known)
				require.Empty(t, positions)
			}
			response, err := previous.GetModuleConfigStatus(ctx, request)
			require.NoError(t, err)
			require.Equal(t, pb.Adoption_ADOPTION_UNAVAILABLE, response.Page.Adoption)
			require.Empty(t, response.Page.Workers)
			require.Empty(t, response.Page.Cohort)
		})
	}
	defer func() { *link = tail }()
	*link = 0
	var active []string
	for position := range generation.ModulePositions("l3b") {
		active = append(active, position.ModuleName)
	}
	require.ElementsMatch(t, names, active)
	current := attach()
	require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
	list, err := current.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	if err != nil {
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Nil(t, list)
	} else {
		members := list.GetPage().GetMembers()
		require.Len(t, members, 2)
		require.Equal(t, names, []string{members[0].GetName(), members[1].GetName()})
	}
	for idx := range 2 {
		response, err := current.GetModuleConfigStatus(ctx, request)
		if err != nil {
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Nil(t, response)
			return
		}
		page := response.Page
		require.Equal(t, baseline.Page.TargetPublication, page.TargetPublication)
		assert.Containsf(t, []pb.Adoption{pb.Adoption_ADOPTION_ADOPTED, pb.Adoption_ADOPTION_UNAVAILABLE}, page.Adoption,
			"active module %s disappeared behind %s on page %d", hidden, visible, idx+1,
		)
		if page.Adoption != pb.Adoption_ADOPTION_ADOPTED {
			require.Empty(t, page.Workers)
		} else {
			require.Len(t, page.Workers, 1)
		}
		if idx == 0 {
			require.Len(t, page.Groups, 2)
			for groupIndex, group := range page.Groups {
				if group.Availability == pb.Availability_AVAILABILITY_UNAVAILABLE {
					require.Empty(t, group.Values)
					require.Empty(t, group.AccumulationId)
				} else {
					require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
					require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.Adoption)
					require.Equal(t, baseline.Page.Groups[groupIndex].Values, group.Values)
					require.Equal(t, baseline.Page.Groups[groupIndex].AccumulationId, group.AccumulationId)
				}
			}
			require.False(t, page.End.Complete)
			require.NotEmpty(t, page.End.NextCursor)
			request.Cursor = page.End.NextCursor
		} else {
			require.Empty(t, page.Groups)
			require.True(t, page.End.Complete)
			require.Empty(t, page.End.NextCursor)
		}
	}
}
