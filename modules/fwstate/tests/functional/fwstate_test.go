package fwstate_test

import (
	"net"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	nativeagent "github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
	fwstate "github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// Memory sizes for the fwstate functional harness.
const (
	fwsCPSize  = 64 * datasize.MB
	fwsDPSize  = 4 * datasize.MB
	fwsMemSize = 16 * datasize.MB
)

// syncMulticastAddr is the IPv6 multicast destination configured on the fwstate module.
var syncMulticastAddr = net.IP{0xff, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01}

// syncPort is the UDP destination port for fwstate sync packets (host byte order).
const syncPort = 9999

// setupFWStateHarness builds a dataplane harness with the fwstate module,
// the fwstate-map object types, and a plain device, attaches a
// control-plane agent, and wires a minimal pipeline.
func setupFWStateHarness(t *testing.T) (*nativetest.Dataplane, *nativeagent.Agent) {
	t.Helper()

	cfg := nativetest.Config{
		CPMemory:    uint64(fwsCPSize),
		DPMemory:    uint64(fwsDPSize),
		Workers:     1,
		Devices:     []string{"port0"},
		Modules:     []string{"fwstate", "forward"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6"},
	}
	h := nativetest.NewDataplane(t, cfg)
	agent := h.AttachAgent(t, "fwstate-test", uint64(fwsMemSize))

	return h, agent
}

// fwstateTestSyncConfig enables synchronization with production timeouts.
func fwstateTestSyncConfig() fwstateshm.SyncConfig {
	return fwstateshm.SyncConfig{
		Endpoints: []fwstateshm.SyncEndpoint{{
			SrcAddr: [16]byte{0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1},
			DstAddr: [16]byte{
				0xff, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01,
			},
			Port: syncPort,
		}},
		Listeners: []fwstateshm.SyncListenEndpoint{{
			DstAddr: [16]byte{
				0xff, 0x02, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01,
			},
			Port: syncPort,
		}},
		TcpSynAck: uint64(120e9),
		TcpSyn:    uint64(120e9),
		TcpFin:    uint64(120e9),
		Tcp:       uint64(120e9),
		Udp:       uint64(30e9),
		Default:   uint64(16e9),
	}
}

// newPublishedFWStateMaps creates one v4 and one v6 fwstate-map object
// under name+"-v4"/name+"-v6", installs the first layer, and publishes
// both so fwstate module configs can link the names.
func newPublishedFWStateMaps(
	t *testing.T,
	h *nativetest.Dataplane,
	agent *nativeagent.Agent,
	name string,
	indexSize uint32,
) (v4, v6 *fwstatemapshm.Map) {
	t.Helper()

	newMap := func(kind fwstatemapshm.Kind) *fwstatemapshm.Map {
		t.Helper()

		objectName := name + "-" + kind.String()
		mapObject, err := fwstatemapshm.NewMap(agent, objectName, kind, fwstatemapshm.Config{IndexSize: indexSize, ExtraBucketCount: 64, WorkerCount: 1})
		require.NoError(t, err)
		require.NoError(t, cpconfig.UpdateObjects(agent.Instance, []*layout.CpObject{mapObject.Object()}, cpconfig.WithDelivery(h.Deliver)))
		t.Cleanup(func() { _ = mapObject.Free() })
		return mapObject
	}

	return newMap(fwstatemapshm.KindV4), newMap(fwstatemapshm.KindV6)
}

// publishFWStateModule builds a fwstate module config of the sync settings
// linked to the named maps and publishes it through the harness's
// workers.
func publishFWStateModule(
	t *testing.T,
	h *nativetest.Dataplane,
	agent *nativeagent.Agent,
	name string,
	syncConfig *fwstateshm.SyncConfig,
	fw4MapName, fw6MapName string,
) *layout.CpModule {
	t.Helper()

	module, err := fwstateshm.NewModule(agent, name, syncConfig, fw4MapName, fw6MapName)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(agent.Instance, []*layout.CpModule{module}, cpconfig.WithDelivery(h.Deliver)))
	return module
}

// configureFWState creates and publishes a fwstate module config linked,
// by name, to freshly published 1024-entry maps.
func configureFWState(t *testing.T, h *nativetest.Dataplane, agent *nativeagent.Agent, name string) {
	t.Helper()

	mapV4, mapV6 := newPublishedFWStateMaps(t, h, agent, name, 1024)

	syncConfig := fwstateTestSyncConfig()
	module := publishFWStateModule(t, h, agent, name, &syncConfig, mapV4.Name(), mapV6.Name())
	t.Cleanup(func() { _ = fwstateshm.FreeModule(module) })
}

// wireFWSPipeline wires chain[fwstate:name -> forward:sink] into a pipeline
// bound to port0.
//
// The input entry point is not allowed to transmit directly, so a catch-all
// forward rule with ModeOut routes packets that pass through fwstate to the
// device output stage, which counts as a reschedule.
func wireFWSPipeline(t *testing.T, h *nativetest.Dataplane, agent *nativeagent.Agent, name string) {
	t.Helper()

	sinkName := name + "-sink"
	forwardtest.PublishSink(t, h, agent, sinkName, forwardtest.IPRules("port0"))

	h.WireInput(t, agent, "port0", name, []cpconfig.ChainModuleConfig{
		{Type: "fwstate", Name: name},
		{Type: "forward", Name: sinkName},
	})
}

// buildSyncPacketLayers returns the gopacket layers for a fwstate sync packet:
// Ethernet (VLAN) -> 802.1Q (IPv6) -> IPv6 (UDP) -> UDP -> syncFrame payload.
//
// srcIP6 is the IPv6 source address. An all-zero source marks an internal
// originator. Any non-zero source is external.
func buildSyncPacketLayers(srcIP6 net.IP, syncFrame []byte) []gopacket.SerializableLayer {
	eth := &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		DstMAC:       net.HardwareAddr{0x33, 0x33, 0x00, 0x00, 0x00, 0x01}, // multicast
		EthernetType: layers.EthernetTypeDot1Q,
	}
	dot1q := &layers.Dot1Q{
		Type: layers.EthernetTypeIPv6,
	}
	ip6 := &layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolUDP,
		HopLimit:   64,
		SrcIP:      srcIP6,
		DstIP:      syncMulticastAddr,
	}
	udp := &layers.UDP{
		SrcPort: layers.UDPPort(12345),
		DstPort: layers.UDPPort(syncPort),
	}
	_ = udp.SetNetworkLayerForChecksum(ip6)
	payload := gopacket.Payload(syncFrame)
	return []gopacket.SerializableLayer{eth, dot1q, ip6, udp, payload}
}

// buildSyncFrame builds a 56-byte fw_state_sync_frame with the given addresses.
// addr_type=6 indicates an IPv6 state entry.
func buildSyncFrame(srcIP6, dstIP6 net.IP) []byte {
	// fw_state_sync_frame layout (56 bytes, packed):
	//   dst_ip      uint32  [0:4]
	//   src_ip      uint32  [4:8]
	//   dst_port    uint16  [8:10]
	//   src_port    uint16  [10:12]
	//   fib         uint8   [12]
	//   proto       uint8   [13]
	//   flags       uint8   [14]   (union, 1 byte)
	//   addr_type   uint8   [15]
	//   dst_ip6     [16]byte [16:32]
	//   src_ip6     [16]byte [32:48]
	//   flow_id6    uint32  [48:52]
	//   extra       uint32  [52:56]
	frame := make([]byte, 56)
	frame[13] = uint8(layers.IPProtocolUDP) // proto
	frame[15] = 6                           // addr_type = IPv6
	copy(frame[16:32], dstIP6.To16())
	copy(frame[32:48], srcIP6.To16())
	return frame
}

// Test_FWState_ExternalSyncLength verifies that the listener consumes a
// complete sync record and passes an incomplete record through unchanged.
func Test_FWState_ExternalSyncLength(t *testing.T) {
	externalSrc := net.IP{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01}
	syncFrame := buildSyncFrame(externalSrc, syncMulticastAddr)

	harness, agent := setupFWStateHarness(t)
	configureFWState(t, harness, agent, "test")
	wireFWSPipeline(t, harness, agent, "test")

	complete := xpacket.LayersToPacket(t, buildSyncPacketLayers(externalSrc, syncFrame)...).Data()
	short := xpacket.LayersToPacket(t, buildSyncPacketLayers(externalSrc, syncFrame[:len(syncFrame)-1])...).Data()
	result, err := harness.Round(0, 0, short, complete)
	require.NoError(t, err)
	require.Equal(t, [][]byte{short}, result.Output)
	require.Equal(t, [][]byte{complete}, result.Drop)
}

// Test_FWStateService_Metrics_LabelsCountersByPosition verifies that the
// fwstate metrics read a configuration's counters at the place the live
// topology runs it: the device, pipeline, function and chain the packet
// went through.
func Test_FWStateService_Metrics_LabelsCountersByPosition(t *testing.T) {
	externalSrc := net.IP{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01}
	h, agent := setupFWStateHarness(t)
	configureFWState(t, h, agent, "test")
	wireFWSPipeline(t, h, agent, "test")
	pkt := xpacket.LayersToPacket(t, buildSyncPacketLayers(externalSrc, buildSyncFrame(externalSrc, syncMulticastAddr))...)
	_, err := h.HandlePackets(pkt)
	require.NoError(t, err)

	metrics, err := fwstate.NewFWStateService(fwstate.NewBackend(agent)).Metrics()
	require.NoError(t, err)

	position := map[string]string{
		"config":   "test",
		"device":   "port0",
		"pipeline": "test",
		"function": "test",
		"chain":    "test_chain",
	}
	require.NotEmpty(t, metrics)
	for _, metric := range metrics {
		labels := map[string]string{}
		for _, label := range metric.GetLabels() {
			labels[label.GetName()] = label.GetValue()
		}
		for name, value := range position {
			require.Equal(t, value, labels[name], "label %q of %s", name, metric.GetName())
		}
	}
}
