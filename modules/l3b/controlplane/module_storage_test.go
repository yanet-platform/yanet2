//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

const storageTarget, storageNeighbor = "72782d05", "aed38bfd"

func moduleStorageFixture(t *testing.T) (*zone.Instance, *agent.Agent, cpconfig.UpdateOption, *l3b.ModulePublisher) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	var modules []cpconfig.ChainModuleConfig
	for _, name := range []string{storageTarget, storageNeighbor} {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: name})
		require.NoError(t, err)
		_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: name, Bindings: &pb.BindingList{}},
			Permit: grant.Permit,
		})
		require.NoError(t, err)
		modules = append(modules, cpconfig.ChainModuleConfig{Type: "l3b", Name: name})
	}
	var chains []cpconfig.FunctionChainConfig
	for _, name := range []string{"left", "right"} {
		chains = append(chains, cpconfig.FunctionChainConfig{
			Chain: cpconfig.ChainConfig{Name: name, Modules: modules}, Weight: 1,
		})
	}
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{Name: "both", Chains: chains}}, delivery))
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
	return instance, owner, delivery, publisher
}

// Test_ModulePublisher_ModuleStorageAlias verifies that conflicting position
// bindings hide the affected totals and reasons even if the sum is unchanged.
func Test_ModulePublisher_ModuleStorageAlias(t *testing.T) {
	ctx := t.Context()
	const target, neighbor = storageTarget, storageNeighbor
	instance, _, _, publisher := moduleStorageFixture(t)
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
	require.Len(t, roots, 2)
	positions, known := cpconfig.ModulePositions(generation, "l3b", target)
	require.True(t, known)
	require.Len(t, positions, 2)
	if positions[0].Chain == "right" {
		positions[0], positions[1] = positions[1], positions[0]
	}
	require.Equal(t, "left", positions[0].Chain)
	require.Equal(t, "right", positions[1].Chain)
	module := generation.LookupModule("l3b", target)
	require.NotNil(t, module)
	var entries [2][2]*layout.CpCounterStorage
	var contexts [2][2]*layout.ModuleEctx
	var originals [2][2]*layout.CounterStorage
	seen := map[*layout.CounterStorage]bool{}
	for worker := range roots {
		root := roots[worker].Get()
		var input *layout.DeviceEntryEctx
		devices := unsafe.Slice(root.DevicePtrs.Get(), root.DeviceCount)
		for idx := range devices {
			if device := devices[idx].Get(); device != nil && device.InputPipelines.Get() != nil {
				require.Nil(t, input)
				input = device.InputPipelines.Get()
			}
		}
		require.NotNil(t, input)
		require.EqualValues(t, 1, input.PipelineCount)
		pipeline := input.Pipeline.Get()
		require.NotNil(t, pipeline)
		require.EqualValues(t, 1, pipeline.Length)
		function := pipeline.Function.Get()
		paths := unsafe.Slice(function.ChainPtrs.Get(), function.ChainCount)
		require.Len(t, paths, 2)
		for idx := range paths {
			chain := paths[idx].Get()
			position := 0
			if shm.String(chain.CpChain.Get().Name[:]) == "right" {
				position = 1
			}
			require.Equal(t, positions[position].Chain, shm.String(chain.CpChain.Get().Name[:]))
			context := chain.ModulePtrs.Get().Get()
			require.Same(t, module, context.CpModule.Get())
			require.Same(t, root, context.ConfigGenEctx.Get())
			item := cpconfig.LookupModuleStorage(root, positions[position])
			require.NotNil(t, item)
			require.EqualValues(t, 2, item.PositionCount)
			storage := item.Storage.Get()
			require.NotNil(t, storage)
			require.Same(t, storage, context.CounterStorage.Get())
			require.False(t, seen[storage])
			seen[storage] = true
			entries[worker][position] = item
			contexts[worker][position] = context
			originals[worker][position] = storage
			registry := storage.Registry.Get()
			require.Same(t, &module.CounterRegistry, registry)
			handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
			packets := [2][2]uint64{{2, 5}, {11, 23}}[worker][position]
			for _, metric := range []string{"rx", "drop", "no_match"} {
				index := cpconfig.LookupCounter(registry, metric)
				require.Less(t, index, registry.Count)
				pair := (*[2]uint64)(unsafe.Pointer(handles[index].Get()))
				require.NotNil(t, pair)
				require.Zero(t, *pair)
				atomic.StoreUint64(&pair[0], packets)
				atomic.StoreUint64(&pair[1], 60*packets)
			}
		}
	}
	read := func(t *testing.T, name string) *pb.PublicationStatusPage {
		t.Helper()
		result, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: name})
		require.NoError(t, err)
		require.True(t, result.Page.End.Complete)
		require.Len(t, result.Page.Groups, 2)
		return result.Page
	}
	baseline, peer := read(t, target), read(t, neighbor)
	want := map[string]bool{"rx": true, "drop": true, "no_match": true}
	for idx, group := range baseline.Groups {
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
		require.Equal(t, group.Availability, peer.Groups[idx].Availability)
		require.NotEmpty(t, group.AccumulationId)
		for _, value := range group.Values {
			if want[value.Metric] {
				require.Equal(t, new(uint64(41)), value.Packets)
				require.Equal(t, new(uint64(2460)), value.Bytes)
				delete(want, value.Metric)
			}
		}
	}
	require.Empty(t, want)
	for _, tc := range []struct {
		name string
		link *shm.Ptr[layout.CounterStorage]
		from *layout.CounterStorage
		swap bool
	}{
		{"other_position", &entries[1][1].Storage, originals[1][0], false},
		{"other_worker", &entries[1][1].Storage, originals[0][1], false},
		{"context_only", &contexts[1][1].CounterStorage, originals[1][0], false},
		{"swapped_positions", &entries[1][1].Storage, originals[1][0], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			func() {
				// No publication or worker rounds while the two views disagree.
				defer tc.link.Set(originals[1][1])
				tc.link.Set(tc.from)
				if tc.swap {
					defer entries[1][0].Storage.Set(originals[1][0])
					entries[1][0].Storage.Set(originals[1][1])
				}
				require.NotSame(t, entries[1][1].Storage.Get(), contexts[1][1].CounterStorage.Get())
				page := read(t, target)
				for idx, group := range page.Groups {
					assert.Equal(t, baseline.Groups[idx].SemanticId, group.SemanticId)
					assert.Equal(t, baseline.TargetPublication, group.Provenance)
					assert.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
					assert.Empty(t, group.Values)
					assert.Empty(t, group.AccumulationId)
				}
				require.True(t, proto.Equal(peer, read(t, neighbor)))
			}()
			for worker := range roots {
				for position := range positions {
					require.Same(t, originals[worker][position], entries[worker][position].Storage.Get())
					require.Same(t, originals[worker][position], contexts[worker][position].CounterStorage.Get())
				}
			}
			require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
			require.True(t, proto.Equal(baseline, read(t, target)))
			require.True(t, proto.Equal(peer, read(t, neighbor)))
		})
	}
}
