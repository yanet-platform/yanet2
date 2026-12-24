//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_UnprovenCounterPeriod verifies that an already oversized
// aggregate cannot justify a reset on the next packet or publication.
func Test_L3BModule_UnprovenCounterPeriod(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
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
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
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
		Config: &pb.ModuleConfig{Name: "test", Services: checkedService(t, publisher, service.Parent, ref)},
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)

	// Inject a missing historical rollover. Each worker saw only 256-byte
	// drops. Each reason fits, but rx and drop already sum to 2^64 bytes.
	const packets uint64 = 1 << 55
	const bytes uint64 = packets * 256
	func() {
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		positions := generation.NamedModulePositions("l3b", "test")
		require.Len(t, positions, 1)
		roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
		require.Len(t, roots, 2)
		for idx, reason := range []string{"no_match", "unsupported_protocol"} {
			item := cpconfig.LookupModuleStorage(roots[idx].Get(), positions[0])
			require.NotNil(t, item)
			storage := item.Storage.Get()
			require.NotNil(t, storage)
			registry := storage.Registry.Get()
			require.NotNil(t, registry)
			handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
			for _, metric := range []string{"rx", "drop", reason} {
				index := cpconfig.LookupCounter(registry, metric)
				require.Less(t, index, registry.Count)
				require.EqualValues(t, 2, registry.Counter(index).Size)
				pair := (*[2]uint64)(unsafe.Pointer(handles[index].Get()))
				require.NotNil(t, pair)
				require.Zero(t, *pair)
				atomic.StoreUint64(&pair[0], packets)
				atomic.StoreUint64(&pair[1], bytes)
			}
		}
	}()
	echo := nativeFrame(t, false, layers.IPProtocolICMPv4, "10.0.0.1", "192.0.2.20", 0, 0)
	miss := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.21", 12345, 80)
	var periods [2][]byte
	read := func(replies, misses uint64) []byte {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, module.Accepted.Token, page.AcceptedToken)
		require.Equal(t, module.Accepted.Incarnation, page.Object.Incarnation)
		require.Len(t, page.Groups, 3)
		totals := page.Groups[0]
		require.Equal(t, "module", string(totals.SemanticId))
		require.Equal(t, page.TargetPublication, totals.Provenance)
		require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, totals.Availability)
		require.Empty(t, totals.Values)
		require.Empty(t, totals.AccumulationId)
		require.Equal(t, "module:reasons", string(page.Groups[1].SemanticId))
		require.Equal(t, append([]byte("echo:"), 4, 192, 0, 2, 20), page.Groups[2].SemanticId)
		for idx, expected := range []map[string][2]uint64{
			{"no_match": {packets + misses, bytes + misses*uint64(len(miss))}, "unsupported_protocol": {packets, bytes}},
			{"replied": {replies, replies * uint64(len(echo))}},
		} {
			group := page.Groups[idx+1]
			require.Equal(t, page.TargetPublication, group.Provenance)
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.NotEmpty(t, group.AccumulationId)
			if periods[idx] == nil {
				periods[idx] = group.AccumulationId
			}
			require.Equal(t, periods[idx], group.AccumulationId)
			for _, value := range group.Values {
				want := expected[value.Metric]
				require.Equal(t, &want[0], value.Packets, value.Metric)
				require.Equal(t, &want[1], value.Bytes, value.Metric)
				delete(expected, value.Metric)
			}
			require.Empty(t, expected)
		}
		return page.TargetPublication
	}
	before := read(0, 0)
	result, err := dataplane.Round(1, 0, echo)
	require.NoError(t, err)
	require.Empty(t, result.Drop)
	require.Len(t, result.Output, 1)
	require.Len(t, result.Output[0], len(echo))
	require.Zero(t, result.Output[0][34])
	require.Equal(t, service.Key.Vip, result.Output[0][26:30])
	require.Equal(t, before, read(1, 0))

	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "unrelated"}))
	after := read(1, 0)
	require.NotEqual(t, before, after)
	result, err = dataplane.Round(0, 0, miss)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{miss}, result.Drop)
	require.Equal(t, after, read(1, 1))
}
