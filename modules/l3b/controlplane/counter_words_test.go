//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_CounterWordBoundary checks that one drop rolls the entire
// group once, even when both words and both aggregation levels overflow.
func Test_L3BModule_CounterWordBoundary(t *testing.T) {
	// Packet limits are arithmetic models only. Ordinary frames consume more
	// than one byte per packet, so the byte limit would intervene first.
	const maximum uint64 = math.MaxUint64
	for _, tc := range []struct {
		name           string
		workers        int
		secondWorker   int
		packets, bytes uint64
	}{
		{"model_packets_local", 1, 0, maximum, 1 << 63},
		{"model_packets_aggregate", 2, 1, maximum, 1 << 63},
		{"model_packets_cell_and_sum", 2, 0, maximum, 1 << 63},
		{"model_both_local", 1, 0, maximum, maximum},
		{"model_both_aggregate", 2, 1, maximum, maximum},
		{"model_both_cell_and_sum", 2, 0, maximum, maximum},
		{"bytes_cell_and_sum", 2, 0, (1 << 56) + 1, maximum},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkCounterWordBoundary(t, tc.workers, tc.secondWorker, tc.packets, tc.bytes)
		})
	}
}

func checkCounterWordBoundary(t *testing.T, workers, secondWorker int, packets, bytes uint64) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, workers)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "test"})
	require.NoError(t, err)
	created, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{}},
		Permit: grant.Permit,
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	require.Len(t, frame, 60)

	// Every input is a drop with one of two reasons. In the byte-only row
	// each half has 2^55 frames of 256 bytes except one of 225 or 226.
	type pair = [2]uint64
	prior := pair{packets - 1, bytes - 60}
	misses := pair{prior[0] / 2, prior[1] / 2}
	other := pair{prior[0] - misses[0], prior[1] - misses[1]}
	// Keep the physical contributions pinned across the synchronous rounds.
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	type cell = [layout.CounterManagedWords]uint64
	inputs := make([]*cell, workers)
	drops := make([]*cell, workers)
	{
		positions, known := cpconfig.ModulePositions(generation, "l3b", "test")
		require.True(t, known)
		require.Len(t, positions, 1)
		roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
		require.Len(t, roots, workers)
		for idx := range roots {
			item := cpconfig.LookupModuleStorage(roots[idx].Get(), positions[0])
			require.NotNil(t, item)
			storage := item.Storage.Get()
			require.NotNil(t, storage)
			registry := storage.Registry.Get()
			require.NotNil(t, registry)
			handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
			seed := func(metric string, value pair) *cell {
				t.Helper()
				index := cpconfig.LookupCounter(registry, metric)
				require.Less(t, index, registry.Count)
				entry := registry.Counter(index)
				require.EqualValues(t, 2, entry.Size)
				require.NotZero(t, entry.Flags&uint32(layout.CounterManagedPair))
				words := (*cell)(unsafe.Pointer(handles[index].Get()))
				require.NotNil(t, words)
				require.Zero(t, *words)
				atomic.StoreUint64(&words[0], value[0])
				atomic.StoreUint64(&words[1], value[1])
				return words
			}
			var total pair
			if idx == 0 {
				seed("no_match", misses)
				total = misses
			}
			if idx == secondWorker {
				seed("unsupported_protocol", other)
				total[0] += other[0]
				total[1] += other[1]
			}
			inputs[idx] = seed("rx", total)
			drops[idx] = seed("drop", total)
		}
	}
	var publication, reasonsPeriod, firstPeriod, nextPeriod []byte
	for idx, total := range []pair{prior, {packets, bytes}, {1, 60}, {2, 120}} {
		if idx > 0 {
			// The trigger always reaches worker zero. The last packet also
			// checks a worker that may still hold values from the old period.
			worker := 0
			if idx == 3 {
				worker = workers - 1
			}
			result, err := dataplane.Round(worker, 0, frame)
			require.NoError(t, err)
			require.Empty(t, result.Output)
			require.Equal(t, [][]byte{frame}, result.Drop)
			misses[0]++
			misses[1] += 60
		}
		// A changed public ID alone cannot distinguish one rollover from two.
		for worker, head := range inputs {
			require.Equal(t, []uint64{0, 0, 1, 1}[idx], atomic.LoadUint64(&head[3]), "step %d worker %d", idx, worker)
			if idx < 2 {
				continue
			}
			var count uint64
			if worker == 0 {
				count++
			}
			if idx == 3 && worker == workers-1 {
				count++
			}
			for _, words := range []*cell{head, drops[worker]} {
				require.Equal(t, count, atomic.LoadUint64(&words[0]))
				require.Equal(t, count*60, atomic.LoadUint64(&words[1]))
			}
		}
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, created.Accepted.Token, page.AcceptedToken)
		require.Equal(t, created.Accepted.Incarnation, page.Object.Incarnation)
		require.Len(t, page.Workers, workers)
		require.Len(t, page.Groups, 2)
		for position, expected := range []map[string]pair{
			{"rx": total, "drop": total, "tx": {}},
			{"no_match": misses, "unsupported_protocol": other},
		} {
			group := page.Groups[position]
			require.Equal(t, []string{"module", "module:reasons"}[position], string(group.SemanticId))
			require.Equal(t, page.TargetPublication, group.Provenance)
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability, "step %d: %v", idx, group)
			require.NotEmpty(t, group.AccumulationId)
			for _, value := range group.Values {
				want := expected[value.Metric]
				require.Equal(t, &want[0], value.Packets, value.Metric)
				require.Equal(t, &want[1], value.Bytes, value.Metric)
				delete(expected, value.Metric)
			}
			require.Empty(t, expected)
		}
		period := page.Groups[0].AccumulationId
		switch idx {
		case 0:
			publication, reasonsPeriod, firstPeriod = page.TargetPublication, page.Groups[1].AccumulationId, period
		case 1:
			require.Equal(t, firstPeriod, period)
		case 2:
			require.NotEqual(t, firstPeriod, period)
			nextPeriod = period
		case 3:
			require.Equal(t, nextPeriod, period)
		}
		require.Equal(t, publication, page.TargetPublication)
		require.Equal(t, reasonsPeriod, page.Groups[1].AccumulationId)
	}
}
