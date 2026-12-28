//go:build linux && (amd64 || arm64)

package aclshm_test

import (
	"fmt"
	"net"
	"syscall"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/classifytest"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// aclDataplane is a dataplane whose devices port0 and port1 run the
// configuration acl0 of the agent "owner" on their input.
type aclDataplane struct {
	*nativetest.Dataplane
	owner *agent.Agent
}

// newACLDataplane returns a one-worker dataplane with the agent "owner"
// attached, its devices port0 and port1 and the fwstate map types loaded,
// and nothing published.
func newACLDataplane(t testing.TB) *aclDataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0", "port1"},
		Modules:     []string{"acl"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(32*datasize.MB))
	require.NoError(t, err)
	return &aclDataplane{Dataplane: dataplane, owner: owner}
}

// deliver returns the option that hands a publication to the dataplane's
// worker.
func (m *aclDataplane) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// publishTopology publishes the function, the pipeline and the devices
// that run acl0 on the input of port0 and port1.
func (m *aclDataplane) publishTopology(t *testing.T) {
	t.Helper()
	instance := m.Instance()
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "acl",
		Chains: []cpconfig.FunctionChainConfig{{
			Chain:  cpconfig.ChainConfig{Name: "acl", Modules: []cpconfig.ChainModuleConfig{{Type: "acl", Name: "acl0"}}},
			Weight: 1,
		}},
	}}, m.deliver()))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "acl", Functions: []string{"acl"}}}, m.deliver()))
	var devices []*layout.CpDevice
	for _, name := range []string{"port0", "port1"} {
		device, err := cpconfig.NewPlainDevice(m.owner, cpconfig.DeviceConfig{
			Name:  name,
			Input: []cpconfig.DevicePipelineConfig{{Name: "acl", Weight: 1}},
		})
		require.NoError(t, err)
		devices = append(devices, device)
	}
	require.NoError(t, cpconfig.UpdateDevices(instance, devices, m.deliver()))
}

// ethernet returns the Ethernet header of a frame carrying the type.
func ethernet(etherType layers.EthernetType) *layers.Ethernet {
	return &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
		EthernetType: etherType,
	}
}

// ipv4 returns an IPv4 header of the protocol between the addresses.
func ipv4(src, dst string, proto layers.IPProtocol) *layers.IPv4 {
	return &layers.IPv4{Version: 4, TTL: 64, Protocol: proto, SrcIP: net.ParseIP(src), DstIP: net.ParseIP(dst)}
}

// ipv6 returns an IPv6 header of the protocol between the addresses.
func ipv6(src, dst string, proto layers.IPProtocol) *layers.IPv6 {
	return &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: proto, SrcIP: net.ParseIP(src), DstIP: net.ParseIP(dst)}
}

// network is an IP header a transport header computes its checksum over.
type network interface {
	gopacket.NetworkLayer
	gopacket.SerializableLayer
}

// serialize returns the bytes of the layers, with their lengths and
// checksums computed.
func serialize(t *testing.T, frame ...gopacket.SerializableLayer) []byte {
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, frame...))
	return buffer.Bytes()
}

// tcpFrame returns a TCP segment between the ports with the flags of a
// connection's first segment, or of a later one.
func tcpFrame(t *testing.T, ip network, srcPort, dstPort uint16, syn bool) []byte {
	tcp := &layers.TCP{SrcPort: layers.TCPPort(srcPort), DstPort: layers.TCPPort(dstPort), SYN: syn, ACK: !syn}
	require.NoError(t, tcp.SetNetworkLayerForChecksum(ip))
	return serialize(t, ethernet(etherType(ip)), ip, tcp)
}

// udpFrame returns a UDP datagram between the ports.
func udpFrame(t *testing.T, ip network, srcPort, dstPort uint16) []byte {
	udp := &layers.UDP{SrcPort: layers.UDPPort(srcPort), DstPort: layers.UDPPort(dstPort)}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return serialize(t, ethernet(etherType(ip)), ip, udp, gopacket.Payload("query"))
}

// icmpFrame returns an ICMP message of the type.
func icmpFrame(t *testing.T, ip *layers.IPv4, icmpType uint8) []byte {
	icmp := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(icmpType, 0)}
	return serialize(t, ethernet(layers.EthernetTypeIPv4), ip, icmp)
}

// icmp6Frame returns a checksummed ICMPv6 message with a four-byte body.
func icmp6Frame(t *testing.T, ip *layers.IPv6, icmpType uint8) []byte {
	icmp := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(icmpType, 0)}
	require.NoError(t, icmp.SetNetworkLayerForChecksum(ip))
	return serialize(t, ethernet(layers.EthernetTypeIPv6), ip, icmp, gopacket.Payload(make([]byte, 4)))
}

// payloadFrame returns an IP packet of a protocol without a transport
// header the build reads.
func payloadFrame(t *testing.T, ip *layers.IPv4) []byte {
	return serialize(t, ethernet(layers.EthernetTypeIPv4), ip, gopacket.Payload("tunnelled packet"))
}

// etherType returns the Ethernet type of an IP header.
func etherType(ip network) layers.EthernetType {
	if _, ok := ip.(*layers.IPv4); ok {
		return layers.EthernetTypeIPv4
	}
	return layers.EthernetTypeIPv6
}

// fragment returns the header of a later fragment of a packet.
func fragment(ip *layers.IPv4) *layers.IPv4 {
	ip.FragOffset = 8
	return ip
}

// ruleCount returns the packets the counter of the name counted in every
// storage of acl0 the published generation holds, summed over the paths
// and the workers.
func (m *aclDataplane) ruleCount(t *testing.T, name string) uint64 {
	t.Helper()
	pinned, err := m.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	groups, err := pinned.Counters([]zone.CounterTag{{Key: "module_name", Value: "acl0"}})
	require.NoError(t, err)
	total := uint64(0)
	for _, group := range groups {
		for _, counter := range group.Counters {
			if counter.Name != name {
				continue
			}
			for _, values := range counter.Values {
				total += values[0]
			}
		}
	}
	return total
}

// Test_NewConfig_DataplaneMatchesRules verifies that the dataplane runs a
// configuration Go built as its rules say, the first match counting the
// packet: the l2 rule of a device, the IPv4 and IPv6 paths with restricted
// and vacuous ports, the ICMP type and TCP flags, a protocol without a
// transport header and a later fragment.
//
// The input entry drops every packet the configuration passes, so the
// counter of the rule that matched tells the rules apart.
func Test_NewConfig_DataplaneMatchesRules(t *testing.T) {
	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierRFC, aclshm.ClassifierDAG, aclshm.ClassifierFieldmark} {
		t.Run(string(classifier), func(t *testing.T) {
			checkClassifier(t, classifier)
		})
	}
}

// checkClassifier exercises the same packet corpus through each handler.
func checkClassifier(t *testing.T, classifier aclshm.Classifier) {
	t.Helper()
	dataplane := newACLDataplane(t)
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", mixedRules(), "", "", aclshm.WithClassifier(classifier))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	const (
		client4 = "10.1.1.1"
		server4 = "192.0.2.10"
		client6 = "2001:db8:1::1"
		server6 = "2001:db8:2::1"
	)
	cases := []struct {
		name    string
		device  uint16
		frame   []byte
		counter string
	}{
		{"any packet of the l2 rule's device", 1, udpFrame(t, ipv6("2001:db8:9::1", server6, layers.IPProtocolUDP), 1, 2), "l2"},
		{"tcp to the restricted port", 0, tcpFrame(t, ipv4(client4, server4, layers.IPProtocolTCP), 40000, 80, false), "web"},
		{"tcp to another port", 0, tcpFrame(t, ipv4(client4, server4, layers.IPProtocolTCP), 40000, 81, false), "rest"},
		{"udp of vacuous ports to the resolver", 0, udpFrame(t, ipv4("198.51.100.1", "192.0.2.53", layers.IPProtocolUDP), 1, 2), "rule 2"},
		{"udp to another server", 0, udpFrame(t, ipv4("198.51.100.1", server4, layers.IPProtocolUDP), 1, 2), "rest"},
		{"icmp echo request", 0, icmpFrame(t, ipv4(client4, server4, layers.IPProtocolICMPv4), layers.ICMPv4TypeEchoRequest), "web"},
		{"icmp echo reply", 0, icmpFrame(t, ipv4(client4, server4, layers.IPProtocolICMPv4), layers.ICMPv4TypeEchoReply), "rest"},
		{"icmpv6 echo request", 0, icmp6Frame(t, ipv6(client6, server6, layers.IPProtocolICMPv6), layers.ICMPv6TypeEchoRequest), "web"},
		{"icmpv6 with the ipv4 echo type", 0, icmp6Frame(t, ipv6(client6, server6, layers.IPProtocolICMPv6), layers.ICMPv4TypeEchoRequest), "rest"},
		{"ipv6 tcp syn", 0, tcpFrame(t, ipv6(client6, server6, layers.IPProtocolTCP), 40000, 443, true), "rule 4"},
		{"ipv6 tcp of other flags", 0, tcpFrame(t, ipv6(client6, server6, layers.IPProtocolTCP), 40000, 443, false), "rest"},
		{"ipv6 udp from the restricted port", 0, udpFrame(t, ipv6(client6, server6, layers.IPProtocolUDP), 53, 40000), "dns6"},
		{"ipv6 udp from another port", 0, udpFrame(t, ipv6(client6, server6, layers.IPProtocolUDP), 54, 40000), "rest"},
		{"gre between the tunnel networks", 0, payloadFrame(t, ipv4(client4, server4, layers.IPProtocolGRE)), "tunnels"},
		{"gre from outside the tunnel networks", 0, payloadFrame(t, ipv4("172.16.0.1", server4, layers.IPProtocolGRE)), "rest"},
		{"later fragment of a tunnelled packet", 0, payloadFrame(t, fragment(ipv4(client4, server4, layers.IPProtocolGRE))), "tunnels"},
		{"later fragment of a udp datagram", 0, payloadFrame(t, fragment(ipv4(client4, server4, layers.IPProtocolUDP))), "fragments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := dataplane.ruleCount(t, tc.counter)

			_, err := dataplane.Round(0, tc.device, tc.frame)

			require.NoError(t, err)
			require.Equal(t, before+1, dataplane.ruleCount(t, tc.counter))
		})
	}
}

// Test_NewConfig_FieldmarkIPv6 verifies that both ends of a sparse row
// and its default preserve the original first match across split masks.
func Test_NewConfig_FieldmarkIPv6(t *testing.T) {
	dataplane := newACLDataplane(t)
	var rules []aclshm.ACLRule
	add := func(counter, source, destination string) {
		rules = append(rules, aclshm.ACLRule{
			Kind: aclshm.RuleKindL3, ProtoRanges: anyProtos,
			Src6s:   []xnetip.BiContiguous{xnetip.MustParseBiContiguous(source)},
			Dst6s:   []xnetip.BiContiguous{xnetip.MustParseBiContiguous(destination)},
			Actions: counted(aclshm.ActionAllow), Counter: counter,
		})
	}
	add("exact", "2001:db8:1::ff/128", "2001:db8:2::/128")
	add("split", "2001:db8::ff/ffff:ffff::ffff:ffff:ffff:ffff", "2001:db8:2::/64")
	add("host", "::/0", "2001:db8:2::ff/128")
	add("network", "::/0", "2001:db8:2::/64")
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "", aclshm.WithClassifier(aclshm.ClassifierFieldmark))
	require.NoError(t, err)
	core := &configOf(module).ClassifierCore6
	require.Equal(t, &layout.ClassifyAttrNet6{}, &core.Net6SrcAttr)
	require.Equal(t, &layout.ClassifyAttrNet6{}, &core.Net6DstAttr)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	for _, tc := range []struct{ source, destination, counter string }{
		{"2001:db8:1::ff", "2001:db8:2::", "exact"},
		{"2001:db8:8::ff", "2001:db8:2::ff", "split"},
		{"2001:db8:8::fe", "2001:db8:2::ff", "host"},
		{"2001:db8:8::1:ff", "2001:db8:2::fe", "network"},
		{"2001:db8:1::ff", "2001:db8:3::", "acl_no_match"},
	} {
		frame := udpFrame(t, ipv6(tc.source, tc.destination, layers.IPProtocolUDP), 100, 200)
		before := dataplane.ruleCount(t, tc.counter)
		_, err = dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Equal(t, before+1, dataplane.ruleCount(t, tc.counter), tc.counter)
	}
}

// Test_NewConfig_FieldmarkOverlay verifies that interleaved defaults and
// exceptions select the right rules even when their slots overlap.
func Test_NewConfig_FieldmarkOverlay(t *testing.T) {
	dataplane := newACLDataplane(t)
	var rules []aclshm.ACLRule
	var frames [][]byte
	const hosts = 64
	for idx := range hosts {
		src := fmt.Sprintf("2001:db8:1::%x", idx)
		dst := fmt.Sprintf("2001:db8:2::%x", idx)
		rules = append(rules, aclshm.ACLRule{
			Kind: aclshm.RuleKindL3, ProtoRanges: anyProtos,
			Src6s:   []xnetip.BiContiguous{xnetip.MustParseBiContiguous(src + "/128")},
			Dst6s:   []xnetip.BiContiguous{xnetip.MustParseBiContiguous(dst + "/128")},
			Actions: counted(aclshm.ActionAllow), Counter: fmt.Sprintf("host%d", idx),
		})
		// The middle destination has a constant miss. Only the last
		// packet matches, so the active indices differ from the input.
		frames = append(frames,
			udpFrame(t, ipv6("2001:db8:3::1", dst, layers.IPProtocolUDP), 100, 200),
			udpFrame(t, ipv6(src, "2001:db8:3::1", layers.IPProtocolUDP), 100, 200),
			udpFrame(t, ipv6(src, dst, layers.IPProtocolUDP), 100, 200),
		)
	}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "", aclshm.WithClassifier(aclshm.ClassifierFieldmark))
	require.NoError(t, err)
	extent := configOf(module).Graph6.Words.Extents.Get()
	require.NotNil(t, extent)
	header := (*layout.AclGraphHeader)(unsafe.Pointer(extent.Block.Get()))
	require.NotZero(t, header.SourceRankBits)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	for start := 0; start < len(frames); start += 32 {
		_, err := dataplane.Round(0, 0, frames[start:start+32]...)
		require.NoError(t, err)
	}
	require.Equal(t, uint64(2*hosts), dataplane.ruleCount(t, "acl_no_match"))
	for idx := range hosts {
		require.Equal(t, uint64(1), dataplane.ruleCount(t, fmt.Sprintf("host%d", idx)))
	}
}

// Test_NewConfig_ActionProgram verifies that the final action still runs
// in a full record and that an empty record differs from a miss.
func Test_NewConfig_ActionProgram(t *testing.T) {
	dataplane := newACLDataplane(t)
	var actions []aclshm.ACLAction
	for range layout.AclMaxActions - 1 {
		actions = append(actions, aclshm.ACLAction{Kind: aclshm.ActionCount})
	}
	actions = append(actions, aclshm.ACLAction{Kind: aclshm.ActionAllow})
	rules := []aclshm.ACLRule{
		{Kind: aclshm.RuleKindL3, ProtoRanges: anyProtos, Src6s: clients6, Dst6s: any6, Actions: actions, Counter: "full"},
		{Kind: aclshm.RuleKindL3, ProtoRanges: anyProtos, Src6s: servers6, Dst6s: any6},
	}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	var frames [][]byte
	for _, source := range []string{"2001:db8:1::1", "2001:db8:2::1", "2001:db8:3::1"} {
		frames = append(frames, udpFrame(t, ipv6(source, "2001:db8::1", layers.IPProtocolUDP), 100, 200))
	}
	_, err = dataplane.Round(0, 0, frames...)
	require.NoError(t, err)
	require.Equal(t, layout.AclMaxActions-1, dataplane.ruleCount(t, "full"))
	for _, counter := range []string{"acl_action_allow", "acl_action_non_term", "acl_no_match"} {
		require.Equal(t, uint64(1), dataplane.ruleCount(t, counter), counter)
	}
}

// Test_NewConfig_FieldmarkBatch verifies the counts for a mixed batch
// of exact matches and misses at each byte of a masked path.
func Test_NewConfig_FieldmarkBatch(t *testing.T) {
	dataplane := newACLDataplane(t)
	const host = "2001:db8:1234:5678:9abc:def0:1234:5678"
	exact := []xnetip.BiContiguous{xnetip.MustParseBiContiguous(host + "/128")}
	rules := []aclshm.ACLRule{
		{
			Kind: aclshm.RuleKindL3, ProtoRanges: anyProtos, Src6s: exact, Dst6s: exact,
			Actions: counted(aclshm.ActionAllow), Counter: "both",
		},
		{
			Kind: aclshm.RuleKindL3, ProtoRanges: anyProtos, Src6s: any6, Dst6s: exact,
			Actions: counted(aclshm.ActionDeny), Counter: "destination",
		},
	}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "", aclshm.WithClassifier(aclshm.ClassifierFieldmark))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	var frames [][]byte
	for idx := range 16 {
		other := net.ParseIP(host)
		other[idx] ^= 1
		for _, pair := range [][2]string{{host, other.String()}, {host, host}, {other.String(), host}} {
			frames = append(frames, udpFrame(t, ipv6(pair[0], pair[1], layers.IPProtocolUDP), 100, 200))
		}
	}
	_, err = dataplane.Round(0, 0, frames...)
	require.NoError(t, err)
	for _, counter := range []string{"both", "destination", "acl_no_match"} {
		require.EqualValues(t, 16, dataplane.ruleCount(t, counter), counter)
	}
}

// Test_NewConfig_WideGraphAddresses verifies that the worker distinguishes
// address classes with identical low 16 bits on both sides of a packet.
func Test_NewConfig_WideGraphAddresses(t *testing.T) {
	// Each half has 256 exact matches and an unmatched class. The
	// independent halves give 257 * 257 distinct address classes.
	// Giving all source rules priority lets destinations share their
	// decisions for every matched source class.
	var sourceRules, destinationRules []aclshm.ACLRule
	for idx := range 256 {
		for _, pattern := range []string{"2001:db8:0:%x::/64", "::%x/::ffff:ffff:ffff:ffff"} {
			networks := []xnetip.BiContiguous{xnetip.MustParseBiContiguous(fmt.Sprintf(pattern, idx+1))}
			sourceRules = append(sourceRules, aclshm.ACLRule{
				Kind: aclshm.RuleKindL3, ProtoRanges: anyProtos, Src6s: networks, Dst6s: any6,
				Actions: counted(aclshm.ActionAllow), Counter: "source",
			})
			destinationRules = append(destinationRules, aclshm.ACLRule{
				Kind: aclshm.RuleKindL3, ProtoRanges: anyProtos, Src6s: any6, Dst6s: networks,
				Actions: counted(aclshm.ActionAllow), Counter: "destination",
			})
		}
	}
	rules := append(sourceRules, destinationRules...)
	// Both formats use the same address classes. Only the paged graph
	// publishes the class dictionaries separately from the graph.
	reference := newACLDataplane(t)
	module, err := aclshm.NewConfig(reference.owner, "acl0", rules, "", "", aclshm.WithClassifier(aclshm.ClassifierDAG))
	require.NoError(t, err)
	core := &configOf(module).ClassifierCore6
	source := wideAddress(t, &core.Net6SrcAttr)
	destination := wideAddress(t, &core.Net6DstAttr)
	require.NoError(t, aclshm.FreeConfig(module))
	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierDAG, aclshm.ClassifierFieldmark} {
		t.Run(string(classifier), func(t *testing.T) {
			checkWideGraph(t, rules, classifier, source, destination)
		})
	}
}

// checkWideGraph sends packets for classes on opposite sides of the 16-bit boundary.
func checkWideGraph(t *testing.T, rules []aclshm.ACLRule, classifier aclshm.Classifier, source, destination string) {
	t.Helper()
	dataplane := newACLDataplane(t)
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "", aclshm.WithClassifier(classifier))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	const unmatched = "2001:db8::"
	for _, tc := range []struct {
		name, source, destination, counter string
	}{
		{"neither address matches", unmatched, unmatched, "acl_no_match"},
		{"only source matches", source, unmatched, "source"},
		{"only destination matches", unmatched, destination, "destination"},
		{"source wins when both match", source, destination, "source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := udpFrame(t, ipv6(tc.source, tc.destination, layers.IPProtocolUDP), 100, 200)
			before := dataplane.ruleCount(t, tc.counter)
			_, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Equal(t, before+1, dataplane.ruleCount(t, tc.counter))
		})
	}
}

// wideAddress finds the first address class beyond the 16-bit boundary
// and checks that truncating it would select the unmatched class.
func wideAddress(t *testing.T, attribute *layout.ClassifyAttrNet6) string {
	t.Helper()
	classes := classifytest.ReadNet6(attribute)
	const prefix = 0x2001_0db8_0000_0000
	require.Zero(t, classes.Class(classifytest.Net6Key{Hi: prefix}))
	for upper := range uint64(257) {
		for lower := range uint64(257) {
			if classes.Class(classifytest.Net6Key{Hi: prefix + upper, Lo: lower}) == 65536 {
				return fmt.Sprintf("2001:db8:0:%x::%x", upper, lower)
			}
		}
	}
	t.Fatal("no address has class 65536")
	return ""
}

// Test_UpdateModules_SwitchesClassifiers verifies that a replacement
// binds the handler to the published configuration for both families.
func Test_UpdateModules_SwitchesClassifiers(t *testing.T) {
	dataplane := newACLDataplane(t)
	instance := dataplane.Instance()
	web := tcpFrame(t, ipv4("10.1.1.1", "192.0.2.10", layers.IPProtocolTCP), 40000, 80, false)
	dns := udpFrame(t, ipv6("2001:db8:1::1", "2001:db8:2::1", layers.IPProtocolUDP), 53, 40000)
	var previous *layout.CpModule
	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierRFC, aclshm.ClassifierDAG, aclshm.ClassifierFieldmark, aclshm.ClassifierRFC} {
		module, err := aclshm.NewConfig(dataplane.owner, "acl0", mixedRules(), "", "", aclshm.WithClassifier(classifier))
		require.NoError(t, err)
		config := configOf(module)
		graph := classifier != aclshm.ClassifierRFC
		require.Equal(t, graph, config.Graph4.Words.ElemLen != 0)
		require.Equal(t, graph, config.Graph6.Words.ElemLen != 0)
		require.Equal(t, !graph, config.ClassifierCore4.NetsJoint.Values.ElemLen != 0)
		require.Equal(t, !graph, config.ClassifierCore6.NetsJoint.Values.ElemLen != 0)
		require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))
		if previous == nil {
			dataplane.publishTopology(t)
		} else {
			require.NoError(t, aclshm.FreeConfig(previous))
		}
		previous = module
		for counter, frame := range map[string][]byte{"web": web, "dns6": dns} {
			before := dataplane.ruleCount(t, counter)
			_, err = dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Equal(t, before+1, dataplane.ruleCount(t, counter))
		}
	}
}

// Test_UpdateModules_RefusesInvalidGraph verifies that inconsistent
// dimensions or a truncated slice leave the previous classifier active.
func Test_UpdateModules_RefusesInvalidGraph(t *testing.T) {
	dataplane := newACLDataplane(t)
	instance := dataplane.Instance()
	published, err := aclshm.NewConfig(dataplane.owner, "acl0", mixedRules(), "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{published}, dataplane.deliver()))
	dataplane.publishTopology(t)

	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierDAG, aclshm.ClassifierFieldmark} {
		t.Run(string(classifier), func(t *testing.T) {
			rejected, err := aclshm.NewConfig(dataplane.owner, "acl0", mixedRules(), "", "", aclshm.WithClassifier(classifier))
			require.NoError(t, err)
			slice := &configOf(rejected).Graph6.Words
			extent := slice.Extents.Get()
			require.NotNil(t, extent)
			require.GreaterOrEqual(t, uintptr(extent.Bytes), unsafe.Sizeof(layout.AclGraphHeader{}))
			header := (*layout.AclGraphHeader)(unsafe.Pointer(extent.Block.Get()))

			for _, tc := range []struct {
				name   string
				damage func()
			}{
				{name: "truncated slice", damage: func() { slice.ElemLen-- }},
				{name: "missing IPv6 graph", damage: func() { slice.ElemLen = 0 }},
				{name: "unknown graph format", damage: func() { header.Format = ^uint32(0) }},
				{name: "oversized source rank", damage: func() { header.SourceRankBits = 17 }},
				{name: "partial IPv6 source edge", damage: func() {
					header.Net6SourceWords++
					header.Lengths[layout.AclGraphDstLow]--
				}},
				{name: "empty source address axis", damage: func() { header.Classes[layout.AclGraphAxisSrc] = 0 }},
				{name: "too many port classes", damage: func() {
					header.Classes[layout.AclGraphAxisDstPort] = uint32(layout.AclGraphMaxDirectClasses) + 1
				}},
				{name: "inconsistent destination levels", damage: func() {
					header.Lengths[layout.AclGraphDstHigh]++
					header.Lengths[layout.AclGraphDstLow]--
				}},
				{name: "partial address page", damage: func() {
					header.Lengths[layout.AclGraphDstLow]--
					header.Lengths[layout.AclGraphSrcLow]++
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					length, original := slice.ElemLen, *header
					t.Cleanup(func() { slice.ElemLen, *header = length, original })
					tc.damage()
					err := cpconfig.UpdateModules(instance, []*layout.CpModule{rejected}, dataplane.deliver())
					var refusal *cpconfig.PrepareError
					require.ErrorAs(t, err, &refusal)
					require.Equal(t, syscall.EINVAL, refusal.Errno)
					require.Zero(t, slice.AbsView)
				})
			}
			require.NoError(t, aclshm.FreeConfig(rejected))
		})
	}

	before := dataplane.ruleCount(t, "dns6")
	frame := udpFrame(t, ipv6("2001:db8:1::1", "2001:db8:2::1", layers.IPProtocolUDP), 53, 40000)
	_, err = dataplane.Round(0, 0, frame)
	require.NoError(t, err)
	require.Equal(t, before+1, dataplane.ruleCount(t, "dns6"))
}

// Test_UpdateModules_EmptyClassifiers verifies that a policy without
// rules counts every packet in both families as a miss.
func Test_UpdateModules_EmptyClassifiers(t *testing.T) {
	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierRFC, aclshm.ClassifierDAG, aclshm.ClassifierFieldmark} {
		t.Run(string(classifier), func(t *testing.T) {
			dataplane := newACLDataplane(t)
			module, err := aclshm.NewConfig(dataplane.owner, "acl0", nil, "", "", aclshm.WithClassifier(classifier))
			require.NoError(t, err)
			require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
			dataplane.publishTopology(t)
			for _, frame := range [][]byte{
				udpFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolUDP), 100, 200),
				udpFrame(t, ipv6("2001:db8::1", "2001:db8::2", layers.IPProtocolUDP), 100, 200),
			} {
				before := dataplane.ruleCount(t, "acl_no_match")
				_, err := dataplane.Round(0, 0, frame)
				require.NoError(t, err)
				require.Equal(t, before+1, dataplane.ruleCount(t, "acl_no_match"))
			}
		})
	}
}

// Test_NewConfig_MergesShadowedAddresses verifies that redundant host
// rules shrink both address axes without losing first-rule counters or misses.
func Test_NewConfig_MergesShadowedAddresses(t *testing.T) {
	dataplane := newACLDataplane(t)
	first := aclshm.ACLRule{
		Kind: aclshm.RuleKindL4, Actions: counted(aclshm.ActionAllow), Counter: "clients",
		Src4s: clients4, Dst4s: servers4, Src6s: clients6, Dst6s: servers6,
		Transports: []aclshm.Transport{udpHeader}, SrcPortRanges: anyPorts, DstPortRanges: anyPorts,
	}
	shadow := first
	shadow.Counter = "shadow"
	shadow.Src4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.9/32")}
	shadow.Dst4s = resolver4
	shadow.Src6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::9/128")}
	shadow.Dst6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:2::9/128")}

	// Two high halves have identical rows. Two low halves are equivalent
	// even though a later rule distinguishes one of the four hosts.
	hosts := first
	hosts.Counter = "hosts"
	hosts.Devices = filter.Devices{{Name: "port1"}}
	hosts.Src4s, hosts.Dst4s = nil, nil
	hosts.Src6s = []xnetip.BiContiguous{
		xnetip.MustParseBiContiguous("2001:db8:3::1/128"),
		xnetip.MustParseBiContiguous("2001:db8:3::2/128"),
		xnetip.MustParseBiContiguous("2001:db8:4::1/128"),
		xnetip.MustParseBiContiguous("2001:db8:4::2/128"),
	}
	later := hosts
	later.Counter = "later"
	later.Src6s = hosts.Src6s[:1]
	// These hosts share the action and all non-address conditions of
	// the preceding hosts. Only their winning rule and counter differ.
	pairs := hosts
	pairs.Counter = "pairs"
	pairs.Src6s = []xnetip.BiContiguous{
		xnetip.MustParseBiContiguous("2001:db8:5::3/128"),
		xnetip.MustParseBiContiguous("2001:db8:6::4/128"),
	}
	rules := []aclshm.ACLRule{first, shadow, hosts, later, pairs}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)
	config := configOf(module)
	core4, core6 := &config.ClassifierCore4, &config.ClassifierCore6
	require.EqualValues(t, 2, core4.NetsJoint.VDim)
	require.EqualValues(t, 2, core4.NetsJoint.HDim)
	require.EqualValues(t, 4, core6.NetsJoint.VDim)
	require.EqualValues(t, 2, core6.NetsJoint.HDim)
	require.EqualValues(t, 3, core6.Net6SrcAttr.Comb.VDim)
	require.EqualValues(t, 4, core6.Net6SrcAttr.Comb.HDim)
	require.Zero(t, core6.Net6DstAttr.Comb.Values.ElemLen)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	const server = "2001:db8:2::9"
	cases := []struct {
		name    string
		device  uint16
		packet  network
		counter string
	}{
		{"shadowed IPv4 pair", 0, ipv4("10.0.0.9", "192.0.2.53", layers.IPProtocolUDP), "clients"},
		{"IPv4 destination miss", 0, ipv4("10.0.0.9", "192.0.3.53", layers.IPProtocolUDP), "acl_no_match"},
		{"direct IPv6 answer", 0, ipv6("2001:db8:1::9", server, layers.IPProtocolUDP), "clients"},
		{"first of overlapping hosts", 1, ipv6("2001:db8:3::1", server, layers.IPProtocolUDP), "hosts"},
		{"merged row and column", 1, ipv6("2001:db8:4::2", server, layers.IPProtocolUDP), "hosts"},
		{"different low half", 1, ipv6("2001:db8:4::9", server, layers.IPProtocolUDP), "acl_no_match"},
		{"different device", 0, ipv6("2001:db8:4::2", server, layers.IPProtocolUDP), "acl_no_match"},
		{"same action different counter", 1, ipv6("2001:db8:5::3", server, layers.IPProtocolUDP), "pairs"},
		{"other matching pair", 1, ipv6("2001:db8:6::4", server, layers.IPProtocolUDP), "pairs"},
		{"crossed halves", 1, ipv6("2001:db8:5::4", server, layers.IPProtocolUDP), "acl_no_match"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := dataplane.ruleCount(t, tc.counter)
			_, err := dataplane.Round(0, tc.device, udpFrame(t, tc.packet, 1234, 53))
			require.NoError(t, err)
			require.Equal(t, before+1, dataplane.ruleCount(t, tc.counter))
		})
	}
}

// Test_NewConfig_MergesAcrossPaths verifies that only transport rules
// beaten by an earlier matching plain rule lose their address distinctions.
func Test_NewConfig_MergesAcrossPaths(t *testing.T) {
	dataplane := newACLDataplane(t)
	earlier := aclshm.ACLRule{
		Kind: aclshm.RuleKindL4, Actions: counted(aclshm.ActionAllow), Counter: "dns",
		Src4s: any4, Dst4s: any4, Transports: []aclshm.Transport{udpHeader},
		SrcPortRanges: anyPorts, DstPortRanges: filter.PortRanges{{From: 53, To: 53}},
	}
	plain := aclshm.ACLRule{
		Kind: aclshm.RuleKindL3, Actions: counted(aclshm.ActionDeny), Counter: "udp",
		Src4s: any4, Dst4s: any4, ProtoRanges: filter.ProtoRanges{{From: 17, To: 17}},
		Fragment: filter.FragmentNone,
	}
	fragments := plain
	fragments.Counter = "fragments"
	fragments.ProtoRanges = anyProtos
	fragments.Fragment = filter.FragmentFrag
	restricted := earlier
	restricted.Counter = "restricted"
	restricted.Src4s, restricted.Dst4s = clients4, resolver4
	restricted.DstPortRanges = filter.PortRanges{{From: 54, To: 54}}
	unrestricted := restricted
	unrestricted.Counter = "unrestricted"
	unrestricted.DstPortRanges = anyPorts
	tcp := earlier
	tcp.Counter = "tcp"
	tcp.Transports = []aclshm.Transport{tcpHeader}
	tcp.DstPortRanges = anyPorts

	rules := []aclshm.ACLRule{earlier, plain, fragments, restricted, unrestricted, tcp}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)
	require.EqualValues(t, 1, configOf(module).ClassifierCore4.NetsJoint.Values.ElemLen)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	const client, server = "10.0.0.1", "192.0.2.53"
	cases := []struct {
		name    string
		frame   []byte
		counter string
	}{
		{"earlier restricted transport wins", udpFrame(t, ipv4(client, server, layers.IPProtocolUDP), 1234, 53), "dns"},
		{"plain beats restricted transport", udpFrame(t, ipv4(client, server, layers.IPProtocolUDP), 1234, 54), "udp"},
		{"plain beats unrestricted transport", udpFrame(t, ipv4(client, server, layers.IPProtocolUDP), 1234, 55), "udp"},
		{"later fragment skips transport", payloadFrame(t, fragment(ipv4(client, server, layers.IPProtocolUDP))), "fragments"},
		{"other protocol and fragment rules leave TCP visible", tcpFrame(t, ipv4(client, server, layers.IPProtocolTCP), 1234, 53, true), "tcp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := dataplane.ruleCount(t, tc.counter)
			_, err := dataplane.Round(0, 0, tc.frame)
			require.NoError(t, err)
			require.Equal(t, before+1, dataplane.ruleCount(t, tc.counter))
		})
	}
}

// Test_UpdateModules_RefusesMissingFwstateMap verifies that a
// configuration linking a fwstate map no generation publishes is refused
// at its publication as missing an object.
func Test_UpdateModules_RefusesMissingFwstateMap(t *testing.T) {
	dataplane := newACLDataplane(t)
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", mixedRules(), "absent", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, aclshm.FreeConfig(module)) })

	err = cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver())

	require.ErrorIs(t, err, cpconfig.ErrMissingObject)
}

// Test_UpdateModules_RefusesSlicePastItsExtents verifies that the dataplane
// refuses a configuration when any one of its tables and trees
// is longer than its extents hold.
func Test_UpdateModules_RefusesSlicePastItsExtents(t *testing.T) {
	// Only IPv6 networks longer than 64 bits fill the table that joins the
	// halves of an address.
	host6 := []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::1/128")}
	// The host must precede the catch-all so both split tables survive.
	rules := append([]aclshm.ACLRule{{
		Kind: aclshm.RuleKindL3, ProtoRanges: anyProtos, Actions: counted(aclshm.ActionAllow), Src6s: host6, Dst6s: host6,
	}}, mixedRules()...)
	for _, tc := range []struct {
		classifier aclshm.Classifier
		slices     int
	}{
		{aclshm.ClassifierRFC, 32},
		{aclshm.ClassifierDAG, 10},
		{aclshm.ClassifierFieldmark, 4},
	} {
		t.Run(string(tc.classifier), func(t *testing.T) {
			dataplane := newACLDataplane(t)
			module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "", aclshm.WithClassifier(tc.classifier))
			require.NoError(t, err)
			dataplane.RequireModuleSliceChecks(t, dataplane.owner, module, tc.slices)
		})
	}
}

// Test_UpdateModules_RefusesRuleTableOfOtherDimensions verifies that a
// configuration with a rule table whose cells are not those of its class map
// and its rows is refused with EINVAL, naming the module.
//
// No build writes such a table, so each case changes a built one, whose cells
// its storage still holds, and puts it back before the module is freed.
func Test_UpdateModules_RefusesRuleTableOfOtherDimensions(t *testing.T) {
	dataplane := newACLDataplane(t)
	instance := dataplane.Instance()
	published, err := aclshm.NewConfig(dataplane.owner, "acl0", mixedRules(), "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{published}, dataplane.deliver()))
	dataplane.publishTopology(t)
	cases := []struct {
		name   string
		change func(table *layout.RuleTable)
	}{
		{name: "a class more in the map", change: func(table *layout.RuleTable) { table.VDim++ }},
		{name: "a row more", change: func(table *layout.RuleTable) { table.ClassCount++ }},
		{name: "a column more", change: func(table *layout.RuleTable) { table.HDim++ }},
		{name: "a cell less", change: func(table *layout.RuleTable) { table.Cells.ElemLen-- }},
		// The rows hold 1<<32 cells, which 32 bits count as none.
		{name: "a count equal in 32 bits only", change: func(table *layout.RuleTable) {
			table.VDim, table.ClassCount, table.HDim = uint32(table.Cells.ElemLen), 2, 1<<31
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			module, err := aclshm.NewConfig(dataplane.owner, "acl0", mixedRules(), "", "")
			require.NoError(t, err)
			table := &configOf(module).FilterIp4Tcp.RootJoint
			vDim, classCount, hDim, cells := table.VDim, table.ClassCount, table.HDim, table.Cells.ElemLen
			tc.change(table)

			err = cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver())

			var refusal *cpconfig.PrepareError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, "module", refusal.Kind)
			require.Equal(t, "acl", refusal.Type)
			require.Equal(t, "acl0", refusal.Name)
			require.Equal(t, syscall.EINVAL, refusal.Errno)
			table.VDim, table.ClassCount, table.HDim, table.Cells.ElemLen = vDim, classCount, hDim, cells
			require.NoError(t, aclshm.FreeConfig(module))
		})
	}
}

// benchmarkRules returns that many rules over distinct IPv4 and IPv6
// networks, half of them restricting a destination port, ending with a
// catch-all.
func benchmarkRules(count int) []aclshm.ACLRule {
	rules := make([]aclshm.ACLRule, 0, count)
	for idx := range count - 1 {
		rule := aclshm.ACLRule{
			Kind:       aclshm.RuleKindL4,
			Actions:    allow,
			Counter:    fmt.Sprintf("rule%d", idx%64),
			Src4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(fmt.Sprintf("10.%d.%d.0/24", idx/256%256, idx%256))},
			Dst4s:      servers4,
			Src6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous(fmt.Sprintf("2001:db8:%x::/48", idx))},
			Dst6s:      servers6,
			Transports: []aclshm.Transport{tcpHeader},
		}
		// The unrestricted sides are spelled explicitly: an empty
		// condition set matches nothing and the benchmark must keep
		// exercising its claimed matched paths.
		rule.SrcPortRanges = anyPorts
		if idx%2 == 0 {
			rule.DstPortRanges = filter.PortRanges{{From: uint16(1000 + idx), To: uint16(1000 + idx)}}
		} else {
			rule.DstPortRanges = anyPorts
		}
		rules = append(rules, rule)
	}
	return append(rules, aclshm.ACLRule{
		Kind:    aclshm.RuleKindL3,
		Actions: deny, Counter: "rest",
		Src4s: any4, Dst4s: any4, Src6s: any6, Dst6s: any6,
		ProtoRanges: anyProtos,
	})
}

// Benchmark_NewConfig measures building an ACL configuration of 1,024
// rules; each build is freed outside the measurement.
func Benchmark_NewConfig(b *testing.B) {
	rules := benchmarkRules(1024)
	owner := newOwner()
	for b.Loop() {
		module, err := aclshm.NewConfig(owner, "acl0", rules, "", "")
		require.NoError(b, err)
		b.StopTimer()
		require.NoError(b, aclshm.FreeConfig(module))
		b.StartTimer()
	}
}

// Benchmark_UpdateModules measures building an ACL configuration of 1,024
// rules and publishing it through the dataplane helper's worker.
//
// The configuration each publication replaced is freed outside the
// measurement, so the agent's memory lasts the run, and the one published
// last is deleted and freed after it.
func Benchmark_UpdateModules(b *testing.B) {
	b.ReportAllocs()
	rules := benchmarkRules(1024)
	dataplane := newACLDataplane(b)
	instance := dataplane.Instance()
	var replaced *layout.CpModule
	for b.Loop() {
		module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
		require.NoError(b, err)
		require.NoError(b, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))
		b.StopTimer()
		if replaced != nil {
			require.NoError(b, aclshm.FreeConfig(replaced))
		}
		replaced = module
		b.StartTimer()
	}
	require.NoError(b, cpconfig.DeleteModule(instance, "acl", "acl0", dataplane.deliver()))
	require.NoError(b, aclshm.FreeConfig(replaced))
}

// Test_NewConfig_FlagRanges verifies that alternating TCP flag ranges
// retain their rule and port when the compiler starts another block.
func Test_NewConfig_FlagRanges(t *testing.T) {
	dataplane := newACLDataplane(t)
	rules := make([]aclshm.ACLRule, 20)
	for idx := range rules {
		port := uint16(1000 + idx)
		var value uint8
		if idx%2 == 0 {
			value = 1 << 1
		}
		rules[idx] = aclshm.ACLRule{
			Kind: aclshm.RuleKindL4, Actions: counted(aclshm.ActionAllow),
			Counter: fmt.Sprintf("port%d", port), Src4s: any4, Dst4s: any4,
			SrcPortRanges: anyPorts, DstPortRanges: filter.PortRanges{{From: port, To: port}},
			Transports: []aclshm.Transport{{
				Protocol: aclshm.TransportTCP,
				TCPFlags: aclshm.TCPFlags{Value: value, Mask: 1 << 1},
			}},
		}
	}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	for idx, rule := range rules {
		syn := idx%2 == 0
		for hits, flag := range []bool{!syn, syn} {
			ip := ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolTCP)
			frame := tcpFrame(t, ip, 80, uint16(1000+idx), flag)
			_, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Equal(t, uint64(hits), dataplane.ruleCount(t, rule.Counter), rule.Counter)
		}
	}
}

// Test_NewConfig_ExplicitLayers verifies that empty sets cannot win a
// first match across L2, L3 and L4 rules.
func Test_NewConfig_ExplicitLayers(t *testing.T) {
	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierRFC, aclshm.ClassifierDAG, aclshm.ClassifierFieldmark} {
		t.Run(string(classifier), func(t *testing.T) {
			checkExplicitLayers(t, classifier)
		})
	}
}

// checkExplicitLayers exercises the same ordered rules in each classifier.
func checkExplicitLayers(t *testing.T, classifier aclshm.Classifier) {
	t.Helper()
	dataplane := newACLDataplane(t)
	rules := []aclshm.ACLRule{
		{Kind: aclshm.RuleKindL3, Counter: "empty family"},
		{Kind: aclshm.RuleKindL3, Counter: "crossed", Src4s: any4, Dst6s: any6},
		{Kind: aclshm.RuleKindL4, Counter: "empty protocol", Src4s: any4, Dst4s: any4, SrcPortRanges: anyPorts, DstPortRanges: anyPorts},
		{Kind: aclshm.RuleKindL4, Counter: "empty ports", Src4s: any4, Dst4s: any4, Transports: []aclshm.Transport{udpHeader}, DstPortRanges: anyPorts},
		{Kind: aclshm.RuleKindL4, Counter: "udp", Src4s: any4, Dst4s: any4, Transports: []aclshm.Transport{udpHeader}, SrcPortRanges: anyPorts, DstPortRanges: anyPorts},
		{Kind: aclshm.RuleKindL3, Counter: "gre", Src4s: any4, Dst4s: any4, ProtoRanges: filter.ProtoRanges{{From: 47, To: 47}}},
		{
			Kind: aclshm.RuleKindL4, Counter: "echo or https", Src4s: any4, Dst4s: any4,
			Transports:    []aclshm.Transport{icmpHeader(layers.ICMPv4TypeEchoRequest), tcpHeader},
			SrcPortRanges: anyPorts, DstPortRanges: filter.PortRanges{{From: 443, To: 443}},
		},
		{
			Kind: aclshm.RuleKindL4, Counter: "echo reply", Src4s: any4, Dst4s: any4,
			Transports: []aclshm.Transport{icmpHeader(layers.ICMPv4TypeEchoReply)},
		},
		{Kind: aclshm.RuleKindL3, Counter: "network", ProtoRanges: anyProtos, Src6s: any6, Dst6s: any6},
		{Kind: aclshm.RuleKindL2, Counter: "fallback"},
	}
	for idx := range rules {
		rules[idx].Actions = counted(aclshm.ActionAllow)
	}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "", aclshm.WithClassifier(classifier))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	udp := udpFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolUDP), 100, 200)
	udp6 := udpFrame(t, ipv6("2001:db8::1", "2001:db8::2", layers.IPProtocolUDP), 100, 200)
	gre := payloadFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolGRE))
	echo := icmpFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolICMPv4), layers.ICMPv4TypeEchoRequest)
	reply := icmpFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolICMPv4), layers.ICMPv4TypeEchoReply)
	https := tcpFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolTCP), 100, 443, true)
	other := tcpFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolTCP), 100, 200, true)
	for _, tc := range []struct {
		name    string
		frame   []byte
		counter string
	}{
		{"empty port set does not catch UDP", udp, "udp"},
		{"IPv6 matches the network rule", udp6, "network"},
		{"GRE matches by IP protocol number", gre, "gre"},
		{"ICMP ignores the TCP port constraint", echo, "echo or https"},
		{"TCP matches the same rule on port 443", https, "echo or https"},
		{"rule following two alternatives retains its own counter", reply, "echo reply"},
		{"TCP on another port falls through", other, "fallback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := dataplane.ruleCount(t, tc.counter)
			_, err := dataplane.Round(0, 0, tc.frame)
			require.NoError(t, err)
			require.Equal(t, before+1, dataplane.ruleCount(t, tc.counter))
		})
	}
}

// Test_NewConfig_PrunesShadowedFamilies verifies that an earlier plain
// rule removes port distinctions only where both address halves match.
func Test_NewConfig_PrunesShadowedFamilies(t *testing.T) {
	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierRFC, aclshm.ClassifierDAG, aclshm.ClassifierFieldmark} {
		t.Run(string(classifier), func(t *testing.T) {
			checkShadowedFamilies(t, classifier)
		})
	}
}

// checkShadowedFamilies checks port classes and first-match counters after pruning.
func checkShadowedFamilies(t *testing.T, classifier aclshm.Classifier) {
	t.Helper()
	dataplane := newACLDataplane(t)
	first := aclshm.ACLRule{
		Kind: aclshm.RuleKindL3, Actions: counted(aclshm.ActionDeny), Counter: "first",
		Src4s: clients4, Dst4s: servers4, ProtoRanges: anyProtos,
		Src6s: []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1:0:abcd::/ffff:ffff:ffff:0:ffff::")}, Dst6s: servers6,
	}
	later := aclshm.ACLRule{
		Kind: aclshm.RuleKindL4, Actions: counted(aclshm.ActionAllow), Devices: filter.Devices{{Name: "port1"}},
		Src4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.1.0.0/16")}, Dst4s: resolver4,
		Src6s: []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1:1:abcd::1/128")}, Dst6s: servers6,
		Transports: []aclshm.Transport{udpHeader}, SrcPortRanges: anyPorts, DstPortRanges: filter.PortRanges{{From: 53, To: 53}},
	}
	partial := later
	partial.Src6s = []xnetip.BiContiguous{later.Src6s[0], xnetip.MustParseBiContiguous("2001:db8:1:1:abcd::/64")}
	partial.DstPortRanges = filter.PortRanges{{From: 54, To: 54}}
	rules := []aclshm.ACLRule{first, later, partial}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "", aclshm.WithClassifier(classifier))
	require.NoError(t, err)
	config := configOf(module)
	require.EqualValues(t, 3, config.TargetCount)
	require.EqualValues(t, 1, config.ClassifierCore4.DevAttr.Line.Size)
	if classifier == aclshm.ClassifierRFC {
		require.EqualValues(t, 1, config.ClassifierPorts4.Joint.HDim)
		require.EqualValues(t, 2, config.ClassifierPorts6.Joint.HDim)
	}
	ports4 := classifytest.Values(&config.ClassifierPorts4.DstAttr.Line)
	ports6 := classifytest.Values(&config.ClassifierPorts6.DstAttr.Line)
	require.Equal(t, ports4[0], ports4[53])
	require.Equal(t, ports4[0], ports4[54])
	require.Equal(t, ports6[0], ports6[53])
	require.NotEqual(t, ports6[0], ports6[54])
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	for _, tc := range []struct {
		name    string
		packet  network
		port    uint16
		counter string
	}{
		{"covered IPv4", ipv4("10.1.2.3", "192.0.2.53", layers.IPProtocolUDP), 53, "first"},
		{"covered IPv6", ipv6("2001:db8:1:1:abcd::1", "2001:db8:2::1", layers.IPProtocolUDP), 53, "first"},
		{"uncovered low half", ipv6("2001:db8:1:1:1234::1", "2001:db8:2::1", layers.IPProtocolUDP), 54, "rule 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := dataplane.ruleCount(t, tc.counter)
			_, err := dataplane.Round(0, 1, udpFrame(t, tc.packet, 1024, tc.port))
			require.NoError(t, err)
			require.Equal(t, before+1, dataplane.ruleCount(t, tc.counter))
		})
	}
	require.Zero(t, dataplane.ruleCount(t, "rule 1"))
}

// Test_NewConfig_RequiresSingleCoveringRule verifies that a packet
// remains visible when no earlier rule covers all its conditions.
func Test_NewConfig_RequiresSingleCoveringRule(t *testing.T) {
	dataplane := newACLDataplane(t)
	base := aclshm.ACLRule{Kind: aclshm.RuleKindL3, Actions: counted(aclshm.ActionDeny), Src4s: clients4, Dst4s: servers4, ProtoRanges: anyProtos}
	otherSource, otherDestination, otherDevice, otherProtocol, otherFragment := base, base, base, base, base
	otherSource.Src4s = servers4
	otherDestination.Dst4s = clients4
	otherDevice.Devices = filter.Devices{{Name: "port0"}}
	otherProtocol.ProtoRanges = filter.ProtoRanges{{From: 6, To: 6}}
	otherFragment.Fragment = filter.FragmentFrag
	last := base
	last.Actions = counted(aclshm.ActionAllow)
	last.Counter = "last"
	last.Dst4s = resolver4
	rules := []aclshm.ACLRule{otherSource, otherDestination, otherDevice, otherProtocol, otherFragment, last}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	_, err = dataplane.Round(0, 1, udpFrame(t, ipv4("10.1.2.3", "192.0.2.53", layers.IPProtocolUDP), 1024, 53))
	require.NoError(t, err)
	require.EqualValues(t, 1, dataplane.ruleCount(t, "last"))
}
