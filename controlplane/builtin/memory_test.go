package builtin_test

import (
	"maps"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

// findMetric returns the named series with the exact, unordered label set.
func findMetric(t *testing.T, metrics []*commonpb.Metric, name string, labels map[string]string) *commonpb.Metric {
	t.Helper()

	for _, metric := range metrics {
		if metric.GetName() != name {
			continue
		}

		actualLabels := map[string]string{}
		for _, label := range metric.GetLabels() {
			actualLabels[label.GetName()] = label.GetValue()
		}
		if len(metric.GetLabels()) == len(labels) && maps.Equal(actualLabels, labels) {
			return metric
		}
	}

	return nil
}

// gaugeValue rejects other metric kinds even when their default value is zero.
func gaugeValue(t *testing.T, metric *commonpb.Metric) float64 {
	t.Helper()

	require.NotNil(t, metric)
	require.IsType(t, &commonpb.Metric_Gauge{}, metric.GetValue())
	return metric.GetGauge()
}

// Test_CPAllocatorMetrics_AllocatorCapacity verifies that shared capacity is
// exported even without agents and zero-valued classes are not omitted.
func Test_CPAllocatorMetrics_AllocatorCapacity(t *testing.T) {
	stats := zone.AllocatorStats{
		FreeBytes:             48,
		LargestFreeBlockBytes: 32,
		Pools: []zone.AllocatorPoolStats{
			{BlockSizeBytes: 8, FreeBlocks: 2},
			{BlockSizeBytes: 16, FreeBlocks: 0},
			{BlockSizeBytes: 32, FreeBlocks: 1},
		},
	}
	metrics := builtin.CPAllocatorMetrics(stats)
	require.Len(t, metrics, 2+len(stats.Pools))
	assertAllocatorMetrics(t, metrics, "cp", "", stats)
}

// Test_MemoryMetrics_AllocatorUsesLiveGeneration verifies that retired
// arenas do not produce duplicate series or inflate live free capacity.
func Test_MemoryMetrics_AllocatorUsesLiveGeneration(t *testing.T) {
	stats := zone.AllocatorStats{
		FreeBytes:             64,
		LargestFreeBlockBytes: 32,
		Pools: []zone.AllocatorPoolStats{
			{BlockSizeBytes: 16, FreeBlocks: 0},
			{BlockSizeBytes: 32, FreeBlocks: 2},
		},
	}
	agents := []zone.AgentMemory{{
		Name: "route",
		Instances: []zone.AgentMemoryInstance{
			{Allocator: stats},
			{Allocator: zone.AllocatorStats{FreeBytes: 1024, LargestFreeBlockBytes: 512}},
		},
	}}
	metrics := builtin.MemoryMetrics(agents)
	assertAllocatorMetrics(t, metrics, "agent", "route", stats)
	var allocatorCount int
	for _, metric := range metrics {
		if strings.HasPrefix(metric.GetName(), "memory_allocator_") {
			allocatorCount++
		}
	}
	require.Equal(t, 2+len(stats.Pools), allocatorCount)
}

// assertAllocatorMetrics checks exact labels and raw size-class counts
// without introducing PID or generation labels into monitoring.
func assertAllocatorMetrics(t *testing.T, metrics []*commonpb.Metric, scope string, agent string, stats zone.AllocatorStats) {
	t.Helper()
	labels := map[string]string{"scope": scope, "agent": agent}
	require.Equal(t, float64(stats.FreeBytes), gaugeValue(t,
		findMetric(t, metrics, "memory_allocator_free_bytes", labels),
	))
	require.Equal(t, float64(stats.LargestFreeBlockBytes), gaugeValue(t,
		findMetric(t, metrics, "memory_allocator_largest_free_block_bytes", labels),
	))
	for _, pool := range stats.Pools {
		labels := map[string]string{
			"scope":            scope,
			"agent":            agent,
			"block_size_bytes": strconv.FormatUint(pool.BlockSizeBytes, 10),
		}
		require.Equal(t, float64(pool.FreeBlocks), gaugeValue(t,
			findMetric(t, metrics, "memory_allocator_free_blocks", labels),
		))
	}
}

// TestMemoryMetricsContextPathResolution verifies that the root node of
// the memory-context tree resolves to a path of just its own name and
// that a child node resolves to its full ancestry chain.
func TestMemoryMetricsContextPathResolution(t *testing.T) {
	agents := []zone.AgentMemory{
		{
			Name: "acl",
			Instances: []zone.AgentMemoryInstance{
				{
					MemoryTree: []zone.MemoryNode{
						{Name: "acl", ParentIdx: math.MaxUint32, BAllocSize: 100},
						{Name: "acl-in", ParentIdx: 0, BAllocSize: 60},
						{Name: "filter", ParentIdx: 1, BAllocSize: 40},
						{Name: "net6-nets", ParentIdx: 2, BAllocSize: 10},
					},
				},
			},
		},
	}

	metrics := builtin.MemoryMetrics(agents)

	root := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/acl"})
	require.Equal(t, float64(100), gaugeValue(t, root))

	leaf := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/acl/acl-in/filter/net6-nets"})
	require.Equal(t, float64(10), gaugeValue(t, leaf))
}

// TestMemoryMetricsContextDistinguishesSiblingSubtrees verifies that
// same-named leaves under different module-config subtrees produce
// distinct series.
func TestMemoryMetricsContextDistinguishesSiblingSubtrees(t *testing.T) {
	agents := []zone.AgentMemory{
		{
			Name: "acl",
			Instances: []zone.AgentMemoryInstance{
				{
					MemoryTree: []zone.MemoryNode{
						{Name: "acl", ParentIdx: math.MaxUint32},
						{Name: "acl-in", ParentIdx: 0},
						{Name: "filter", ParentIdx: 1},
						{Name: "net6-nets", ParentIdx: 2, BAllocSize: 10},
						{Name: "acl-out", ParentIdx: 0},
						{Name: "filter", ParentIdx: 4},
						{Name: "net6-nets", ParentIdx: 5, BAllocSize: 25},
					},
				},
			},
		},
	}

	metrics := builtin.MemoryMetrics(agents)

	inLeaf := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/acl/acl-in/filter/net6-nets"})
	require.Equal(t, float64(10), gaugeValue(t, inLeaf))

	outLeaf := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/acl/acl-out/filter/net6-nets"})
	require.Equal(t, float64(25), gaugeValue(t, outLeaf))
}

// TestMemoryMetricsContextClampsUnderflow verifies that a torn snapshot
// where BFreeSize exceeds BAllocSize publishes a zero gauge instead of the
// unsigned-subtraction wraparound value.
func TestMemoryMetricsContextClampsUnderflow(t *testing.T) {
	agents := []zone.AgentMemory{
		{
			Name: "acl",
			Instances: []zone.AgentMemoryInstance{
				{
					MemoryTree: []zone.MemoryNode{
						{Name: "root", ParentIdx: math.MaxUint32, BAllocSize: 10, BFreeSize: 20},
					},
				},
			},
		},
	}

	metrics := builtin.MemoryMetrics(agents)

	used := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/root"})
	require.Equal(t, float64(0), gaugeValue(t, used))
}

// TestMemoryMetricsRetiredArenaBytes verifies that only the live generation
// feeds the arena limit gauge, that retired generations are summed into
// their own gauge, and that a single-generation agent still emits a
// present, zero-valued retired gauge.
func TestMemoryMetricsRetiredArenaBytes(t *testing.T) {
	agents := []zone.AgentMemory{
		{
			Name: "acl",
			Instances: []zone.AgentMemoryInstance{
				{MemoryLimit: 1000, FreeBytes: 700},
				{MemoryLimit: 200},
				{MemoryLimit: 300},
			},
		},
		{
			Name: "decap",
			Instances: []zone.AgentMemoryInstance{
				{MemoryLimit: 500, FreeBytes: 500},
			},
		},
	}

	metrics := builtin.MemoryMetrics(agents)

	limit := findMetric(t, metrics, "memory_arena_limit_bytes", map[string]string{"agent": "acl"})
	require.Equal(t, float64(1000), gaugeValue(t, limit))

	free := findMetric(t, metrics, "memory_arena_free_bytes", map[string]string{"agent": "acl"})
	require.Equal(t, float64(700), gaugeValue(t, free))

	retired := findMetric(t, metrics, "memory_retired_arena_bytes", map[string]string{"agent": "acl"})
	require.Equal(t, float64(500), gaugeValue(t, retired))

	singleGenRetired := findMetric(t, metrics, "memory_retired_arena_bytes", map[string]string{"agent": "decap"})
	require.Equal(t, float64(0), gaugeValue(t, singleGenRetired))
}

// TestMemoryMetricsNonDecreasingParentResolvesToRoot verifies that a node
// whose ParentIdx is not strictly less than its own index -- out of
// range, equal to its own index, greater than its own index, or the
// math.MaxUint32 sentinel -- is treated as a root instead of panicking
// or hanging, guarding against a torn best-effort snapshot.
func TestMemoryMetricsNonDecreasingParentResolvesToRoot(t *testing.T) {
	agents := []zone.AgentMemory{
		{
			Name: "acl",
			Instances: []zone.AgentMemoryInstance{
				{
					MemoryTree: []zone.MemoryNode{
						{Name: "out-of-range", ParentIdx: 99, BAllocSize: 10},
						{Name: "self-ref", ParentIdx: 1, BAllocSize: 20},
						{Name: "forward-ref", ParentIdx: 3, BAllocSize: 30},
						{Name: "target", ParentIdx: math.MaxUint32, BAllocSize: 40},
					},
				},
			},
		},
	}

	var metrics []*commonpb.Metric
	require.NotPanics(t, func() {
		metrics = builtin.MemoryMetrics(agents)
	})

	outOfRange := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/out-of-range"})
	require.Equal(t, float64(10), gaugeValue(t, outOfRange))

	selfRef := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/self-ref"})
	require.Equal(t, float64(20), gaugeValue(t, selfRef))

	forwardRef := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/forward-ref"})
	require.Equal(t, float64(30), gaugeValue(t, forwardRef))

	target := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/target"})
	require.Equal(t, float64(40), gaugeValue(t, target))
}

// TestMemoryMetricsContextAggregatesDuplicateLabels verifies that sibling
// nodes sharing a name under the same parent resolve to an identical
// path and are summed into a single series instead of being emitted as
// duplicates under the same label set.
func TestMemoryMetricsContextAggregatesDuplicateLabels(t *testing.T) {
	agents := []zone.AgentMemory{
		{
			Name: "acl",
			Instances: []zone.AgentMemoryInstance{
				{
					MemoryTree: []zone.MemoryNode{
						{Name: "root", ParentIdx: math.MaxUint32, BAllocSize: 100},
						{Name: "filter", ParentIdx: 0, BAllocSize: 30},
						{Name: "filter", ParentIdx: 0, BAllocSize: 20},
					},
				},
			},
		},
	}

	metrics := builtin.MemoryMetrics(agents)

	var seriesCount int
	for _, metric := range metrics {
		if metric.GetName() == "memory_context_used_bytes" {
			seriesCount++
		}
	}
	require.Equal(t, 2, seriesCount)

	filter := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/root/filter"})
	require.Equal(t, float64(50), gaugeValue(t, filter))
}

// TestMemoryMetricsContextClampsBeforeAggregating verifies that each
// sibling is clamped to zero on underflow before the sum, so an
// underflowing sibling cannot cancel a healthy one's contribution.
func TestMemoryMetricsContextClampsBeforeAggregating(t *testing.T) {
	agents := []zone.AgentMemory{
		{
			Name: "acl",
			Instances: []zone.AgentMemoryInstance{
				{
					MemoryTree: []zone.MemoryNode{
						{Name: "root", ParentIdx: math.MaxUint32, BAllocSize: 100},
						{Name: "filter", ParentIdx: 0, BAllocSize: 100, BFreeSize: 0},
						{Name: "filter", ParentIdx: 0, BAllocSize: 10, BFreeSize: 40},
					},
				},
			},
		},
	}

	metrics := builtin.MemoryMetrics(agents)

	filter := findMetric(t, metrics, "memory_context_used_bytes",
		map[string]string{"agent": "acl", "path": "/root/filter"})
	require.Equal(t, float64(100), gaugeValue(t, filter))
}

// TestMemoryMetricsSkipsAgentWithNoInstances verifies that an agent whose
// Instances slice is empty is skipped rather than indexed into.
func TestMemoryMetricsSkipsAgentWithNoInstances(t *testing.T) {
	agents := []zone.AgentMemory{
		{Name: "empty"},
	}

	require.NotPanics(t, func() {
		metrics := builtin.MemoryMetrics(agents)
		require.Empty(t, metrics)
	})
}

// TestCPMemoryMetricsZoneTree verifies that the controlplane zone's own
// snapshot exports the allocator's free byte count and per-path context
// gauges rooted at the "cp" bootstrap context.
func TestCPMemoryMetricsZoneTree(t *testing.T) {
	cp := zone.CPMemory{
		FreeBytes: 4096,
		MemoryTree: []zone.MemoryNode{
			{Name: "cp", ParentIdx: math.MaxUint32, BAllocSize: 100},
			{Name: "ectx", ParentIdx: 0, BAllocSize: 60, BFreeSize: 10},
			{Name: "counter_storage", ParentIdx: 0, BAllocSize: 20},
			{Name: "dataplane", ParentIdx: 0, BAllocSize: 15},
		},
	}

	metrics := builtin.CPMemoryMetrics(cp)

	free := findMetric(t, metrics, "memory_cp_free_bytes", map[string]string{})
	require.Equal(t, float64(4096), gaugeValue(t, free))

	root := findMetric(t, metrics, "memory_cp_context_used_bytes",
		map[string]string{"path": "/cp"})
	require.Equal(t, float64(100), gaugeValue(t, root))

	ectx := findMetric(t, metrics, "memory_cp_context_used_bytes",
		map[string]string{"path": "/cp/ectx"})
	require.Equal(t, float64(50), gaugeValue(t, ectx))

	counters := findMetric(t, metrics, "memory_cp_context_used_bytes",
		map[string]string{"path": "/cp/counter_storage"})
	require.Equal(t, float64(20), gaugeValue(t, counters))

	systemAgent := findMetric(t, metrics, "memory_cp_context_used_bytes",
		map[string]string{"path": "/cp/dataplane"})
	require.Equal(t, float64(15), gaugeValue(t, systemAgent))
}

// Test_Memory_Collect_ExportsCPZone verifies that a live instance's
// exported gauges carry the controlplane zone: a positive free-byte gauge
// and context gauges for the zone's fixed ectx and counter-storage
// contexts.
func Test_Memory_Collect_ExportsCPZone(t *testing.T) {
	instance := newMemoryHarness(t).Instance()
	svc := builtin.NewMemory(instance)

	metrics := svc.Collect()

	free := findMetric(t, metrics, "memory_cp_free_bytes", map[string]string{})
	require.NotNil(t, free)
	require.Greater(t, gaugeValue(t, free), float64(0))

	for _, path := range []string{"/cp", "/cp/ectx", "/cp/counter_storage"} {
		context := findMetric(t, metrics, "memory_cp_context_used_bytes",
			map[string]string{"path": path})
		require.NotNil(t, context, "path %q must be exported", path)
	}
}

// moduleAgentSize is the arena a test module agent is attached with, far
// below the controlplane pool of newMemoryHarness so it can grow.
const moduleAgentSize = 4 * datasize.MB

// newMemoryHarness returns a single-instance dataplane harness with a
// 32 MiB controlplane pool, freed when the test ends.
func newMemoryHarness(t *testing.T) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		Workers:     1,
		Devices:     []string{"d0"},
		DeviceTypes: []string{"plain"},
	})
}

// attachModuleAgent attaches an agent with its own arena under the given name.
func attachModuleAgent(t *testing.T, instance *zone.Instance, name string) {
	t.Helper()
	_, err := agent.Attach(instance, name, uint64(moduleAgentSize))
	require.NoError(t, err)
}

// liveArenaLimit returns the memory limit ListArenas reports for the live
// generation of the named agent.
func liveArenaLimit(t *testing.T, svc *builtin.Memory, name string) uint64 {
	t.Helper()

	response, err := svc.ListArenas(t.Context(), &ynpb.ListArenasRequest{})
	require.NoError(t, err)

	for _, arena := range response.GetArenas() {
		if arena.GetAgent() == name && !arena.GetRetired() {
			return arena.GetMemoryLimit()
		}
	}

	require.FailNow(t, "no live arena listed", "agent %q", name)
	return 0
}

// Test_Memory_ListArenas_RetainedMetadata verifies that registry order and
// each attachment's generation, process and capacity survive RPC conversion.
func Test_Memory_ListArenas_RetainedMetadata(t *testing.T) {
	dataplane := newMemoryHarness(t)
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, deliver))
	previous, err := agent.Attach(instance, "route", 64)
	require.NoError(t, err)
	require.NotZero(t, previous.Agent.Gen)
	previous.Agent.Pid = 101
	atomic.StoreUint64(&previous.Agent.LoadedEntityCount, 1)
	defer atomic.StoreUint64(&previous.Agent.LoadedEntityCount, 0)
	previousBlock := shmalloc.ContextAlloc(&previous.Agent.MemoryContext, 8)
	require.NotNil(t, previousBlock)
	defer shmalloc.ContextFree(&previous.Agent.MemoryContext, previousBlock, 8)
	other, err := agent.Attach(instance, "acl", 128)
	require.NoError(t, err)
	other.Agent.Pid = 202
	require.NoError(t, cpconfig.UpdateModules(instance, nil, deliver))
	current, err := agent.Attach(instance, "route", 256)
	require.NoError(t, err)
	require.Greater(t, current.Agent.Gen, previous.Agent.Gen)
	current.Agent.Pid = 303
	currentBlock := shmalloc.ContextAlloc(&current.Agent.MemoryContext, 16)
	require.NotNil(t, currentBlock)
	defer shmalloc.ContextFree(&current.Agent.MemoryContext, currentBlock, 16)
	service := builtin.NewMemory(instance)
	expected := &ynpb.ListArenasResponse{Arenas: []*ynpb.ArenaInfo{
		{Agent: "route", Generation: current.Agent.Gen, Pid: 303, MemoryLimit: 256, FreeBytes: 240},
		{Agent: "route", Generation: previous.Agent.Gen, Pid: 101, MemoryLimit: 64, FreeBytes: 56, Retired: true},
		{Agent: "acl", Generation: other.Agent.Gen, Pid: 202, MemoryLimit: 128, FreeBytes: 128},
	}}

	response, err := service.ListArenas(t.Context(), &ynpb.ListArenasRequest{})

	require.NoError(t, err)
	require.True(t, proto.Equal(expected, response), "expected %v, got %v", expected, response)
	atomic.StoreUint64(&previous.Agent.LoadedEntityCount, 0)
	service.Collect()
	response, err = service.ListArenas(t.Context(), &ynpb.ListArenasRequest{})
	require.NoError(t, err)
	require.True(t, proto.Equal(expected, response), "reads must not sweep a retained attachment")
}

// Test_Memory_ExtendAgent_GrowsModuleAgent verifies that growing a module
// agent by an aligned size reports the attached size plus exactly that
// size.
func Test_Memory_ExtendAgent_GrowsModuleAgent(t *testing.T) {
	instance := newMemoryHarness(t).Instance()
	attachModuleAgent(t, instance, "route")
	svc := builtin.NewMemory(instance)

	response, err := svc.ExtendAgent(t.Context(), &ynpb.ExtendAgentRequest{
		Agent: "route",
		Size:  uint64(datasize.MB),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(moduleAgentSize+datasize.MB), response.GetMemoryLimit())
}

// Test_Memory_ExtendAgent_ListsGrownLimit verifies that the limit a growth
// reports is the one the arena listing shows for the live generation.
func Test_Memory_ExtendAgent_ListsGrownLimit(t *testing.T) {
	instance := newMemoryHarness(t).Instance()
	attachModuleAgent(t, instance, "route")
	svc := builtin.NewMemory(instance)

	response, err := svc.ExtendAgent(t.Context(), &ynpb.ExtendAgentRequest{
		Agent: "route",
		Size:  uint64(datasize.MB),
	})
	require.NoError(t, err)
	require.Equal(t, response.GetMemoryLimit(), liveArenaLimit(t, svc, "route"))
}

// Test_Memory_ExtendAgent_ExportsGrownLimit verifies that the limit a
// growth reports is the one the arena limit gauge exports for the agent.
func Test_Memory_ExtendAgent_ExportsGrownLimit(t *testing.T) {
	instance := newMemoryHarness(t).Instance()
	attachModuleAgent(t, instance, "route")
	svc := builtin.NewMemory(instance)

	response, err := svc.ExtendAgent(t.Context(), &ynpb.ExtendAgentRequest{
		Agent: "route",
		Size:  uint64(datasize.MB),
	})
	require.NoError(t, err)

	limit := findMetric(t, svc.Collect(), "memory_arena_limit_bytes",
		map[string]string{"agent": "route"})
	require.Equal(t, float64(response.GetMemoryLimit()), gaugeValue(t, limit))
}

// Test_Memory_ExtendAgent_RoundsUpUnalignedSize verifies that a size below
// the allocator granularity still grows the agent, by more than was asked.
func Test_Memory_ExtendAgent_RoundsUpUnalignedSize(t *testing.T) {
	instance := newMemoryHarness(t).Instance()
	attachModuleAgent(t, instance, "route")
	svc := builtin.NewMemory(instance)

	response, err := svc.ExtendAgent(t.Context(), &ynpb.ExtendAgentRequest{
		Agent: "route",
		Size:  1,
	})
	require.NoError(t, err)
	require.Greater(t, response.GetMemoryLimit(), uint64(moduleAgentSize)+1)
}

// Test_Memory_ExtendAgent_Rejects verifies that backend failures report
// their gRPC status and leave every attached agent at its prior limit.
func Test_Memory_ExtendAgent_Rejects(t *testing.T) {
	cases := []struct {
		name     string
		agent    string
		unready  bool
		borrowed bool
		size     uint64
		code     codes.Code
	}{
		{name: "agent nobody attached", agent: "missing", size: uint64(datasize.MB), code: codes.NotFound},
		{name: "dataplane instance not initialised", agent: "route", unready: true, size: uint64(datasize.MB), code: codes.Unavailable},
		{name: "controlplane pool too small", agent: "route", size: uint64(datasize.GB), code: codes.ResourceExhausted},
		{name: "system agent uses controlplane pool", agent: "route", borrowed: true, size: uint64(datasize.MB), code: codes.FailedPrecondition},
		{name: "rounding would overflow", agent: "route", size: math.MaxUint64, code: codes.InvalidArgument},
		{name: "NUL name preserves prefix agent", agent: "route\x00suffix", size: 8, code: codes.Internal},
		{name: "readiness precedes NUL rejection", agent: "route\x00suffix", unready: true, size: 8, code: codes.Unavailable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instance := newMemoryHarness(t).Instance()
			attached, err := agent.Attach(instance, "route", uint64(moduleAgentSize))
			require.NoError(t, err)
			if tc.borrowed {
				attached.Agent.MemoryContext.BlockAllocator.Set(&instance.Cp.BlockAllocator)
				defer attached.Agent.MemoryContext.BlockAllocator.Set(&attached.Agent.BlockAllocator)
			}
			service := builtin.NewMemory(instance)
			before := service.Collect()
			if tc.unready {
				atomic.StoreUint64(&instance.Dp.ReadyMagic, 0)
				defer atomic.StoreUint64(&instance.Dp.ReadyMagic, layout.DpConfigReadyMagic)
			}

			_, err = service.ExtendAgent(
				t.Context(),
				&ynpb.ExtendAgentRequest{Agent: tc.agent, Size: tc.size},
			)
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)
			require.Equal(t, limitGauges(before), limitGauges(service.Collect()),
				"a rejected growth must leave every arena limit as it was",
			)
		})
	}
}

// limitGauges returns the arena limit gauge of every agent, keyed by the
// agent name.
func limitGauges(metrics []*commonpb.Metric) map[string]float64 {
	limits := map[string]float64{}
	for _, metric := range metrics {
		if metric.GetName() != "memory_arena_limit_bytes" {
			continue
		}
		for _, label := range metric.GetLabels() {
			if label.GetName() == "agent" {
				limits[label.GetValue()] = metric.GetGauge()
			}
		}
	}

	return limits
}
