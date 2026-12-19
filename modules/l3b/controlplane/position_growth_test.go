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
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_PositionGrowth verifies that a new path inherits only the
// surviving contributions and its first drop can overflow the combined total.
func Test_L3BModule_PositionGrowth(t *testing.T) {
	for _, tc := range []struct {
		name  string
		keepA bool
	}{
		{"add B at maximum", true},
		{"replace A with B", false},
	} {
		t.Run(tc.name, func(t *testing.T) { checkPositionGrowth(t, tc.keepA) })
	}
}

// checkPositionGrowth holds the original publication across one topology change.
func checkPositionGrowth(t *testing.T, keepA bool) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     1,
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
	topology, err := agent.Attach(instance, "topology", 16<<20)
	require.NoError(t, err)
	dataplane.WireChain(t, "a", "count", []cpconfig.ChainModuleConfig{{Type: "l3b", Name: "test"}})
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "b"}, {Name: "out"},
	}, delivery))
	output := []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}
	dataplane.UpdatePlainDevices(t, topology,
		cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "a", Weight: 1}}, Output: output},
		cpconfig.DeviceConfig{Name: "port1", Input: []cpconfig.DevicePipelineConfig{{Name: "b", Weight: 1}}, Output: output},
	)
	old, err := instance.Pin()
	require.NoError(t, err)
	defer old.Release()
	positions, known := cpconfig.ModulePositions(old, "l3b", "test")
	require.True(t, known)
	require.Len(t, positions, 1)
	require.Equal(t, "a", positions[0].Pipeline)
	first := cpconfig.LookupModuleStorage(old.Gen.ConfigGenEctxs.Get().Get(), positions[0])
	require.NotNil(t, first)
	oldEpoch := first.PositionEpoch
	require.NotZero(t, oldEpoch)
	storage := first.Storage.Get()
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
	// Model 256-byte drops except one of 255 bytes. Neither reason is full.
	const packets uint64 = 1 << 55
	const half uint64 = packets * 256
	seed("rx", 2*packets, math.MaxUint64)
	seed("drop", 2*packets, math.MaxUint64)
	seed("no_match", packets, half)
	seed("unsupported_protocol", packets, half-1)
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	length := uint64(len(frame))
	read := func(retained bool, sent uint64) *pb.PublicationStatusPage {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, created.Accepted.Incarnation, page.Object.Incarnation)
		require.Equal(t, created.Accepted.Token, page.AcceptedToken)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.Adoption)
		require.Len(t, page.Groups, 2)
		totals := [2]uint64{sent, sent * length}
		misses := totals
		var unsupported [2]uint64
		if retained {
			misses = [2]uint64{packets + sent, half + sent*length}
			unsupported = [2]uint64{packets, half - 1}
			if sent == 0 {
				totals = [2]uint64{2 * packets, math.MaxUint64}
			}
		}
		for idx, expected := range []map[string][2]uint64{
			{"rx": totals, "drop": totals, "tx": {}},
			{"no_match": misses, "unsupported_protocol": unsupported},
		} {
			group := page.Groups[idx]
			require.Equal(t, []string{"module", "module:reasons"}[idx], string(group.SemanticId))
			require.Equal(t, page.TargetPublication, group.Provenance)
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability, "%v", group)
			require.NotEmpty(t, group.AccumulationId)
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
	before := read(true, 0)
	change := []cpconfig.PipelineConfig{{Name: "b", Functions: []string{"count"}}}
	if !keepA {
		change = append(change, cpconfig.PipelineConfig{Name: "a"})
	}
	require.NoError(t, cpconfig.UpdatePipelines(instance, change, delivery))
	installed := read(keepA, 0)
	require.NotEqual(t, before.TargetPublication, installed.TargetPublication)
	for idx := range before.Groups {
		require.NotEqual(t, before.Groups[idx].AccumulationId, installed.Groups[idx].AccumulationId)
	}
	current, err := instance.Pin()
	require.NoError(t, err)
	defer current.Release()
	positions, known = cpconfig.ModulePositions(current, "l3b", "test")
	require.True(t, known)
	paths := []string{}
	for _, position := range positions {
		paths = append(paths, position.Pipeline)
		item := cpconfig.LookupModuleStorage(current.Gen.ConfigGenEctxs.Get().Get(), position)
		require.NotNil(t, item)
		require.NotEqual(t, oldEpoch, item.PositionEpoch)
	}
	devices := []uint16{1, 1}
	if keepA {
		require.ElementsMatch(t, []string{"a", "b"}, paths)
		devices[1] = 0
	} else {
		require.Equal(t, []string{"b"}, paths)
	}
	var period []byte
	for idx, device := range devices {
		result, err := dataplane.Round(0, device, frame)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{frame}, result.Drop)
		page := read(keepA, uint64(idx+1))
		require.Equal(t, installed.TargetPublication, page.TargetPublication)
		require.Equal(t, installed.Groups[1].AccumulationId, page.Groups[1].AccumulationId)
		if idx == 0 {
			period = page.Groups[0].AccumulationId
			require.NotEqual(t, before.Groups[0].AccumulationId, period)
			if keepA {
				require.NotEqual(t, installed.Groups[0].AccumulationId, period)
			} else {
				require.Equal(t, installed.Groups[0].AccumulationId, period)
			}
		} else {
			require.Equal(t, period, page.Groups[0].AccumulationId)
		}
	}
	require.Equal(t, oldEpoch, first.PositionEpoch)
	require.Equal(t, uint64(1), first.PositionCount)
}
