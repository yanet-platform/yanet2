package builtin

import (
	"context"
	"errors"
	"strconv"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Memory is an in-process gRPC service for reporting per-agent
// shared-memory arena utilization and for growing an agent's arena.
type Memory struct {
	instance *zone.Instance
}

// NewMemory creates a new Memory service.
func NewMemory(instance *zone.Instance) *Memory {
	return &Memory{instance: instance}
}

// Name returns the service name.
func (m *Memory) Name() string { return "memory" }

// Endpoint returns empty string indicating in-process service.
func (m *Memory) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names served by this service.
func (m *Memory) ServicesNames() []string {
	return []string{ynfb.MemoryService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Memory) RegisterService(server *grpc.Server) {
	ynfb.RegisterMemoryServiceServer(server, m)
}

// ListArenas returns arena utilization for every agent generation.
func (m *Memory) ListArenas(
	ctx context.Context,
	request *ynfb.ListArenasRequest,
) (*xgrpc.FlatBuffer[ynfb.ListArenasResponse], error) {
	agents := m.instance.Agents()
	builder := flatbuffers.NewBuilder(64 + 80*len(agents))
	offsets := make([]flatbuffers.UOffsetT, 0, len(agents))
	for _, agent := range agents {
		if !utf8.ValidString(agent.Name) {
			return nil, status.Error(codes.Internal, "agent name is not valid UTF-8")
		}
		name := builder.CreateString(agent.Name)
		for idx, instance := range agent.Instances {
			ynfb.ArenaInfoStart(builder)
			ynfb.ArenaInfoAddAgent(builder, name)
			ynfb.ArenaInfoAddGeneration(builder, instance.Generation)
			ynfb.ArenaInfoAddPid(builder, uint32(instance.Pid))
			ynfb.ArenaInfoAddMemoryLimit(builder, instance.MemoryLimit)
			ynfb.ArenaInfoAddFreeBytes(builder, instance.FreeBytes)
			ynfb.ArenaInfoAddRetired(builder, idx > 0)
			offsets = append(offsets, ynfb.ArenaInfoEnd(builder))
		}
	}

	arenas := builder.CreateVectorOfTables(offsets)
	ynfb.ListArenasResponseStart(builder)
	ynfb.ListArenasResponseAddArenas(builder, arenas)
	builder.Finish(ynfb.ListArenasResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ynfb.ListArenasResponse](builder), nil
}

// ExtendAgent grows the arena of a live agent by the requested size.
//
// The size is a lower bound. The allocator rounds it up to its own
// granularity, so the reported limit may exceed what was asked for.
func (m *Memory) ExtendAgent(
	ctx context.Context,
	request *ynfb.ExtendAgentRequest,
) (*xgrpc.FlatBuffer[ynfb.ExtendAgentResponse], error) {
	name := string(request.Agent())
	memoryLimit, err := agent.Extend(m.instance, name, request.Size())
	switch {
	case errors.Is(err, zone.ErrNotReady):
		return nil, status.Error(codes.Unavailable, "dataplane instance is not ready")
	case errors.Is(err, agent.ErrNotFound):
		return nil, status.Errorf(codes.NotFound, "agent %q is not attached", name)
	case errors.Is(err, agent.ErrFailedPrecondition):
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, agent.ErrInvalidArgument):
		return nil, status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, shmalloc.ErrNoMemory):
		return nil, status.Error(codes.ResourceExhausted, err.Error())
	case err != nil:
		return nil, status.Error(codes.Internal, err.Error())
	}

	builder := flatbuffers.NewBuilder(32)
	response := ynfb.ExtendAgentResponseT{MemoryLimit: memoryLimit}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.ExtendAgentResponse](builder), nil
}

// Collect returns shared and per-agent allocator capacity, arena occupancy
// and memory-context attribution gauges.
//
// The free-byte count is the authoritative measure of how full an arena
// is: the block allocator behind the memory-context tree rounds each
// request up to a pool size, and an out-of-order module teardown can
// drop a live subtree from the tree walk, so the tree is attribution
// only.
func (m *Memory) Collect() []metrics.Sample {
	samples := MemoryMetrics(m.instance.AgentMemory())
	samples = append(samples, CPMemoryMetrics(m.instance.CPMemory())...)
	return append(samples, CPAllocatorMetrics(m.instance.CPAllocatorStats())...)
}

// CPAllocatorMetrics reports shared control-plane capacity independently of
// whether any agent has attached.
func CPAllocatorMetrics(stats zone.AllocatorStats) []metrics.Sample {
	return allocatorMetrics("cp", "", stats)
}

func allocatorMetrics(scope string, agent string, stats zone.AllocatorStats) []metrics.Sample {
	labels := []metrics.Label{
		{Name: "scope", Value: scope},
		{Name: "agent", Value: agent},
	}
	samples := []metrics.Sample{
		metrics.NewGaugeSample("memory_allocator_free_bytes", float64(stats.FreeBytes), labels...),
		metrics.NewGaugeSample("memory_allocator_largest_free_block_bytes", float64(stats.LargestFreeBlockBytes), labels...),
	}
	for _, pool := range stats.Pools {
		samples = append(samples, metrics.NewGaugeSample(
			"memory_allocator_free_blocks",
			float64(pool.FreeBlocks),
			labels[0],
			labels[1],
			metrics.Label{Name: "block_size_bytes", Value: strconv.FormatUint(pool.BlockSizeBytes, 10)},
		))
	}
	return samples
}

// MemoryMetrics converts a shared-memory agent snapshot into gauges.
func MemoryMetrics(agents []zone.AgentMemory) []metrics.Sample {
	samples := make([]metrics.Sample, 0)

	for _, agent := range agents {
		if len(agent.Instances) == 0 {
			continue
		}

		live := agent.Instances[0]
		agentLabel := metrics.Label{Name: "agent", Value: agent.Name}

		var retiredBytes uint64
		for _, instance := range agent.Instances[1:] {
			retiredBytes += instance.MemoryLimit
		}

		samples = append(samples,
			metrics.NewGaugeSample("memory_arena_limit_bytes", float64(live.MemoryLimit), agentLabel),
			metrics.NewGaugeSample("memory_arena_free_bytes", float64(live.FreeBytes), agentLabel),
			metrics.NewGaugeSample("memory_retired_arena_bytes", float64(retiredBytes), agentLabel),
		)
		samples = append(samples, contextUsedMetrics(agent.Name, live.MemoryTree)...)
		samples = append(samples, allocatorMetrics("agent", agent.Name, live.Allocator)...)
	}

	return samples
}

// contextUsedMetrics builds the per-context-path attribution gauge from
// one agent generation's memory-context tree.
//
// Each series is keyed by a node's full path from the root, not by name
// and parent alone, so same-named leaves under different module configs
// stay distinguishable. Nodes that still resolve to an identical path
// are summed into one series instead of being emitted as duplicates,
// which a scraper would otherwise reject.
func contextUsedMetrics(agent string, tree []zone.MemoryNode) []metrics.Sample {
	usage := contextPathUsed(tree)

	samples := make([]metrics.Sample, 0, len(usage))
	for _, entry := range usage {
		samples = append(samples, metrics.NewGaugeSample(
			"memory_context_used_bytes",
			float64(entry.Used),
			metrics.Label{Name: "agent", Value: agent},
			metrics.Label{Name: "path", Value: entry.Path},
		))
	}

	return samples
}

// CPMemoryMetrics converts the controlplane zone's own memory snapshot
// into gauges.
//
// The zone is not an agent arena, and a path key alone cannot separate it
// from an agent of the same name, so its gauges live under memory_cp_*
// names instead of the agent-labelled memory_* ones.
func CPMemoryMetrics(cp zone.CPMemory) []metrics.Sample {
	usage := contextPathUsed(cp.MemoryTree)

	samples := make([]metrics.Sample, 0, len(usage)+1)
	samples = append(samples,
		metrics.NewGaugeSample("memory_cp_free_bytes", float64(cp.FreeBytes)),
	)
	for _, entry := range usage {
		samples = append(samples, metrics.NewGaugeSample(
			"memory_cp_context_used_bytes",
			float64(entry.Used),
			metrics.Label{Name: "path", Value: entry.Path},
		))
	}

	return samples
}

// contextUsage is one summed per-path live-byte total.
type contextUsage struct {
	Path string
	Used uint64
}

// contextPathUsed sums live bytes (balloc minus bfree) per full
// root-to-node path over a depth-first tree snapshot, preserving first
// appearance order.
func contextPathUsed(tree []zone.MemoryNode) []contextUsage {
	paths := make([]string, len(tree))
	index := make(map[string]int, len(tree))
	usage := make([]contextUsage, 0, len(tree))

	for idx, node := range tree {
		path := "/" + node.Name
		if int(node.ParentIdx) < idx {
			path = paths[node.ParentIdx] + "/" + node.Name
		}
		paths[idx] = path

		var nodeUsed uint64
		if node.BAllocSize > node.BFreeSize {
			nodeUsed = node.BAllocSize - node.BFreeSize
		}

		if entryIdx, ok := index[path]; ok {
			usage[entryIdx].Used += nodeUsed
			continue
		}
		index[path] = len(usage)
		usage = append(usage, contextUsage{Path: path, Used: nodeUsed})
	}

	return usage
}
