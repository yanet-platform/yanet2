//go:build linux && (amd64 || arm64)

package fwstatemapshm_test

import (
	"net"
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
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// stateDataplane is a one-worker dataplane whose port0 input runs the ACL
// config acl0 and then the fwstate config fw0, both linking the Go-built
// IPv4 map fw4, all published by the agent "owner".
type stateDataplane struct {
	*nativetest.Dataplane
	fwMap *fwstatemapshm.Map
	start time.Time
}

// host returns the /32 network of an IPv4 address.
func host(address string) []xnetip.Contiguous[xnetip.Network4] {
	return []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(address + "/32")}
}

// newStateDataplane returns a state dataplane whose acl0 creates state for
// UDP from 10.0.0.1 to 10.0.0.2 and checks state for UDP back, denying
// what it finds none for.
func newStateDataplane(t *testing.T) *stateDataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{"acl", "fwstate"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6"},
	})
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	owner, err := agent.Attach(instance, "owner", uint64(32*datasize.MB))
	require.NoError(t, err)
	memory := &stateDataplane{Dataplane: dataplane, start: time.Unix(1000, 0)}
	require.NoError(t, dataplane.SetTime(memory.start))

	memory.fwMap, err = fwstatemapshm.NewMap(owner, "fw4", fwstatemapshm.KindV4, fwstatemapshm.Config{IndexSize: 1024, ExtraBucketCount: 64, WorkerCount: 1})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{memory.fwMap.Object()}, deliver))
	udp := filter.ProtoRanges{filter.NewProtoRange(uint8(layers.IPProtocolUDP), filter.AnySubtype())}
	anyPorts := filter.PortRanges{{From: 0, To: 65535}}
	acl, err := aclshm.NewConfig(owner, "acl0", []aclshm.ACLRule{
		{
			Kind:       aclshm.RuleKindL4,
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Actions:    []aclshm.ACLAction{{Kind: aclshm.ActionCreateState}, {Kind: aclshm.ActionAllow}},
			Src4s:      host("10.0.0.1"), Dst4s: host("10.0.0.2"), ProtoRanges: udp,
			SrcPortRanges: anyPorts, DstPortRanges: anyPorts,
		},
		{
			Kind:       aclshm.RuleKindL4,
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Actions:    []aclshm.ACLAction{{Kind: aclshm.ActionCheckState}, {Kind: aclshm.ActionDeny}},
			Src4s:      host("10.0.0.2"), Dst4s: host("10.0.0.1"), ProtoRanges: udp,
			SrcPortRanges: anyPorts, DstPortRanges: anyPorts,
		},
	}, "fw4", "")
	require.NoError(t, err)
	fw0, err := fwstateshm.NewModule(owner, "fw0", nil, "fw4", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{acl, fw0}, deliver))
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "state",
		Chains: []cpconfig.FunctionChainConfig{{Chain: cpconfig.ChainConfig{Name: "state", Modules: []cpconfig.ChainModuleConfig{
			{Type: "acl", Name: "acl0"}, {Type: "fwstate", Name: "fw0"},
		}}, Weight: 1}},
	}}, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "state", Functions: []string{"state"}}}, deliver))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "state", Weight: 1}}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver))
	return memory
}

// round runs a UDP datagram between the addresses and ports through
// port0 at the given time after the start.
func (m *stateDataplane) round(t *testing.T, after time.Duration, src string, srcPort uint16, dst string, dstPort uint16) {
	t.Helper()
	require.NoError(t, m.SetTime(m.start.Add(after)))
	ip := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP(src), DstIP: net.ParseIP(dst)}
	udp := &layers.UDP{SrcPort: layers.UDPPort(srcPort), DstPort: layers.UDPPort(dstPort)}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	ethernet := &layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeIPv4}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, ethernet, ip, udp, gopacket.Payload("data")))
	_, err := m.Round(0, 0, buffer.Bytes())
	require.NoError(t, err)
}

// aclCount returns what acl0 counted under the counter's name.
func (m *stateDataplane) aclCount(t *testing.T, name string) uint64 {
	t.Helper()
	pinned, err := m.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	groups, err := pinned.Counters([]zone.CounterTag{{Key: "module_name", Value: "acl0"}})
	require.NoError(t, err)
	total := uint64(0)
	for _, group := range groups {
		for _, counter := range group.Counters {
			if counter.Name == name {
				for _, values := range counter.Values {
					total += values[0]
				}
			}
		}
	}
	return total
}

// barrier republishes the map, so every worker runs a generation after
// what came before.
func (m *stateDataplane) barrier(t *testing.T) {
	t.Helper()
	require.NoError(t, cpconfig.UpdateObjects(m.Instance(), []*layout.CpObject{m.fwMap.Object()}, cpconfig.WithDelivery(m.Deliver)))
}

// Test_Map_ServesStateAcrossLayers verifies that ACL finds the state it
// created in a Go-built map: in the layer it was created in, behind a
// newer layer inserted later, and in the newer layer once a refresh moved
// it there and the older layer was reclaimed.
func Test_Map_ServesStateAcrossLayers(t *testing.T) {
	dataplane := newStateDataplane(t)
	reverse := func(after time.Duration) {
		dataplane.round(t, after, "10.0.0.2", 53, "10.0.0.1", 1000)
	}

	reverse(0)
	require.Equal(t, uint64(1), dataplane.aclCount(t, "acl_action_check_miss"), "no state before one is created")

	dataplane.round(t, time.Second, "10.0.0.1", 1000, "10.0.0.2", 53)
	reverse(2 * time.Second)
	require.Equal(t, uint64(1), dataplane.aclCount(t, "acl_action_check_pass"))

	require.NoError(t, dataplane.fwMap.InsertLayer(1024, 64, 1))
	dataplane.barrier(t)
	reverse(3 * time.Second)
	require.Equal(t, uint64(2), dataplane.aclCount(t, "acl_action_check_pass"), "the state is found behind the new layer")

	dataplane.round(t, 10*time.Second, "10.0.0.1", 1000, "10.0.0.2", 53)
	expired := uint64(dataplane.start.Add(31 * time.Second).UnixNano())
	require.True(t, dataplane.fwMap.HasReclaimable(expired))
	dataplane.barrier(t)
	dataplane.fwMap.UnlinkStaleLayers(expired)
	dataplane.barrier(t)
	dataplane.fwMap.FreeStaleLayers()
	require.Equal(t, uint32(1), dataplane.fwMap.Stats().LayerCount)

	reverse(31 * time.Second)
	require.Equal(t, uint64(3), dataplane.aclCount(t, "acl_action_check_pass"), "the refreshed state is found in the new layer")
	require.Equal(t, uint64(1), dataplane.aclCount(t, "acl_action_check_miss"))
}
