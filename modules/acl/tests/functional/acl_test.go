package acl_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/xnetip"
	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/bindings/go/filter"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	plain "github.com/yanet-platform/yanet2/devices/plain/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/bindings/go/cacl"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/bindings/go/cforward"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
)

// Memory sizes for the ACL functional harness.
const (
	aclCPSize  = 64 * datasize.MB
	aclDPSize  = 4 * datasize.MB
	aclMemSize = 16 * datasize.MB
)

// udpProto matches any UDP packet.
var udpProto = filter.ProtoRanges{
	filter.NewProtoRange(uint8(layers.IPProtocolUDP), filter.AnySubtype()),
}

// tcpProto matches any TCP packet.
var tcpProto = filter.ProtoRanges{
	filter.NewProtoRange(uint8(layers.IPProtocolTCP), filter.AnySubtype()),
}

// icmp4Proto matches ICMP echo request.
var icmp4Proto = filter.ProtoRanges{
	filter.NewProtoRange(uint8(layers.IPProtocolICMPv4), filter.ExactSubtype(layers.ICMPv4TypeEchoRequest)),
}

// icmp6Proto matches ICMPv6 echo request.
var icmp6Proto = filter.ProtoRanges{
	filter.NewProtoRange(uint8(layers.IPProtocolICMPv6), filter.ExactSubtype(layers.ICMPv6TypeEchoRequest)),
}

// allPorts is a port range covering every port number.
var allPorts = filter.PortRanges{{From: 0, To: 65535}}

// setupACLHarness builds a dataplane harness with the ACL module loaded and
// attaches a control-plane agent.
//
// devices is the set of logical port names to register in the harness topology.
// Cleanup is wired via tb.Cleanup in LIFO order.
func setupACLHarness(
	tb testing.TB,
	devices []string,
) (*dataplaneut.Harness, *ffi.Agent, acl.Backend) {
	tb.Helper()
	return setupACLHarnessSized(tb, devices, aclCPSize, aclMemSize)
}

// setupACLHarnessSized is the parametrized form of setupACLHarness for
// callers that need non-default CP/agent memory, e.g. a differential test
// compiling a production-scale ruleset.
//
// devices is the set of logical port names to register in the harness topology.
// Cleanup is wired via tb.Cleanup in LIFO order.
func setupACLHarnessSized(
	tb testing.TB,
	devices []string,
	cpMemory, agentMemory datasize.ByteSize,
) (*dataplaneut.Harness, *ffi.Agent, acl.Backend) {
	tb.Helper()

	cfg := dataplaneut.Config{
		CPMemory:      uint64(cpMemory),
		DPMemory:      uint64(aclDPSize),
		WorkerCount:   1,
		Devices:       devices,
		Modules:       []string{"acl", "forward"},
		DevicesToLoad: []string{"plain"},
	}
	h, err := dataplaneut.NewHarness(cfg)
	require.NoError(tb, err)
	tb.Cleanup(h.Free)

	shm := h.SharedMemory()
	agent, err := shm.AgentAttach("acl-test", 0, agentMemory)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = agent.CleanUp() })

	backend := acl.NewBackend(agent)
	return h, agent, backend
}

// applyACLRules pushes rules into a new ACL module config and publishes it to
// the dataplane. The module handle is freed via tb.Cleanup.
func applyACLRules(
	tb testing.TB,
	backend acl.Backend,
	name string,
	rules []cacl.ACLRule,
) acl.ModuleHandle {
	tb.Helper()

	handle, err := backend.NewModule(name, rules, "", "")
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = handle.Free() })

	require.NoError(tb, backend.UpdateModule(handle))
	return handle
}

// wireACLPipeline wires chain[acl:configName -> forward:sink] -> function ->
// pipeline -> plain-device topology so the harness routes packets through the
// ACL module and then forwards allowed packets to the device output stage.
//
// The input entry point is not allowed to transmit directly, so a catch-all
// forward rule with ModeOut routes any packet that survives the ACL (i.e. was
// allowed) to the output stage via pending_output.
//
// Must be called after applyACLRules, because the ACL module config must exist
// before UpdatePlainDevices resolves chain module references.
func wireACLPipeline(
	tb testing.TB,
	agent *ffi.Agent,
	device, configName string,
) {
	tb.Helper()

	sinkName := configName + "-sink"
	sinkRules := []cforward.ForwardRule{
		{
			Target:  device,
			Mode:    cforward.ModeOut,
			Counter: "sink4",
		},
		{
			Target:  device,
			Mode:    cforward.ModeOut,
			Counter: "sink6",
		},
	}
	sinkHandle, err := forward.NewBackend(agent).UpdateModule(sinkName, sinkRules)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = sinkHandle.Free() })

	require.NoError(tb, agent.UpdateFunction(ffi.FunctionConfig{
		Name: configName,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name: configName + "_chain",
				Modules: []ffi.ChainModuleConfig{
					{Type: "acl", Name: configName},
					{Type: "forward", Name: sinkName},
				},
			},
		}},
	}))
	require.NoError(tb, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      configName,
		Functions: []string{configName},
	}))
	require.NoError(tb, agent.UpdatePipeline(ffi.PipelineConfig{
		Name: "dummy",
	}))
	_, err = plain.UpdateDevices(agent, []ffi.DeviceConfig{{
		Name:   device,
		Input:  []ffi.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []ffi.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	}})
	require.NoError(tb, err)
}

// aclCounterPath returns the CounterPath for an ACL module in the test topology.
func aclCounterPath(device, configName string) dataplaneut.CounterPath {
	return dataplaneut.CounterPath{
		Device:     device,
		Pipeline:   configName,
		Function:   configName,
		Chain:      configName + "_chain",
		ModuleType: "acl",
		ModuleName: configName,
	}
}

// requireModuleCounterPackets asserts that the named size-1 module counter
// holds wantPackets at worker 0.
func requireModuleCounterPackets(
	t *testing.T,
	h *dataplaneut.Harness,
	path dataplaneut.CounterPath,
	counterName string,
	wantPackets uint64,
) {
	t.Helper()

	counters := h.SharedMemory().DPConfig(0).ModuleCounters(
		path.Device, path.Pipeline, path.Function, path.Chain,
		path.ModuleType, path.ModuleName, []string{counterName},
	)
	byName := map[string][]uint64{}
	for _, c := range counters {
		if len(c.Values) > 0 {
			byName[c.Name] = c.Values[0]
		}
	}
	vals, ok := byName[counterName]
	require.True(t, ok, "counter %q not found", counterName)
	require.GreaterOrEqual(t, len(vals), 1)
	require.Equal(t, wantPackets, vals[0], "counter %q packet count mismatch", counterName)
}

// allow4Rule builds an IPv4 ALLOW rule for the given source and destination host
// addresses and protocol range.
func allow4Rule(src4, dst4 []xnetip.Contiguous[xnetip.Network4], protos filter.ProtoRanges) cacl.ACLRule {
	return cacl.ACLRule{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         src4,
		Dst4s:         dst4,
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges:   protos,
		Fragment:      filter.FragmentAny,
	}
}

// deny4Rule builds an IPv4 DENY rule for the given source and destination host
// addresses and protocol range.
func deny4Rule(src4, dst4 []xnetip.Contiguous[xnetip.Network4], protos filter.ProtoRanges) cacl.ACLRule {
	r := allow4Rule(src4, dst4, protos)
	r.Actions = []cacl.ACLAction{{Kind: cacl.ActionDeny}}
	return r
}

// allow6Rule builds an IPv6 ALLOW rule for the given source and destination
// prefixes and protocol range.
func allow6Rule(src6, dst6 []xnetip.BiContiguous, protos filter.ProtoRanges) cacl.ACLRule {
	return cacl.ACLRule{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Src6s:         src6,
		Dst6s:         dst6,
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges:   protos,
	}
}

// Test_ACL_MixedProtocolAlternatives verifies that adding a TCP alternative
// does not remove a GRE match from an IP-scoped deny rule.
func Test_ACL_MixedProtocolAlternatives(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mixed    bool
		protocol layers.IPProtocol
		wantDrop bool
	}{
		{"GRE only denies GRE", false, layers.IPProtocolGRE, true},
		{"TCP SYN plus GRE denies GRE", true, layers.IPProtocolGRE, true},
		{"TCP SYN plus GRE denies TCP SYN", true, layers.IPProtocolTCP, true},
		{"TCP SYN plus GRE allows UDP", true, layers.IPProtocolUDP, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protocols := filter.ProtoRanges{{From: 0x2f00, To: 0x2fff}}
			if tc.mixed {
				protocols = append(protocols, filter.ProtoRange{From: 0x0602, To: 0x0602})
			}
			networks := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
			rules := []cacl.ACLRule{
				deny4Rule(networks, networks, protocols),
				allow4Rule(networks, networks, filter.ProtoRanges{{From: 0, To: 65535}}),
			}
			ethernet := layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeIPv4}
			network := layers.IPv4{Version: 4, TTL: 64, SrcIP: net.ParseIP("192.0.2.1"), DstIP: net.ParseIP("198.51.100.1"), Protocol: tc.protocol}
			var transport gopacket.SerializableLayer
			switch tc.protocol {
			case layers.IPProtocolGRE:
				transport = &layers.GRE{Protocol: layers.EthernetTypeIPv4}
			case layers.IPProtocolTCP:
				tcp := &layers.TCP{SrcPort: 12345, DstPort: 443, SYN: true}
				require.NoError(t, tcp.SetNetworkLayerForChecksum(&network))
				transport = tcp
			case layers.IPProtocolUDP:
				udp := &layers.UDP{SrcPort: 12345, DstPort: 443}
				require.NoError(t, udp.SetNetworkLayerForChecksum(&network))
				transport = udp
			}
			packetLayers := []gopacket.SerializableLayer{&ethernet, &network, transport}
			if tc.protocol == layers.IPProtocolGRE {
				packetLayers = append(packetLayers,
					&layers.IPv4{Version: 4, TTL: 64, SrcIP: net.ParseIP("203.0.113.1"), DstIP: net.ParseIP("203.0.113.2"), Protocol: layers.IPProtocolICMPv4},
					&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)},
				)
			}
			packetLayers = append(packetLayers, gopacket.Payload(make([]byte, 32)))
			packet := xpacket.LayersToPacket(t, packetLayers...)
			harness, agent, backend := setupACLHarness(t, []string{"port0"})
			applyACLRules(t, backend, "mixed", rules)
			wireACLPipeline(t, agent, "port0", "mixed")
			result, err := harness.HandlePackets(packet)
			require.NoError(t, err)
			t.Logf("protocol=%d output=%d drop=%d", tc.protocol, len(result.Output), len(result.Drop))
			if tc.wantDrop {
				assert.Empty(t, result.Output)
				assert.Len(t, result.Drop, 1)
			} else {
				assert.Len(t, result.Output, 1)
				assert.Empty(t, result.Drop)
			}
		})
	}
}

// Test_ACL_ICMPProtocolTypeCorrelation verifies that a dual-stack rule does
// not apply an IPv4 ICMP type constraint to IPv6 packets.
func Test_ACL_ICMPProtocolTypeCorrelation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mixed     bool
		icmpType  uint8
		wantAllow bool
	}{
		{"IPv6 only denies unrelated type", false, 3, false},
		{"dual stack denies IPv4 type in IPv6", true, 3, false},
		{"dual stack allows intended IPv6 type", true, 128, true},
		{"dual stack denies other IPv6 type", true, 129, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protocols := filter.ProtoRanges{{From: 0x3a80, To: 0x3a80}}
			if tc.mixed {
				protocols = append(protocols, filter.ProtoRange{From: 0x0103, To: 0x0103})
			}
			networks4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
			networks6 := []xnetip.BiContiguous{filter.UnspecifiedIPv6}
			allow := allow4Rule(networks4, networks4, protocols)
			allow.Src6s, allow.Dst6s = networks6, networks6
			deny := allow
			deny.Actions = []cacl.ACLAction{{Kind: cacl.ActionDeny}}
			deny.ProtoRanges = filter.ProtoRanges{{From: 0, To: 65535}}
			ethernet := layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeIPv6}
			network := layers.IPv6{Version: 6, HopLimit: 64, SrcIP: net.ParseIP("2001:db8::1"), DstIP: net.ParseIP("2001:db8::2"), NextHeader: layers.IPProtocolICMPv6}
			icmp := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(tc.icmpType, 0)}
			require.NoError(t, icmp.SetNetworkLayerForChecksum(&network))
			payload := gopacket.Payload(make([]byte, 48))
			if tc.icmpType == 3 {
				quotedNetwork := layers.IPv6{Version: 6, HopLimit: 1, NextHeader: layers.IPProtocolUDP, SrcIP: network.DstIP, DstIP: network.SrcIP}
				quotedUDP := layers.UDP{SrcPort: 12345, DstPort: 80}
				require.NoError(t, quotedUDP.SetNetworkLayerForChecksum(&quotedNetwork))
				quoted := gopacket.NewSerializeBuffer()
				require.NoError(t, gopacket.SerializeLayers(quoted, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, &quotedNetwork, &quotedUDP))
				payload = append(make([]byte, 4), quoted.Bytes()...)
			}
			packet := xpacket.LayersToPacket(t, &ethernet, &network, icmp, payload)
			harness, agent, backend := setupACLHarness(t, []string{"port0"})
			applyACLRules(t, backend, "correlation", []cacl.ACLRule{allow, deny})
			wireACLPipeline(t, agent, "port0", "correlation")
			result, err := harness.HandlePackets(packet)
			require.NoError(t, err)
			t.Logf("type=%d mixed=%t output=%d drop=%d", tc.icmpType, tc.mixed, len(result.Output), len(result.Drop))
			if tc.wantAllow {
				assert.Len(t, result.Output, 1)
				assert.Empty(t, result.Drop)
			} else {
				assert.Empty(t, result.Output)
				assert.Len(t, result.Drop, 1)
			}
		})
	}
}

// Test_ACL_ConfigFreeReclaimsCompilerMemory verifies that repeatedly compiling
// and freeing unpublished configurations does not consume the agent's arena.
func Test_ACL_ConfigFreeReclaimsCompilerMemory(t *testing.T) {
	_, agent, _ := setupACLHarness(t, []string{"port0"})
	for idx := range 3 {
		before := agent.BlockAllocatorFreeSize()
		config, err := cforward.NewModuleConfig(agent, "control")
		require.NoError(t, err)
		require.NoError(t, config.Free())
		after := agent.BlockAllocatorFreeSize()
		t.Logf("forward control iteration=%d before=%d after=%d", idx, before, after)
		require.Equal(t, before, after)
	}
	networks := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	rules := []cacl.ACLRule{allow4Rule(networks, networks, tcpProto)}
	for idx := range 6 {
		before := agent.BlockAllocatorFreeSize()
		config, err := cacl.NewModuleConfig(agent, "lifecycle", rules, "", "")
		require.NoError(t, err)
		require.NoError(t, config.Free())
		after := agent.BlockAllocatorFreeSize()
		t.Logf("iteration=%d before=%d after=%d lost=%d", idx, before, after, int64(before)-int64(after))
		if idx > 0 {
			assert.Equal(t, before, after, "unpublished configuration must release its allocations")
		}
	}
}

// Test_ACL_CounterNameRejectedSafely verifies that invalid counter input
// returns an error without terminating the configuration process.
func Test_ACL_CounterNameRejectedSafely(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length int
	}{
		{"maximum terminated counter succeeds", 127},
		{"unterminated counter returns error", 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executable, err := os.Executable()
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, executable, "-test.run=^Test_ACL_CounterNameProcess$", "-test.v", "-test.timeout=20s")
			command.Env = append(os.Environ(), "ACL_REPRO_COUNTER_LENGTH="+strconv.Itoa(tc.length))
			output, err := command.CombinedOutput()
			t.Logf("counter_length=%d process_error=%v\n%s", tc.length, err, output)
			require.NoError(t, ctx.Err())
			require.NoError(t, err)
		})
	}
}

// Test_ACL_CounterNameProcess verifies counter rejection in an isolated process
// so a native cleanup failure cannot terminate unrelated diagnostic cases.
func Test_ACL_CounterNameProcess(t *testing.T) {
	lengthText := os.Getenv("ACL_REPRO_COUNTER_LENGTH")
	if lengthText == "" {
		t.Skip("subprocess only")
	}
	length, err := strconv.Atoi(lengthText)
	require.NoError(t, err)
	_, agent, _ := setupACLHarness(t, []string{"port0"})
	networks := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	rule := allow4Rule(networks, networks, tcpProto)
	rule.Counter = strings.Repeat("a", length)
	t.Logf("creating configuration with counter_length=%d", length)
	config, err := cacl.NewModuleConfig(agent, "counter", []cacl.ACLRule{rule}, "", "")
	if length == 128 {
		require.Error(t, err)
		require.Nil(t, config)
		t.Logf("configuration rejected: %v", err)
	} else {
		require.NoError(t, err)
		require.NoError(t, config.Free())
	}
}

// TestACL_NoMatch_Drop verifies that a packet not matched by any rule is
// dropped and the acl_no_match counter increments.
func TestACL_NoMatch_Drop(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	icmp4 := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}
	// Rule matches a different source address, so the test packet misses it.
	rules := []cacl.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.10.10.10/255.255.255.255")},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			icmp4Proto,
		),
	}
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp4)

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "no-match packet must not reach output")
	require.Len(t, result.Drop, 1, "no-match packet must be dropped")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_no_match", 1)
}

// Test_ACLService_UpdateConfig_ConcurrentCompiles verifies that two configs
// compiled at the same time on one agent each publish their own verdict.
func Test_ACLService_UpdateConfig_ConcurrentCompiles(t *testing.T) {
	udpRules := func(kind aclpb.ActionKind) []*aclpb.Rule {
		return []*aclpb.Rule{{
			Actions: []*aclpb.Action{{Kind: kind}},
			Devices: []*filterpb.Device{{Name: "port0"}},
			// 0.0.0.0/0.0.0.0: the explicit zero address and zero mask match all.
			Sources4:      []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}},
			Destinations4: []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}},
			// UDP (17) with any subtype: proto in the high byte.
			ProtoRanges:   []*filterpb.ProtoRange{{From: 17 << 8, To: 17<<8 | 0xFF}},
			SrcPortRanges: []*filterpb.PortRange{{From: 0, To: 65535}},
			DstPortRanges: []*filterpb.PortRange{{From: 0, To: 65535}},
		}}
	}
	pass := udpRules(aclpb.ActionKind_ACTION_KIND_PASS)
	deny := udpRules(aclpb.ActionKind_ACTION_KIND_DENY)

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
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

	// A round holds two published and two compiling configs, which the
	// production default agent memory fits even with sanitizer red zones.
	h, agent, backend := setupACLHarnessSized(t, []string{"port0"}, 128*datasize.MB, 64*datasize.MB)
	svc := acl.NewACLService(backend)

	verdictCounters := func(config string) map[string]uint64 {
		path := aclCounterPath("port0", config)
		return dataplaneut.SingleValueCounters(h.SharedMemory().DPConfig(0).ModuleCounters(
			path.Device, path.Pipeline, path.Function, path.Chain,
			path.ModuleType, path.ModuleName, []string{"acl_action_deny", "acl_no_match"},
		))
	}

	for round := range 50 {
		// Swapping the verdicts every round makes every update compile.
		rulesA, rulesB := pass, deny
		denyA := false
		if round%2 == 1 {
			rulesA, rulesB = deny, pass
			denyA = true
		}

		var group errgroup.Group
		group.Go(func() error {
			_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "a", Rules: rulesA})
			return err
		})
		group.Go(func() error {
			_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "b", Rules: rulesB})
			return err
		})
		require.NoError(t, group.Wait())

		if round == 0 {
			wireACLPipeline(t, agent, "port0", "a")
			wireACLPipeline(t, agent, "port0", "b")
		}

		cases := []struct {
			config string
			denies bool
		}{
			{config: "a", denies: denyA},
			{config: "b", denies: !denyA},
		}
		for _, tc := range cases {
			_, err := plain.UpdateDevices(agent, []ffi.DeviceConfig{{
				Name:   "port0",
				Input:  []ffi.DevicePipelineConfig{{Name: tc.config, Weight: 1}},
				Output: []ffi.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
			}})
			require.NoError(t, err)

			before := verdictCounters(tc.config)
			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			after := verdictCounters(tc.config)

			wantOutputs, wantDenies := 1, uint64(0)
			if tc.denies {
				wantOutputs, wantDenies = 0, 1
			}
			require.Len(t, result.Output, wantOutputs, "round %d: config %q output", round, tc.config)
			require.Equal(t, wantDenies, after["acl_action_deny"]-before["acl_action_deny"],
				"round %d: config %q deny verdicts", round, tc.config)
			require.Zero(t, after["acl_no_match"]-before["acl_no_match"],
				"round %d: config %q must match its rule", round, tc.config)
		}
	}
}

// TestACL_TCP_SYNFlag verifies the proto subtype byte selects on TCP flags.
//
// A rule that targets TCP with exact subtype 0x02 (SYN only) matches a
// SYN-only handshake packet and misses a RST-only packet.
func TestACL_TCP_SYNFlag(t *testing.T) {
	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges: filter.ProtoRanges{
			filter.NewProtoRange(uint8(layers.IPProtocolTCP), filter.ExactSubtype(0x02)),
		},
	}}

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	synTCP := layers.TCP{SrcPort: 12345, DstPort: 80, SYN: true}
	synTCP.SetNetworkLayerForChecksum(&ip4)
	synPkt := xpacket.LayersToPacket(t, &eth, &ip4, &synTCP)

	rstTCP := layers.TCP{SrcPort: 12345, DstPort: 80, RST: true}
	rstTCP.SetNetworkLayerForChecksum(&ip4)
	rstPkt := xpacket.LayersToPacket(t, &eth, &ip4, &rstTCP)

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	t.Run("syn_matches", func(t *testing.T) {
		result, err := h.HandlePackets(synPkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "SYN packet must match the SYN-only rule")
	})

	t.Run("rst_no_match", func(t *testing.T) {
		result, err := h.HandlePackets(rstPkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 0, "RST packet must not match the SYN-only rule")
	})
}

// TestACL_Allow_UDP_IPv4 verifies that a UDP IPv4 packet matching an ALLOW
// rule passes through and increments acl_action_allow.
func TestACL_Allow_UDP_IPv4(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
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

	rules := []cacl.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "UDP ALLOW packet must reach output")
	require.Empty(t, result.Drop, "UDP ALLOW packet must not be dropped")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// Test_ACL_ProtocolAlternatives_ICMPFamilies verifies that an ICMP type
// alternative applies only to its authored IP protocol, not the other family.
func Test_ACL_ProtocolAlternatives_ICMPFamilies(t *testing.T) {
	for _, tc := range []struct {
		name     string
		family6  bool
		icmpType uint8
		allow    bool
	}{
		{"ipv4 destination unreachable allowed", false, 3, true},
		{"ipv4 echo denied", false, 8, false},
		{"ipv6 echo allowed", true, 128, true},
		{"ipv6 destination unreachable denied", true, 1, false},
		{"ipv6 time exceeded denied", true, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := allow4Rule(
				[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				filter.ProtoRanges{{From: 0x0103, To: 0x0103}, {From: 0x3a80, To: 0x3a80}},
			)
			rule.Src6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
			rule.Dst6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
			fallback := rule
			fallback.ProtoRanges = filter.ProtoRanges{{From: 0, To: 65535}}
			fallback.Actions = []cacl.ACLAction{{Kind: cacl.ActionDeny}}
			harness, agent, backend := setupACLHarness(t, []string{"port0"})
			applyACLRules(t, backend, "test", []cacl.ACLRule{rule, fallback})
			wireACLPipeline(t, agent, "port0", "test")
			ethernet := layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeIPv4}
			var packet gopacket.Packet
			if tc.family6 {
				ethernet.EthernetType = layers.EthernetTypeIPv6
				ip := layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolICMPv6, SrcIP: net.ParseIP("2001:db8::1"), DstIP: net.ParseIP("2001:db8::2")}
				icmp := layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(tc.icmpType, 0)}
				require.NoError(t, icmp.SetNetworkLayerForChecksum(&ip))
				quotedIP := layers.IPv6{Version: 6, HopLimit: 1, NextHeader: layers.IPProtocolUDP, SrcIP: ip.DstIP, DstIP: ip.SrcIP}
				quotedUDP := layers.UDP{SrcPort: 12345, DstPort: 80}
				require.NoError(t, quotedUDP.SetNetworkLayerForChecksum(&quotedIP))
				quoted := gopacket.NewSerializeBuffer()
				require.NoError(t, gopacket.SerializeLayers(quoted, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, &quotedIP, &quotedUDP))
				packet = xpacket.LayersToPacket(t, &ethernet, &ip, &icmp, gopacket.Payload(append(make([]byte, 4), quoted.Bytes()...)))
			} else {
				ip := layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4, SrcIP: net.ParseIP("192.0.2.1"), DstIP: net.ParseIP("192.0.2.2")}
				icmp := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(tc.icmpType, 0)}
				quotedIP := layers.IPv4{Version: 4, TTL: 1, Protocol: layers.IPProtocolUDP, SrcIP: ip.DstIP, DstIP: ip.SrcIP}
				quotedUDP := layers.UDP{SrcPort: 12345, DstPort: 80}
				require.NoError(t, quotedUDP.SetNetworkLayerForChecksum(&quotedIP))
				quoted := gopacket.NewSerializeBuffer()
				require.NoError(t, gopacket.SerializeLayers(quoted, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, &quotedIP, &quotedUDP))
				packet = xpacket.LayersToPacket(t, &ethernet, &ip, &icmp, gopacket.Payload(quoted.Bytes()))
			}
			result, err := harness.HandlePackets(packet)
			require.NoError(t, err)
			t.Logf("family6=%t type=%d output=%d drop=%d expectedAllow=%t frame=%x", tc.family6, tc.icmpType, len(result.Output), len(result.Drop), tc.allow, packet.Data())
			assert.Equal(t, tc.allow, len(result.Output) == 1)
			assert.Equal(t, !tc.allow, len(result.Drop) == 1)
		})
	}
}

// Test_ACL_ProtocolAlternatives_TCPAndGRE verifies that a TCP flag restriction
// does not suppress the independent GRE alternative of the same deny rule.
func Test_ACL_ProtocolAlternatives_TCPAndGRE(t *testing.T) {
	for _, tc := range []struct {
		name     string
		greOnly  bool
		protocol layers.IPProtocol
		syn      bool
		deny     bool
	}{
		{"mixed rule denies GRE", false, layers.IPProtocolGRE, false, true},
		{"GRE only rule denies GRE", true, layers.IPProtocolGRE, false, true},
		{"mixed rule denies TCP SYN", false, layers.IPProtocolTCP, true, true},
		{"mixed rule allows TCP ACK", false, layers.IPProtocolTCP, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protocols := filter.ProtoRanges{{From: 0x0602, To: 0x0602}, {From: 0x2f00, To: 0x2fff}}
			if tc.greOnly {
				protocols = protocols[1:]
			}
			rule := deny4Rule(
				[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				protocols,
			)
			fallback := rule
			fallback.ProtoRanges = filter.ProtoRanges{{From: 0, To: 65535}}
			fallback.Actions = []cacl.ACLAction{{Kind: cacl.ActionAllow}}
			harness, agent, backend := setupACLHarness(t, []string{"port0"})
			applyACLRules(t, backend, "test", []cacl.ACLRule{rule, fallback})
			wireACLPipeline(t, agent, "port0", "test")
			ethernet := layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeIPv4}
			ip := layers.IPv4{Version: 4, TTL: 64, Protocol: tc.protocol, SrcIP: net.ParseIP("192.0.2.1"), DstIP: net.ParseIP("192.0.2.2")}
			var packet gopacket.Packet
			if tc.protocol == layers.IPProtocolTCP {
				tcp := layers.TCP{SrcPort: 12345, DstPort: 80, SYN: tc.syn, ACK: !tc.syn}
				require.NoError(t, tcp.SetNetworkLayerForChecksum(&ip))
				packet = xpacket.LayersToPacket(t, &ethernet, &ip, &tcp)
			} else {
				gre := layers.GRE{Protocol: layers.EthernetTypeIPv4}
				inner := layers.IPv4{Version: 4, TTL: 32, Protocol: layers.IPProtocolICMPv4, SrcIP: net.ParseIP("198.51.100.1"), DstIP: net.ParseIP("198.51.100.2")}
				icmp := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(8, 0)}
				packet = xpacket.LayersToPacket(t, &ethernet, &ip, &gre, &inner, &icmp)
			}
			result, err := harness.HandlePackets(packet)
			require.NoError(t, err)
			t.Logf("protocol=%d greOnly=%t output=%d drop=%d expectedDeny=%t frame=%x", tc.protocol, tc.greOnly, len(result.Output), len(result.Drop), tc.deny, packet.Data())
			assert.Equal(t, tc.deny, len(result.Drop) == 1)
			assert.Equal(t, !tc.deny, len(result.Output) == 1)
		})
	}
}

// Test_ACL_ModuleConfig_CounterLength verifies that an overlong counter returns
// an error without crashing, while shorter counters still compile.
func Test_ACL_ModuleConfig_CounterLength(t *testing.T) {
	if length := os.Getenv("ACL_COUNTER_CHILD_LENGTH"); length != "" {
		count, err := strconv.Atoi(length)
		require.NoError(t, err)
		_, agent, _ := setupACLHarness(t, []string{"port0"})
		rule := allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			filter.ProtoRanges{{From: 0, To: 65535}},
		)
		rule.Counter = strings.Repeat("a", count)
		t.Logf("calling public constructor with %d non-NUL ASCII counter bytes", count)
		config, err := cacl.NewModuleConfig(agent, "test", []cacl.ACLRule{rule}, "", "")
		if count == 128 {
			require.Error(t, err)
			t.Logf("constructor returned: %v", err)
		} else {
			require.NoError(t, err)
			require.NoError(t, config.Free())
		}
		return
	}
	for _, count := range []int{0, 16, 127, 128} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^Test_ACL_ModuleConfig_CounterLength$", "-test.v", "-test.timeout=15s")
			command.Env = append(os.Environ(), "ACL_COUNTER_CHILD_LENGTH="+strconv.Itoa(count))
			output, err := command.CombinedOutput()
			t.Logf("counterBytes=%d processError=%v output:\n%s", count, err, output)
			require.NoError(t, err)
		})
	}
}

// Test_ACL_ModuleConfig_FreeReclaimsAllocator verifies that repeated successful
// unpublished configurations return allocator capacity after warm-up.
func Test_ACL_ModuleConfig_FreeReclaimsAllocator(t *testing.T) {
	for _, family := range []string{"forward", "empty", "ipv4", "ipv6", "dual"} {
		t.Run(family, func(t *testing.T) {
			harness, agent, _ := setupACLHarness(t, []string{"port0"})
			var rules []cacl.ACLRule
			if family != "empty" && family != "forward" {
				rule := allow4Rule(
					[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
					[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
					filter.ProtoRanges{{From: 0x1100, To: 0x11ff}},
				)
				if family != "ipv4" {
					rule.Src6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
					rule.Dst6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
				}
				if family == "ipv6" {
					rule.Src4s, rule.Dst4s = nil, nil
				}
				rules = []cacl.ACLRule{rule}
			}
			var warmed uint64
			for idx := range 12 {
				before := agent.BlockAllocatorFreeSize()
				var config interface{ Free() error }
				var err error
				if family == "forward" {
					config, err = cforward.NewModuleConfig(agent, "test")
				} else {
					config, err = cacl.NewModuleConfig(agent, "test", rules, "", "")
				}
				require.NoError(t, err)
				live := agent.BlockAllocatorFreeSize()
				if idx == 0 {
					for _, info := range harness.SharedMemory().DPConfig(0).Agents() {
						for _, instance := range info.Instances {
							for _, node := range instance.MemoryTree {
								t.Logf("live context: %+v", node)
							}
						}
					}
				}
				require.NoError(t, config.Free())
				after := agent.BlockAllocatorFreeSize()
				t.Logf("cycle=%d before=%d live=%d after=%d unreclaimed=%d", idx, before, live, after, int64(before)-int64(after))
				if idx == 0 {
					warmed = after
				}
			}
			t.Logf("remaining contexts: %+v", harness.SharedMemory().DPConfig(0).Agents())
			assert.Equal(t, warmed, agent.BlockAllocatorFreeSize(), "unpublished configs must not retain more memory per cycle")
		})
	}
}

// TestACL_Deny_UDP_IPv4 verifies that a UDP IPv4 packet matching a DENY rule
// is dropped and increments acl_action_deny.
func TestACL_Deny_UDP_IPv4(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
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

	rules := []cacl.ACLRule{
		deny4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "UDP DENY packet must not reach output")
	require.Len(t, result.Drop, 1, "UDP DENY packet must be dropped")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_deny", 1)
}

// TestACL_PortRange_UDP verifies that port-range filtering works correctly for
// UDP packets via the filter_ip4_port branch.
func TestACL_PortRange_UDP(t *testing.T) {
	// Rule allows UDP dst ports 150-450 only.
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}

	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 150, To: 450}},
		ProtoRanges:   udpProto,
	}}

	t.Run("in_range", func(t *testing.T) {
		udp := layers.UDP{SrcPort: 12345, DstPort: 300}
		udp.SetNetworkLayerForChecksum(&ip4)
		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "UDP dst port 300 in range [150,450] must pass")
		require.Empty(t, result.Drop)
	})

	t.Run("out_of_range", func(t *testing.T) {
		udp := layers.UDP{SrcPort: 12345, DstPort: 600}
		udp.SetNetworkLayerForChecksum(&ip4)
		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Empty(t, result.Output, "UDP dst port 600 outside range [150,450] must be dropped")
		require.Len(t, result.Drop, 1)
	})
}

// TestACL_PortRange_BatchResultsAdvance verifies that per-packet port-filter
// results are consumed with advancing indices across a single packet batch.
func TestACL_PortRange_BatchResultsAdvance(t *testing.T) {
	t.Run("ipv4_udp_filter_ip4_port", func(t *testing.T) {
		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
		}
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolUDP,
			SrcIP:    net.ParseIP("192.0.2.1"),
			DstIP:    net.ParseIP("10.0.0.1"),
		}

		rules := []cacl.ACLRule{{
			Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{},
			Dst6s:         []xnetip.BiContiguous{},
			SrcPortRanges: allPorts,
			DstPortRanges: filter.PortRanges{{From: 150, To: 450}},
			ProtoRanges:   udpProto,
		}}

		missUDP := layers.UDP{SrcPort: 12345, DstPort: 600}
		missUDP.SetNetworkLayerForChecksum(&ip4)
		missPkt := xpacket.LayersToPacket(t, &eth, &ip4, &missUDP)

		matchUDP := layers.UDP{SrcPort: 12345, DstPort: 300}
		matchUDP.SetNetworkLayerForChecksum(&ip4)
		matchPkt := xpacket.LayersToPacket(t, &eth, &ip4, &matchUDP)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		result, err := h.HandlePackets(missPkt, matchPkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		require.Len(t, result.Drop, 1)
	})

	t.Run("ipv6_tcp_filter_ip6_port", func(t *testing.T) {
		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv6,
		}
		ip6 := layers.IPv6{
			Version:    6,
			HopLimit:   64,
			NextHeader: layers.IPProtocolTCP,
			SrcIP:      net.ParseIP("2001:db8::1"),
			DstIP:      net.ParseIP("2001:db8::2"),
		}

		rules := []cacl.ACLRule{{
			Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
			Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			SrcPortRanges: allPorts,
			DstPortRanges: filter.PortRanges{{From: 150, To: 450}},
			ProtoRanges:   tcpProto,
		}}

		missTCP := layers.TCP{SrcPort: 12345, DstPort: 600, SYN: true}
		missTCP.SetNetworkLayerForChecksum(&ip6)
		missPkt := xpacket.LayersToPacket(t, &eth, &ip6, &missTCP)

		matchTCP := layers.TCP{SrcPort: 12345, DstPort: 300, SYN: true}
		matchTCP.SetNetworkLayerForChecksum(&ip6)
		matchPkt := xpacket.LayersToPacket(t, &eth, &ip6, &matchTCP)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		result, err := h.HandlePackets(missPkt, matchPkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		require.Len(t, result.Drop, 1)
	})
}

// TestACL_Subnet_IPv4 verifies that a /24 source CIDR rule correctly allows
// packets from within the subnet.
func TestACL_Subnet_IPv4(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		// Host 192.0.2.100 is inside the /24 subnet 192.0.2.0/24.
		SrcIP: net.ParseIP("192.0.2.100"),
		DstIP: net.ParseIP("10.0.0.1"),
	}
	udp := layers.UDP{SrcPort: 12345, DstPort: 80}
	udp.SetNetworkLayerForChecksum(&ip4)
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

	rules := []cacl.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "source inside /24 subnet must match ALLOW rule")
	require.Empty(t, result.Drop)
}

// TestACL_TCP_IPv4 verifies that a TCP rule routes through the
// filter_ip4_port branch (TCP + port ranges).
func TestACL_TCP_IPv4(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	tcp := layers.TCP{SrcPort: 12345, DstPort: 443, SYN: true}
	tcp.SetNetworkLayerForChecksum(&ip4)
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &tcp)

	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges:   tcpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "TCP ALLOW packet via filter_ip4_port must reach output")
	require.Empty(t, result.Drop)

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// TestACL_ICMP_IPv4 verifies that an ICMP echo request matching a rule goes
// through the filter_ip4 branch (no port filter for ICMP).
func TestACL_ICMP_IPv4(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	icmp4 := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp4)

	// ICMP has no port concept, so the rule uses the ip4 filter, not ip4_port.
	rules := []cacl.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			icmp4Proto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "ICMP echo request matching filter_ip4 rule must reach output")
	require.Empty(t, result.Drop)

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// TestACL_IPv6_TCP verifies that a TCP IPv6 packet routes through the
// filter_ip6_port branch and is allowed.
func TestACL_IPv6_TCP(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv6,
	}
	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolTCP,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}
	tcp := layers.TCP{SrcPort: 12345, DstPort: 443, SYN: true}
	tcp.SetNetworkLayerForChecksum(&ip6)
	pkt := xpacket.LayersToPacket(t, &eth, &ip6, &tcp)

	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges:   tcpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "IPv6 TCP ALLOW packet via filter_ip6_port must reach output")
	require.Empty(t, result.Drop)

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// TestACL_IPv6_ICMP verifies that an ICMPv6 echo request routes through the
// filter_ip6 branch (no port filter for ICMPv6) and is allowed.
func TestACL_IPv6_ICMP(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv6,
	}
	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolICMPv6,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}
	icmp6 := layers.ICMPv6{
		TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0),
	}
	icmp6.SetNetworkLayerForChecksum(&ip6)
	pkt := xpacket.LayersToPacket(t, &eth, &ip6, &icmp6)

	rules := []cacl.ACLRule{
		allow6Rule(
			[]xnetip.BiContiguous{filter.UnspecifiedIPv6},
			[]xnetip.BiContiguous{filter.UnspecifiedIPv6},
			icmp6Proto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "ICMPv6 echo request matching filter_ip6 rule must reach output")
	require.Empty(t, result.Drop)

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// TestACL_Overlapping_RulePriority verifies that when multiple rules match a
// packet, the ACL handler selects the action with the lowest rule index via
// the min-action logic in acl_handle_packets.
//
// Rule 0 (index 0): ALLOW for /31 (192.0.2.0-192.0.2.1)
// Rule 1 (index 1): DENY  for /28 (192.0.2.0-192.0.2.15)
// Rule 2 (index 2): ALLOW for /24 (192.0.2.0/24)
// Rule 3 (index 3): DENY  for /16 (192.0.0.0/16)
//
// A packet from 192.0.2.1 (/31) matches rules 0, 1, 2, 3 — min index is 0
// (ALLOW). A packet from 192.0.2.5 (/28 but not /31) matches rules 1, 2, 3 —
// min index is 1 (DENY). A packet from 192.0.2.100 (/24 but not /28) matches
// rules 2 and 3 — min index is 2 (ALLOW). A packet from 192.0.10.1 (/16 but
// not /24) matches only rule 3 — min index is 3 (DENY).
func TestACL_Overlapping_RulePriority(t *testing.T) {
	rules := []cacl.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/255.255.255.254")},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, udpProto,
		),
		deny4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/255.255.255.240")},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, udpProto,
		),
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
		deny4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.0.0/16")},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}

	t.Run("allow_/31", func(t *testing.T) {
		ip := ip4
		ip.SrcIP = net.ParseIP("192.0.2.1")
		udp := layers.UDP{SrcPort: 12345, DstPort: 80}
		udp.SetNetworkLayerForChecksum(&ip)
		pkt := xpacket.LayersToPacket(t, &eth, &ip, &udp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "source in /31 (rule 0 = ALLOW) must pass")
		require.Empty(t, result.Drop)
	})

	t.Run("deny_/28", func(t *testing.T) {
		ip := ip4
		ip.SrcIP = net.ParseIP("192.0.2.5")
		udp := layers.UDP{SrcPort: 12345, DstPort: 80}
		udp.SetNetworkLayerForChecksum(&ip)
		pkt := xpacket.LayersToPacket(t, &eth, &ip, &udp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Empty(t, result.Output, "source in /28 (rule 1 = DENY) must be dropped")
		require.Len(t, result.Drop, 1)
	})

	t.Run("allow_/24", func(t *testing.T) {
		ip := ip4
		ip.SrcIP = net.ParseIP("192.0.2.100")
		udp := layers.UDP{SrcPort: 12345, DstPort: 80}
		udp.SetNetworkLayerForChecksum(&ip)
		pkt := xpacket.LayersToPacket(t, &eth, &ip, &udp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "source in /24 (rule 2 = ALLOW) must pass")
		require.Empty(t, result.Drop)
	})

	t.Run("deny_/16", func(t *testing.T) {
		ip := ip4
		ip.SrcIP = net.ParseIP("192.0.10.1")
		udp := layers.UDP{SrcPort: 12345, DstPort: 80}
		udp.SetNetworkLayerForChecksum(&ip)
		pkt := xpacket.LayersToPacket(t, &eth, &ip, &udp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Empty(t, result.Output, "source in /16 (rule 3 = DENY) must be dropped")
		require.Len(t, result.Drop, 1)
	})
}

// TestACL_NonIP_Drop verifies that a non-IP packet (ARP) is dropped and
// increments acl_no_match when no vlan/L2-only rule matches.
//
// An ARP packet has no IP header, so neither the ip4 nor ip6 branch is taken.
// With no matching vlan rule (the vlan filter result is FILTER_RULE_INVALID),
// target stays NULL and the packet is counted as no_match and dropped.
func TestACL_NonIP_Drop(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("ff:ff:ff:ff:ff:ff")),
		EthernetType: layers.EthernetTypeARP,
	}
	arp := layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   4,
		Operation:         layers.ARPRequest,
		SourceHwAddress:   xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		SourceProtAddress: net.ParseIP("10.0.0.1").To4(),
		DstHwAddress:      net.HardwareAddr{0, 0, 0, 0, 0, 0},
		DstProtAddress:    net.ParseIP("10.0.0.2").To4(),
	}
	pkt := xpacket.LayersToPacket(t, &eth, &arp)

	// The rule only matches UDP IPv4 — it is invisible to the vlan filter for
	// the ARP packet, so the vlan filter returns FILTER_RULE_INVALID.
	rules := []cacl.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "non-IP ARP packet must not reach output")
	require.Len(t, result.Drop, 1, "non-IP ARP packet must be dropped")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_no_match", 1)
}

// serializeFragPacket serializes layers into a raw Ethernet frame and returns
// it as a gopacket.Packet without asserting that all layers decoded cleanly.
//
// Used for fragment packets whose inner payload cannot be decoded by gopacket
// because no L4 header is present (or the layer type is reported as Fragment).
func serializeFragPacket(t *testing.T, lyrs ...gopacket.SerializableLayer) gopacket.Packet {
	t.Helper()

	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{
		FixLengths:       true,
		ComputeChecksums: true,
	}
	require.NoError(t, gopacket.SerializeLayers(buf, opts, lyrs...))
	return xpacket.ParseEtherPacket(buf.Bytes())
}

// TestACL_Counters exercises both size-2 per-rule COUNT counters and size-1
// action counters to verify the counter semantics documented in
// modules/acl/api/controlplane.c.
func TestACL_Counters(t *testing.T) {
	t.Run("per_rule_count_action", func(t *testing.T) {
		// Rule: COUNT (size 2: packets+bytes) then ALLOW.
		rules := []cacl.ACLRule{{
			Actions:       []cacl.ACLAction{{Kind: cacl.ActionCount}, {Kind: cacl.ActionAllow}},
			Counter:       "acl_http",
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{},
			Dst6s:         []xnetip.BiContiguous{},
			SrcPortRanges: allPorts,
			DstPortRanges: allPorts,
			ProtoRanges:   udpProto,
		}}

		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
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
		pktSize := uint64(len(pkt.Data()))

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		for range 3 {
			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
		}

		path := aclCounterPath("port0", "test")
		dataplaneut.RequireRuleCounter(t, h, path, "acl_http", 3, 3*pktSize)
	})

	t.Run("multiple_named_counters", func(t *testing.T) {
		// Two rules, each with a distinct named counter, matched by different
		// source IPs.  Verifies that per-rule COUNT counters are independent.
		rules := []cacl.ACLRule{
			{
				Actions:       []cacl.ACLAction{{Kind: cacl.ActionCount}, {Kind: cacl.ActionAllow}},
				Counter:       "http",
				Devices:       filter.Devices{{Name: "port0"}},
				Src4s:         []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.1/255.255.255.255")},
				Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				Src6s:         []xnetip.BiContiguous{},
				Dst6s:         []xnetip.BiContiguous{},
				SrcPortRanges: allPorts,
				DstPortRanges: allPorts,
				ProtoRanges:   udpProto,
			},
			{
				Actions:       []cacl.ACLAction{{Kind: cacl.ActionCount}, {Kind: cacl.ActionAllow}},
				Counter:       "dns",
				Devices:       filter.Devices{{Name: "port0"}},
				Src4s:         []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.2/255.255.255.255")},
				Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				Src6s:         []xnetip.BiContiguous{},
				Dst6s:         []xnetip.BiContiguous{},
				SrcPortRanges: allPorts,
				DstPortRanges: allPorts,
				ProtoRanges:   udpProto,
			},
		}

		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
		}
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolUDP,
			SrcIP:    net.ParseIP("10.0.0.1"),
			DstIP:    net.ParseIP("10.1.0.1"),
		}

		// Build a packet from 10.0.0.1 (matches rule 0, counter "http").
		udp0 := layers.UDP{SrcPort: 12345, DstPort: 80}
		udp0.SetNetworkLayerForChecksum(&ip4)
		pkt0 := xpacket.LayersToPacket(t, &eth, &ip4, &udp0)
		pktSize0 := uint64(len(pkt0.Data()))

		// Build a packet from 10.0.0.2 (matches rule 1, counter "dns").
		ip4b := ip4
		ip4b.SrcIP = net.ParseIP("10.0.0.2")
		udp1 := layers.UDP{SrcPort: 53, DstPort: 53}
		udp1.SetNetworkLayerForChecksum(&ip4b)
		pkt1 := xpacket.LayersToPacket(t, &eth, &ip4b, &udp1)
		pktSize1 := uint64(len(pkt1.Data()))

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		// Send 3 packets through rule 0.
		for range 3 {
			result, err := h.HandlePackets(pkt0)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
		}

		// Send 2 packets through rule 1.
		for range 2 {
			result, err := h.HandlePackets(pkt1)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
		}

		path := aclCounterPath("port0", "test")
		dataplaneut.RequireRuleCounter(t, h, path, "http", 3, 3*pktSize0)
		dataplaneut.RequireRuleCounter(t, h, path, "dns", 2, 2*pktSize1)
	})

	t.Run("rules_counters_via_service", func(t *testing.T) {
		// GetRulesCounters serves the per-rule counters of a config applied
		// through the service, while Metrics reports no per-rule counters.
		pbRules := []*aclpb.Rule{{
			Actions: []*aclpb.Action{
				{Kind: aclpb.ActionKind_ACTION_KIND_COUNT},
				{Kind: aclpb.ActionKind_ACTION_KIND_PASS},
			},
			Counter: "svc_counter",
			Devices: []*filterpb.Device{{Name: "port0"}},
			// 0.0.0.0/0.0.0.0: the explicit zero address and zero mask match all.
			Sources4:      []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}},
			Destinations4: []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}},
			// UDP (17) with any subtype: proto in the high byte.
			ProtoRanges:   []*filterpb.ProtoRange{{From: 17 << 8, To: 17<<8 | 0xFF}},
			SrcPortRanges: []*filterpb.PortRange{{From: 0, To: 65535}},
			DstPortRanges: []*filterpb.PortRange{{From: 0, To: 65535}},
		}}

		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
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
		pktSize := uint64(len(pkt.Data()))

		h, agent, _ := setupACLHarness(t, []string{"port0"})
		svc := acl.NewACLService(acl.NewBackend(agent))
		_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
			Name:  "test",
			Rules: pbRules,
		})
		require.NoError(t, err)
		wireACLPipeline(t, agent, "port0", "test")

		for range 3 {
			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
		}

		named, err := svc.GetRulesCounters(t.Context(), &aclpb.GetRulesCountersRequest{Name: "test"})
		require.NoError(t, err)
		require.Len(t, named.GetCounters(), 1)
		got := named.GetCounters()[0]
		require.Equal(t, "test", got.GetConfig())
		require.Equal(t, "port0", got.GetDevice())
		require.Equal(t, "test", got.GetPipeline())
		require.Equal(t, "test", got.GetFunction())
		require.Equal(t, "test_chain", got.GetChain())
		require.Equal(t, "svc_counter", got.GetCounter())
		require.Equal(t, uint64(3), got.GetPackets())
		require.Equal(t, 3*pktSize, got.GetBytes())

		all, err := svc.GetRulesCounters(t.Context(), &aclpb.GetRulesCountersRequest{})
		require.NoError(t, err)
		require.Len(t, all.GetCounters(), 1)

		// ModuleCounters returns the predefined counters only; the
		// rule counter is served through the runtime-kind tag query.
		path := aclCounterPath("port0", "test")
		moduleCounters := h.SharedMemory().DPConfig(0).ModuleCounters(
			path.Device, path.Pipeline, path.Function, path.Chain,
			path.ModuleType, path.ModuleName, []string{"svc_counter"},
		)
		require.Empty(t, moduleCounters)
		ruleCounters := dataplaneut.RuleCounters(t, h, path, []string{"svc_counter"})
		require.Len(t, ruleCounters, 1)

		collected, err := svc.Metrics(t.Context())
		require.NoError(t, err)
		metricNames := make(map[string]struct{}, len(collected))
		for _, metric := range collected {
			metricNames[metric.GetName()] = struct{}{}
		}
		require.NotContains(t, metricNames, "acl_rule_packets")
		require.NotContains(t, metricNames, "acl_rule_bytes")
		require.Contains(t, metricNames, "acl_action_allow_packets")

		ruleMetrics, err := svc.RuleMetrics(t.Context(), &aclpb.GetMetricsRulesRequest{})
		require.NoError(t, err)

		byName := make(map[string]*commonpb.Metric, len(ruleMetrics))
		for _, metric := range ruleMetrics {
			byName[metric.GetName()] = metric
			require.NotContains(t, metric.GetName(), "acl_action_")
		}

		rulePackets, ok := byName["acl_rule_packets"]
		require.True(t, ok, "rule metrics must carry acl_rule_packets")
		require.Equal(t, uint64(3), rulePackets.GetCounter())

		ruleBytes, ok := byName["acl_rule_bytes"]
		require.True(t, ok, "rule metrics must carry acl_rule_bytes")
		require.Equal(t, 3*pktSize, ruleBytes.GetCounter())

		labels := make(map[string]string, len(rulePackets.GetLabels()))
		for _, label := range rulePackets.GetLabels() {
			labels[label.GetName()] = label.GetValue()
		}
		require.Equal(t, "svc_counter", labels["counter"])
		require.Equal(t, "test", labels["config"])
		require.Equal(t, "port0", labels["device"])

		ruleMetricNames := func(req *aclpb.GetMetricsRulesRequest) []string {
			t.Helper()

			got, err := svc.RuleMetrics(t.Context(), req)
			require.NoError(t, err)

			names := make([]string, 0, len(got))
			for _, metric := range got {
				names = append(names, metric.GetName())
			}

			return names
		}

		for _, selected := range []*aclpb.GetMetricsRulesRequest{
			{Config: "test"},
			{Device: "port0"},
			{Pipeline: "test"},
			{Function: "test"},
			{Chain: "test_chain"},
			{Config: "test", Device: "port0", Chain: "test_chain"},
		} {
			require.Contains(t, ruleMetricNames(selected), "acl_rule_packets",
				"selector %v must select the installed position", selected,
			)
		}

		for _, excluded := range []*aclpb.GetMetricsRulesRequest{
			{Config: "other"},
			{Device: "port9"},
			{Chain: "other_chain"},
			{Config: "test", Device: "port9"},
		} {
			require.Empty(t, ruleMetricNames(excluded),
				"selector %v must exclude the installed position", excluded,
			)
		}

		_, err = svc.GetRulesCounters(t.Context(), &aclpb.GetRulesCountersRequest{Name: "missing"})
		require.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("default_counter_name", func(t *testing.T) {
		// A rule with no Counter field causes the C config layer to synthesise
		// the name "rule 0" (0-based index).  Verifies the synthetic name is
		// observable from the harness.
		rules := []cacl.ACLRule{{
			Actions: []cacl.ACLAction{{Kind: cacl.ActionCount}, {Kind: cacl.ActionAllow}},
			// Counter intentionally left empty — C layer synthesises "rule 0".
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{},
			Dst6s:         []xnetip.BiContiguous{},
			SrcPortRanges: allPorts,
			DstPortRanges: allPorts,
			ProtoRanges:   udpProto,
		}}

		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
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
		pktSize := uint64(len(pkt.Data()))

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		for range 2 {
			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
		}

		path := aclCounterPath("port0", "test")
		dataplaneut.RequireRuleCounter(t, h, path, "rule 0", 2, 2*pktSize)
	})

	t.Run("named_counter_no_count_action", func(t *testing.T) {
		// A rule with a named Counter but no ACTION_COUNT registers the counter
		// unconditionally (counter_registry_register is called per-target in the
		// C config layer regardless of actions), but the counter stays at zero
		// because ACTION_COUNT is what increments it at packet-processing time.
		rules := []cacl.ACLRule{{
			Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
			Counter:       "unused",
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{},
			Dst6s:         []xnetip.BiContiguous{},
			SrcPortRanges: allPorts,
			DstPortRanges: allPorts,
			ProtoRanges:   udpProto,
		}}

		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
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

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "ALLOW-only rule must pass the packet")
		require.Empty(t, result.Drop)

		// The "unused" counter is registered but stays at zero because no
		// ACTION_COUNT is present in the rule's action list.
		path := aclCounterPath("port0", "test")
		dataplaneut.RequireRuleCounter(t, h, path, "unused", 0, 0)
		requireModuleCounterPackets(t, h, path, "acl_action_allow", 1)
	})

	t.Run("action_counters_size1", func(t *testing.T) {
		// Two rules: first allows packets from 10.0.0.1, second denies from 10.0.0.2.
		rules := []cacl.ACLRule{
			allow4Rule(
				[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.1/255.255.255.255")},
				[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				udpProto,
			),
			deny4Rule(
				[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.2/255.255.255.255")},
				[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				udpProto,
			),
		}

		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
		}
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolUDP,
			SrcIP:    net.ParseIP("192.0.2.1"),
			DstIP:    net.ParseIP("10.0.0.1"),
		}

		makeUDP := func(srcIP string) layers.UDP {
			ip := ip4
			ip.SrcIP = net.ParseIP(srcIP)
			udp := layers.UDP{SrcPort: 12345, DstPort: 80}
			udp.SetNetworkLayerForChecksum(&ip)
			return udp
		}

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, agent, "port0", "test")

		// Send two allow packets (from 10.0.0.1).
		for range 2 {
			ip := ip4
			ip.SrcIP = net.ParseIP("10.0.0.1")
			udp := makeUDP("10.0.0.1")
			pkt := xpacket.LayersToPacket(t, &eth, &ip, &udp)
			_, err := h.HandlePackets(pkt)
			require.NoError(t, err)
		}

		// Send one deny packet (from 10.0.0.2).
		{
			ip := ip4
			ip.SrcIP = net.ParseIP("10.0.0.2")
			udp := makeUDP("10.0.0.2")
			pkt := xpacket.LayersToPacket(t, &eth, &ip, &udp)
			_, err := h.HandlePackets(pkt)
			require.NoError(t, err)
		}

		path := aclCounterPath("port0", "test")
		requireModuleCounterPackets(t, h, path, "acl_action_allow", 2)
		requireModuleCounterPackets(t, h, path, "acl_action_deny", 1)
	})
}

// TestACL_Log_AllowPasses verifies that ACTION_LOG is a non-terminating no-op
// and the subsequent ACTION_ALLOW is reached, allowing the packet through.
//
// Covers the ACTION_LOG case in the action switch and the ACTION_ALLOW goto
// in the same target's action list.
func TestACL_Log_AllowPasses(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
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

	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionLog}, {Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges:   udpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	assert.Len(t, result.Output, 1, "LOG+ALLOW packet must reach output")
	assert.Empty(t, result.Drop, "LOG+ALLOW packet must not be dropped")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// TestACL_NoTerminatingAction_Drop verifies the no-terminating-action path.
//
// A rule with only ACTION_COUNT causes the inner loop to exit without hitting
// goto apply. The code falls through into the apply label with allow=false,
// incrementing acl_action_non_term and then acl_action_deny before dropping.
// The per-rule COUNT counter also increments.
func TestACL_NoTerminatingAction_Drop(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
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
	pktSize := uint64(len(pkt.Data()))

	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionCount}},
		Counter:       "acl_count_only",
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges:   udpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	assert.Empty(t, result.Output, "count-only packet must not reach output")
	assert.Len(t, result.Drop, 1, "count-only packet must be dropped")

	path := aclCounterPath("port0", "test")
	requireModuleCounterPackets(t, h, path, "acl_action_non_term", 1)
	requireModuleCounterPackets(t, h, path, "acl_action_deny", 1)
	dataplaneut.RequireRuleCounter(t, h, path, "acl_count_only", 1, pktSize)
}

// TestACL_IPv4Fragment_FirstFragment documents the parser's behavior for the
// first fragment of a UDP datagram (FragOffset=0, MF=1).
//
// The first fragment carries the full L4 header, so the parser reads the real
// UDP source and destination ports. A port-based ALLOW rule that matches those
// ports therefore allows the packet through. This is the expected behavior.
func TestACL_IPv4Fragment_FirstFragment(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	// First fragment: MoreFragments=1, FragOffset=0 — carries the L4 header.
	ip4.Protocol = layers.IPProtocolUDP
	ip4.Flags = layers.IPv4MoreFragments
	ip4.FragOffset = 0
	udp := layers.UDP{SrcPort: 12345, DstPort: 80}
	udp.SetNetworkLayerForChecksum(&ip4)

	// The serializeFragPacket helper is used because gopacket decodes this as a
	// Fragment layer (not a UDP layer) on the receive side, which would cause
	// LayersToPacket to report an error layer.
	pkt := serializeFragPacket(t, &eth, &ip4, &udp)

	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 80, To: 80}},
		ProtoRanges:   udpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	// First fragment has a real L4 header so port matching succeeds.
	assert.Len(t, result.Output, 1, "first fragment with matching ports must be allowed")
	assert.Empty(t, result.Drop)

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// TestACL_IPv4Fragment_LaterFragment_PortRule asserts that a non-first IPv4
// fragment does NOT match a port-based rule, because the fragment carries no
// transport header and therefore no readable ports.
func TestACL_IPv4Fragment_LaterFragment_PortRule(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	// Non-first fragment: FragOffset=8 (64 bytes into the original datagram),
	// MF=0 — no L4 header, just raw payload.
	ip4.Protocol = layers.IPProtocolUDP
	ip4.Flags = 0
	ip4.FragOffset = 8

	// The fragment carries only flow payload; a port rule cannot match
	// because no UDP header is available to read ports from.
	payload := gopacket.Payload([]byte{0x00, 0x00, 0x00, 0x50, 0xAA, 0xBB, 0xCC, 0xDD})

	pkt := serializeFragPacket(t, &eth, &ip4, payload)

	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 80, To: 80}},
		ProtoRanges:   udpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	assert.Empty(t, result.Output, "non-first fragment must NOT match port-based rule")
	require.Len(t, result.Drop, 1, "non-first fragment must be dropped")
	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_no_match", 1)
}

// TestACL_IPv4Fragment_LaterFragment_NoPortRule verifies that a non-first
// IPv4 fragment matches a rule that uses only IP-level and protocol criteria.
//
// The fragment keeps its declared protocol, so a protocol-range rule matches
// it even though no UDP header is present: the fragment passes through
// unchanged.
func TestACL_IPv4Fragment_LaterFragment_NoPortRule(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	ip4.Flags = 0
	ip4.FragOffset = 8

	payload := gopacket.Payload([]byte{0xDE, 0xAD, 0xBE, 0xEF, 0x01, 0x02, 0x03, 0x04})
	pkt := serializeFragPacket(t, &eth, &ip4, payload)

	rules := []cacl.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	assert.Len(t, result.Output, 1, "non-first fragment must be allowed by IP-only rule")
	assert.Empty(t, result.Drop)
	assert.True(t, bytes.Equal(result.Output[0].RawData, pkt.Data()),
		"an allowed fragment must pass through byte-identical")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// TestACL_IPv6Fragment_FirstFragment documents the parser's behavior for the
// first fragment of an IPv6 TCP datagram.
//
// The IPv6 parser walks the Fragment extension header (IPPROTO_FRAGMENT),
// advances offset past the 8-byte fragment header, and sets transport_header.type
// to TCP. For a first fragment (FragmentOffset=0) the TCP header immediately
// follows, so port matching operates on the real TCP ports.
func TestACL_IPv6Fragment_FirstFragment(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv6,
	}
	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolIPv6Fragment,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}
	// IPv6 with a Fragment extension header: NextHeader -> Fragment -> TCP.

	frag := layers.IPv6Fragment{
		NextHeader:     layers.IPProtocolTCP,
		FragmentOffset: 0,
		MoreFragments:  true,
		Identification: 0x12345678,
	}

	tcp := layers.TCP{SrcPort: 54321, DstPort: 443, SYN: true}
	tcp.SetNetworkLayerForChecksum(&ip6)

	pkt := serializeFragPacket(t, &eth, &ip6, &frag, &tcp)

	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 443, To: 443}},
		ProtoRanges:   tcpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	// First fragment: real TCP header is present, port 443 matches the rule.
	assert.Len(t, result.Output, 1, "IPv6 first fragment with matching TCP port must be allowed")
	assert.Empty(t, result.Drop)

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// TestACL_IPv6Fragment_LaterFragment asserts that a non-first IPv6 fragment
// does NOT match a port-based rule, because the fragment carries no transport
// header and therefore no readable ports. A few payload bytes are enough:
// the fragment parses regardless of the missing transport header.
func TestACL_IPv6Fragment_LaterFragment(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv6,
	}
	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolIPv6Fragment,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}

	// Non-first fragment: FragmentOffset=8 (64 bytes in), MoreFragments=false.
	frag := layers.IPv6Fragment{
		NextHeader:     layers.IPProtocolTCP,
		FragmentOffset: 8,
		MoreFragments:  false,
		Identification: 0x12345678,
	}

	// Flow payload only: deliberately shorter than any TCP header.
	payload := gopacket.Payload([]byte{0x00, 0x01, 0xBB, 0x00, 0x00, 0x00, 0x00, 0x50})

	pkt := serializeFragPacket(t, &eth, &ip6, &frag, payload)

	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 443, To: 443}},
		ProtoRanges:   tcpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	assert.Empty(t, result.Output, "non-first fragment must NOT match port-based rule")
	require.Len(t, result.Drop, 1, "non-first fragment must be dropped")
	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_no_match", 1)
}

// rawIPv4Frame builds an unpadded Ethernet frame carrying an IPv4 header set
// from the given DF/MF flags, 8-byte-unit fragment offset and protocol
// number, followed by the payload verbatim. No serializer padding is added,
// so a short fragment stays short.
func rawIPv4Frame(
	dontFragment, moreFragments bool,
	offsetUnits uint16,
	proto layers.IPProtocol,
	payload []byte,
) []byte {
	frame := make([]byte, 14+20+len(payload))
	copy(frame[0:6], []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66})
	copy(frame[6:12], []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
	binary.BigEndian.PutUint16(frame[12:14], 0x0800)
	frame[14] = 0x45
	binary.BigEndian.PutUint16(frame[16:18], uint16(20+len(payload)))
	fragmentField := offsetUnits
	if moreFragments {
		fragmentField |= 1 << 13
	}
	if dontFragment {
		fragmentField |= 1 << 14
	}
	binary.BigEndian.PutUint16(frame[20:22], fragmentField)
	frame[22] = 64
	frame[23] = byte(proto)
	copy(frame[26:30], net.IP{192, 0, 2, 1}.To4())
	copy(frame[30:34], net.IP{10, 0, 0, 1}.To4())
	copy(frame[34:], payload)
	return frame
}

// TestACL_Fragment_ProtoRuleDeclaredProtocol verifies that a proto-based TCP
// rule classifies a non-initial fragment by its declared protocol: the
// fragment matches the rule without any transport header being read, and an
// unfragmented DF-only packet with the same addresses matches as before.
func TestACL_Fragment_ProtoRuleDeclaredProtocol(t *testing.T) {
	rules := []cacl.ACLRule{{
		Actions:       []cacl.ACLAction{{Kind: cacl.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges:   tcpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	fragment := rawIPv4Frame(true, true, 1, layers.IPProtocolTCP, make([]byte, 8))
	result, err := h.HandleSegmentedPackets([][]byte{fragment})
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"a non-initial fragment must match the rule by its declared protocol")
	assert.Empty(t, result.Drop)
	assert.True(t, bytes.Equal(result.Output[0], fragment),
		"an allowed fragment must pass through byte-identical")

	dfOnly := rawIPv4Frame(true, false, 0, layers.IPProtocolTCP, bytes.Repeat([]byte{0x51}, 20))
	result, err = h.HandleSegmentedPackets([][]byte{dfOnly})
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "an unfragmented DF-only packet must match the proto rule")
	assert.Empty(t, result.Drop)
	assert.True(t, bytes.Equal(result.Output[0], dfOnly),
		"an allowed packet must pass through byte-identical")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 2)
}

// TestACL_Fragment_TCPFragRuleDeny verifies that an explicit deny rule for
// fragmented TCP catches a non-initial TCP fragment while the same fragment
// of a UDP flow and unfragmented TCP traffic fall through to the allow rule:
// the fragmentation condition keeps its offset-based meaning, and the
// protocol condition keeps its declared-protocol meaning.
func TestACL_Fragment_TCPFragRuleDeny(t *testing.T) {
	allProtos := filter.ProtoRanges{{From: 0, To: 65535}}
	deny := allow4Rule(
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		tcpProto,
	)
	deny.Actions = []cacl.ACLAction{{Kind: cacl.ActionDeny}}
	deny.Fragment = filter.FragmentFrag
	rules := []cacl.ACLRule{
		deny,
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			allProtos,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	tcpFragment := rawIPv4Frame(false, true, 1, layers.IPProtocolTCP, make([]byte, 8))
	result, err := h.HandleSegmentedPackets([][]byte{tcpFragment})
	require.NoError(t, err)
	assert.Empty(t, result.Output, "a non-initial TCP fragment must be denied by the TCP FRAG rule")
	require.Len(t, result.Drop, 1, "a non-initial TCP fragment must be dropped")

	udpFragment := rawIPv4Frame(false, true, 1, layers.IPProtocolUDP, make([]byte, 8))
	result, err = h.HandleSegmentedPackets([][]byte{udpFragment})
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"a non-initial UDP fragment must fall through to the allow rule")
	assert.Empty(t, result.Drop)

	dfOnly := rawIPv4Frame(true, false, 0, layers.IPProtocolTCP, bytes.Repeat([]byte{0x51}, 20))
	result, err = h.HandleSegmentedPackets([][]byte{dfOnly})
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"unfragmented TCP must not be denied by the FRAG rule")
	assert.Empty(t, result.Drop)

	mfFirst := rawIPv4Frame(false, true, 0, layers.IPProtocolTCP, bytes.Repeat([]byte{0x51}, 20))
	result, err = h.HandleSegmentedPackets([][]byte{mfFirst})
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"a first TCP fragment must not be denied by the offset-based FRAG rule")
	assert.Empty(t, result.Drop)

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_deny", 1)
	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 3)
}

// TestACL_Fragment_ProtoZeroRuleSkipsFragments verifies that a rule for
// protocol 0 does not catch fragments of other protocols: the declared
// protocol of a non-initial fragment never collapses into the protocol-0
// class, while a real protocol-0 packet still matches the rule.
func TestACL_Fragment_ProtoZeroRuleSkipsFragments(t *testing.T) {
	protoZero := filter.ProtoRanges{{From: 0, To: 255}}
	allProtos := filter.ProtoRanges{{From: 0, To: 65535}}
	zeroDeny := allow4Rule(
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		protoZero,
	)
	zeroDeny.Actions = []cacl.ACLAction{{Kind: cacl.ActionDeny}}
	rules := []cacl.ACLRule{
		zeroDeny,
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			allProtos,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, agent, "port0", "test")

	tcpFragment := rawIPv4Frame(true, true, 1, layers.IPProtocolTCP, make([]byte, 8))
	result, err := h.HandleSegmentedPackets([][]byte{tcpFragment})
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"a non-initial TCP fragment must not match the protocol-0 rule")
	assert.Empty(t, result.Drop)
	assert.True(t, bytes.Equal(result.Output[0], tcpFragment),
		"the fragment must pass through byte-identical")

	protoZeroPacket := rawIPv4Frame(true, false, 0, 0x00, bytes.Repeat([]byte{0x51}, 20))
	result, err = h.HandleSegmentedPackets([][]byte{protoZeroPacket})
	require.NoError(t, err)
	assert.Empty(t, result.Output,
		"a real protocol-0 packet must still match the protocol-0 rule")
	require.Len(t, result.Drop, 1, "a real protocol-0 packet must be denied")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_deny", 1)
	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}
