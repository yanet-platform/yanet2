//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_StatusFanout measures one-step pages and rejects partial sums.
func Test_L3BModule_StatusFanout(t *testing.T) {
	for _, count := range []int{1, 64, 256} {
		for _, peer := range []string{"ordinary", "aed38bfd"} {
			t.Run(fmt.Sprintf("paths_%d/%s", count, peer), func(t *testing.T) {
				measureStatusFanout(t, count, peer, nil)
			})
		}
	}
	t.Run("partial collision bucket hides adoption on both pages", func(t *testing.T) {
		measureStatusFanout(t, 2, "aed38bfd", new(uint32(3)))
	})
}

func measureStatusFanout(t *testing.T, count int, peer string, budget *uint32) {
	t.Helper()
	// The low 32 bits of the name hash are 0x26a28277 for both hex names.
	const target = "72782d05"
	ctx := t.Context()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplaneWorkers(t, 2)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryRequirements = xcfg.MustNonZero(32 * datasize.MB)
	config.Policy.ListMaxScanSteps = new(uint32(1))
	config.Policy.StatusMaxCounterCells = budget
	config.Policy.ReadMaxResponseBytes = new(uint32(4096))
	var publisher *l3b.ModulePublisher
	factory := func(owner *agent.Agent, options ...cpconfig.UpdateOption) l3b.BackendV2 {
		require.NoError(t, dataplane.UseAllocatorMapping(owner.Instance))
		require.NoError(t, cpconfig.UpdateModules(owner.Instance, nil, options...))
		publisher = l3b.NewModulePublisher(owner, options...)
		return publisher
	}
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	module, err := l3b.NewL3BModule(config, l3b.WithV2Backend(factory, nil), l3b.WithUpdateOptions(delivery))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, module.Close()) })
	instance := dataplane.Instance()
	for _, name := range []string{target, peer} {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: name})
		require.NoError(t, err)
		_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: name, Bindings: &pb.BindingList{}},
			Permit: grant.Permit,
		})
		require.NoError(t, err)
	}
	chains := make([]cpconfig.FunctionChainConfig, count)
	for idx := range chains {
		chains[idx] = cpconfig.FunctionChainConfig{
			Chain: cpconfig.ChainConfig{
				Name:    fmt.Sprintf("path%d", idx),
				Modules: []cpconfig.ChainModuleConfig{{Type: "l3b", Name: target}, {Type: "l3b", Name: peer}},
			},
			Weight: 1,
		}
	}
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{Name: "many", Chains: chains}}, delivery))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "in", Functions: []string{"many"}}, {Name: "out"},
	}, delivery))
	owner, err := agent.Attach(instance, "topology", 16<<20)
	require.NoError(t, err)
	dataplane.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	})
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
	require.Len(t, roots, 2)
	positions, known := cpconfig.ModulePositions(generation, "l3b", target)
	require.True(t, known)
	require.Len(t, positions, count)
	others, known := cpconfig.ModulePositions(generation, "l3b", peer)
	require.True(t, known)
	require.Len(t, others, count)
	registered := roots[0].Get().CounterStorageRegistry.Get()
	items := unsafe.Slice(registered.Items.Get(), registered.Count)
	longest := 0
	for idx := range items {
		length := 0
		for link := items[idx].PositionBucket; link != 0; link = items[link-1].PositionNext {
			require.LessOrEqual(t, int(link), len(items))
			length++
			require.LessOrEqual(t, length, len(items))
		}
		longest = max(longest, length)
	}
	if peer == "aed38bfd" {
		require.Equal(t, count*2, longest)
	}
	t.Logf("longest position bucket=%d", longest)
	// Seed every contributor while the two workers are idle.
	for worker := range roots {
		for _, position := range positions {
			require.Equal(t, target, position.ModuleName)
			item := cpconfig.LookupModuleStorage(roots[worker].Get(), position)
			require.NotNil(t, item)
			storage := item.Storage.Get()
			registry := storage.Registry.Get()
			handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
			for _, metric := range []string{"rx", "drop", "no_match"} {
				index := cpconfig.LookupCounter(registry, metric)
				require.Less(t, index, registry.Count)
				pair := (*[2]uint64)(unsafe.Pointer(handles[index].Get()))
				require.NotNil(t, pair)
				atomic.StoreUint64(&pair[0], 1)
				atomic.StoreUint64(&pair[1], 60)
			}
		}
	}
	request := &pb.GetModuleConfigStatusRequest{Name: target, Limit: 100}
	if budget != nil {
		// Both names are reachable before the last probe, but the complete
		// set of contributors cannot be proved within the budget.
		for idx := range 2 {
			response, err := publisher.GetModuleConfigStatus(ctx, request)
			require.NoError(t, err)
			page := response.Page
			require.Equal(t, pb.Adoption_ADOPTION_UNAVAILABLE, page.Adoption)
			require.Empty(t, page.Workers)
			require.Empty(t, page.Cohort)
			require.Len(t, page.Groups, 2*(1-idx))
			for _, group := range page.Groups {
				require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
				require.Empty(t, group.Values)
				require.Empty(t, group.AccumulationId)
			}
			require.Equal(t, idx == 1, page.End.Complete)
			request.Cursor = page.End.NextCursor
		}
		return
	}
	read := func(query *pb.GetModuleConfigStatusRequest) *pb.PublicationStatusPage {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, query)
		require.NoError(t, err)
		require.LessOrEqual(t, proto.Size(response), 4096)
		require.Len(t, response.Page.Workers, 1)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, response.Page.Adoption)
		return response.Page
	}
	first := read(request)
	require.False(t, first.End.Complete)
	require.NotEmpty(t, first.End.NextCursor)
	next := &pb.GetModuleConfigStatusRequest{Name: target, Limit: 100, Cursor: first.End.NextCursor}
	last := read(next)
	require.True(t, last.End.Complete)
	require.Empty(t, last.Groups)
	require.NotEqual(t, first.Workers[0].WorkerId, last.Workers[0].WorkerId)
	peerRequest := &pb.GetModuleConfigStatusRequest{Name: peer, Limit: 100}
	neighbor := read(peerRequest)
	for idx, page := range []*pb.PublicationStatusPage{first, neighbor} {
		require.Len(t, page.Groups, 2)
		want := map[string]bool{"rx": true, "drop": true, "no_match": true}
		for _, group := range page.Groups {
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.NotEmpty(t, group.AccumulationId)
			for _, value := range group.Values {
				var packets uint64
				if want[value.Metric] && idx == 0 {
					packets = uint64(count * 2)
				}
				require.Equal(t, &packets, value.Packets, value.Metric)
				require.Equal(t, new(60*packets), value.Bytes, value.Metric)
				delete(want, value.Metric)
			}
		}
		require.Empty(t, want)
	}
	for idx, query := range []*pb.GetModuleConfigStatusRequest{request, next} {
		const samples = 51
		var times [samples]time.Duration
		var before, after runtime.MemStats
		var response *pb.GetModuleConfigStatusResponse
		runtime.ReadMemStats(&before)
		for sample := range times {
			start := time.Now()
			response, err = publisher.GetModuleConfigStatus(ctx, query)
			times[sample] = time.Since(start)
			if err != nil {
				t.Fatal(err)
			}
		}
		runtime.ReadMemStats(&after)
		slices.Sort(times[:])
		require.True(t, proto.Equal([]*pb.PublicationStatusPage{first, last}[idx], response.Page))
		t.Logf("positions=%d peer=%s steps=1 page=%d p50=%s p95=%s B/op=%d allocs/op=%d response=%d",
			count, peer, idx+1, times[25], times[48], (after.TotalAlloc-before.TotalAlloc)/samples, (after.Mallocs-before.Mallocs)/samples, proto.Size(response))
	}
	missing := func(group *pb.CounterGroup) {
		t.Helper()
		require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
		require.Equal(t, first.TargetPublication, group.Provenance)
		require.Empty(t, group.Values)
		require.Empty(t, group.AccumulationId)
	}
	item := cpconfig.LookupModuleStorage(roots[1].Get(), positions[count-1])
	require.NotNil(t, item)
	func() {
		epoch := item.PositionEpoch
		defer func() { item.PositionEpoch = epoch }()
		item.PositionEpoch = 0
		page := read(request)
		require.Len(t, page.Groups, 2)
		missing(page.Groups[0])
		missing(page.Groups[1])
		require.True(t, proto.Equal(neighbor, read(peerRequest)))
	}()
	func() {
		storage := item.Storage.Get()
		registry := storage.Registry.Get()
		handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
		handle := &handles[cpconfig.LookupCounter(registry, "rx")]
		defer handle.Set(handle.Get())
		handle.Set(nil)
		page := read(request)
		require.Len(t, page.Groups, 2)
		missing(page.Groups[0])
		require.True(t, proto.Equal(first.Groups[1], page.Groups[1]))
	}()
	require.True(t, proto.Equal(first, read(request)))
}
