//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_PositionCounterPeriod verifies that removing the second
// contributor cannot revive the first period, even across owner takeover.
func Test_L3BModule_PositionCounterPeriod(t *testing.T) {
	ctx := t.Context()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0", "port1"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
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
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "b"}))
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "out"}))
	output := []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}
	dataplane.UpdatePlainDevices(t, topology,
		cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "a", Weight: 1}}, Output: output},
		cpconfig.DeviceConfig{Name: "port1", Input: []cpconfig.DevicePipelineConfig{{Name: "b", Weight: 1}}, Output: output},
	)
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	send := func(device uint16) {
		t.Helper()
		result, err := dataplane.Round(0, device, frame)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{frame}, result.Drop)
	}
	read := func(packets uint64) *pb.PublicationStatusPage {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, created.Accepted.Incarnation, page.Object.Incarnation)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.Adoption)
		require.Len(t, page.Groups, 2)
		for idx, semantic := range []string{"module", "module:reasons"} {
			group := page.Groups[idx]
			require.Equal(t, semantic, string(group.SemanticId))
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.Equal(t, page.TargetPublication, group.Provenance)
			require.NotEmpty(t, group.AccumulationId)
			metrics := make(map[string]*pb.CounterValue)
			for _, value := range group.Values {
				metrics[value.Metric] = value
			}
			for _, metric := range [][]string{{"rx", "drop"}, {"no_match"}}[idx] {
				require.Contains(t, metrics, metric)
				require.Equal(t, &packets, metrics[metric].Packets, metric)
				require.Equal(t, new(packets*uint64(len(frame))), metrics[metric].Bytes, metric)
			}
		}
		return page
	}
	send(0)
	first := read(1)
	require.Equal(t, created.Accepted.Token, first.AcceptedToken)
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "b", Functions: []string{"count"}}))
	send(1)
	send(1)
	both := read(3)
	require.Equal(t, first.AcceptedToken, both.AcceptedToken)
	require.NotEqual(t, first.TargetPublication, both.TargetPublication)
	publisher = attach()
	recovered := read(3)
	require.NotEqual(t, both.AcceptedToken, recovered.AcceptedToken)
	require.Equal(t, both.TargetPublication, recovered.TargetPublication)
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "b"}))
	remaining := read(1)
	require.Equal(t, recovered.AcceptedToken, remaining.AcceptedToken)
	require.NotEqual(t, recovered.TargetPublication, remaining.TargetPublication)
	send(0)
	continued := read(2)
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
	require.Len(t, roots, 2)
	var lost *layout.CpCounterStorage
	for position := range generation.ModulePositions("l3b") {
		lost = cpconfig.LookupModuleStorage(roots[1].Get(), position)
	}
	require.NotNil(t, lost)
	lost.PositionEpoch = 0
	missing, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
	require.NoError(t, err)
	for _, group := range missing.Page.Groups {
		require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
		require.Empty(t, group.Values)
		require.Empty(t, group.AccumulationId)
	}
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	repaired := read(2)
	require.Zero(t, lost.PositionEpoch, "publication must not edit a pinned generation")
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	stable := read(2)
	for idx, group := range first.Groups {
		t.Run(string(group.SemanticId), func(t *testing.T) {
			require.NotEqual(t, group.AccumulationId, both.Groups[idx].AccumulationId)
			require.Equal(t, both.Groups[idx].AccumulationId, recovered.Groups[idx].AccumulationId)
			require.NotEqual(t, recovered.Groups[idx].AccumulationId, remaining.Groups[idx].AccumulationId)
			require.Equal(t, remaining.Groups[idx].AccumulationId, continued.Groups[idx].AccumulationId)
			require.NotEqual(t, group.AccumulationId, remaining.Groups[idx].AccumulationId, "return to A reused its first period")
			require.NotEqual(t, continued.Groups[idx].AccumulationId, repaired.Groups[idx].AccumulationId)
			require.Equal(t, repaired.Groups[idx].AccumulationId, stable.Groups[idx].AccumulationId)
		})
	}
}
