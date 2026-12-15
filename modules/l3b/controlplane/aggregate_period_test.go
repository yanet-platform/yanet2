//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_AggregateCounterPeriod verifies that a drop overflowing
// local or combined byte totals starts one period and counts exactly once.
func Test_L3BModule_AggregateCounterPeriod(t *testing.T) {
	for _, tc := range []struct {
		name          string
		workers       int
		secondHistory int
		batch         bool
	}{
		{"local", 1, 0, false},
		{"aggregate", 2, 1, false},
		{"skewed", 2, 0, false},
		{"mid_batch", 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkCounterRollover(t, tc.workers, tc.secondHistory, tc.batch)
		})
	}
}

// checkCounterRollover places the second drop history independently of the
// worker that receives the first packet of the new period.
func checkCounterRollover(t *testing.T, workers, secondHistory int, batch bool) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, workers)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	attach := func() *l3b.ModulePublisher {
		t.Helper()
		owner, err := agent.Attach(instance, "l3b", 16<<20)
		require.NoError(t, err)
		return l3b.NewModulePublisher(owner, delivery)
	}
	publisher := attach()
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{
		Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(),
		Name: "test",
	})
	require.NoError(t, err)
	created, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{}},
		Permit: grant.Permit,
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	length := uint64(len(frame))
	require.LessOrEqual(t, length, uint64(191))

	// Model two reasons with 2^55 previous drops each. All frames
	// were 256 bytes except one of 255 minus the next frame's length.
	// Distinct reasons keep both reason totals below the byte limit.
	const packetsPerReason uint64 = 1 << 55
	const half uint64 = packetsPerReason * 256
	otherBytes := half - 1 - length
	func() {
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		positions := slices.Collect(generation.ModulePositions("l3b"))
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
			seed := func(metric string, packets, bytes uint64) {
				t.Helper()
				index := cpconfig.LookupCounter(registry, metric)
				require.Less(t, index, registry.Count)
				require.EqualValues(t, 2, registry.Counter(index).Size)
				pair := (*[2]uint64)(unsafe.Pointer(handles[index].Get()))
				require.NotNil(t, pair)
				require.Zero(t, *pair)
				atomic.StoreUint64(&pair[0], packets)
				atomic.StoreUint64(&pair[1], bytes)
			}
			var packets, bytes uint64
			if idx == 0 {
				seed("no_match", packetsPerReason, half)
				packets, bytes = packetsPerReason, half
			}
			if idx == secondHistory {
				seed("unsupported_protocol", packetsPerReason, otherBytes)
				packets += packetsPerReason
				bytes += otherBytes
			}
			seed("rx", packets, bytes)
			seed("drop", packets, bytes)
		}
	}()
	var sent, sentBytes uint64
	send := func(worker int, frames ...[]byte) {
		t.Helper()
		result, err := dataplane.Round(worker, 0, frames...)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, frames, result.Drop)
		for _, input := range frames {
			sent++
			sentBytes += uint64(len(input))
		}
	}
	read := func(packets, bytes uint64) *pb.PublicationStatusPage {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, created.Accepted.Incarnation, page.Object.Incarnation)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.Adoption)
		require.Len(t, page.Workers, workers)
		require.Len(t, page.Groups, 2)
		t.Logf("sent=%d module=%v", sent, page.Groups[0])
		check := func(group *pb.CounterGroup, semantic string, expected map[string][2]uint64) {
			t.Helper()
			require.Equal(t, semantic, string(group.SemanticId))
			require.Equal(t, page.TargetPublication, group.Provenance)
			if !assert.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability, semantic) {
				require.Empty(t, group.Values)
				require.Empty(t, group.AccumulationId)
				return
			}
			require.NotEmpty(t, group.AccumulationId)
			for _, value := range group.Values {
				want := expected[value.Metric]
				assert.Equal(t, &want[0], value.Packets, value.Metric)
				assert.Equal(t, &want[1], value.Bytes, value.Metric)
				delete(expected, value.Metric)
			}
			require.Empty(t, expected)
		}
		check(page.Groups[1], "module:reasons", map[string][2]uint64{
			"no_match":             {packetsPerReason + sent, half + sentBytes},
			"unsupported_protocol": {packetsPerReason, otherBytes},
		})
		check(page.Groups[0], "module", map[string][2]uint64{
			"rx":   {packets, bytes},
			"drop": {packets, bytes},
			"tx":   {},
		})
		return page
	}
	before := read(2*packetsPerReason, math.MaxUint64-length)
	periodPackets, periodBytes := uint64(1), length
	if batch {
		// Only the first frame fits. Distinct Ethernet padding identifies
		// the two frames that must be counted in the new period.
		trigger := append(slices.Clone(frame), make([]byte, 8)...)
		tail := append(slices.Clone(frame), make([]byte, 24)...)
		send(0, frame, trigger, tail)
		periodPackets, periodBytes = 2, uint64(len(trigger)+len(tail))
	} else {
		send(0, frame)
		maximum := read(2*packetsPerReason+1, math.MaxUint64)
		require.Equal(t, before.TargetPublication, maximum.TargetPublication)
		require.Equal(t, before.AcceptedToken, maximum.AcceptedToken)
		for idx := range before.Groups {
			require.Equal(t, before.Groups[idx].AccumulationId, maximum.Groups[idx].AccumulationId)
		}
		// Even an idle worker's first frame can overflow the sum.
		send(workers-1, frame)
	}
	restarted := read(periodPackets, periodBytes)
	assert.NotEqual(t, before.Groups[0].AccumulationId, restarted.Groups[0].AccumulationId)
	publisher = attach()
	recovered := read(periodPackets, periodBytes)
	require.NotEmpty(t, recovered.AcceptedToken)
	require.NotEqual(t, restarted.AcceptedToken, recovered.AcceptedToken)
	send(0, frame)
	continued := read(periodPackets+1, periodBytes+length)
	require.Equal(t, recovered.AcceptedToken, continued.AcceptedToken)
	for _, page := range []*pb.PublicationStatusPage{before, restarted} {
		require.Equal(t, created.Accepted.Token, page.AcceptedToken)
	}
	for _, page := range []*pb.PublicationStatusPage{recovered, continued} {
		require.Equal(t, restarted.Groups[0].AccumulationId, page.Groups[0].AccumulationId)
	}
	for _, page := range []*pb.PublicationStatusPage{restarted, recovered, continued} {
		require.Equal(t, before.TargetPublication, page.TargetPublication)
		require.Equal(t, before.Groups[1].AccumulationId, page.Groups[1].AccumulationId)
	}
}
