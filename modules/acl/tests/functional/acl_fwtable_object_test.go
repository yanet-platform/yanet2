package acl_test

import (
	"encoding/binary"
	"github.com/yanet-platform/xnetip"
	"net"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// setupACLFWTableHarness builds a harness with the fwstate-map object
// types registered so acl configs can link them by name.
func setupACLFWTableHarness(tb testing.TB) (*dataplaneut.Harness, *ffi.Agent, acl.Backend) {
	return setupACLFWTableHarnessSized(tb, aclMemSize)
}

// setupACLFWTableHarnessSized is the fwtable harness with an explicit
// agent memory budget, for scenarios holding several ACL module configs
// alive at once. The control-plane zone grows to match, because the
// agent arena is carved out of it.
func setupACLFWTableHarnessSized(
	tb testing.TB, agentMemory datasize.ByteSize,
) (*dataplaneut.Harness, *ffi.Agent, acl.Backend) {
	tb.Helper()

	cpMemory := aclCPSize
	if agentMemory > aclMemSize {
		cpMemory = agentMemory * 4
	}

	cfg := dataplaneut.Config{
		CPMemory:      uint64(cpMemory),
		DPMemory:      uint64(aclDPSize),
		WorkerCount:   1,
		Devices:       []string{"port0", "port1"},
		Modules:       []string{"acl", "forward", "fwstate"},
		DevicesToLoad: []string{"plain"},
		ObjectsToLoad: []string{"fwstate_map_v4", "fwstate_map_v6"},
	}
	h, err := dataplaneut.NewHarness(cfg)
	require.NoError(tb, err)
	tb.Cleanup(h.Free)

	shm := h.SharedMemory()
	agent, err := shm.AgentAttach("acl-fwtable-test", 0, agentMemory)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = agent.CleanUp() })

	backend := newBackend(tb, h, agent)
	return h, agent, backend
}

// seedV4State gives the IPv4 map of the name a live external state for
// the direction srcIP:srcPort to dstIP:dstPort, of the TTL from the
// harness's current time, through fwstate's sync path.
//
// A fwstate config linking the map, with the TTL as its UDP timeout,
// receives a sync frame of the state on port1 in one harness round, as a
// peer's sync would arrive; the state is external and counts one forward
// packet.
func seedV4State(
	t *testing.T,
	h *dataplaneut.Harness,
	agent *ffi.Agent,
	mapName string,
	ttl uint64,
	srcIP net.IP,
	srcPort uint16,
	dstIP net.IP,
	dstPort uint16,
) {
	t.Helper()

	listener := fwstateshm.SyncListenEndpoint{DstAddr: [16]byte(net.ParseIP("ff02::1").To16()), Port: 9999}
	syncConfig := fwstateshm.DefaultSyncConfig()
	syncConfig.Udp = ttl
	syncConfig.Listeners = []fwstateshm.SyncListenEndpoint{listener}
	publishFWStateConfig(t, h, agent, "seed", &syncConfig, mapName, "")
	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: "seed",
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain:  ffi.ChainConfig{Name: "seed_chain", Modules: []ffi.ChainModuleConfig{{Type: "fwstate", Name: "seed"}}},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "seed", Functions: []string{"seed"}}))
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:  "port1",
		Input: []cpconfig.DevicePipelineConfig{{Name: "seed", Weight: 1}},
	})

	frame := make([]byte, fwstatemapshm.SyncFrameSize)
	copy(frame[0:4], dstIP.To4())
	copy(frame[4:8], srcIP.To4())
	binary.NativeEndian.PutUint16(frame[8:10], dstPort)
	binary.NativeEndian.PutUint16(frame[10:12], srcPort)
	frame[13] = uint8(layers.IPProtocolUDP)
	frame[15] = 4
	ip6 := &layers.IPv6{
		Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolUDP,
		SrcIP: net.ParseIP("fd00::99"), DstIP: listener.DstAddr[:],
	}
	udp := &layers.UDP{SrcPort: 9999, DstPort: layers.UDPPort(listener.Port)}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip6))
	packet := xpacket.LayersToPacket(t,
		&layers.Ethernet{SrcMAC: net.HardwareAddr{0x02, 0, 0, 0, 0, 9}, DstMAC: net.HardwareAddr{0x33, 0x33, 0, 0, 0, 1}, EthernetType: layers.EthernetTypeDot1Q},
		&layers.Dot1Q{Type: layers.EthernetTypeIPv6},
		ip6, udp, gopacket.Payload(frame),
	)
	result, err := h.HandleFramesOnDevice(0, 1, packet.Data())
	require.NoError(t, err)
	require.Len(t, result.Drop, 1, "fwstate must consume the sync frame")
	requireModuleCounterPackets(t, h, dataplaneut.CounterPath{
		Device: "port1", Pipeline: "seed", Function: "seed", Chain: "seed_chain", ModuleType: "fwstate", ModuleName: "seed",
	}, "fwstate_sync_v4_inserted", 1)
}

// checkStateDeny4Rule builds a rule that allows a packet only when its
// reverse direction has state in the linked fwtable.
func checkStateDeny4Rule() aclshm.ACLRule {
	return aclshm.ACLRule{
		Actions: []aclshm.ACLAction{
			{Kind: aclshm.ActionCheckState},
			{Kind: aclshm.ActionDeny},
		},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges:   udpProto,
		Fragment:      filter.FragmentAny,
	}
}

// TestACL_FWTableObjectStateLookup verifies that an ACL config linking
// fwstate-map objects resolves their fwtables and answers CHECK_STATE
// from them: a packet whose reverse direction has state passes, an
// unrelated packet is denied.
func TestACL_FWTableObjectStateLookup(t *testing.T) {
	h, agent, backend := setupACLFWTableHarness(t)

	map4 := publishFWStateMap(t, h, agent, "obj4", fwstatemapshm.KindV4, fwstatemapshm.Config{IndexSize: 1024, WorkerCount: 1})

	publishFWStateMap(t, h, agent, "obj6", fwstatemapshm.KindV6, fwstatemapshm.Config{IndexSize: 1024, WorkerCount: 1})

	handle, err := backend.NewModule(
		"acl0", []aclshm.ACLRule{checkStateDeny4Rule()}, "obj4", "obj6",
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })
	require.NoError(t, backend.UpdateModule(handle))

	wireACLPipeline(t, h, agent, "port0", "acl0")

	now := time.Now()
	h.SetCurrentTime(now)
	const ttl = 60 * uint64(time.Second)

	srcIP := net.ParseIP("192.0.2.1")
	dstIP := net.ParseIP("10.0.0.1")
	// CHECK_STATE looks up the reverse of the packet's tuple, so the
	// state entry is seeded for the opposite direction.
	seedV4State(t, h, agent, map4.Name(), ttl, dstIP, 80, srcIP, 12345)

	eth := layers.Ethernet{
		EthernetType: layers.EthernetTypeIPv4,
		SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 1},
		DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 2},
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    srcIP,
		DstIP:    dstIP,
	}
	udp := layers.UDP{SrcPort: 12345, DstPort: 80}
	udp.SetNetworkLayerForChecksum(&ip4)
	stateful := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

	result, err := h.HandlePackets(stateful)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "packet with matching state must be allowed")
	require.Empty(t, result.Drop)
	requireModuleCounterPackets(t, h, aclCounterPath("port0", "acl0"), "acl_action_check_pass", 1)

	udpMiss := layers.UDP{SrcPort: 12345, DstPort: 81}
	udpMiss.SetNetworkLayerForChecksum(&ip4)
	stateless := xpacket.LayersToPacket(t, &eth, &ip4, &udpMiss)

	result, err = h.HandlePackets(stateless)
	require.NoError(t, err)
	require.Len(t, result.Drop, 1, "packet without matching state must be denied")
	require.Empty(t, result.Output)
	requireModuleCounterPackets(t, h, aclCounterPath("port0", "acl0"), "acl_action_check_miss", 1)
}

// Test_ACL_FWTableObject_FragmentStateLookupMiss verifies that a
// non-initial fragment cannot pass CHECK_STATE by carrying the real
// transport ports as payload bytes: the unavailable-transport tag keeps
// the state key from being derived, so the fragment is denied even when
// its payload ports equal the ports of a seeded state, while the
// unfragmented twin with the same ports is allowed.
func Test_ACL_FWTableObject_FragmentStateLookupMiss(t *testing.T) {
	h, agent, backend := setupACLFWTableHarness(t)

	map4 := publishFWStateMap(t, h, agent, "obj4", fwstatemapshm.KindV4, fwstatemapshm.Config{IndexSize: 1024, WorkerCount: 1})

	publishFWStateMap(t, h, agent, "obj6", fwstatemapshm.KindV6, fwstatemapshm.Config{IndexSize: 1024, WorkerCount: 1})

	handle, err := backend.NewModule(
		"acl0", []aclshm.ACLRule{checkStateDeny4Rule()}, "obj4", "obj6",
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })
	require.NoError(t, backend.UpdateModule(handle))

	wireACLPipeline(t, h, agent, "port0", "acl0")

	now := time.Now()
	h.SetCurrentTime(now)
	const ttl = 60 * uint64(time.Second)

	srcIP := net.ParseIP("192.0.2.1")
	dstIP := net.ParseIP("10.0.0.1")
	// CHECK_STATE looks up the reverse of the packet's tuple, so the
	// state entry is seeded for the opposite direction.
	seedV4State(t, h, agent, map4.Name(), ttl, dstIP, 80, srcIP, 12345)

	// Control: the unfragmented packet with the real header passes.
	eth := layers.Ethernet{
		EthernetType: layers.EthernetTypeIPv4,
		SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 1},
		DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 2},
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    srcIP,
		DstIP:    dstIP,
	}
	udp := layers.UDP{SrcPort: 12345, DstPort: 80}
	udp.SetNetworkLayerForChecksum(&ip4)
	stateful := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

	result, err := h.HandlePackets(stateful)
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"the unfragmented packet must pass the state check")
	requireModuleCounterPackets(
		t, h, aclCounterPath("port0", "acl0"), "acl_action_check_pass", 1,
	)

	// The fragment carries the same ports as payload bytes, ordered so the
	// unguarded state-key derivation would swap them into the seeded
	// tuple: a pass here would prove payload reached the state lookup.
	fragment := rawIPv4Frame(false, false, 1, layers.IPProtocolUDP,
		[]byte{0x30, 0x39, 0x00, 0x50})

	fragmentResult, err := h.HandleSegmentedPackets([][]byte{fragment})
	require.NoError(t, err)
	require.Len(t, fragmentResult.Drop, 1,
		"a fragment must miss the state check and be denied")
	require.Empty(t, fragmentResult.Output)
	requireModuleCounterPackets(
		t, h, aclCounterPath("port0", "acl0"), "acl_action_check_miss", 1,
	)
}

// TestACL_FWTableObjectFallbackWithoutNames verifies that a config with no
// map-object names keeps the pre-object behavior: CHECK_STATE finds no
// state anywhere and the packet is denied.
func TestACL_FWTableObjectFallbackWithoutNames(t *testing.T) {
	h, agent, backend := setupACLFWTableHarness(t)

	handle, err := backend.NewModule(
		"acl0", []aclshm.ACLRule{checkStateDeny4Rule()}, "", "",
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })
	require.NoError(t, backend.UpdateModule(handle))

	wireACLPipeline(t, h, agent, "port0", "acl0")

	eth := layers.Ethernet{
		EthernetType: layers.EthernetTypeIPv4,
		SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 1},
		DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 2},
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	udp := layers.UDP{SrcPort: 12345, DstPort: 80}
	udp.SetNetworkLayerForChecksum(&ip4)
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Drop, 1, "state check without any state source must miss and deny")
	require.Empty(t, result.Output)
	requireModuleCounterPackets(t, h, aclCounterPath("port0", "acl0"), "acl_action_check_miss", 1)
}

// TestACL_FWTableObjectUnknownNameRejected verifies that publishing a
// config whose map-object link names no published object fails the
// publish itself with the linked-object error naming the missing object,
// instead of silently resolving a NULL table.
func TestACL_FWTableObjectUnknownNameRejected(t *testing.T) {
	_, _, backend := setupACLFWTableHarness(t)

	handle, err := backend.NewModule(
		"acl0", []aclshm.ACLRule{checkStateDeny4Rule()}, "no-such-map", "",
	)
	require.NoError(t, err, "construction only declares the link and must succeed")
	t.Cleanup(func() { _ = handle.Free() })

	err = backend.UpdateModule(handle)
	require.Error(t, err, "publishing a config that links an unknown object must fail")
	require.Contains(t, err.Error(), "linked object")
	require.Contains(t, err.Error(), "no-such-map")
}

// TestACL_FWTableObjectDeleteRefusedWhileLinked verifies that deleting a
// published map object is refused while a published module config links
// it, and that republishing the module without the link unpins the
// object so the deletion then succeeds.
func TestACL_FWTableObjectDeleteRefusedWhileLinked(t *testing.T) {
	// The scenario holds two ACL configs alive at once (the linked one
	// stays referenced by its published generation), so the agent needs
	// a doubled memory budget.
	h, agent, backend := setupACLFWTableHarnessSized(t, aclMemSize*2)

	publishFWStateMap(t, h, agent, "obj4", fwstatemapshm.KindV4, fwstatemapshm.Config{IndexSize: 1024, WorkerCount: 1})

	publishFWStateMap(t, h, agent, "obj6", fwstatemapshm.KindV6, fwstatemapshm.Config{IndexSize: 1024, WorkerCount: 1})

	handle, err := backend.NewModule(
		"acl0", []aclshm.ACLRule{checkStateDeny4Rule()}, "obj4", "obj6",
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })
	require.NoError(t, backend.UpdateModule(handle))

	wireACLPipeline(t, h, agent, "port0", "acl0")

	native := h.NativeAgent(t, agent)
	deliver := cpconfig.WithDelivery(h.NativeDelivery(t))
	err = cpconfig.DeleteObject(native.Instance, fwstatemapshm.KindV4.ObjectType(), "obj4", deliver)
	require.ErrorIs(t, err, cpconfig.ErrObjectLinked, "deleting a map a published module links must be refused")

	unlinked, err := backend.NewModule(
		"acl0", []aclshm.ACLRule{checkStateDeny4Rule()}, "", "",
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unlinked.Free() })
	require.NoError(t, backend.UpdateModule(unlinked))
	handle.Free()

	require.NoError(t, cpconfig.DeleteObject(native.Instance, fwstatemapshm.KindV4.ObjectType(), "obj4", deliver))
}

// Test_ACL_FWTableObject_FollowsMapReplacedByAnotherAgent verifies that an
// ACL configuration linking a fwstate map another agent published answers
// CHECK_STATE from the map that agent publishes under the same name in its
// place, and that the replaced map is freed once no generation holds it.
//
// The second agent stands for the fwstate service, which creates and
// replaces the maps the ACL configurations link by name.
func Test_ACL_FWTableObject_FollowsMapReplacedByAnotherAgent(t *testing.T) {
	h, agent, backend := setupACLFWTableHarness(t)

	// The fwstate agent holds two small maps at most, so a quarter of the
	// ACL agent's arena leaves the control-plane zone room for both
	// arenas.
	fwstateAgent, err := h.SharedMemory().AgentAttach("fwstate", 0, aclMemSize/4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = fwstateAgent.CleanUp() })

	publishMap := func() *fwstatemapshm.Map {
		t.Helper()
		return publishFWStateMap(t, h, fwstateAgent, "obj4", fwstatemapshm.KindV4, fwstatemapshm.Config{IndexSize: 1024, WorkerCount: 1})
	}
	original := publishMap()

	handle, err := backend.NewModule(
		"acl0", []aclshm.ACLRule{checkStateDeny4Rule()}, "obj4", "",
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })
	require.NoError(t, backend.UpdateModule(handle))

	wireACLPipeline(t, h, agent, "port0", "acl0")

	require.ErrorIs(t, original.Free(), cpconfig.ErrStillReferenced,
		"the linked map must stay while the published generation holds it")

	replacement := publishMap()
	require.NoError(t, original.Free(),
		"the replaced map must be freed once no generation holds it")

	now := time.Now()
	h.SetCurrentTime(now)
	const ttl = 60 * uint64(time.Second)

	srcIP := net.ParseIP("192.0.2.1")
	dstIP := net.ParseIP("10.0.0.1")
	// CHECK_STATE looks up the reverse of the packet's tuple, so the
	// state entry is seeded for the opposite direction.
	seedV4State(t, h, agent, replacement.Name(), ttl, dstIP, 80, srcIP, 12345)

	eth := layers.Ethernet{
		EthernetType: layers.EthernetTypeIPv4,
		SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 1},
		DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 2},
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    srcIP,
		DstIP:    dstIP,
	}
	udp := layers.UDP{SrcPort: 12345, DstPort: 80}
	udp.SetNetworkLayerForChecksum(&ip4)
	stateful := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

	result, err := h.HandlePackets(stateful)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "state in the replacement map must let the packet pass")
	require.Empty(t, result.Drop)
	requireModuleCounterPackets(t, h, aclCounterPath("port0", "acl0"), "acl_action_check_pass", 1)
}
