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

// Test_L3BModule_ReasonCounterPeriod verifies that consecutive drops start
// independent periods for module totals and then for the entire reason group.
func Test_L3BModule_ReasonCounterPeriod(t *testing.T) {
	t.Run("local", func(t *testing.T) { checkReasonPeriod(t, 1, false) })
	t.Run("aggregate", func(t *testing.T) { checkReasonPeriod(t, 2, false) })
	t.Run("exhausted module period", func(t *testing.T) { checkReasonPeriod(t, 2, true) })
}

func checkReasonPeriod(t *testing.T, workers int, exhausted bool) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, workers)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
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
	require.Len(t, frame, 60)
	trigger := append(slices.Clone(frame), make([]byte, 8)...)

	// Model 2^56 misses of 256 bytes except one of 195, plus one 60-byte
	// unsupported packet. Both groups start with the same drop history.
	const misses uint64 = 1 << 56
	func() {
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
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
			packets := misses / uint64(workers)
			bytes := (packets - 1) * 256
			if idx == 0 {
				seed("no_match", packets, bytes+195)
				seed("unsupported_protocol", 1, 60)
				packets++
				bytes += 255
			} else {
				bytes += 256
				seed("no_match", packets, bytes)
			}
			seed("rx", packets, bytes)
			seed("drop", packets, bytes)
			if exhausted && idx == workers-1 {
				// The last worker has no successor period for the module totals.
				head := (*[6]uint64)(unsafe.Pointer(handles[cpconfig.LookupCounter(registry, "rx")].Get()))
				head[2], head[3], head[4], head[5] = 2, math.MaxUint64, 0, math.MaxUint64
			}
		}
	}()
	send := func(worker int, input []byte) {
		t.Helper()
		result, err := dataplane.Round(worker, 0, input)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{input}, result.Drop)
	}
	type pair = [2]uint64
	var publication []byte
	var totalsUnavailable bool
	read := func(totals, unmatched, unsupported pair) [2][]byte {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, created.Accepted.Incarnation, page.Object.Incarnation)
		require.Equal(t, created.Accepted.Token, page.AcceptedToken)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.Adoption)
		if publication == nil {
			publication = page.TargetPublication
		}
		require.Equal(t, publication, page.TargetPublication)
		require.Len(t, page.Groups, 2)
		var periods [2][]byte
		for idx, expected := range []map[string]pair{
			{"rx": totals, "drop": totals, "tx": {}},
			{"no_match": unmatched, "unsupported_protocol": unsupported},
		} {
			group := page.Groups[idx]
			require.Equal(t, []string{"module", "module:reasons"}[idx], string(group.SemanticId))
			require.Equal(t, publication, group.Provenance)
			if idx == 0 && totalsUnavailable {
				require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
				require.Empty(t, group.Values)
				require.Empty(t, group.AccumulationId)
				continue
			}
			if !assert.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability, "%s", group.SemanticId) {
				require.Empty(t, group.Values)
				require.Empty(t, group.AccumulationId)
				continue
			}
			require.NotEmpty(t, group.AccumulationId)
			periods[idx] = group.AccumulationId
			for _, value := range group.Values {
				want := expected[value.Metric]
				assert.Equal(t, &want[0], value.Packets, value.Metric)
				assert.Equal(t, &want[1], value.Bytes, value.Metric)
				delete(expected, value.Metric)
			}
			require.Empty(t, expected)
		}
		return periods
	}
	before := read(pair{misses + 1, math.MaxUint64}, pair{misses, math.MaxUint64 - 60}, pair{1, 60})
	send(0, frame)
	totalsUnavailable = exhausted
	maximum := read(pair{1, 60}, pair{misses + 1, math.MaxUint64}, pair{1, 60})
	assert.NotEqual(t, before[0], maximum[0])
	assert.Equal(t, before[1], maximum[1])

	// The old unsupported drop belongs to the same group as the overflowing
	// reason, even when it came from a different worker.
	send(workers-1, trigger)
	restarted := read(pair{2, 128}, pair{1, 68}, pair{})
	assert.Equal(t, maximum[0], restarted[0])
	assert.NotEqual(t, maximum[1], restarted[1])
	send(0, frame)
	require.Equal(t, restarted, read(pair{3, 188}, pair{2, 128}, pair{}))
	if exhausted {
		for idx := range 512 {
			send(idx%workers, frame)
		}
		require.Equal(t, restarted, read(pair{}, pair{514, 128 + 512*60}, pair{}))
	}
}
