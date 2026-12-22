//go:build linux && (amd64 || arm64)

package fwstateshm_test

import (
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm/fwstatemaptest"
)

// syncDataplane is a one-worker dataplane running the fwstate config fw0
// on port0's input, after the ACL config acl0 when one is given, with
// both fwstate maps fw4 and fw6 built and published by the agent "owner".
type syncDataplane struct {
	*nativetest.Dataplane
	owner *agent.Agent
	maps  [2]*fwstatemapshm.Map
	now   time.Time
}

// newSyncDataplane returns a sync dataplane whose fw0 holds the sync
// settings and whose chain runs an ACL config of the rules first unless
// there are none.
func newSyncDataplane(t *testing.T, sync *fwstateshm.SyncConfig, rules []aclshm.ACLRule) *syncDataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{"acl", "fwstate"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(32*datasize.MB))
	require.NoError(t, err)
	memory := &syncDataplane{Dataplane: dataplane, owner: owner, now: time.Unix(1000, 0)}
	require.NoError(t, dataplane.SetTime(memory.now))
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)

	for idx, kind := range []fwstatemapshm.Kind{fwstatemapshm.KindV4, fwstatemapshm.KindV6} {
		fwMap, err := fwstatemapshm.NewMap(owner, "fw"+[]string{"4", "6"}[idx], kind, fwstatemapshm.Config{IndexSize: 1024, ExtraBucketCount: 64, WorkerCount: 1})
		require.NoError(t, err)
		memory.maps[idx] = fwMap
	}
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{memory.maps[0].Object(), memory.maps[1].Object()}, deliver))

	chain := []cpconfig.ChainModuleConfig{{Type: "fwstate", Name: "fw0"}}
	modules := []*layout.CpModule{}
	if len(rules) > 0 {
		acl, err := aclshm.NewConfig(owner, "acl0", rules, "fw4", "fw6")
		require.NoError(t, err)
		modules = append(modules, acl)
		chain = append([]cpconfig.ChainModuleConfig{{Type: "acl", Name: "acl0"}}, chain...)
	}
	fw0, err := fwstateshm.NewModule(owner, "fw0", sync, "fw4", "fw6")
	require.NoError(t, err)
	modules = append(modules, fw0)
	require.NoError(t, cpconfig.UpdateModules(instance, modules, deliver))
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name:   "sync",
		Chains: []cpconfig.FunctionChainConfig{{Chain: cpconfig.ChainConfig{Name: "sync", Modules: chain}, Weight: 1}},
	}}, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "sync", Functions: []string{"sync"}}}, deliver))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "sync", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver))
	return memory
}

// moduleCounter returns what fw0 counted under the counter's name, summed
// over its values' first slot and the workers.
func (m *syncDataplane) moduleCounter(t *testing.T, name string) uint64 {
	t.Helper()
	pinned, err := m.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	total := uint64(0)
	for position := range pinned.ModulePositions("fwstate") {
		counters, err := pinned.ModuleCounters(position, []string{name})
		require.NoError(t, err)
		for _, counter := range counters {
			for _, values := range counter.Values {
				total += values[0]
			}
		}
	}
	return total
}

// serialize returns the bytes of the layers, with their lengths and
// checksums computed.
func serialize(t *testing.T, frame ...gopacket.SerializableLayer) []byte {
	t.Helper()
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, frame...))
	return buffer.Bytes()
}

// udp4Frame returns a UDP datagram from 10.0.0.1:1000 to 10.0.0.2:53.
func udp4Frame(t *testing.T) []byte {
	ip := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP("10.0.0.1"), DstIP: net.ParseIP("10.0.0.2")}
	udp := &layers.UDP{SrcPort: 1000, DstPort: 53}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	ethernet := &layers.Ethernet{
		SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2},
		EthernetType: layers.EthernetTypeIPv4,
	}
	return serialize(t, ethernet, ip, udp, gopacket.Payload("query"))
}

// syncPacket returns a sync packet of the frames to a listener's address
// and port, from fd00::99.
func syncPacket(t *testing.T, listener fwstateshm.SyncListenEndpoint, frames ...[]byte) []byte {
	ip := &layers.IPv6{
		Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolUDP,
		SrcIP: net.ParseIP("fd00::99"), DstIP: listener.DstAddr[:],
	}
	udp := &layers.UDP{SrcPort: 9999, DstPort: layers.UDPPort(listener.Port)}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	var payload []byte
	for _, frame := range frames {
		payload = append(payload, frame...)
	}
	return serialize(t,
		&layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 9}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeDot1Q},
		&layers.Dot1Q{VLANIdentifier: 1, Type: layers.EthernetTypeIPv6},
		ip, udp, gopacket.Payload(payload),
	)
}

// tcp4SyncFrame returns the sync frame of an IPv4 TCP state from
// 192.0.2.1:40000 to 192.0.2.2:80 carrying every flag bit of both
// directions.
func tcp4SyncFrame() []byte {
	frame := make([]byte, fwstatemapshm.SyncFrameSize)
	copy(frame[0:4], net.ParseIP("192.0.2.2").To4())
	copy(frame[4:8], net.ParseIP("192.0.2.1").To4())
	binary.NativeEndian.PutUint16(frame[8:10], 80)
	binary.NativeEndian.PutUint16(frame[10:12], 40000)
	frame[13] = uint8(layers.IPProtocolTCP)
	frame[14] = 0xff
	frame[15] = 4
	return frame
}

// listener is the sync listener of the tests' configurations.
var listener = fwstateshm.SyncListenEndpoint{DstAddr: netip.MustParseAddr("ff02::1").As16(), Port: 9999}

// Test_NewModule_EmitsSyncOverGoBuiltMaps verifies that a configuration
// Go built applies the state ACL stashed in a Go-built map and emits it to
// each of its endpoints, from the endpoint's source to its address and
// port, with the stashed frame as payload.
func Test_NewModule_EmitsSyncOverGoBuiltMaps(t *testing.T) {
	endpoints := []fwstateshm.SyncEndpoint{
		{SrcAddr: netip.MustParseAddr("fd00::1").As16(), DstAddr: netip.MustParseAddr("ff02::1").As16(), Port: 9999},
		{SrcAddr: netip.MustParseAddr("fd00::1").As16(), DstAddr: netip.MustParseAddr("2001:db8::3").As16(), Port: 10000},
	}
	sync := fwstateshm.DefaultSyncConfig()
	sync.Endpoints = endpoints
	any4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	dataplane := newSyncDataplane(t, &sync, []aclshm.ACLRule{{
		Kind:       aclshm.RuleKindL4,
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Actions:    []aclshm.ACLAction{{Kind: aclshm.ActionCreateState}, {Kind: aclshm.ActionAllow}},
		Src4s:      any4, Dst4s: any4,
		ProtoRanges:   filter.ProtoRanges{{From: 0, To: 0xffff}},
		SrcPortRanges: filter.PortRanges{{From: 0, To: 65535}},
		DstPortRanges: filter.PortRanges{{From: 0, To: 65535}},
	}})

	result, err := dataplane.Round(0, 0, udp4Frame(t))
	require.NoError(t, err)

	records, err := dataplane.maps[0].StashRecords(0)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, fwstatemapshm.StashRecordApplied, records[0].Status)
	var emitted []fwstateshm.SyncEndpoint
	for _, frame := range append(result.Output, result.Drop...) {
		packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
		ip, ok := packet.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
		if !ok {
			continue
		}
		udp := packet.Layer(layers.LayerTypeUDP).(*layers.UDP)
		require.Equal(t, records[0].Frame, []byte(udp.Payload))
		emitted = append(emitted, fwstateshm.SyncEndpoint{
			SrcAddr: [16]byte(ip.SrcIP.To16()), DstAddr: [16]byte(ip.DstIP.To16()), Port: uint16(udp.DstPort),
		})
	}
	require.ElementsMatch(t, endpoints, emitted)
	require.Equal(t, uint64(0), dataplane.moduleCounter(t, "fwstate_sync_alloc_failed"))

	state, err := fwstatemaptest.LookupState(dataplane.maps[0], fwstatemapshm.StateKey{
		Proto: uint32(layers.IPProtocolUDP), SrcPort: 1000, DstPort: 53,
		SrcAddr: []byte{10, 0, 0, 1}, DstAddr: []byte{10, 0, 0, 2},
	})
	require.NoError(t, err)
	require.True(t, state.Found)
	require.False(t, state.External)
}

// Test_NewModule_StoresExternalTTL verifies that the dataplane stores the
// TTL a Go-built configuration selects for an external state, with the
// external flag and every TCP flag bit set beside it, and that the cursor
// read reports that TTL and the expiry it implies exactly, the largest TTL
// included.
func Test_NewModule_StoresExternalTTL(t *testing.T) {
	cases := []struct {
		name string
		ttl  uint64
	}{
		{name: "ttl of distinct bytes", ttl: 0xa1b2c3d4e5f6},
		{name: "largest ttl", ttl: layout.FwstateTtl48Max},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ttl := tc.ttl
			sync := fwstateshm.DefaultSyncConfig()
			sync.Listeners = []fwstateshm.SyncListenEndpoint{listener}
			sync.TcpFin = ttl
			dataplane := newSyncDataplane(t, &sync, nil)

			_, err := dataplane.Round(0, 0, syncPacket(t, listener, tcp4SyncFrame()))
			require.NoError(t, err)

			require.Equal(t, uint64(1), dataplane.moduleCounter(t, "fwstate_sync_v4_inserted"))
			now := uint64(dataplane.now.UnixNano())
			entries, _, _, err := dataplane.maps[0].ReadForward(0, 0, true, now, 10)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			value := entries[0].Value
			require.True(t, value.External)
			require.Equal(t, uint32(0xff), value.Flags)
			require.Equal(t, ttl, value.LastTTL)
			require.Equal(t, now+ttl, value.ExpiresAt())
			state, err := fwstatemaptest.LookupState(dataplane.maps[0], entries[0].Key)
			require.NoError(t, err)
			require.Equal(t, now+ttl, state.Deadline)
		})
	}
}
