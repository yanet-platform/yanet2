package acl_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/common/metricsfb/metricstest"
	metricsfb "github.com/yanet-platform/yanet2/common/metricsfb/v1"
	nativeagent "github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/tests/acltest"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// Memory sizes for the ACL functional harness.
const (
	aclCPSize  = 64 * datasize.MB
	aclDPSize  = 4 * datasize.MB
	aclMemSize = 8 * datasize.MB
)

var (
	udpProto = []aclshm.Transport{{Protocol: aclshm.TransportUDP}}
	tcpProto = []aclshm.Transport{{Protocol: aclshm.TransportTCP}}
	tcpSYN   = []aclshm.Transport{{
		Protocol: aclshm.TransportTCP,
		TCPFlags: aclshm.TCPFlags{Value: 1 << 1, Mask: 1<<1 | 1<<4},
	}}
	icmp4Proto = []aclshm.Transport{{Protocol: aclshm.TransportICMPv4, ICMPTypes: []uint32{layers.ICMPv4TypeEchoRequest}}}
	icmp6Proto = []aclshm.Transport{{Protocol: aclshm.TransportICMPv6, ICMPTypes: []uint32{layers.ICMPv6TypeEchoRequest}}}
	allPorts   = filter.PortRanges{{To: 65535}}
	allProtos  = filter.ProtoRanges{{To: 255}}
	greProto   = filter.ProtoRanges{{From: 47, To: 47}}
)

// ip4Rule selects IP numbers even on packets without a transport header.
func ip4Rule(src, dst []xnetip.Contiguous[xnetip.Network4], protocols filter.ProtoRanges, action uint32) aclshm.ACLRule {
	return aclshm.ACLRule{Kind: aclshm.RuleKindL3, Src4s: src, Dst4s: dst, Devices: filter.Devices{{Name: "port0"}}, ProtoRanges: protocols, Actions: []aclshm.ACLAction{{Kind: action}}}
}

// setupACLHarness builds a dataplane harness with the ACL module loaded and
// attaches a control-plane agent.
//
// devices is the set of logical port names to register in the harness topology.
// Cleanup is wired via tb.Cleanup in LIFO order.
func setupACLHarness(
	tb testing.TB,
	devices []string,
) (*nativetest.Dataplane, *nativeagent.Agent, acl.Backend) {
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
) (*nativetest.Dataplane, *nativeagent.Agent, acl.Backend) {
	tb.Helper()

	cfg := nativetest.Config{
		CPMemory: uint64(cpMemory),
		DPMemory: uint64(aclDPSize),
		Workers:  1,
		Devices:  devices,
		Modules:  []string{"acl", "forward"},
	}
	h := nativetest.NewDataplane(tb, cfg)
	agent := h.AttachAgent(tb, "acl-test", uint64(agentMemory))

	backend := newBackend(tb, h, agent)
	return h, agent, backend
}

// newBackend delivers every ACL publication to the harness workers.
func newBackend(tb testing.TB, h *nativetest.Dataplane, agent *nativeagent.Agent) acl.Backend {
	tb.Helper()
	return acl.NewBackend(agent, cpconfig.WithDelivery(h.Deliver))
}

// applyACLRules pushes rules into a new ACL module config and publishes it to
// the dataplane. The module handle is freed via tb.Cleanup.
func applyACLRules(
	tb testing.TB,
	backend acl.Backend,
	name string,
	rules []aclshm.ACLRule,
) acl.ModuleHandle {
	tb.Helper()

	handle, err := backend.NewModule(name, rules, "", "")
	require.NoError(tb, err)
	tb.Cleanup(func() {
		if err := handle.Free(); !errors.Is(err, cpconfig.ErrStillReferenced) {
			require.NoError(tb, err)
		}
	})

	require.NoError(tb, backend.UpdateModule(handle))
	return handle
}

// wireACLPipeline wires chain[acl:configName -> forward:sink] -> function ->
// pipeline -> plain-device topology so the harness routes packets through the
// ACL module and then forwards allowed packets to the device output stage.
//
// The input entry point is not allowed to transmit directly, so a catch-all
// forward rule with ModeOut routes any packet that survives the ACL (i.e. was
// allowed) to the output stage, which counts as a reschedule.
//
// Must be called after applyACLRules, because the ACL module config must exist
// before UpdatePlainDevices resolves chain module references.
func wireACLPipeline(
	tb testing.TB,
	h *nativetest.Dataplane,
	agent *nativeagent.Agent,
	device, configName string,
) {
	tb.Helper()

	sinkName := configName + "-sink"
	sinkRules := []forwardshm.ForwardRule{
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     device,
			Mode:       forwardshm.ModeOut,
			Counter:    "sink4",
		},
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     device,
			Mode:       forwardshm.ModeOut,
			Counter:    "sink6",
		},
	}
	forwardtest.PublishSink(tb, h, agent, sinkName, sinkRules)

	h.WireInput(tb, agent, device, configName, []cpconfig.ChainModuleConfig{
		{Type: "acl", Name: configName},
		{Type: "forward", Name: sinkName},
	})
}

// aclCounterPath locates an ACL module in the test topology.
func aclCounterPath(device, configName string) zone.ModulePosition {
	return zone.ModulePosition{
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
	h *nativetest.Dataplane,
	path zone.ModulePosition,
	counterName string,
	wantPackets uint64,
) {
	t.Helper()

	values := nativetest.SingleValueCounters(h.ModuleCounters(t, path, []string{counterName}))
	packets, ok := values[counterName]
	require.True(t, ok, "counter %q missing a packet count", counterName)
	require.Equal(t, wantPackets, packets, "counter %q packet count mismatch", counterName)
}

// requireModuleCounterBytes asserts that the named size-2 module counter
// holds wantBytes in its byte slot at worker 0.
func requireModuleCounterBytes(
	t *testing.T,
	h *nativetest.Dataplane,
	path zone.ModulePosition,
	counterName string,
	wantBytes uint64,
) {
	t.Helper()

	counters := h.ModuleCounters(
		t,
		path,
		[]string{counterName},
	)
	for _, counter := range counters {
		if counter.Name == counterName && len(counter.Values) > 0 {
			require.GreaterOrEqual(t, len(counter.Values[0]), 2)
			require.Equal(t, wantBytes, counter.Values[0][1], "counter %q byte count mismatch", counterName)
			return
		}
	}
	require.Failf(t, "counter not found", "counter %q not found", counterName)
}

// allow4Rule builds an IPv4 ALLOW rule for the given source and destination host
// addresses and transport alternatives.
func allow4Rule(src4, dst4 []xnetip.Contiguous[xnetip.Network4], protos []aclshm.Transport) aclshm.ACLRule {
	return aclshm.ACLRule{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         src4,
		Dst4s:         dst4,
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		Transports:    protos,
		Fragment:      filter.FragmentAny,
	}
}

// deny4Rule builds an IPv4 DENY rule for the given source and destination host
// addresses and transport alternatives.
func deny4Rule(src4, dst4 []xnetip.Contiguous[xnetip.Network4], protos []aclshm.Transport) aclshm.ACLRule {
	r := allow4Rule(src4, dst4, protos)
	r.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionDeny}}
	return r
}

// allow6Rule builds an IPv6 ALLOW rule for the given source and destination
// prefixes and transport alternatives.
func allow6Rule(src6, dst6 []xnetip.BiContiguous, protos []aclshm.Transport) aclshm.ACLRule {
	return aclshm.ACLRule{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Src6s:         src6,
		Dst6s:         dst6,
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		Transports:    protos,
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
	rules := []aclshm.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.10.10.10/255.255.255.255")},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			icmp4Proto,
		),
	}
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp4)

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "no-match packet must not reach output")
	require.Len(t, result.Drop, 1, "no-match packet must be dropped")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_no_match", 1)
}

// denyAll is a rule that drops every packet and counts it as "denied".
var denyAll = aclshm.ACLRule{
	Kind:    aclshm.RuleKindL2,
	Counter: "denied",
	Actions: []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionDeny}},
}

// overtakenBackend runs an update after each counter read, which puts the
// update halfway through what the service reads.
//
// An update that fails fails the read too. The service reads on a goroutine
// of its own, where the test cannot be failed directly.
type overtakenBackend struct {
	acl.Backend

	update func() error
}

func (m *overtakenBackend) ModuleCounters(generation *zone.Generation, position zone.ModulePosition, names []string) ([]zone.Counter, error) {
	counters, err := generation.ModuleCounters(position, names)
	return counters, errors.Join(err, m.update())
}

func (m *overtakenBackend) CountersByTags(generation *zone.Generation, tags []zone.CounterTag) ([]zone.CounterGroup, error) {
	groups, err := generation.Counters(tags)
	return groups, errors.Join(err, m.update())
}

// Test_ACLService_OvertakenReads_FollowReplacement verifies that a read a
// replacement of the config overtakes reports the compile metadata and the
// continued counters of the replacement alone, and that one overtaken on
// every attempt asks to be repeated.
func Test_ACLService_OvertakenReads_FollowReplacement(t *testing.T) {
	cases := []struct {
		name string
		read func(svc *acl.ACLService) (map[string]float64, error)
		want map[string]float64
	}{
		{
			name: "metrics",
			read: func(svc *acl.ACLService) (map[string]float64, error) {
				values := map[string]float64{}
				samples, err := svc.Metrics(t.Context())
				for _, sample := range samples {
					values[sample.Name] += sample.Gauge + float64(sample.Counter)
				}
				return values, err
			},
			want: map[string]float64{"acl_filter_rule_count_l2": 2, "acl_action_deny_packets": 1},
		},
		{
			name: "rule counters",
			read: func(svc *acl.ACLService) (map[string]float64, error) {
				values := map[string]float64{}
				counters, err := svc.RuleCounters(t.Context(), acl.RulePosition{})
				if err != nil {
					return nil, err
				}
				for counter := range counters {
					values[counter.Name] += float64(counter.Packets)
				}
				return values, nil
			},
			want: map[string]float64{"denied": 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, agent, published := setupACLHarness(t, []string{"port0"})
			backend := &overtakenBackend{Backend: published}
			svc := acl.NewACLService(backend)
			packet := multibatchPacket(t, kindICMP4Allow, 0)
			var rules []aclshm.ACLRule
			// Each replacement holds one more rule and drops one more packet.
			replace := func() error {
				rules = append(rules, denyAll)
				if _, err := svc.UpdateConfig(t.Context(), acltest.Update("test", rules)); err != nil {
					return err
				}
				_, err := h.HandlePackets(packet)
				return err
			}
			// No pipeline runs the first one yet, so its packet is not counted.
			require.NoError(t, replace())
			wireACLPipeline(t, h, agent, "port0", "test")

			backend.update = sync.OnceValue(replace)
			values, err := tc.read(svc)
			require.NoError(t, err)
			require.Subset(t, values, tc.want)

			backend.update = replace
			_, err = tc.read(svc)
			require.Equal(t, codes.Aborted, status.Code(err))
		})
	}
}

// Test_ACLService_Metrics_DescribeRunningConfigs verifies that a scrape
// reports how a config compiled for as long as a chain runs it.
func Test_ACLService_Metrics_DescribeRunningConfigs(t *testing.T) {
	h, agent, backend := setupACLHarness(t, []string{"port0"})
	svc := acl.NewACLService(backend)
	_, err := svc.UpdateConfig(t.Context(), acltest.Update("test", []aclshm.ACLRule{denyAll}))
	require.NoError(t, err)
	scrape := func() map[string]float64 {
		samples, err := svc.Metrics(t.Context())
		require.NoError(t, err)
		gauges := map[string]float64{}
		for _, sample := range samples {
			gauges[sample.Name] = sample.Gauge
		}
		return gauges
	}

	wireACLPipeline(t, h, agent, "port0", "test")
	gauges := scrape()
	require.Equal(t, 1.0, gauges["acl_filter_rule_count_l2"])
	require.Positive(t, gauges["acl_compilation_time_ns"])

	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{Name: "port0"})
	require.Empty(t, scrape())
}

// Test_ACLService_UpdateConfig_ConcurrentCompiles verifies that two configs
// compiled at the same time on one agent each publish their own verdict.
func Test_ACLService_UpdateConfig_ConcurrentCompiles(t *testing.T) {
	udpRules := func(kind uint32) []aclshm.ACLRule {
		return []aclshm.ACLRule{{
			Kind:          aclshm.RuleKindL4,
			Actions:       []aclshm.ACLAction{{Kind: kind}},
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Transports:    udpProto,
			SrcPortRanges: allPorts,
			DstPortRanges: allPorts,
		}}
	}
	pass := udpRules(aclshm.ActionAllow)
	deny := udpRules(aclshm.ActionDeny)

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
	// production default agent memory fits.
	h, agent, backend := setupACLHarnessSized(t, []string{"port0"}, 128*datasize.MB, 64*datasize.MB)
	svc := acl.NewACLService(backend)

	verdictCounters := func(config string) map[string]uint64 {
		path := aclCounterPath("port0", config)
		return nativetest.SingleValueCounters(h.ModuleCounters(
			t,
			path,
			[]string{"acl_action_deny", "acl_no_match"},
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
			_, err := svc.UpdateConfig(t.Context(), acltest.Update("a", rulesA))
			return err
		})
		group.Go(func() error {
			_, err := svc.UpdateConfig(t.Context(), acltest.Update("b", rulesB))
			return err
		})
		require.NoError(t, group.Wait())

		if round == 0 {
			wireACLPipeline(t, h, agent, "port0", "a")
			wireACLPipeline(t, h, agent, "port0", "b")
		}

		cases := []struct {
			config string
			denies bool
		}{
			{config: "a", denies: denyA},
			{config: "b", denies: !denyA},
		}
		for _, tc := range cases {
			h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
				Name:   "port0",
				Input:  []cpconfig.DevicePipelineConfig{{Name: tc.config, Weight: 1}},
				Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
			})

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

// TestACL_TCP_SYNFlag verifies a TCP condition requiring SYN and a clear ACK.
func TestACL_TCP_SYNFlag(t *testing.T) {
	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		Transports:    tcpSYN,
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
	wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "UDP ALLOW packet must reach output")
	require.Empty(t, result.Drop, "UDP ALLOW packet must not be dropped")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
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

	rules := []aclshm.ACLRule{
		deny4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 150, To: 450}},
		Transports:    udpProto,
	}}

	t.Run("in_range", func(t *testing.T) {
		udp := layers.UDP{SrcPort: 12345, DstPort: 300}
		udp.SetNetworkLayerForChecksum(&ip4)
		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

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
		wireACLPipeline(t, h, agent, "port0", "test")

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

		rules := []aclshm.ACLRule{{
			Kind:          aclshm.RuleKindL4,
			Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{},
			Dst6s:         []xnetip.BiContiguous{},
			SrcPortRanges: allPorts,
			DstPortRanges: filter.PortRanges{{From: 150, To: 450}},
			Transports:    udpProto,
		}}

		missUDP := layers.UDP{SrcPort: 12345, DstPort: 600}
		missUDP.SetNetworkLayerForChecksum(&ip4)
		missPkt := xpacket.LayersToPacket(t, &eth, &ip4, &missUDP)

		matchUDP := layers.UDP{SrcPort: 12345, DstPort: 300}
		matchUDP.SetNetworkLayerForChecksum(&ip4)
		matchPkt := xpacket.LayersToPacket(t, &eth, &ip4, &matchUDP)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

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

		rules := []aclshm.ACLRule{{
			Kind:          aclshm.RuleKindL4,
			Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
			Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			SrcPortRanges: allPorts,
			DstPortRanges: filter.PortRanges{{From: 150, To: 450}},
			Transports:    tcpProto,
		}}

		missTCP := layers.TCP{SrcPort: 12345, DstPort: 600, SYN: true}
		missTCP.SetNetworkLayerForChecksum(&ip6)
		missPkt := xpacket.LayersToPacket(t, &eth, &ip6, &missTCP)

		matchTCP := layers.TCP{SrcPort: 12345, DstPort: 300, SYN: true}
		matchTCP.SetNetworkLayerForChecksum(&ip6)
		matchPkt := xpacket.LayersToPacket(t, &eth, &ip6, &matchTCP)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "source inside /24 subnet must match ALLOW rule")
	require.Empty(t, result.Drop)
}

// generatedPortPacket returns a distinct flow with a bounded destination port.
func generatedPortPacket(t *testing.T, ipv6, tcp bool, idx int, port uint16) gopacket.Packet {
	t.Helper()
	ethernet := &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{2, 0, 0, 0, 0, 1},
		DstMAC:       net.HardwareAddr{2, 0, 0, 0, 0, 2},
		EthernetType: layers.EthernetTypeIPv4,
	}
	protocol := layers.IPProtocolUDP
	if tcp {
		protocol = layers.IPProtocolTCP
	}
	var network gopacket.NetworkLayer
	var networkLayer gopacket.SerializableLayer
	if ipv6 {
		ethernet.EthernetType = layers.EthernetTypeIPv6
		header := &layers.IPv6{
			Version: 6, HopLimit: 64, NextHeader: protocol,
			SrcIP: net.ParseIP(fmt.Sprintf("2001:db8::%x", idx+1)),
			DstIP: net.ParseIP("2001:db8:1::1"),
		}
		network, networkLayer = header, header
	} else {
		header := &layers.IPv4{
			Version: 4, TTL: 64, Protocol: protocol,
			SrcIP: net.IPv4(192, 0, byte(idx/256), byte(idx%256)),
			DstIP: net.IPv4(198, 51, 100, 1),
		}
		network, networkLayer = header, header
	}
	var transport gopacket.SerializableLayer
	if tcp {
		header := &layers.TCP{SrcPort: layers.TCPPort(idx + 1024), DstPort: layers.TCPPort(port), SYN: true}
		require.NoError(t, header.SetNetworkLayerForChecksum(network))
		transport = header
	} else {
		header := &layers.UDP{SrcPort: layers.UDPPort(idx + 1024), DstPort: layers.UDPPort(port)}
		require.NoError(t, header.SetNetworkLayerForChecksum(network))
		transport = header
	}
	return xpacket.LayersToPacket(t, ethernet, networkLayer, transport, gopacket.Payload([]byte("acl-generated-flow")))
}

// Test_ACL_PortPaths_GeneratedTrafficAndReplacement verifies that every flow
// keeps its expected first-match verdict and counter across config replacement.
func Test_ACL_PortPaths_GeneratedTrafficAndReplacement(t *testing.T) {
	for _, tc := range []struct {
		name string
		ipv6 bool
		tcp  bool
	}{
		{"ipv4 udp", false, false}, {"ipv4 tcp", false, true},
		{"ipv6 udp", true, false}, {"ipv6 tcp", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, agent, backend := setupACLHarness(t, []string{"port0"})
			ports := []uint16{99, 100, 149, 150, 160, 161, 200, 201}
			// 0: no match, 1: first narrow rule, 2: broader later rule.
			matches := []int{0, 2, 2, 1, 1, 2, 2, 0}
			packets := make([]gopacket.Packet, 512)
			counts := [3]uint64{}
			bytes := [3]uint64{}
			for idx := range packets {
				packets[idx] = generatedPortPacket(t, tc.ipv6, tc.tcp, idx, ports[idx%len(ports)])
				match := matches[idx%len(matches)]
				counts[match]++
				bytes[match] += uint64(len(packets[idx].Data()))
			}
			for round := range 3 {
				firstAction, broadAction := uint32(aclshm.ActionAllow), uint32(aclshm.ActionDeny)
				if round == 1 {
					firstAction, broadAction = aclshm.ActionDeny, aclshm.ActionAllow
				}
				base := aclshm.ACLRule{
					Kind:          aclshm.RuleKindL4,
					Devices:       filter.Devices{{Name: "port0"}},
					SrcPortRanges: allPorts,
					Transports:    udpProto,
				}
				if tc.tcp {
					base.Transports = tcpProto
				}
				if tc.ipv6 {
					base.Src6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
					base.Dst6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
				} else {
					base.Src4s = []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
					base.Dst4s = []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
				}
				first, shadowed, broad := base, base, base
				first.DstPortRanges = filter.PortRanges{{From: 150, To: 160}}
				shadowed.DstPortRanges = first.DstPortRanges
				broad.DstPortRanges = filter.PortRanges{{From: 100, To: 200}}
				first.Counter = fmt.Sprintf("first-%d", round)
				shadowed.Counter = fmt.Sprintf("shadowed-%d", round)
				broad.Counter = fmt.Sprintf("broad-%d", round)
				first.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: firstAction}}
				shadowed.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: broadAction}}
				broad.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: broadAction}}
				applyACLRules(t, backend, "generated", []aclshm.ACLRule{first, shadowed, broad})
				if round == 0 {
					wireACLPipeline(t, harness, agent, "port0", "generated")
				}
				result, err := harness.HandlePackets(packets...)
				require.NoError(t, err)
				require.Len(t, result.Output, int(counts[1+round%2]))
				seen := map[uint16]bool{}
				for _, output := range result.Output {
					require.False(t, seen[output.SrcPort])
					seen[output.SrcPort] = true
					require.Equal(t, 1+round%2, matches[(int(output.SrcPort)-1024)%len(matches)])
				}
				for _, dropped := range result.Drop {
					require.False(t, seen[dropped.SrcPort])
					seen[dropped.SrcPort] = true
					require.NotEqual(t, 1+round%2, matches[(int(dropped.SrcPort)-1024)%len(matches)])
				}
				require.Len(t, seen, len(packets))
				path := aclCounterPath("port0", "generated")
				harness.RequireRuleCounter(t, path, first.Counter, counts[1], bytes[1])
				harness.RequireRuleCounter(t, path, shadowed.Counter, 0, 0)
				harness.RequireRuleCounter(t, path, broad.Counter, counts[2], bytes[2])
			}
			t.Log("1536 generated flows: per-flow verdicts and first-match counters verified across three configurations")
		})
	}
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

	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		Transports:    tcpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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
	rules := []aclshm.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			icmp4Proto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		Transports:    tcpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{
		allow6Rule(
			[]xnetip.BiContiguous{filter.UnspecifiedIPv6},
			[]xnetip.BiContiguous{filter.UnspecifiedIPv6},
			icmp6Proto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "ICMPv6 echo request matching filter_ip6 rule must reach output")
	require.Empty(t, result.Drop)

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// newACLEthernetPacket builds an Ethernet frame with computed checksums.
func newACLEthernetPacket(t *testing.T, builders ...framework.LayerBuilder) gopacket.Packet {
	t.Helper()
	packet, err := framework.NewPacket(nil, append([]framework.LayerBuilder{framework.Ether()}, builders...)...)
	require.NoError(t, err)
	return packet
}

// Test_ACL_ICMPTypesPerProtocol verifies that a dual-stack ALLOW before DENY
// matches each exact or wildcard ICMP type only for its own protocol.
func Test_ACL_ICMPTypesPerProtocol(t *testing.T) {
	client4, server4 := "192.0.2.1", "198.51.100.1"
	datagram := newACLEthernetPacket(
		t,
		framework.IPv4(framework.IPSrc(client4), framework.IPDst(server4)),
		framework.UDP(framework.UDPSport(1024), framework.UDPDport(9000)), framework.Raw([]byte("acl-quoted-datagram")),
	)
	unreachable4 := newACLEthernetPacket(
		t,
		framework.IPv4(framework.IPSrc(server4), framework.IPDst(client4)),
		framework.ICMP(framework.ICMPTypeCode(layers.ICMPv4TypeDestinationUnreachable, layers.ICMPv4CodePort)),
		framework.Raw(datagram.LinkLayer().LayerPayload()),
	).Data()
	echo4 := multibatchPacket(t, kindICMP4Allow, 0).Data()
	ipv6 := framework.IPv6(framework.IPv6Src("2001:db8::1"), framework.IPv6Dst("2001:db8::2"), framework.IPv6HopLimit(1))
	echo6 := newACLEthernetPacket(t, ipv6, framework.ICMPv6EchoRequest())
	reply6 := newACLEthernetPacket(t, ipv6, framework.ICMPv6EchoReply()).Data()
	router := framework.IPv6(framework.IPv6Src("2001:db8::3"), framework.IPv6Dst("2001:db8::1"))
	// Time Exceeded carries four reserved bytes followed by the invoking IPv6 packet.
	timeExceeded6 := newACLEthernetPacket(
		t, router, framework.ICMPv6TimeExceeded(),
		framework.Raw(make([]byte, 4)), framework.Raw(echo6.LinkLayer().LayerPayload()),
	).Data()

	any4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	any6 := []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	deny := ip4Rule(any4, any4, allProtos, aclshm.ActionDeny)
	deny.Src6s, deny.Dst6s = any6, any6
	unreachable := []uint32{layers.ICMPv4TypeDestinationUnreachable}
	echoRequest := []uint32{layers.ICMPv6TypeEchoRequest}
	for _, tc := range []struct {
		Name         string
		ICMP4, ICMP6 []uint32
		Output, Drop [][]byte
	}{
		{
			Name:   "exact types before deny",
			ICMP4:  unreachable,
			ICMP6:  echoRequest,
			Output: [][]byte{unreachable4, echo6.Data()},
			Drop:   [][]byte{timeExceeded6, reply6},
		},
		{"any ICMPv4 type", nil, echoRequest, [][]byte{echo4}, [][]byte{timeExceeded6}},
		{"any ICMPv6 type", unreachable, nil, [][]byte{timeExceeded6}, [][]byte{echo4}},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			allow := deny
			allow.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionAllow}}
			allow.Kind, allow.ProtoRanges = aclshm.RuleKindL4, nil
			allow.Transports = []aclshm.Transport{{Protocol: aclshm.TransportICMPv4, ICMPTypes: tc.ICMP4}, {Protocol: aclshm.TransportICMPv6, ICMPTypes: tc.ICMP6}}
			harness, agent, backend := setupACLHarness(t, []string{"port0"})
			applyACLRules(t, backend, "test", []aclshm.ACLRule{allow, deny})
			wireACLPipeline(t, harness, agent, "port0", "test")
			result, err := harness.Round(0, 0, slices.Concat(tc.Output, tc.Drop)...)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.Output, result.Output)
			require.ElementsMatch(t, tc.Drop, result.Drop)
			requireModuleCounterPackets(t, harness, aclCounterPath("port0", "test"), "acl_action_deny", uint64(len(tc.Drop)))
		})
	}
}

// Test_ACL_ICMPTypeChecksRequireMatchingIPFamily verifies that an ICMP type
// rule applies to the matching IP family and other packets use the plain rule.
func Test_ACL_ICMPTypeChecksRequireMatchingIPFamily(t *testing.T) {
	any4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	any6 := []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	allow := ip4Rule(any4, any4, allProtos, aclshm.ActionAllow)
	allow.Src6s, allow.Dst6s = any6, any6
	deny := allow
	deny.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionDeny}}
	// Either type lookup would select the deny rule for both test types.
	types := []uint32{layers.ICMPv4TypeEchoRequest, layers.ICMPv6TypeEchoRequest}
	deny.Kind, deny.ProtoRanges = aclshm.RuleKindL4, nil
	deny.Transports = []aclshm.Transport{{Protocol: aclshm.TransportICMPv4, ICMPTypes: types}, {Protocol: aclshm.TransportICMPv6, ICMPTypes: types}}

	ipv4 := []framework.IPv4Option{framework.IPSrc("192.0.2.1"), framework.IPDst("198.51.100.1")}
	ipv6 := []framework.IPv6Option{framework.IPv6Src("2001:db8::1"), framework.IPv6Dst("2001:db8::2")}
	echo4 := newACLEthernetPacket(t, framework.IPv4(ipv4...), framework.ICMP())
	echo6 := newACLEthernetPacket(t, framework.IPv6(ipv6...), framework.ICMPv6EchoRequest())
	// Keep the type bytes identical so the verdict depends on the protocol numbers.
	ipv4WithICMPv6 := newACLEthernetPacket(
		t, framework.IPv4(append(ipv4, framework.IPProto(layers.IPProtocolICMPv6))...),
		framework.Raw(echo4.NetworkLayer().LayerPayload()),
	).Data()
	ipv6WithICMPv4 := newACLEthernetPacket(
		t, framework.IPv6(append(ipv6, framework.IPv6NextHeader(layers.IPProtocolICMPv4))...),
		framework.Raw(echo6.NetworkLayer().LayerPayload()),
	).Data()

	harness, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", []aclshm.ACLRule{deny, allow})
	wireACLPipeline(t, harness, agent, "port0", "test")
	result, err := harness.Round(0, 0, ipv4WithICMPv6, echo4.Data(), ipv6WithICMPv4, echo6.Data())
	require.NoError(t, err)
	require.ElementsMatch(t, [][]byte{ipv4WithICMPv6, ipv6WithICMPv4}, result.Output)
	require.ElementsMatch(t, [][]byte{echo4.Data(), echo6.Data()}, result.Drop)
	requireModuleCounterPackets(t, harness, aclCounterPath("port0", "test"), "acl_action_deny", 2)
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
	rules := []aclshm.ACLRule{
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
		wireACLPipeline(t, h, agent, "port0", "test")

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
		wireACLPipeline(t, h, agent, "port0", "test")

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
		wireACLPipeline(t, h, agent, "port0", "test")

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
		wireACLPipeline(t, h, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Empty(t, result.Output, "source in /16 (rule 3 = DENY) must be dropped")
		require.Len(t, result.Drop, 1)
	})
}

// TestACL_NonIP_Drop verifies that a non-IP packet (ARP) is dropped and
// increments acl_no_match when no L2-only rule matches.
//
// An ARP packet has no IP header, so neither the ip4 nor ip6 branch is taken.
// With no matching L2 rule (the L2 filter result is FILTER_RULE_INVALID),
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

	// The rule only matches UDP IPv4 — it is invisible to the L2 filter for
	// the ARP packet, so the L2 filter returns FILTER_RULE_INVALID.
	rules := []aclshm.ACLRule{
		allow4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			udpProto,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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
// modules/acl/controlplane/aclshm.
func TestACL_Counters(t *testing.T) {
	t.Run("per_rule_count_action", func(t *testing.T) {
		// Rule: COUNT (size 2: packets+bytes) then ALLOW.
		rules := []aclshm.ACLRule{{
			Kind:          aclshm.RuleKindL4,
			Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}},
			Counter:       "acl_http",
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{},
			Dst6s:         []xnetip.BiContiguous{},
			SrcPortRanges: allPorts,
			DstPortRanges: allPorts,
			Transports:    udpProto,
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
		wireACLPipeline(t, h, agent, "port0", "test")

		for range 3 {
			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
		}

		path := aclCounterPath("port0", "test")
		h.RequireRuleCounter(t, path, "acl_http", 3, 3*pktSize)
	})

	t.Run("multiple_named_counters", func(t *testing.T) {
		// Two rules, each with a distinct named counter, matched by different
		// source IPs.  Verifies that per-rule COUNT counters are independent.
		rules := []aclshm.ACLRule{
			{
				Kind:          aclshm.RuleKindL4,
				Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}},
				Counter:       "http",
				Devices:       filter.Devices{{Name: "port0"}},
				Src4s:         []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.1/255.255.255.255")},
				Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				Src6s:         []xnetip.BiContiguous{},
				Dst6s:         []xnetip.BiContiguous{},
				SrcPortRanges: allPorts,
				DstPortRanges: allPorts,
				Transports:    udpProto,
			},
			{
				Kind:          aclshm.RuleKindL4,
				Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}},
				Counter:       "dns",
				Devices:       filter.Devices{{Name: "port0"}},
				Src4s:         []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.2/255.255.255.255")},
				Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				Src6s:         []xnetip.BiContiguous{},
				Dst6s:         []xnetip.BiContiguous{},
				SrcPortRanges: allPorts,
				DstPortRanges: allPorts,
				Transports:    udpProto,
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
		wireACLPipeline(t, h, agent, "port0", "test")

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
		h.RequireRuleCounter(t, path, "http", 3, 3*pktSize0)
		h.RequireRuleCounter(t, path, "dns", 2, 2*pktSize1)
	})

	t.Run("rules_counters_via_service", func(t *testing.T) {
		// GetRulesCounters serves the per-rule counters of a config applied
		// through the service, while Metrics reports no per-rule counters.
		rules := []aclshm.ACLRule{{
			Kind:          aclshm.RuleKindL4,
			Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}},
			Counter:       "svc_counter",
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Transports:    udpProto,
			SrcPortRanges: allPorts,
			DstPortRanges: allPorts,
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
		svc := acl.NewACLService(backend)
		_, err := svc.UpdateConfig(t.Context(), acltest.Update("test", rules))
		require.NoError(t, err)
		wireACLPipeline(t, h, agent, "port0", "test")

		for range 3 {
			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
		}

		named, err := svc.GetRulesCounters(t.Context(), acltest.Counters("test"))
		require.NoError(t, err)
		response := fbtest.Receive(named)
		require.Equal(t, 1, response.CountersLength())
		var got aclfb.RuleCounter
		require.True(t, response.Counters(&got, 0))
		require.Equal(t, "test", string(got.Config()))
		require.Equal(t, "port0", string(got.Device()))
		require.Equal(t, "test", string(got.Pipeline()))
		require.Equal(t, "test", string(got.Function()))
		require.Equal(t, "test_chain", string(got.Chain()))
		require.Equal(t, "svc_counter", string(got.Counter()))
		require.Equal(t, uint64(3), got.Packets())
		require.Equal(t, 3*pktSize, got.Bytes())

		all, err := svc.GetRulesCounters(t.Context(), acltest.Counters(""))
		require.NoError(t, err)
		require.Equal(t, 1, fbtest.Receive(all).CountersLength())

		// ModuleCounters returns the predefined counters only; the
		// rule counter is served through the runtime-kind tag query.
		path := aclCounterPath("port0", "test")
		moduleCounters := h.ModuleCounters(
			t,
			path,
			[]string{"svc_counter"},
		)
		require.Empty(t, moduleCounters)
		ruleCounters := h.RuleCounters(t, path, []string{"svc_counter"})
		require.Len(t, ruleCounters, 1)

		scraper := acl.NewMetricsService(svc)
		metricsResponse, err := scraper.GetMetrics(t.Context(), fbtest.Receive(metricsfb.NewRequest()))
		require.NoError(t, err)
		collected := metricstest.Samples(fbtest.Receive(metricsResponse))
		metricNames := make(map[string]struct{}, len(collected))
		for _, metric := range collected {
			metricNames[metric.Name] = struct{}{}
		}
		require.NotContains(t, metricNames, "acl_rule_packets")
		require.NotContains(t, metricNames, "acl_rule_bytes")
		require.Contains(t, metricNames, "acl_action_allow_packets")

		metricsResponse, err = scraper.GetMetricsRules(t.Context(), acltest.RuleSelector{}.Request())
		require.NoError(t, err)
		ruleMetrics := metricstest.Samples(fbtest.Receive(metricsResponse))

		byName := make(map[string]metrics.Sample, len(ruleMetrics))
		for _, metric := range ruleMetrics {
			byName[metric.Name] = metric
			require.NotContains(t, metric.Name, "acl_action_")
		}

		rulePackets, ok := byName["acl_rule_packets"]
		require.True(t, ok, "rule metrics must carry acl_rule_packets")
		require.Equal(t, uint64(3), rulePackets.Counter)

		ruleBytes, ok := byName["acl_rule_bytes"]
		require.True(t, ok, "rule metrics must carry acl_rule_bytes")
		require.Equal(t, 3*pktSize, ruleBytes.Counter)

		labels := make(map[string]string, len(rulePackets.Labels))
		for _, label := range rulePackets.Labels {
			labels[label.Name] = label.Value
		}
		require.Equal(t, "svc_counter", labels["counter"])
		require.Equal(t, "test", labels["config"])
		require.Equal(t, "port0", labels["device"])

		ruleMetricNames := func(req acltest.RuleSelector) []string {
			t.Helper()

			response, err := scraper.GetMetricsRules(t.Context(), req.Request())
			require.NoError(t, err)
			got := metricstest.Samples(fbtest.Receive(response))

			names := make([]string, 0, len(got))
			for _, metric := range got {
				names = append(names, metric.Name)
			}

			return names
		}

		for _, selected := range []acltest.RuleSelector{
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

		for _, excluded := range []acltest.RuleSelector{
			{Config: "other"},
			{Device: "port9"},
			{Chain: "other_chain"},
			{Config: "test", Device: "port9"},
		} {
			require.Empty(t, ruleMetricNames(excluded),
				"selector %v must exclude the installed position", excluded,
			)
		}

		_, err = svc.GetRulesCounters(t.Context(), acltest.Counters("missing"))
		require.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("default_counter_name", func(t *testing.T) {
		// A rule with no Counter field causes the C config layer to synthesise
		// the name "rule 0" (0-based index).  Verifies the synthetic name is
		// observable from the harness.
		rules := []aclshm.ACLRule{{
			Kind:    aclshm.RuleKindL4,
			Actions: []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}},
			// Counter intentionally left empty — C layer synthesises "rule 0".
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{},
			Dst6s:         []xnetip.BiContiguous{},
			SrcPortRanges: allPorts,
			DstPortRanges: allPorts,
			Transports:    udpProto,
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
		wireACLPipeline(t, h, agent, "port0", "test")

		for range 2 {
			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
		}

		path := aclCounterPath("port0", "test")
		h.RequireRuleCounter(t, path, "rule 0", 2, 2*pktSize)
	})

	t.Run("named_counter_no_count_action", func(t *testing.T) {
		// A rule with a named Counter but no ACTION_COUNT registers the counter
		// unconditionally (counter_registry_register is called per-target in the
		// C config layer regardless of actions), but the counter stays at zero
		// because ACTION_COUNT is what increments it at packet-processing time.
		rules := []aclshm.ACLRule{{
			Kind:          aclshm.RuleKindL4,
			Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
			Counter:       "unused",
			Devices:       filter.Devices{{Name: "port0"}},
			Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Src6s:         []xnetip.BiContiguous{},
			Dst6s:         []xnetip.BiContiguous{},
			SrcPortRanges: allPorts,
			DstPortRanges: allPorts,
			Transports:    udpProto,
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
		wireACLPipeline(t, h, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "ALLOW-only rule must pass the packet")
		require.Empty(t, result.Drop)

		// The "unused" counter is registered but stays at zero because no
		// ACTION_COUNT is present in the rule's action list.
		path := aclCounterPath("port0", "test")
		h.RequireRuleCounter(t, path, "unused", 0, 0)
		requireModuleCounterPackets(t, h, path, "acl_action_allow", 1)
	})

	t.Run("action_counters_size1", func(t *testing.T) {
		// Two rules: first allows packets from 10.0.0.1, second denies from 10.0.0.2.
		rules := []aclshm.ACLRule{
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
		wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionLog}, {Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		Transports:    udpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionCount}},
		Counter:       "acl_count_only",
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		Transports:    udpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	assert.Empty(t, result.Output, "count-only packet must not reach output")
	assert.Len(t, result.Drop, 1, "count-only packet must be dropped")

	path := aclCounterPath("port0", "test")
	requireModuleCounterPackets(t, h, path, "acl_action_non_term", 1)
	requireModuleCounterPackets(t, h, path, "acl_action_deny", 1)
	h.RequireRuleCounter(t, path, "acl_count_only", 1, pktSize)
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

	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 80, To: 80}},
		Transports:    udpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 80, To: 80}},
		Transports:    udpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{
		ip4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			filter.ProtoRanges{{From: 17, To: 17}}, aclshm.ActionAllow,
		),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 443, To: 443}},
		Transports:    tcpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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

	rules := []aclshm.ACLRule{{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{},
		Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: 443, To: 443}},
		Transports:    tcpProto,
	}}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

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
	any4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	rules := []aclshm.ACLRule{ip4Rule(any4, any4, filter.ProtoRanges{{From: 6, To: 6}}, aclshm.ActionAllow)}
	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	fragment := rawIPv4Frame(true, true, 1, layers.IPProtocolTCP, make([]byte, 8))
	result, err := h.SegmentedRound(0, 0, [][]byte{fragment})
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"a non-initial fragment must match the rule by its declared protocol")
	assert.Empty(t, result.Drop)
	assert.True(t, bytes.Equal(result.Output[0], fragment),
		"an allowed fragment must pass through byte-identical")

	dfOnly := rawIPv4Frame(true, false, 0, layers.IPProtocolTCP, bytes.Repeat([]byte{0x51}, 20))
	result, err = h.SegmentedRound(0, 0, [][]byte{dfOnly})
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
	deny := ip4Rule(
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		filter.ProtoRanges{{From: 6, To: 6}}, aclshm.ActionDeny,
	)
	deny.Fragment = filter.FragmentFrag
	rules := []aclshm.ACLRule{
		deny,
		ip4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, allProtos, aclshm.ActionAllow),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	tcpFragment := rawIPv4Frame(false, true, 1, layers.IPProtocolTCP, make([]byte, 8))
	result, err := h.SegmentedRound(0, 0, [][]byte{tcpFragment})
	require.NoError(t, err)
	assert.Empty(t, result.Output, "a non-initial TCP fragment must be denied by the TCP FRAG rule")
	require.Len(t, result.Drop, 1, "a non-initial TCP fragment must be dropped")

	udpFragment := rawIPv4Frame(false, true, 1, layers.IPProtocolUDP, make([]byte, 8))
	result, err = h.SegmentedRound(0, 0, [][]byte{udpFragment})
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"a non-initial UDP fragment must fall through to the allow rule")
	assert.Empty(t, result.Drop)

	dfOnly := rawIPv4Frame(true, false, 0, layers.IPProtocolTCP, bytes.Repeat([]byte{0x51}, 20))
	result, err = h.SegmentedRound(0, 0, [][]byte{dfOnly})
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"unfragmented TCP must not be denied by the FRAG rule")
	assert.Empty(t, result.Drop)

	mfFirst := rawIPv4Frame(false, true, 0, layers.IPProtocolTCP, bytes.Repeat([]byte{0x51}, 20))
	result, err = h.SegmentedRound(0, 0, [][]byte{mfFirst})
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
	protoZero := filter.ProtoRanges{{From: 0, To: 0}}
	zeroDeny := ip4Rule(
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, protoZero, aclshm.ActionDeny)
	rules := []aclshm.ACLRule{
		zeroDeny,
		ip4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, allProtos, aclshm.ActionAllow),
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	tcpFragment := rawIPv4Frame(true, true, 1, layers.IPProtocolTCP, make([]byte, 8))
	result, err := h.SegmentedRound(0, 0, [][]byte{tcpFragment})
	require.NoError(t, err)
	require.Len(t, result.Output, 1,
		"a non-initial TCP fragment must not match the protocol-0 rule")
	assert.Empty(t, result.Drop)
	assert.True(t, bytes.Equal(result.Output[0], tcpFragment),
		"the fragment must pass through byte-identical")

	protoZeroPacket := rawIPv4Frame(true, false, 0, 0x00, bytes.Repeat([]byte{0x51}, 20))
	result, err = h.SegmentedRound(0, 0, [][]byte{protoZeroPacket})
	require.NoError(t, err)
	assert.Empty(t, result.Output,
		"a real protocol-0 packet must still match the protocol-0 rule")
	require.Len(t, result.Drop, 1, "a real protocol-0 packet must be denied")

	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_deny", 1)
	requireModuleCounterPackets(t, h, aclCounterPath("port0", "test"), "acl_action_allow", 1)
}

// The burst kinds cycle through every family and protocol path of the
// module, plus a source no rule covers.
const (
	kindUDP4Allow = iota
	kindTCP4Deny
	kindICMP4Allow
	kindUDP6Allow
	kindTCP6Deny
	kindICMP6Deny
	kindNoMatch
	kindCount
)

// multibatchCount exceeds three full handler batches and leaves the last
// batch partial, so both the batch boundary crossing and the tail are
// exercised in a single burst.
const multibatchCount = 3*64 + 5

// multibatchEth returns Ethernet templates for both families.
func multibatchEth(v6 bool) layers.Ethernet {
	ethType := layers.EthernetTypeIPv4
	if v6 {
		ethType = layers.EthernetTypeIPv6
	}
	return layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: ethType,
	}
}

// multibatchPacket builds one burst packet of the given kind; idx keeps
// every packet's addresses distinct.
func multibatchPacket(t *testing.T, kind, idx int) gopacket.Packet {
	t.Helper()

	srcLast := byte(1 + idx%200)

	switch kind {
	case kindUDP4Allow, kindNoMatch:
		srcFmt := "192.0.2.%d"
		if kind == kindNoMatch {
			srcFmt = "198.51.100.%d"
		}
		eth := multibatchEth(false)
		ip4 := layers.IPv4{
			Version: 4, TTL: 64,
			Protocol: layers.IPProtocolUDP,
			SrcIP:    net.ParseIP(fmt.Sprintf(srcFmt, srcLast)),
			DstIP:    net.ParseIP("10.0.0.1"),
		}
		udp := layers.UDP{SrcPort: 1024, DstPort: 53}
		require.NoError(t, udp.SetNetworkLayerForChecksum(&ip4))
		return xpacket.LayersToPacket(t, &eth, &ip4, &udp)
	case kindTCP4Deny:
		eth := multibatchEth(false)
		ip4 := layers.IPv4{
			Version: 4, TTL: 64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP(fmt.Sprintf("192.0.2.%d", srcLast)),
			DstIP:    net.ParseIP("10.0.0.1"),
		}
		tcp := layers.TCP{SrcPort: 1024, DstPort: 80, SYN: true}
		require.NoError(t, tcp.SetNetworkLayerForChecksum(&ip4))
		return xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	case kindICMP4Allow:
		eth := multibatchEth(false)
		ip4 := layers.IPv4{
			Version: 4, TTL: 64,
			Protocol: layers.IPProtocolICMPv4,
			SrcIP:    net.ParseIP(fmt.Sprintf("192.0.2.%d", srcLast)),
			DstIP:    net.ParseIP("10.0.0.1"),
		}
		icmp := layers.ICMPv4{
			TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
		}
		return xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	case kindUDP6Allow:
		eth := multibatchEth(true)
		ip6 := layers.IPv6{
			Version: 6, HopLimit: 64,
			NextHeader: layers.IPProtocolUDP,
			SrcIP:      net.ParseIP(fmt.Sprintf("2001:db8::%x", srcLast)),
			DstIP:      net.ParseIP("2001:db8:1::1"),
		}
		udp := layers.UDP{SrcPort: 1024, DstPort: 53}
		require.NoError(t, udp.SetNetworkLayerForChecksum(&ip6))
		return xpacket.LayersToPacket(t, &eth, &ip6, &udp)
	case kindTCP6Deny:
		eth := multibatchEth(true)
		ip6 := layers.IPv6{
			Version: 6, HopLimit: 64,
			NextHeader: layers.IPProtocolTCP,
			SrcIP:      net.ParseIP(fmt.Sprintf("2001:db8::%x", srcLast)),
			DstIP:      net.ParseIP("2001:db8:1::1"),
		}
		tcp := layers.TCP{SrcPort: 1024, DstPort: 80, SYN: true}
		require.NoError(t, tcp.SetNetworkLayerForChecksum(&ip6))
		return xpacket.LayersToPacket(t, &eth, &ip6, &tcp)
	case kindICMP6Deny:
		eth := multibatchEth(true)
		ip6 := layers.IPv6{
			Version: 6, HopLimit: 64,
			NextHeader: layers.IPProtocolICMPv6,
			SrcIP:      net.ParseIP(fmt.Sprintf("2001:db8::%x", srcLast)),
			DstIP:      net.ParseIP("2001:db8:1::1"),
		}
		icmp6 := layers.ICMPv6{
			TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0),
		}
		icmp6.SetNetworkLayerForChecksum(&ip6)
		return xpacket.LayersToPacket(t, &eth, &ip6, &icmp6)
	}
	t.Fatalf("unknown burst kind %d", kind)
	return nil
}

// Test_ACL_MultiBatchBurst verifies that a burst spanning several handler
// batches keeps every packet's verdict bound to its own packet: the output
// and drop sets hold exactly the allowed and denied packets by content, and
// each rule counter holds exactly the packets and bytes of its kind.
func Test_ACL_MultiBatchBurst(t *testing.T) {
	v6Net := xnetip.MustParseBiContiguous("2001:db8::/ffff:ffff::")
	allow4 := []xnetip.Contiguous[xnetip.Network4]{
		xnetip.MustParseContiguous4("192.0.2.0/255.255.255.0"),
	}

	udp4 := allow4Rule(allow4, []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, udpProto)
	udp4.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}}
	udp4.Counter = "udp4"
	tcp4 := deny4Rule(allow4, []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, tcpProto)
	tcp4.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionDeny}}
	tcp4.Counter = "tcp4"
	icmp4 := allow4Rule(allow4, []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, icmp4Proto)
	icmp4.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}}
	icmp4.Counter = "icmp4"

	udp6 := allow6Rule(
		[]xnetip.BiContiguous{v6Net},
		[]xnetip.BiContiguous{filter.UnspecifiedIPv6},
		udpProto,
	)
	udp6.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}}
	udp6.Counter = "udp6"
	tcp6 := allow6Rule(
		[]xnetip.BiContiguous{v6Net},
		[]xnetip.BiContiguous{filter.UnspecifiedIPv6},
		tcpProto,
	)
	tcp6.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionDeny}}
	tcp6.Counter = "tcp6"
	icmp6 := allow6Rule(
		[]xnetip.BiContiguous{v6Net},
		[]xnetip.BiContiguous{filter.UnspecifiedIPv6},
		icmp6Proto,
	)
	icmp6.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionDeny}}
	icmp6.Counter = "icmp6"

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "multibatch", []aclshm.ACLRule{
		udp4, tcp4, icmp4, udp6, tcp6, icmp6,
	})
	wireACLPipeline(t, h, agent, "port0", "multibatch")

	counts := make([]int, kindCount)
	sizes := make([]int, kindCount)
	packets := make([]gopacket.Packet, multibatchCount)
	wantOutput := map[string]int{}
	wantDrop := map[string]int{}
	for idx := range packets {
		kind := idx % kindCount
		packets[idx] = multibatchPacket(t, kind, idx)
		counts[kind]++
		sizes[kind] = len(packets[idx].Data())

		switch kind {
		case kindUDP4Allow, kindICMP4Allow, kindUDP6Allow:
			wantOutput[string(packets[idx].Data())]++
		default:
			wantDrop[string(packets[idx].Data())]++
		}
	}

	result, err := h.HandlePackets(packets...)
	require.NoError(t, err)

	allowed := counts[kindUDP4Allow] + counts[kindICMP4Allow] + counts[kindUDP6Allow]
	require.Len(t, result.Output, allowed, "allowed kinds must survive")
	require.Len(t, result.Drop, multibatchCount-allowed, "denied kinds must be dropped")

	gotOutput := map[string]int{}
	for _, pkt := range result.Output {
		gotOutput[string(pkt.RawData)]++
	}
	require.Equal(t, wantOutput, gotOutput, "output must hold exactly the allowed packets by content")
	gotDrop := map[string]int{}
	for _, pkt := range result.Drop {
		gotDrop[string(pkt.RawData)]++
	}
	require.Equal(t, wantDrop, gotDrop, "drop must hold exactly the denied packets by content")

	path := aclCounterPath("port0", "multibatch")
	for _, kind := range []struct {
		name string
		kind int
	}{
		{"udp4", kindUDP4Allow},
		{"tcp4", kindTCP4Deny},
		{"icmp4", kindICMP4Allow},
		{"udp6", kindUDP6Allow},
		{"tcp6", kindTCP6Deny},
		{"icmp6", kindICMP6Deny},
	} {
		h.RequireRuleCounter(
			t, path, kind.name,
			uint64(counts[kind.kind]), uint64(counts[kind.kind]*sizes[kind.kind]),
		)
	}
	requireModuleCounterPackets(t, h, path, "acl_no_match", uint64(counts[kindNoMatch]))
}

// grePayload carries a minimal GRE header - zero flags and version,
// the IPv4 ethertype - over eight bytes of payload.
var grePayload = append([]byte{0x00, 0x00, 0x08, 0x00}, make([]byte, 8)...)

// Test_ACL_MixedProtocolAlternatives verifies the union of an L4 SYN rule and an L3 GRE rule.
func Test_ACL_MixedProtocolAlternatives(t *testing.T) {
	unspec4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	rules := []aclshm.ACLRule{
		deny4Rule(unspec4, unspec4, tcpSYN),
		ip4Rule(unspec4, unspec4, greProto, aclshm.ActionDeny),
		ip4Rule(unspec4, unspec4, allProtos, aclshm.ActionAllow),
	}

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}

	t.Run("tcp_syn_denied", func(t *testing.T) {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP("192.0.2.1"),
			DstIP:    net.ParseIP("10.0.0.1"),
		}
		tcp := layers.TCP{SrcPort: 12345, DstPort: 80, SYN: true}
		tcp.SetNetworkLayerForChecksum(&ip4)
		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &tcp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		assert.Empty(t, result.Output, "the SYN alternative must deny the SYN packet")
		require.Len(t, result.Drop, 1)
	})

	t.Run("tcp_other_allowed", func(t *testing.T) {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP("192.0.2.1"),
			DstIP:    net.ParseIP("10.0.0.1"),
		}
		tcp := layers.TCP{SrcPort: 12345, DstPort: 80, ACK: true}
		tcp.SetNetworkLayerForChecksum(&ip4)
		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &tcp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "an unsynchronized TCP packet keeps the fallback allow")
		assert.Empty(t, result.Drop)
	})

	t.Run("udp_allowed", func(t *testing.T) {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolUDP,
			SrcIP:    net.ParseIP("192.0.2.1"),
			DstIP:    net.ParseIP("10.0.0.1"),
		}
		udp := layers.UDP{SrcPort: 12345, DstPort: 300}
		udp.SetNetworkLayerForChecksum(&ip4)
		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "a UDP packet keeps the fallback allow")
		assert.Empty(t, result.Drop)
	})

	t.Run("gre_denied", func(t *testing.T) {
		gre := rawIPv4Frame(false, false, 0, layers.IPProtocolGRE, grePayload)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

		result, err := h.SegmentedRound(0, 0, [][]byte{gre})
		require.NoError(t, err)
		assert.Empty(t, result.Output, "the L3 GRE alternative must deny the GRE packet")
		require.Len(t, result.Drop, 1)
	})

	t.Run("tcp_fragment_allowed", func(t *testing.T) {
		// Neither the TCP header condition nor the GRE protocol number matches.
		frag := rawIPv4Frame(true, true, 1, layers.IPProtocolTCP, make([]byte, 8))

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

		result, err := h.SegmentedRound(0, 0, [][]byte{frag})
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "a TCP fragment keeps the fallback allow")
		assert.Empty(t, result.Drop)
	})
}

// Test_ACL_GreOnlyDeny verifies GRE matching on the L3 path.
func Test_ACL_GreOnlyDeny(t *testing.T) {
	unspec4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	rules := []aclshm.ACLRule{
		ip4Rule(unspec4, unspec4, greProto, aclshm.ActionDeny),
		ip4Rule(unspec4, unspec4, allProtos, aclshm.ActionAllow),
	}

	gre := rawIPv4Frame(false, false, 0, layers.IPProtocolGRE, grePayload)

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	result, err := h.SegmentedRound(0, 0, [][]byte{gre})
	require.NoError(t, err)
	assert.Empty(t, result.Output, "a L3 GRE rule must deny the GRE packet")
	require.Len(t, result.Drop, 1)
}

// Test_ACL_NoProtoRanges_MatchesNothing verifies an empty L3 set falls through.
func Test_ACL_NoProtoRanges_MatchesNothing(t *testing.T) {
	unspec4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	rules := []aclshm.ACLRule{
		ip4Rule(unspec4, unspec4, filter.ProtoRanges{}, aclshm.ActionDeny),
		ip4Rule(unspec4, unspec4, allProtos, aclshm.ActionAllow),
	}

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}

	h, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", rules)
	wireACLPipeline(t, h, agent, "port0", "test")

	t.Run("gre_allowed", func(t *testing.T) {
		gre := rawIPv4Frame(false, false, 0, layers.IPProtocolGRE, grePayload)
		result, err := h.SegmentedRound(0, 0, [][]byte{gre})
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		assert.Empty(t, result.Drop)
	})

	t.Run("tcp_allowed", func(t *testing.T) {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP("192.0.2.1"),
			DstIP:    net.ParseIP("10.0.0.1"),
		}
		tcp := layers.TCP{SrcPort: 12345, DstPort: 80, SYN: true}
		tcp.SetNetworkLayerForChecksum(&ip4)
		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &tcp)

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		assert.Empty(t, result.Drop)
	})

	t.Run("udp_allowed", func(t *testing.T) {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolUDP,
			SrcIP:    net.ParseIP("192.0.2.1"),
			DstIP:    net.ParseIP("10.0.0.1"),
		}
		udp := layers.UDP{SrcPort: 12345, DstPort: 300}
		udp.SetNetworkLayerForChecksum(&ip4)
		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		assert.Empty(t, result.Drop)
	})
}

// Test_ACL_SnapshotDecisions verifies that the published rules forward or
// drop dual-stack traffic and count each match under the right name.
func Test_ACL_SnapshotDecisions(t *testing.T) {
	any4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	any6 := []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	devices := filter.Devices{{Name: "port0"}}
	rules := []aclshm.ACLRule{
		{
			Kind: aclshm.RuleKindL4, Devices: devices, Counter: "allowed",
			Actions: []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}},
			Src4s:   any4, Dst4s: any4, Src6s: any6, Dst6s: any6,
			SrcPortRanges: allPorts, DstPortRanges: allPorts,
			Transports: []aclshm.Transport{tcpSYN[0], icmp6Proto[0]},
		},
		{
			Kind: aclshm.RuleKindL3, Devices: devices, Counter: "denied",
			Actions: []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionDeny}},
			Src4s:   any4, Dst4s: any4, Src6s: any6, Dst6s: any6,
			ProtoRanges: allProtos,
		},
	}
	ipv4 := framework.IPv4(framework.IPSrc("192.0.2.1"), framework.IPDst("198.51.100.1"))
	ipv6 := framework.IPv6(framework.IPv6Src("2001:db8::1"), framework.IPv6Dst("2001:db8::2"))
	syn := newACLEthernetPacket(t, ipv4, framework.TCP(framework.TCPFlags("S"))).Data()
	synAck := newACLEthernetPacket(t, ipv4, framework.TCP(framework.TCPFlags("SA"))).Data()
	echo := newACLEthernetPacket(t, ipv6, framework.ICMPv6EchoRequest()).Data()
	reply := newACLEthernetPacket(t, ipv6, framework.ICMPv6EchoReply()).Data()
	harness, agent, backend := setupACLHarness(t, []string{"port0"})
	service := acl.NewACLService(backend)
	_, err := service.UpdateConfig(t.Context(), acltest.Update("edge", rules))
	require.NoError(t, err)
	wireACLPipeline(t, harness, agent, "port0", "edge")
	result, err := harness.Round(0, 0, syn, synAck, echo, reply)
	require.NoError(t, err)
	require.ElementsMatch(t, [][]byte{syn, echo}, result.Output)
	require.ElementsMatch(t, [][]byte{synAck, reply}, result.Drop)
	path := aclCounterPath("port0", "edge")
	harness.RequireRuleCounter(t, path, "allowed", 2, uint64(len(syn)+len(echo)))
	harness.RequireRuleCounter(t, path, "denied", 2, uint64(len(synAck)+len(reply)))
}
