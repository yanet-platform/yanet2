//go:build linux && (amd64 || arm64)

package vlanshm_test

import (
	"bytes"
	"net"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// newDataplane returns a one-worker dataplane of the port port0 that loads
// the plain and vlan devices, with the agent "owner" attached and the
// empty pipelines "in" and "out" published.
func newDataplane(t *testing.T) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain", "vlan"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(4*datasize.MB))
	require.NoError(t, err)
	err = cpconfig.UpdatePipelines(
		dataplane.Instance(),
		[]cpconfig.PipelineConfig{{Name: "in"}, {Name: "out"}},
		cpconfig.WithDelivery(dataplane.Deliver),
	)
	require.NoError(t, err)
	return dataplane, owner
}

// publishVlan builds the vlan device of a name and vlan whose input runs
// the pipeline in and whose output runs out, and publishes it.
func publishVlan(t *testing.T, dataplane *nativetest.Dataplane, owner *agent.Agent, name string, vlan uint16) *layout.CpDevice {
	t.Helper()
	return publishVlanInto(t, dataplane, owner, name, vlan, "out")
}

// publishVlanInto builds the vlan device of a name and vlan whose input
// runs the pipeline in and whose output runs the given pipeline, and
// publishes it.
func publishVlanInto(t *testing.T, dataplane *nativetest.Dataplane, owner *agent.Agent, name string, vlan uint16, output string) *layout.CpDevice {
	t.Helper()
	device, err := vlanshm.NewDevice(owner, cpconfig.DeviceConfig{
		Name:   name,
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: output, Weight: 1}},
	}, vlan)
	require.NoError(t, err)
	err = cpconfig.UpdateDevices(dataplane.Instance(), []*layout.CpDevice{device}, cpconfig.WithDelivery(dataplane.Deliver))
	require.NoError(t, err)
	return device
}

// newVlanForwardingDataplane returns a one-worker dataplane of the port
// port0 that loads the plain and vlan devices and the forward module,
// with the agent "owner" attached, the empty pipelines "in" and
// "port-out" and the pipeline "by-rule" published.
//
// The pipeline "by-rule" holds the forward module of the given rules. A
// rule sends the packets it matches to the output of port0. Every other
// frame finishes the entry of the vlan device, which backs no port, and
// lands on the drop list, so the frames a stage puts out are the ones a
// rule matched.
func newVlanForwardingDataplane(t *testing.T, rules ...forwardshm.ForwardRule) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		Modules:     []string{"forward"},
		DeviceTypes: []string{"plain", "vlan"},
	})
	owner := dataplane.AttachAgent(t, "owner", uint64(16*datasize.MB))
	deliver := cpconfig.WithDelivery(dataplane.Deliver)

	_, err := forward.NewBackend(owner, deliver).Update(
		"router", forward.RuleSet{Compiled: rules},
	)
	require.NoError(t, err)

	dataplane.WireChain(t, "by-rule", "by-rule-func", []cpconfig.ChainModuleConfig{
		{Type: "forward", Name: "router"},
	})
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "in"}))
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "port-out"}))
	// The harness topology holds the name of port0 alone, and the
	// pipeline sends its packets to the output of the device of that
	// name: the device is published here, with an empty output pipeline.
	dataplane.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "port-out", Weight: 1}},
	})
	return dataplane, owner
}

// vlanRule returns a rule sending out of port0 the packets of the VLAN id.
func vlanRule(vlan uint16) forwardshm.ForwardRule {
	return forwardshm.ForwardRule{
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Counter:    "by_vlan",
		VlanRanges: filter.VlanRanges{{From: vlan, To: vlan}},
	}
}

// destinationRule returns a rule sending out of port0 the datagrams bound
// for a destination of the routing test, of either address family.
func destinationRule() forwardshm.ForwardRule {
	return forwardshm.ForwardRule{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Counter:    "by_destination",
		Src4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("198.51.100.1/32")},
		Src6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8::1/128")},
	}
}

// newVlanAclDataplane returns a one-worker dataplane of the port port0
// that loads the plain and vlan devices and the acl module, with the agent
// "owner" attached, the empty pipeline "in", the acl module acl0 of the
// given rules and the pipeline "by-rule" holding it published.
//
// The module counts the frames it allows and the frames it denies, which
// tells the rule that matched apart.
func newVlanAclDataplane(t *testing.T, rules ...aclshm.ACLRule) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{"acl"},
		DeviceTypes: []string{"plain", "vlan"},
	})
	owner := dataplane.AttachAgent(t, "owner", uint64(32*datasize.MB))
	deliver := cpconfig.WithDelivery(dataplane.Deliver)

	module, err := aclshm.NewConfig(owner, "acl0", rules, "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module}, deliver))

	dataplane.WireChain(t, "by-rule", "by-rule-func", []cpconfig.ChainModuleConfig{
		{Type: "acl", Name: "acl0"},
	})
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "in"}))
	return dataplane, owner
}

// aclPosition is where the output pipeline of the vlan device holds the
// acl module of the port test.
var aclPosition = zone.ModulePosition{
	Device: "vlan0", Pipeline: "by-rule", Function: "by-rule-func",
	Chain: "by-rule-func_chain", ModuleType: "acl", ModuleName: "acl0",
}

// deviceSlot returns the registry slot of the published device of a name.
func deviceSlot(t *testing.T, dataplane *nativetest.Dataplane, name string) uint16 {
	t.Helper()
	pinned, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	for _, device := range pinned.Devices() {
		if device.Name == name {
			return uint16(device.Index)
		}
	}
	t.Fatalf("the published generation holds no device %q", name)
	return 0
}

// The destination addresses the frames are built for: one per address
// family that the routing rule names, and one it does not.
var (
	ipv4Destination  = net.IPv4(198, 51, 100, 1)
	ipv6Destination  = net.ParseIP("2001:db8::1")
	otherDestination = net.IPv4(192, 0, 2, 200)
)

// ethernetStack returns the Ethernet header and the 802.1Q tags, outermost
// first, that carry the given control identifiers, announcing the type of
// what follows the last of them.
func ethernetStack(etherType layers.EthernetType, tcis ...uint16) []gopacket.SerializableLayer {
	ethernet := &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02},
		DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01},
		EthernetType: etherType,
	}
	stack := []gopacket.SerializableLayer{ethernet}
	for idx, tci := range tcis {
		announced := etherType
		if idx+1 < len(tcis) {
			announced = layers.EthernetTypeDot1Q
		}
		stack = append(stack, &layers.Dot1Q{
			Priority:       uint8(tci >> 13),
			DropEligible:   tci&0x1000 != 0,
			VLANIdentifier: tci & 0x0fff,
			Type:           announced,
		})
	}
	if len(tcis) != 0 {
		ethernet.EthernetType = layers.EthernetTypeDot1Q
	}
	return stack
}

// udpFrame returns the Ethernet frame of a UDP datagram to the destination
// port, to the destination address and from the source address of its
// family, carrying the 802.1Q tags of the given control identifiers,
// outermost first.
//
// The payload keeps the frame past the Ethernet minimum, so the frame
// carries no padding a tag's room would move.
func udpFrame(t *testing.T, destination net.IP, port uint16, tcis ...uint16) []byte {
	t.Helper()
	etherType := layers.EthernetTypeIPv4
	var network gopacket.NetworkLayer
	var header gopacket.SerializableLayer
	if destination.To4() == nil {
		etherType = layers.EthernetTypeIPv6
		ipv6 := &layers.IPv6{
			Version:    6,
			HopLimit:   64,
			NextHeader: layers.IPProtocolUDP,
			SrcIP:      net.ParseIP("2001:db8::2"),
			DstIP:      destination,
		}
		network, header = ipv6, ipv6
	} else {
		ipv4 := &layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolUDP,
			SrcIP:    net.IPv4(192, 0, 2, 1),
			DstIP:    destination,
		}
		network, header = ipv4, ipv4
	}
	udp := &layers.UDP{SrcPort: 12345, DstPort: layers.UDPPort(port)}
	require.NoError(t, udp.SetNetworkLayerForChecksum(network))
	stack := append(
		ethernetStack(etherType, tcis...),
		header,
		udp,
		gopacket.Payload(bytes.Repeat([]byte{0xab}, 64)),
	)
	return xpacket.LayersToPacket(t, stack...).Data()
}

// arpFrame returns the Ethernet frame of an ARP request carrying the 802.1Q
// tags of the given control identifiers, outermost first: a frame of no
// address family, in which the parser finds no transport header.
func arpFrame(t *testing.T, tcis ...uint16) []byte {
	t.Helper()
	request := &layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   4,
		Operation:         layers.ARPRequest,
		SourceHwAddress:   []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		SourceProtAddress: []byte{192, 0, 2, 1},
		DstHwAddress:      []byte{0, 0, 0, 0, 0, 0},
		DstProtAddress:    []byte{192, 0, 2, 2},
	}
	return xpacket.LayersToPacket(t, append(ethernetStack(layers.EthernetTypeARP, tcis...), request)...).Data()
}

// taggedFrame returns the frame of the UDP datagram to port 9 at the IPv4
// destination, carrying the 802.1Q tags of the given control identifiers,
// outermost first.
func taggedFrame(t *testing.T, tcis ...uint16) []byte {
	t.Helper()
	return udpFrame(t, ipv4Destination, 9, tcis...)
}

// ethernetFrame returns an Ethernet frame of an IPv4 UDP datagram, tagged
// with the vlan when it is not zero.
func ethernetFrame(t *testing.T, vlan uint16) []byte {
	t.Helper()
	if vlan == 0 {
		return taggedFrame(t)
	}
	return taggedFrame(t, vlan)
}

// Lengths of an Ethernet header and of an 802.1Q tag.
const (
	etherHeaderLen = 14
	tagLen         = 4
)

// innerTagFrame returns the double-tagged Ethernet frame of an IPv4 UDP
// datagram cut to the given count of bytes of its inner tag: fewer than
// a whole tag, the frame announces a second tag it does not carry whole;
// a whole one, the frame ends with that tag.
func innerTagFrame(t *testing.T, innerBytes int) []byte {
	t.Helper()
	return taggedFrame(t, 0x0abc, 0x5bcd)[:etherHeaderLen+tagLen+innerBytes]
}

// strippedTag returns the frame without the tag that follows its Ethernet
// header.
func strippedTag(frame []byte) []byte {
	stripped := make([]byte, 0, len(frame)-tagLen)
	stripped = append(stripped, frame[:etherHeaderLen]...)
	return append(stripped, frame[etherHeaderLen+tagLen:]...)
}

// Test_NewDevice_DataplaneTagsOutput verifies that the dataplane's vlan
// device tags the packets its output entry runs with the vlan Go wrote,
// or strips their tag for vlan 0.
//
// The device backs no port, so its output ends in the drop list.
func Test_NewDevice_DataplaneTagsOutput(t *testing.T) {
	cases := []struct {
		name   string
		vlan   uint16
		frame  uint16
		tagged uint16
	}{
		{"untagged frame gets the tag", 100, 0, 100},
		{"tagged frame gets the tag in place of its own", 100, 7, 100},
		{"tagged frame loses its tag on vlan 0", 0, 7, 0},
		{"untagged frame stays untagged on vlan 0", 0, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newDataplane(t)
			publishVlan(t, dataplane, owner, "vlan0", tc.vlan)

			result, err := dataplane.RunStage(nativetest.Stage{
				Device: deviceSlot(t, dataplane, "vlan0"),
				Output: true,
			}, ethernetFrame(t, tc.frame))

			require.NoError(t, err)
			require.Equal(t, [][]byte{ethernetFrame(t, tc.tagged)}, result.Drop)
		})
	}
}

// Test_NewDevice_DataplaneOutputReportsCarriedVlan verifies that a frame
// leaving the output entry of a vlan device is classified downstream by
// the VLAN id it carries there, not by the one it arrived with.
//
// The output pipeline of the published device forwards a packet out of
// port0 when its VLAN id is the case's and lets every other fall to the
// drop list, so the list a frame leaves on shows the id the device
// reported: none after its only tag is stripped or once the frame is left
// announcing a tag it does not carry whole, the inner id of a
// double-tagged frame whether or not anything follows that tag, and the
// device's own 12-bit id after a retag or an injected tag.
func Test_NewDevice_DataplaneOutputReportsCarriedVlan(t *testing.T) {
	// The frames cut two and three bytes into their inner tag, and
	// ending with that tag.
	cutTwo := innerTagFrame(t, 2)
	cutThree := innerTagFrame(t, 3)
	wholeTag := innerTagFrame(t, tagLen)
	cases := []struct {
		name string
		// The tag the device is configured for.
		device uint16
		// The frame the device receives.
		frame []byte
		// The VLAN id the output pipeline forwards.
		vlan uint16
		// The frame the device leaves.
		emitted []byte
		// Whether the pipeline lets the frame fall to the drop list:
		// it is asked for an id the device must no longer report.
		dropped bool
	}{
		{
			name:    "stripped frame reports no vlan",
			frame:   taggedFrame(t, 7),
			vlan:    0,
			emitted: taggedFrame(t),
		},
		{
			name:    "stripped frame is not forwarded under its removed vlan",
			frame:   taggedFrame(t, 7),
			vlan:    7,
			emitted: taggedFrame(t),
			dropped: true,
		},
		{
			name:    "double-tagged frame reports its inner vlan",
			frame:   taggedFrame(t, 0x0abc, 0x5bcd),
			vlan:    0xbcd,
			emitted: taggedFrame(t, 0x5bcd),
		},
		{
			name:    "retagged frame reports the device vlan",
			device:  100,
			frame:   taggedFrame(t, 7),
			vlan:    100,
			emitted: taggedFrame(t, 100),
		},
		{
			name:    "retagged frame is not forwarded under its previous vlan",
			device:  100,
			frame:   taggedFrame(t, 7),
			vlan:    7,
			emitted: taggedFrame(t, 100),
			dropped: true,
		},
		{
			name:    "injected tag reports the device vlan",
			device:  100,
			frame:   taggedFrame(t),
			vlan:    100,
			emitted: taggedFrame(t, 100),
		},
		{
			name:    "a device vlan above 12 bits reports its 12 bits",
			device:  0x1000 | 0xabc,
			frame:   taggedFrame(t),
			vlan:    0xabc,
			emitted: taggedFrame(t, 0x1000|0xabc),
		},
		{
			name:    "a retagged frame reports the 12 bits of a device vlan above them",
			device:  0x1000 | 0xabc,
			frame:   taggedFrame(t, 7),
			vlan:    0xabc,
			emitted: taggedFrame(t, 0x1000|0xabc),
		},
		{
			name:    "a frame left announcing a tag cut to two bytes reports no vlan",
			frame:   cutTwo,
			vlan:    0,
			emitted: strippedTag(cutTwo),
		},
		{
			name:    "a frame left announcing a tag cut to two bytes is not forwarded under the cut id",
			frame:   cutTwo,
			vlan:    0xbcd,
			emitted: strippedTag(cutTwo),
			dropped: true,
		},
		{
			name:    "a frame left announcing a tag cut to three bytes reports no vlan",
			frame:   cutThree,
			vlan:    0,
			emitted: strippedTag(cutThree),
		},
		{
			name:    "a frame left ending with a whole tag reports that tag's vlan",
			frame:   wholeTag,
			vlan:    0xbcd,
			emitted: strippedTag(wholeTag),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newVlanForwardingDataplane(t, vlanRule(tc.vlan))
			publishVlanInto(t, dataplane, owner, "vlan0", tc.device, "by-rule")

			result, err := dataplane.RunStage(nativetest.Stage{
				Device: deviceSlot(t, dataplane, "vlan0"),
				Output: true,
			}, tc.frame)
			require.NoError(t, err)

			if tc.dropped {
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{tc.emitted}, result.Drop)
				return
			}
			require.Equal(t, [][]byte{tc.emitted}, result.Output)
			require.Empty(t, result.Drop)
		})
	}
}

// Test_NewDevice_DataplaneOutputRoutesRewrittenFrames verifies that a frame
// the output entry of a vlan device stripped of its tag or gave a tag is
// routed by the addresses it carries, as an untouched and a retagged frame
// is.
//
// The output pipeline of the published device holds a forward rule sending
// out of port0 the datagrams bound for one destination of either address
// family. Every other frame finishes the entry of the vlan device, which
// backs no port, and lands on the drop list.
func Test_NewDevice_DataplaneOutputRoutesRewrittenFrames(t *testing.T) {
	cases := []struct {
		name string
		// The tag the device is configured for.
		device uint16
		// The destination address of the frame's datagram.
		destination net.IP
		// The tags the frame arrives with.
		tags []uint16
		// Whether the rule sends the frame out of port0.
		routed bool
	}{
		{
			name:        "untouched ipv4 frame is routed",
			destination: ipv4Destination,
			routed:      true,
		},
		{
			name:        "retagged ipv4 frame is routed",
			device:      100,
			destination: ipv4Destination,
			tags:        []uint16{7},
			routed:      true,
		},
		{
			name:        "stripped ipv4 frame is routed",
			destination: ipv4Destination,
			tags:        []uint16{7},
			routed:      true,
		},
		{
			name:        "ipv4 frame given a tag is routed",
			device:      100,
			destination: ipv4Destination,
			routed:      true,
		},
		{
			name:        "untouched ipv6 frame is routed",
			destination: ipv6Destination,
			routed:      true,
		},
		{
			name:        "stripped ipv6 frame is routed",
			destination: ipv6Destination,
			tags:        []uint16{7},
			routed:      true,
		},
		{
			name:        "ipv6 frame given a tag is routed",
			device:      100,
			destination: ipv6Destination,
			routed:      true,
		},
		{
			name:        "stripped frame of another destination is not routed",
			destination: otherDestination,
			tags:        []uint16{7},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newVlanForwardingDataplane(t, destinationRule())
			publishVlanInto(t, dataplane, owner, "vlan0", tc.device, "by-rule")

			result, err := dataplane.RunStage(nativetest.Stage{
				Device: deviceSlot(t, dataplane, "vlan0"),
				Output: true,
			}, udpFrame(t, tc.destination, 9, tc.tags...))
			require.NoError(t, err)

			// The frame the device leaves carries the device's tag,
			// or none when the device has none.
			var left []uint16
			if tc.device != 0 {
				left = []uint16{tc.device}
			}
			frame := udpFrame(t, tc.destination, 9, left...)
			if tc.routed {
				require.Equal(t, [][]byte{frame}, result.Output)
				require.Empty(t, result.Drop)
				return
			}
			require.Empty(t, result.Output)
			require.Equal(t, [][]byte{frame}, result.Drop)
		})
	}
}

// The IP protocol number of UDP.
const protoUDP = 17

// aclPortRules returns the rules of the acl of the port test: one allowing
// the UDP datagrams of any address to port 9, and one denying anything.
func aclPortRules() []aclshm.ACLRule {
	return []aclshm.ACLRule{
		{
			Kind:          aclshm.RuleKindL4,
			VlanRanges:    filter.VlanRanges{{To: 4095}},
			Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			ProtoRanges:   filter.ProtoRanges{filter.NewProtoRange(protoUDP, filter.AnySubtype())},
			SrcPortRanges: filter.PortRanges{{From: 0, To: 65535}},
			DstPortRanges: filter.PortRanges{{From: 9, To: 9}},
		},
		{
			Kind:          aclshm.RuleKindL4,
			VlanRanges:    filter.VlanRanges{{To: 4095}},
			Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionDeny}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			ProtoRanges:   filter.ProtoRanges{{From: 0, To: 0xffff}},
			SrcPortRanges: filter.PortRanges{{From: 0, To: 65535}},
			DstPortRanges: filter.PortRanges{{From: 0, To: 65535}},
		},
	}
}

// aclActions returns the packets the acl module of the dataplane allowed
// and the packets it denied.
func aclActions(t *testing.T, dataplane *nativetest.Dataplane) (allowed, denied uint64) {
	t.Helper()
	for _, counter := range dataplane.ModuleCounters(t, aclPosition, []string{"acl_action_allow", "acl_action_deny"}) {
		require.Len(t, counter.Values, 1, "the counter has a slot for the one worker")
		require.Len(t, counter.Values[0], 1, "the counter holds packets alone")
		switch counter.Name {
		case "acl_action_allow":
			allowed = counter.Values[0][0]
		case "acl_action_deny":
			denied = counter.Values[0][0]
		}
	}
	require.NotZero(t, allowed+denied, "the acl leaves no frame uncounted")
	return allowed, denied
}

// Test_NewDevice_DataplaneOutputMatchesRewrittenFramesByPort verifies that
// the transport header of a frame the output entry of a vlan device
// stripped of its tag or gave a tag is read where it lies, as it is for an
// untouched and a retagged frame.
//
// The output pipeline of the published device holds an acl whose first
// rule allows the datagrams to one destination port and whose last rule
// denies anything. The module counts the frames it allows and the frames
// it denies, so the counter that moved shows where the port was read from.
func Test_NewDevice_DataplaneOutputMatchesRewrittenFramesByPort(t *testing.T) {
	cases := []struct {
		name string
		// The tag the device is configured for.
		device uint16
		// The destination address of the frame's datagram.
		destination net.IP
		// The tags the frame arrives with.
		tags []uint16
		// The destination port of the frame's datagram.
		port uint16
		// Whether the port rule allows the frame.
		allowed bool
	}{
		{
			name:        "untouched ipv4 frame matches by its port",
			destination: ipv4Destination,
			port:        9,
			allowed:     true,
		},
		{
			name:        "retagged ipv4 frame matches by its port",
			device:      100,
			destination: ipv4Destination,
			tags:        []uint16{7},
			port:        9,
			allowed:     true,
		},
		{
			name:        "stripped ipv4 frame matches by its port",
			destination: ipv4Destination,
			tags:        []uint16{7},
			port:        9,
			allowed:     true,
		},
		{
			name:        "ipv4 frame given a tag matches by its port",
			device:      100,
			destination: ipv4Destination,
			port:        9,
			allowed:     true,
		},
		{
			name:        "untouched ipv6 frame matches by its port",
			destination: ipv6Destination,
			port:        9,
			allowed:     true,
		},
		{
			name:        "stripped ipv6 frame matches by its port",
			destination: ipv6Destination,
			tags:        []uint16{7},
			port:        9,
			allowed:     true,
		},
		{
			name:        "ipv6 frame given a tag matches by its port",
			device:      100,
			destination: ipv6Destination,
			port:        9,
			allowed:     true,
		},
		{
			name:        "ipv4 frame of another port is denied",
			destination: ipv4Destination,
			port:        10,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newVlanAclDataplane(t, aclPortRules()...)
			publishVlanInto(t, dataplane, owner, "vlan0", tc.device, "by-rule")

			_, err := dataplane.RunStage(nativetest.Stage{
				Device: deviceSlot(t, dataplane, "vlan0"),
				Output: true,
			}, udpFrame(t, tc.destination, tc.port, tc.tags...))
			require.NoError(t, err)

			allowed, denied := aclActions(t, dataplane)
			if tc.allowed {
				require.Equal(t, uint64(1), allowed, "packets the acl allowed")
				require.Zero(t, denied, "packets the acl denied")
				return
			}
			require.Zero(t, allowed, "packets the acl allowed")
			require.Equal(t, uint64(1), denied, "packets the acl denied")
		})
	}
}

// Test_NewDevice_DataplaneOutputMovesOnlyRecordedHeaders verifies that the
// output entry of a vlan device moves the parsed headers of a frame that is
// not IP no further than the frame has them: its network header follows the
// frame, and the transport header the parser left unrecorded stays so,
// whether the device stripped a tag from the frame or gave it one.
//
// That absent header sits at offset zero, where a shift would leave it
// naming bytes of the Ethernet header or a position past the frame. The
// stage reports the offsets of every frame, which shows where each header
// is read from. The device backs no port, so the frame ends in the drop
// list.
func Test_NewDevice_DataplaneOutputMovesOnlyRecordedHeaders(t *testing.T) {
	cases := []struct {
		name string
		// The tag the device is configured for.
		device uint16
		// The tags the frame arrives with.
		tags []uint16
		// The offset of the network header in the frame that leaves.
		network uint16
	}{
		{
			name:    "stripped frame that is not ip",
			tags:    []uint16{7},
			network: etherHeaderLen,
		},
		{
			name:    "frame that is not ip given a tag",
			device:  100,
			network: etherHeaderLen + tagLen,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, owner := newDataplane(t)
			publishVlan(t, dataplane, owner, "vlan0", tc.device)

			result, err := dataplane.RunStage(nativetest.Stage{
				Device: deviceSlot(t, dataplane, "vlan0"),
				Output: true,
			}, arpFrame(t, tc.tags...))
			require.NoError(t, err)

			require.Len(t, result.DropDescriptors, 1, "the descriptor of the one frame")
			require.Equal(t, tc.network, result.DropDescriptors[0].NetworkOffset, "offset of the network header")
			require.Zero(t, result.DropDescriptors[0].TransportOffset, "offset of the absent transport header")
		})
	}
}

// Test_Vlan_ReadsPinnedGeneration verifies that the vlan of a vlan device
// is read from the generation a pin holds, and that no vlan is found
// under a name no vlan device of that generation has.
func Test_Vlan_ReadsPinnedGeneration(t *testing.T) {
	dataplane, owner := newDataplane(t)
	publishVlan(t, dataplane, owner, "vlan0", 100)
	pinned, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()

	publishVlan(t, dataplane, owner, "vlan0", 200)
	fresh, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer fresh.Release()

	vlan, ok := vlanshm.Vlan(pinned, "vlan0")
	require.True(t, ok)
	require.Equal(t, uint16(100), vlan, "the pinned generation's vlan")
	vlan, ok = vlanshm.Vlan(fresh, "vlan0")
	require.True(t, ok)
	require.Equal(t, uint16(200), vlan, "the republished vlan")
	_, ok = vlanshm.Vlan(fresh, "vlan1")
	require.False(t, ok, "an unpublished name")
	_, ok = vlanshm.Vlan(fresh, "port0")
	require.False(t, ok, "the name of a plain device")
}

// Test_FreeDevice_RefusesPublishedDevice verifies that a published vlan
// device is refused as still referenced, untouched, and once deleted is
// freed, giving the agent back every byte.
func Test_FreeDevice_RefusesPublishedDevice(t *testing.T) {
	dataplane, owner := newDataplane(t)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	device := publishVlan(t, dataplane, owner, "vlan0", 100)
	held := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	require.ErrorIs(t, vlanshm.FreeDevice(device), cpconfig.ErrStillReferenced)
	require.Equal(t, held, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")

	require.NoError(t, cpconfig.DeleteDevice(dataplane.Instance(), "vlan0", cpconfig.WithDelivery(dataplane.Deliver)))
	require.NoError(t, vlanshm.FreeDevice(device))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}

// Test_FreeDevice_FreesOnlyItsOwnDevice verifies that a plain and a vlan
// device of one agent, published in one generation, are both refused to
// free while it holds them, and that once it retires each type's free
// destroys its own device alone: the vlan free gives its bytes back and
// leaves the plain device whole for its own free, which gives back the
// rest.
func Test_FreeDevice_FreesOnlyItsOwnDevice(t *testing.T) {
	dataplane, owner := newDataplane(t)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	plain, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:  "d0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
	})
	require.NoError(t, err)
	tagged, err := vlanshm.NewDevice(owner, cpconfig.DeviceConfig{
		Name:  "v0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
	}, 100)
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateDevices(dataplane.Instance(), []*layout.CpDevice{plain, tagged}, deliver))

	require.ErrorIs(t, cpconfig.FreePlainDevice(plain), cpconfig.ErrStillReferenced)
	require.ErrorIs(t, vlanshm.FreeDevice(tagged), cpconfig.ErrStillReferenced)
	require.NoError(t, cpconfig.DeleteDevice(dataplane.Instance(), "d0", deliver))
	require.NoError(t, cpconfig.DeleteDevice(dataplane.Instance(), "v0", deliver))
	held := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	require.NoError(t, vlanshm.FreeDevice(tagged))

	require.Greater(t, shmalloc.FreeSize(&owner.Agent.BlockAllocator), held, "the vlan free gives its bytes back")
	require.Equal(t, "d0", shm.String(plain.Name[:]), "the plain device stays whole")
	require.NoError(t, cpconfig.FreePlainDevice(plain))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}
