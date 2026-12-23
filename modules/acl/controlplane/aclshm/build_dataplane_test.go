//go:build linux && (amd64 || arm64)

package aclshm_test

import (
	"fmt"
	"net"
	"syscall"
	"testing"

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
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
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
	dataplane := newACLDataplane(t)
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", mixedRules(), "", "")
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
	dataplane := newACLDataplane(t)
	// Only IPv6 networks longer than 64 bits fill the table that joins the
	// halves of an address.
	host6 := []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::1/128")}
	rules := append(mixedRules(), aclshm.ACLRule{Kind: aclshm.RuleKindL3, Devices: filter.Devices{{Name: "*"}}, ProtoRanges: anyProtos, Actions: counted(aclshm.ActionAllow), Src6s: host6, Dst6s: host6})
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)

	dataplane.RequireModuleSliceChecks(t, dataplane.owner, module, 32)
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
			Kind: aclshm.RuleKindL4, Devices: filter.Devices{{Name: "*"}},
			Actions:    allow,
			Counter:    fmt.Sprintf("rule%d", idx%64),
			Src4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(fmt.Sprintf("10.%d.%d.0/24", idx/256%256, idx%256))},
			Dst4s:      servers4,
			Src6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous(fmt.Sprintf("2001:db8:%x::/48", idx))},
			Dst6s:      servers6,
			Transports: []*aclpb.Transport{tcpHeader},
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
		Kind: aclshm.RuleKindL3, Devices: filter.Devices{{Name: "*"}},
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

// Test_NewConfig_ExplicitLayers verifies that empty sets cannot win a
// first match across L2, L3 and L4 rules.
func Test_NewConfig_ExplicitLayers(t *testing.T) {
	dataplane := newACLDataplane(t)
	rules := []aclshm.ACLRule{
		{Kind: aclshm.RuleKindL3, Counter: "empty family"},
		{Kind: aclshm.RuleKindL3, Counter: "crossed", Src4s: any4, Dst6s: any6},
		{Kind: aclshm.RuleKindL4, Counter: "empty protocol", Src4s: any4, Dst4s: any4, SrcPortRanges: anyPorts, DstPortRanges: anyPorts},
		{Kind: aclshm.RuleKindL4, Counter: "empty ports", Src4s: any4, Dst4s: any4, Transports: []*aclpb.Transport{udpHeader}, DstPortRanges: anyPorts},
		{Kind: aclshm.RuleKindL4, Counter: "udp", Src4s: any4, Dst4s: any4, Transports: []*aclpb.Transport{udpHeader}, SrcPortRanges: anyPorts, DstPortRanges: anyPorts},
		{Kind: aclshm.RuleKindL3, Counter: "gre", Src4s: any4, Dst4s: any4, ProtoRanges: filter.ProtoRanges{{From: 47, To: 47}}},
		{Kind: aclshm.RuleKindL3, Counter: "network", ProtoRanges: anyProtos, Src6s: any6, Dst6s: any6},
		{Kind: aclshm.RuleKindL2, Counter: "fallback"},
	}
	for idx := range rules {
		rules[idx].Devices = filter.Devices{{Name: "*"}}
		rules[idx].Actions = counted(aclshm.ActionAllow)
	}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	udp := udpFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolUDP), 100, 200)
	udp6 := udpFrame(t, ipv6("2001:db8::1", "2001:db8::2", layers.IPProtocolUDP), 100, 200)
	gre := payloadFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolGRE))
	for _, tc := range []struct {
		frame   []byte
		counter string
	}{
		{udp, "udp"}, {udp6, "network"}, {gre, "gre"},
		{tcpFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolTCP), 100, 200, true), "fallback"},
	} {
		t.Run(tc.counter, func(t *testing.T) {
			before := dataplane.ruleCount(t, tc.counter)
			_, err := dataplane.Round(0, 0, tc.frame)
			require.NoError(t, err)
			require.Equal(t, before+1, dataplane.ruleCount(t, tc.counter))
		})
	}
}

// Test_NewConfig_DeviceGlobs verifies that late bindings preserve every
// matching rule and its order across exact and overlapping selectors.
func Test_NewConfig_DeviceGlobs(t *testing.T) {
	dataplane := newACLDataplane(t)
	mixed := mixedRules()
	rules := []aclshm.ACLRule{mixed[0], mixed[1], mixed[2], mixed[6], mixed[0]}
	rules[0].Devices = filter.Devices{{Name: "missing*"}}
	rules[2].Devices = filter.Devices{{Name: "*0"}, {Name: "p?rt[!1]"}}
	rules[3].Devices = filter.Devices{{Name: "port[0-1]"}}
	rules[4].Devices = filter.Devices{{Name: "port*"}}
	rules[4].Counter = "fallback"
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	const client = "10.1.1.1"
	const server = "192.0.2.10"
	web := tcpFrame(t, ipv4(client, server, layers.IPProtocolTCP), 40000, 80, false)
	dns := udpFrame(t, ipv4(client, "192.0.2.53", layers.IPProtocolUDP), 1, 2)
	gre := payloadFrame(t, ipv4(client, server, layers.IPProtocolGRE))
	for _, tc := range []struct {
		device  uint16
		frame   []byte
		counter string
	}{
		{0, web, "web"}, {1, web, "fallback"}, {0, dns, "rule 2"}, {1, dns, "fallback"}, {0, gre, "tunnels"}, {1, gre, "tunnels"},
	} {
		before := dataplane.ruleCount(t, tc.counter)
		_, err := dataplane.Round(0, tc.device, tc.frame)
		require.NoError(t, err)
		require.Equal(t, before+1, dataplane.ruleCount(t, tc.counter), "%s on port%d", tc.counter, tc.device)
	}
}

// Test_NewConfig_InvalidDeviceGlob verifies that failed compilation rejects the rule.
func Test_NewConfig_InvalidDeviceGlob(t *testing.T) {
	dataplane := newACLDataplane(t)
	rules := mixedRules()
	rules[0].Devices = filter.Devices{{Name: "port["}}
	_, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.ErrorIs(t, err, aclshm.ErrInvalidRule)
}

// Test_NewConfig_DeviceFallback verifies that a device selected only by an
// IPv4 rule cannot match the explicit fallback in the L2 projection.
func Test_NewConfig_DeviceFallback(t *testing.T) {
	dataplane := newACLDataplane(t)
	rules := mixedRules()[:2]
	rules[0].Devices = filter.Devices{{Name: ""}}
	rules[1].Devices = filter.Devices{{Name: "port[0]"}}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	frame := tcpFrame(t, ipv4("10.1.1.1", "192.0.2.10", layers.IPProtocolTCP), 40000, 80, false)
	_, err = dataplane.Round(0, 0, frame)
	require.NoError(t, err)
	require.Equal(t, uint64(1), dataplane.ruleCount(t, "web"))
	_, err = dataplane.Round(0, 1, frame)
	require.NoError(t, err)
	require.Equal(t, uint64(1), dataplane.ruleCount(t, "l2"))
}

// Test_NewConfig_EmptyDevices verifies that no layer can match an omitted
// device list and that an explicit star still reaches both devices.
func Test_NewConfig_EmptyDevices(t *testing.T) {
	dataplane := newACLDataplane(t)
	rules := []aclshm.ACLRule{
		{Kind: aclshm.RuleKindL2, Counter: "empty l2"},
		{Kind: aclshm.RuleKindL3, Counter: "empty l3", Src4s: any4, Dst4s: any4, ProtoRanges: anyProtos},
		{Kind: aclshm.RuleKindL4, Counter: "empty l4", Devices: filter.Devices{}, Src4s: any4, Dst4s: any4, Transports: []*aclpb.Transport{udpHeader}, SrcPortRanges: anyPorts, DstPortRanges: anyPorts},
		{Kind: aclshm.RuleKindL2, Counter: "all", Devices: filter.Devices{{Name: "*"}}},
	}
	for idx := range rules {
		rules[idx].Actions = counted(aclshm.ActionAllow)
	}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", rules, "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)
	frame := udpFrame(t, ipv4("10.1.1.1", "192.0.2.1", layers.IPProtocolUDP), 100, 200)
	for _, port := range []uint16{0, 1} {
		_, err := dataplane.Round(0, port, frame)
		require.NoError(t, err)
	}
	require.Equal(t, uint64(2), dataplane.ruleCount(t, "all"))
	for _, rule := range rules[:3] {
		require.Zero(t, dataplane.ruleCount(t, rule.Counter))
	}
}
