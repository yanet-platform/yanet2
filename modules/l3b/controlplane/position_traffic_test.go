//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_PositionTraffic verifies that late rounds count shared
// cells once and cannot reset them using a departed path's history.
func Test_L3BModule_PositionTraffic(t *testing.T) {
	ctx := t.Context()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		CPMemory:    128 << 20,
		Devices:     []string{"port0", "port1"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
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
	topology, err := agent.Attach(instance, "topology", 16<<20)
	require.NoError(t, err)
	dataplane.WireChain(t, "a", "count", []cpconfig.ChainModuleConfig{{Type: "l3b", Name: "test"}})
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "b", Functions: []string{"count"}}))
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "out"}))
	output := []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}
	dataplane.UpdatePlainDevices(t, topology,
		cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "a", Weight: 1}}, Output: output},
		cpconfig.DeviceConfig{Name: "port1", Input: []cpconfig.DevicePipelineConfig{{Name: "b", Weight: 1}}, Output: output},
	)
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	require.Len(t, frame, 60)
	send := func(worker int, device uint16) {
		t.Helper()
		result, err := dataplane.Round(worker, device, frame)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{frame}, result.Drop)
	}
	old, err := instance.Pin()
	require.NoError(t, err)
	defer old.Release()
	type pair = [2]uint64
	cell := func(generation *zone.Generation, path string, worker int, metric string) *pair {
		t.Helper()
		positions, known := cpconfig.ModulePositions(generation, "l3b", "test")
		require.True(t, known)
		roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
		require.Len(t, roots, 2)
		for _, position := range positions {
			if position.Pipeline != path {
				continue
			}
			item := cpconfig.LookupModuleStorage(roots[worker].Get(), position)
			require.NotNil(t, item)
			storage := item.Storage.Get()
			require.NotNil(t, storage)
			registry := storage.Registry.Get()
			require.NotNil(t, registry)
			index := cpconfig.LookupCounter(registry, metric)
			require.Less(t, index, registry.Count)
			require.EqualValues(t, 2, registry.Counter(index).Size)
			handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
			address := handles[index].Get()
			require.NotNil(t, address)
			return (*pair)(unsafe.Pointer(address))
		}
		t.Fatalf("missing path %s", path)
		return nil
	}
	// A had 2^56 drops of 256 bytes except one of 135. Two real drops
	// on B bring the old aggregate to the last representable byte.
	metrics := []string{"rx", "drop", "no_match"}
	for _, metric := range metrics {
		words := cell(old, "a", 0, metric)
		require.Zero(t, *words)
		atomic.StoreUint64(&words[0], 1<<56)
		atomic.StoreUint64(&words[1], math.MaxUint64-120)
	}
	send(0, 1)
	send(1, 1)
	expectedToken := created.Accepted.Token
	read := func(adoption pb.Adoption, total pair) *pb.PublicationStatusPage {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, expectedToken, page.AcceptedToken)
		require.Equal(t, created.Accepted.Incarnation, page.Object.Incarnation)
		require.Equal(t, adoption, page.Adoption)
		require.Len(t, page.Workers, 2)
		require.Len(t, page.Groups, 2)
		for idx, expected := range []map[string]pair{{"rx": total, "drop": total, "tx": {}}, {"no_match": total}} {
			group := page.Groups[idx]
			require.Equal(t, []string{"module", "module:reasons"}[idx], string(group.SemanticId))
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.NotEmpty(t, group.AccumulationId)
			require.Equal(t, page.TargetPublication, group.Provenance)
			for _, value := range group.Values {
				want := expected[value.Metric]
				require.Equal(t, &want[0], value.Packets, value.Metric)
				require.Equal(t, &want[1], value.Bytes, value.Metric)
				delete(expected, value.Metric)
			}
			require.Empty(t, expected)
		}
		return page
	}
	first := read(pb.Adoption_ADOPTION_ADOPTED, pair{(1 << 56) + 2, math.MaxUint64})
	previous := first
	shared := [2]uint64{1, 1}
	frames := func(count uint64) pair { return pair{count, count * 60} }
	for _, returning := range []bool{false, true} {
		pipeline := cpconfig.PipelineConfig{Name: "a"}
		if returning {
			pipeline.Functions = []string{"count"}
		}
		prior, err := instance.Pin()
		require.NoError(t, err)
		defer prior.Release()
		var pending *pb.PublicationStatusPage
		// The new topology is visible, but both workers still execute the old one.
		window := cpconfig.WithDelivery(func(config *layout.DpConfig, generation *layout.CpConfigGen) {
			defer dataplane.Deliver(config, generation)
			require.Same(t, generation, instance.Cp.CpConfigGen.Load())
			workers := unsafe.Slice(config.Workers.Get(), config.WorkerCount)
			require.Len(t, workers, 2)
			checkOld := func() {
				t.Helper()
				for idx := range workers {
					root := workers[idx].Get().ConfigGenEctx.Load()
					require.NotNil(t, root)
					require.Same(t, prior.Gen, root.CpConfigGen.Get())
				}
			}
			checkOld()
			before := read(pb.Adoption_ADOPTION_PENDING, frames(shared[0]+shared[1]))
			if !returning {
				send(0, 0)
				unchanged := read(pb.Adoption_ADOPTION_PENDING, frames(shared[0]+shared[1]))
				for idx := range before.Groups {
					require.True(t, proto.Equal(before.Groups[idx], unchanged.Groups[idx]))
				}
			}
			const rounds = 17
			_, err := dataplane.MeasureRounds(rounds, [][]byte{frame}, nativetest.BenchConfig{DeviceIDs: []uint16{1}})
			require.NoError(t, err)
			shared[0] += rounds
			send(1, 1)
			shared[1]++
			checkOld()
			pending = read(pb.Adoption_ADOPTION_PENDING, frames(shared[0]+shared[1]))
			for idx := range pending.Groups {
				require.Equal(t, before.Groups[idx].AccumulationId, pending.Groups[idx].AccumulationId)
			}
		})
		require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{pipeline}, window))
		require.NotNil(t, pending)
		adopted := read(pb.Adoption_ADOPTION_ADOPTED, frames(shared[0]+shared[1]))
		require.Equal(t, pending.TargetPublication, adopted.TargetPublication)
		require.NotEqual(t, previous.TargetPublication, adopted.TargetPublication)
		for idx, group := range adopted.Groups {
			require.True(t, proto.Equal(pending.Groups[idx], group))
			require.NotEqual(t, previous.Groups[idx].AccumulationId, group.AccumulationId)
			require.NotEqual(t, first.Groups[idx].AccumulationId, group.AccumulationId)
		}
		current, err := instance.Pin()
		require.NoError(t, err)
		defer current.Release()
		positions, known := cpconfig.ModulePositions(current, "l3b", "test")
		require.True(t, known)
		if returning {
			require.Len(t, positions, 2)
		} else {
			require.Len(t, positions, 1)
		}
		for worker, count := range shared {
			for _, metric := range metrics {
				if returning {
					require.Zero(t, *cell(current, "a", worker, metric))
				}
				words := cell(current, "b", worker, metric)
				require.Same(t, cell(old, "b", worker, metric), words)
				require.Equal(t, frames(count), *words, metric)
			}
		}
		previous = adopted
	}
	send(1, 0)
	continued := read(pb.Adoption_ADOPTION_ADOPTED, frames(shared[0]+shared[1]+1))
	for idx, group := range continued.Groups {
		require.Equal(t, previous.Groups[idx].AccumulationId, group.AccumulationId)
	}
	// Traffic continues between takeover and the successor's first read.
	successor, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	send(0, 0)
	send(1, 1)
	publisher = l3b.NewModulePublisher(successor, delivery)
	recovered, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
	require.NoError(t, err)
	expectedToken = recovered.Page.Accepted.Token
	require.NotEqual(t, created.Accepted.Token, expectedToken)
	for idx := range 2 {
		send(idx, uint16(1-idx))
		page := read(pb.Adoption_ADOPTION_ADOPTED, frames(shared[0]+shared[1]+4+uint64(idx)))
		require.Equal(t, continued.TargetPublication, page.TargetPublication)
		for position, group := range page.Groups {
			require.Equal(t, continued.Groups[position].AccumulationId, group.AccumulationId)
		}
	}
}
