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

// Test_L3BModule_GroupIntegrity checks that a damaged contributor cannot
// revive the first period or prevent accounting in an independent group.
func Test_L3BModule_GroupIntegrity(t *testing.T) {
	for _, fault := range []string{"sequence", "period", "inverse", "copy", "both zero", "overflowed neighbor",
		"clear active", "clear idle", "clear all", "clear sole contributor"} {
		t.Run(fault, func(t *testing.T) { checkGroupIntegrity(t, fault) })
	}
}

func checkGroupIntegrity(t *testing.T, fault string) {
	t.Helper()
	const sequence, period, inverse, replica = 2, 3, 4, 5
	require.GreaterOrEqual(t, int(layout.CounterManagedWords), replica+1)
	ctx := t.Context()
	workers := 2
	if fault == "clear sole contributor" {
		workers = 1
	}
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
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	positions, known := cpconfig.ModulePositions(generation, "l3b", "test")
	require.True(t, known)
	require.Len(t, positions, 1)
	roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
	require.Len(t, roots, workers)
	type cellWords = [layout.CounterManagedWords]uint64
	heads := make([]*cellWords, workers)
	var outputs, drops [2]*cellWords
	// Across both reasons, all modeled drops are 256 bytes except one of 255.
	const packets uint64 = 1 << 55
	const half uint64 = 1 << 63
	for idx, reason := range []string{"no_match", "unsupported_protocol"} {
		worker := idx % workers
		item := cpconfig.LookupModuleStorage(roots[worker].Get(), positions[0])
		require.NotNil(t, item)
		storage := item.Storage.Get()
		require.NotNil(t, storage)
		registry := storage.Registry.Get()
		require.NotNil(t, registry)
		handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
		metrics := []string{reason}
		if idx < workers {
			metrics = append(metrics, "rx", "tx", "drop")
		}
		for _, metric := range metrics {
			index := cpconfig.LookupCounter(registry, metric)
			require.Less(t, index, registry.Count)
			entry := registry.Counter(index)
			require.EqualValues(t, 2, entry.Size)
			require.NotZero(t, entry.Flags&uint32(layout.CounterManagedPair))
			cell := (*cellWords)(unsafe.Pointer(handles[index].Get()))
			require.NotNil(t, cell)
			require.Zero(t, *cell)
			if metric == "tx" {
				outputs[idx] = cell
				continue
			}
			if workers == 1 && metric != reason {
				atomic.StoreUint64(&cell[0], 2*packets)
				atomic.StoreUint64(&cell[1], math.MaxUint64)
			} else {
				atomic.StoreUint64(&cell[0], packets)
				atomic.StoreUint64(&cell[1], half-uint64(idx))
			}
			if metric == "rx" {
				heads[idx] = cell
			} else if metric == "drop" {
				drops[idx] = cell
			}
		}
	}
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	require.Len(t, frame, 60)
	var sent uint64
	send := func(worker int) {
		t.Helper()
		result, err := dataplane.Round(worker, 0, frame)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{frame}, result.Drop)
		sent++
	}
	var reasonsID []byte
	read := func(available bool) []byte {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.Equal(t, created.Accepted.Token, page.AcceptedToken)
		require.Len(t, page.Groups, 2)
		totals, reasons := page.Groups[0], page.Groups[1]
		require.Equal(t, "module:reasons", string(reasons.SemanticId))
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, reasons.Availability)
		require.NotEmpty(t, reasons.AccumulationId)
		if reasonsID == nil {
			reasonsID = reasons.AccumulationId
		}
		require.Equal(t, reasonsID, reasons.AccumulationId)
		check := func(group *pb.CounterGroup, expected map[string][2]uint64) {
			t.Helper()
			for _, value := range group.Values {
				want := expected[value.Metric]
				require.Equal(t, &want[0], value.Packets, value.Metric)
				require.Equal(t, &want[1], value.Bytes, value.Metric)
				delete(expected, value.Metric)
			}
			require.Empty(t, expected)
		}
		check(reasons, map[string][2]uint64{
			"no_match":             {packets + sent, half + 60*sent},
			"unsupported_protocol": {packets, half - 1},
		})
		require.Equal(t, "module", string(totals.SemanticId))
		require.Equal(t, page.TargetPublication, totals.Provenance)
		if !available {
			require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, totals.Availability)
			require.Empty(t, totals.Values)
			require.Empty(t, totals.AccumulationId)
			return nil
		}
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, totals.Availability)
		require.NotEmpty(t, totals.AccumulationId)
		pair := [2]uint64{sent, sent * 60}
		if sent == 0 {
			pair = [2]uint64{2 * packets, math.MaxUint64}
		}
		check(totals, map[string][2]uint64{"rx": pair, "tx": {}, "drop": pair})
		return totals.AccumulationId
	}
	before := read(true)
	if fault == "overflowed neighbor" {
		// Inject a corrupt aggregate after a valid snapshot. A drop never touches tx.
		for _, output := range outputs {
			atomic.StoreUint64(&output[0], packets)
			atomic.StoreUint64(&output[1], half)
		}
		read(false)
		for worker := range 2 {
			send(worker)
			read(false)
			for idx, head := range heads {
				for _, cell := range []*cellWords{head, drops[idx]} {
					require.Equal(t, packets, atomic.LoadUint64(&cell[0]))
					require.Equal(t, half-uint64(idx), atomic.LoadUint64(&cell[1]))
				}
				require.Zero(t, atomic.LoadUint64(&head[period]))
				require.Equal(t, packets, atomic.LoadUint64(&outputs[idx][0]))
				require.Equal(t, half, atomic.LoadUint64(&outputs[idx][1]))
			}
		}
		return
	}
	send(0)
	restarted := read(true)
	require.NotEqual(t, before, restarted)
	for _, head := range heads {
		require.Zero(t, atomic.LoadUint64(&head[sequence])&1)
		require.Equal(t, uint64(1), atomic.LoadUint64(&head[period]))
		require.Equal(t, ^uint64(1), atomic.LoadUint64(&head[inverse]))
		require.Equal(t, uint64(1), atomic.LoadUint64(&head[replica]))
	}
	head := heads[workers-1]
	switch fault {
	case "clear active", "clear idle", "clear all", "clear sole contributor":
		for idx, current := range heads {
			if (fault == "clear active" && idx != 0) || (fault == "clear idle" && idx == 0) {
				continue
			}
			for word := period; word <= replica; word++ {
				atomic.StoreUint64(&current[word], 0)
			}
		}
		read(false)
		require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	case "copy":
		atomic.StoreUint64(&head[replica], 0)
	case "sequence":
		atomic.StoreUint64(&head[sequence], math.MaxUint64-1)
		require.Equal(t, restarted, read(true))
	case "period":
		atomic.StoreUint64(&head[period], 0)
	case "inverse":
		atomic.StoreUint64(&head[inverse], 0)
	case "both zero":
		atomic.StoreUint64(&head[period], 0)
		atomic.StoreUint64(&head[inverse], 0)
	}
	if fault != "sequence" {
		read(false)
	}
	for worker := range workers {
		send(worker)
		read(false)
		for _, current := range heads {
			require.Equal(t, uint64(math.MaxUint64), atomic.LoadUint64(&current[sequence]))
		}
	}
}
