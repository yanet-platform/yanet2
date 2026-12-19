//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
)

// Test_L3BModule_EchoCounterPeriod verifies that removing a contributor
// cannot revive a surviving VIP cell from a closed accumulation period.
func Test_L3BModule_EchoCounterPeriod(t *testing.T) {
	for removed, name := range []string{"remove first", "remove last"} {
		t.Run(name, func(t *testing.T) {
			t.Run("trigger on removed path", func(t *testing.T) { checkEchoPeriod(t, removed, false) })
			t.Run("trigger on surviving path", func(t *testing.T) { checkEchoPeriod(t, removed, true) })
		})
	}
}

func checkEchoPeriod(t *testing.T, removed int, triggerOnSurvivor bool) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     1,
		CPMemory:    128 << 20,
		Devices:     []string{"port0", "port1"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b", "forward"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	module, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{ref}}},
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	// Each input pipeline reaches the same function through a distinct device.
	nativePipeline(t, dataplane)
	topology, err := agent.Attach(instance, "extra-path", 16<<20)
	require.NoError(t, err)
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "a", Functions: []string{"test"}}))
	dataplane.UpdatePlainDevices(t, topology, cpconfig.DeviceConfig{
		Name:   "port1",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "a", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	})
	old, err := instance.Pin()
	require.NoError(t, err)
	defer old.Release()
	positions, known := cpconfig.ModulePositions(old, "l3b", "test")
	require.True(t, known)
	require.Len(t, positions, 2)
	// Keep the published order. The first contributor can disappear on either port.
	require.ElementsMatch(t, []string{"port0", "port1"}, []string{positions[0].Device, positions[1].Device})
	departing, survivor := positions[removed], positions[1-removed]
	require.NotEqual(t, departing.Pipeline, survivor.Pipeline)
	devices := map[string]uint16{"port0": 0, "port1": 1}
	survivorDevice := devices[survivor.Device]
	triggerDevice := devices[departing.Device]
	var survivingReplies uint64
	if triggerOnSurvivor {
		triggerDevice = survivorDevice
		survivingReplies = 1
	}
	t.Logf("removed=%s survivor=%s trigger=%d", departing.Device, survivor.Device, triggerDevice)
	item := cpconfig.LookupModuleStorage(old.Gen.ConfigGenEctxs.Get().Get(), survivor)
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
		cell := (*[2]uint64)(unsafe.Pointer(handles[index].Get()))
		require.NotNil(t, cell)
		require.Zero(t, *cell)
		atomic.StoreUint64(&cell[0], packets)
		atomic.StoreUint64(&cell[1], bytes)
	}
	// Replies were 256 bytes except one of 195. One extra miss makes input
	// reach the byte limit one frame before the VIP reply count does.
	const replies uint64 = 1 << 56
	seed("rx", replies+1, math.MaxUint64)
	seed("tx", replies, math.MaxUint64-60)
	seed("drop", 1, 60)
	seed("no_match", 1, 60)
	seed("echo_replied", replies, math.MaxUint64-60)
	seed(l3bshm.EchoCounter(service.Key.Vip), replies, math.MaxUint64-60)
	frame := nativeFrame(t, false, layers.IPProtocolICMPv4, "10.0.0.1", "192.0.2.20", 0, 0)
	require.Len(t, frame, 60)
	send := func(device uint16) {
		t.Helper()
		result, err := dataplane.Round(0, device, frame)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		require.Len(t, result.Output[0], 60)
		require.Zero(t, result.Output[0][34])
		require.Equal(t, service.Key.Vip, result.Output[0][26:30])
	}
	type pair = [2]uint64
	read := func(input, output, drops, echo pair) *pb.PublicationStatusPage {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, module.Accepted.Token, page.AcceptedToken)
		require.Equal(t, module.Accepted.Incarnation, page.Object.Incarnation)
		require.Len(t, page.Groups, 3)
		require.Equal(t, append([]byte("echo:"), 4, 192, 0, 2, 20), page.Groups[2].SemanticId)
		for idx, expected := range []map[string]pair{
			{"rx": input, "tx": output, "drop": drops},
			{"no_match": {1, 60}},
			{"replied": echo},
		} {
			group := page.Groups[idx]
			require.Equal(t, page.TargetPublication, group.Provenance)
			if !assert.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability, "%s", group.SemanticId) {
				require.Empty(t, group.Values)
				require.Empty(t, group.AccumulationId)
				continue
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
		return page
	}
	one := pair{1, 60}
	history := pair{replies, math.MaxUint64 - 60}
	before := read(pair{replies + 1, math.MaxUint64}, history, one, history)
	send(survivorDevice)
	maximum := read(one, one, pair{}, pair{replies + 1, math.MaxUint64})
	send(triggerDevice)
	restarted := read(pair{2, 120}, pair{2, 120}, pair{}, one)
	assert.NotEqual(t, before.Groups[0].AccumulationId, maximum.Groups[0].AccumulationId)
	assert.Equal(t, maximum.Groups[0].AccumulationId, restarted.Groups[0].AccumulationId)
	assert.Equal(t, before.Groups[2].AccumulationId, maximum.Groups[2].AccumulationId)
	assert.NotEqual(t, maximum.Groups[2].AccumulationId, restarted.Groups[2].AccumulationId)
	for _, page := range []*pb.PublicationStatusPage{maximum, restarted} {
		require.Equal(t, before.TargetPublication, page.TargetPublication)
		require.Equal(t, before.Groups[1].AccumulationId, page.Groups[1].AccumulationId)
	}

	// Only the survivor's replies from the current period may remain.
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: departing.Pipeline}))
	current, err := instance.Pin()
	require.NoError(t, err)
	defer current.Release()
	remaining, known := cpconfig.ModulePositions(current, "l3b", "test")
	require.True(t, known)
	require.Len(t, remaining, 1)
	require.Equal(t, survivor, remaining[0])
	frames := func(count uint64) pair { return pair{count, 60 * count} }
	totals := frames(1 + survivingReplies)
	shrunk := read(totals, totals, pair{}, frames(survivingReplies))
	require.NotEqual(t, restarted.TargetPublication, shrunk.TargetPublication)
	for idx, group := range shrunk.Groups {
		for _, prior := range []*pb.PublicationStatusPage{before, maximum, restarted} {
			assert.NotEqual(t, prior.Groups[idx].AccumulationId, group.AccumulationId)
		}
	}
	send(survivorDevice)
	totals = frames(2 + survivingReplies)
	continued := read(totals, totals, pair{}, frames(1+survivingReplies))
	require.Equal(t, shrunk.TargetPublication, continued.TargetPublication)
	for idx := range shrunk.Groups {
		assert.Equal(t, shrunk.Groups[idx].AccumulationId, continued.Groups[idx].AccumulationId)
	}
	require.Equal(t, uint64(2), item.PositionCount)
}
