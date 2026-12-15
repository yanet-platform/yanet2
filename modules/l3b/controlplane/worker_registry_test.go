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
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_ModulePublisher_WorkerRegistry distinguishes a known empty topology
// from an incomplete worker roster or a missing counter source.
func Test_ModulePublisher_WorkerRegistry(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	const target, neighbor, inactive = "test", "neighbor", "inactive"
	names := []string{target, neighbor, inactive}
	for _, name := range names {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: name})
		require.NoError(t, err)
		_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: name, Bindings: &pb.BindingList{}},
			Permit: grant.Permit,
		})
		require.NoError(t, err)
	}
	read := func(t *testing.T, name string) *pb.PublicationStatusPage {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: name})
		require.NoError(t, err)
		require.True(t, response.Page.End.Complete)
		require.Len(t, response.Page.Groups, 2)
		return response.Page
	}
	missing := func(t *testing.T, page *pb.PublicationStatusPage) {
		t.Helper()
		for idx, group := range page.Groups {
			assert.Equal(t, []string{"module", "module:reasons"}[idx], string(group.SemanticId))
			assert.Equal(t, page.TargetPublication, group.Provenance)
			assert.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
			assert.Empty(t, group.Values)
			assert.Empty(t, group.AccumulationId)
		}
	}
	noCohort := func(t *testing.T, name string, adoption pb.Adoption) {
		t.Helper()
		page := read(t, name)
		assert.Equal(t, adoption, page.Adoption, name)
		assert.Empty(t, page.Workers, name)
		assert.Empty(t, page.Cohort, name)
		missing(t, page)
	}

	t.Run("no active modules", func(t *testing.T) {
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
		require.Len(t, roots, 2)
		for idx := range roots {
			registered := roots[idx].Get().CounterStorageRegistry.Get()
			require.EqualValues(t, 1, registered.Count)
			require.EqualValues(t, registered.Count, registered.TagIndex.Count)
			require.EqualValues(t, 8, registered.Capacity)
		}
		require.True(t, cpconfig.CheckModulePositions(generation, "l3b"))
		positions, known := cpconfig.BoundedModulePositions(generation, "l3b", inactive, 0, false)
		require.True(t, known)
		require.Empty(t, positions)
		baseline := read(t, inactive)
		noCohort(t, inactive, pb.Adoption_ADOPTION_NOT_APPLICABLE)

		// Only change the header of an idle, device-only registry. No worker rounds
		// or publications run before the original relative links are restored.
		registered := roots[0].Get().CounterStorageRegistry.Get()
		index := &registered.TagIndex
		items, entries := registered.Items.Get(), index.Entries.Get()
		capacity, indexCapacity := registered.Capacity, index.Capacity
		count, indexed := registered.Count, index.Count
		for _, tc := range []struct {
			name   string
			change func()
		}{
			{"zero_capacity", func() { registered.Capacity, index.Capacity = 0, 0 }},
			{"below_minimum", func() { registered.Capacity, index.Capacity = 4, 4 }},
			{"non_power_of_two", func() { registered.Capacity, index.Capacity = 12, 12 }},
			{"above_block_limit", func() { registered.Capacity, index.Capacity = 32768, 32768 }},
			{"count_over_capacity", func() { registered.Count, index.Count = capacity+1, indexCapacity+1 }},
			{"index_capacity", func() { index.Capacity /= 2 }},
			{"index_count", func() { index.Count = 0 }},
			{"no_items", func() { registered.Items.Set(nil) }},
			{"no_entries", func() { index.Entries.Set(nil) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				defer func() {
					registered.Items.Set(items)
					index.Entries.Set(entries)
					registered.Count, index.Count = count, indexed
					registered.Capacity, index.Capacity = capacity, indexCapacity
				}()
				tc.change()
				require.False(t, cpconfig.CheckModulePositions(generation, "l3b"))
				positions, known := cpconfig.ModulePositions(generation, "l3b", inactive)
				require.False(t, known)
				require.Empty(t, positions)
				noCohort(t, inactive, pb.Adoption_ADOPTION_UNAVAILABLE)
			})
			require.True(t, cpconfig.CheckModulePositions(generation, "l3b"))
			require.True(t, proto.Equal(baseline, read(t, inactive)))
		}
	})

	nativePipeline(t, dataplane, cpconfig.ChainModuleConfig{Type: "l3b", Name: neighbor})
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	require.True(t, cpconfig.CheckModulePositions(generation, "l3b"))
	roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
	require.Len(t, roots, 2)
	first, second := roots[0].Get(), roots[1].Get()
	require.NotSame(t, first, second)
	baseline := map[string]*pb.PublicationStatusPage{inactive: read(t, inactive)}
	noCohort(t, inactive, pb.Adoption_ADOPTION_NOT_APPLICABLE)
	var targetItem *layout.CpCounterStorage
	for idx, name := range []string{target, neighbor} {
		positions, known := cpconfig.ModulePositions(generation, "l3b", name)
		require.True(t, known)
		require.Len(t, positions, 1)
		factor := uint64(idx + 1)
		for worker := range roots {
			item := cpconfig.LookupModuleStorage(roots[worker].Get(), positions[0])
			require.NotNil(t, item)
			if name == target && worker == 1 {
				targetItem = item
			}
			storage := item.Storage.Get()
			registry := storage.Registry.Get()
			index := cpconfig.LookupCounter(registry, "rx")
			require.Less(t, index, registry.Count)
			handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
			pair := (*[2]uint64)(unsafe.Pointer(handles[index].Get()))
			require.NotNil(t, pair)
			require.Zero(t, *pair)
			packets := factor * []uint64{3, 7}[worker]
			atomic.StoreUint64(&pair[0], packets)
			atomic.StoreUint64(&pair[1], 60*packets)
		}
		page := read(t, name)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.Adoption)
		require.Len(t, page.Workers, 2)
		for _, group := range page.Groups {
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.NotEmpty(t, group.AccumulationId)
			require.NotEmpty(t, group.Values)
		}
		value := page.Groups[0].Values[0]
		require.Equal(t, "rx", value.Metric)
		require.Equal(t, new(10*factor), value.Packets)
		require.Equal(t, new(600*factor), value.Bytes)
		baseline[name] = page
	}
	restored := func() {
		t.Helper()
		require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
		require.Same(t, first, roots[0].Get())
		require.Same(t, second, roots[1].Get())
		require.True(t, cpconfig.CheckModulePositions(generation, "l3b"))
		for _, name := range names {
			require.True(t, proto.Equal(baseline[name], read(t, name)), name)
		}
	}
	t.Run("repeated_root", func(t *testing.T) {
		defer roots[1].Set(second)
		roots[1].Set(first)
		require.False(t, cpconfig.CheckModulePositions(generation, "l3b"))
		for _, name := range names {
			noCohort(t, name, pb.Adoption_ADOPTION_UNAVAILABLE)
		}
	})
	restored()
	t.Run("second_worker_index", func(t *testing.T) {
		index := &second.CounterStorageRegistry.Get().TagIndex
		count := index.Count
		require.Positive(t, count)
		defer func() { index.Count = count }()
		index.Count--
		require.False(t, cpconfig.CheckModulePositions(generation, "l3b"))
		for _, name := range []string{target, neighbor} {
			missing(t, read(t, name))
		}
	})
	restored()
	t.Run("false_empty", func(t *testing.T) {
		registered := first.CounterStorageRegistry.Get()
		count, indexed := registered.Count, registered.TagIndex.Count
		defer func() { registered.Count, registered.TagIndex.Count = count, indexed }()
		registered.Count, registered.TagIndex.Count = 0, 0
		var active []string
		for position := range generation.ModulePositions("l3b") {
			active = append(active, position.ModuleName)
		}
		require.ElementsMatch(t, []string{target, neighbor}, active)
		require.False(t, cpconfig.CheckModulePositions(generation, "l3b"))
		for _, name := range active {
			noCohort(t, name, pb.Adoption_ADOPTION_UNAVAILABLE)
		}
	})
	restored()
	t.Run("local_context", func(t *testing.T) {
		defer targetItem.PositionContext.Set(targetItem.PositionContext.Get())
		targetItem.PositionContext.Set(nil)
		require.False(t, cpconfig.CheckModulePositions(generation, "l3b"))
		missing(t, read(t, target))
		for _, name := range []string{neighbor, inactive} {
			require.True(t, proto.Equal(baseline[name], read(t, name)), name)
		}
	})
	restored()
}
