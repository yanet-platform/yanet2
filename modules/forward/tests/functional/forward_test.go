package forward_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/xnetip"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	nativeagent "github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// Memory sizes for the forward functional harness.
const (
	fwdCPSize  = 64 * datasize.MB
	fwdDPSize  = 4 * datasize.MB
	fwdMemSize = 16 * datasize.MB
)

// setupForwardHarness builds a dataplane harness with the forward module
// loaded and attaches a control-plane agent.
//
// devices is the set of logical port names to register in the harness
// topology. The first device in the list serves as the primary ingress port.
// Cleanup is wired via t.Cleanup in LIFO order.
func setupForwardHarness(
	t *testing.T,
	devices []string,
) (*nativetest.Dataplane, *nativeagent.Agent, forward.Backend) {
	return setupForwardHarnessWithLimit(t, devices, 0)
}

// Builds a forward harness with an explicit packet-lineage redirect limit.
func setupForwardHarnessWithLimit(
	t *testing.T,
	devices []string,
	packetRecircLimit uint16,
) (*nativetest.Dataplane, *nativeagent.Agent, forward.Backend) {
	t.Helper()

	config := nativetest.Config{
		CPMemory:          uint64(fwdCPSize),
		DPMemory:          uint64(fwdDPSize),
		Workers:           1,
		PacketRecircLimit: packetRecircLimit,
		Devices:           devices,
		Modules:           []string{"forward"},
		DeviceTypes:       []string{"plain"},
	}
	h := nativetest.NewDataplane(t, config)
	agent := h.AttachAgent("fwd-test", uint64(fwdMemSize))

	backend := forward.NewBackend(agent, cpconfig.WithDelivery(h.Deliver))
	return h, agent, backend
}

// applyRules pushes the given rules via the backend.
//
// The module handle is freed via t.Cleanup. The caller must wire the pipeline
// after calling applyRules, because the forward module config must exist in
// shared memory before UpdatePlainDevices resolves chain module references.
func applyRules(
	t *testing.T,
	backend forward.Backend,
	name string,
	rules []forwardshm.ForwardRule,
) crud.Handle {
	t.Helper()

	handle, err := backend.Update(name, forward.RuleSet{Compiled: rules})
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })
	return handle
}

// catchAllForwardRules returns forward rules with ModeOut that match every
// packet type (IPv4, IPv6, and non-IP L2) and route them to the given device's
// output stage.
//
// The input entry point is not allowed to transmit directly, so pass-through
// packets need a catch-all ModeOut rule to reach egress via pending_output.
func catchAllForwardRules(device string) []forwardshm.ForwardRule {
	return []forwardshm.ForwardRule{
		{
			Target:  device,
			Mode:    forwardshm.ModeOut,
			Counter: "sink4",
			Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		},
		{
			Target:  device,
			Mode:    forwardshm.ModeOut,
			Counter: "sink6",
			Src6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		},
		{
			Target:  device,
			Mode:    forwardshm.ModeOut,
			Counter: "sink_l2",
			Devices: filter.Devices{{Name: device}},
		},
	}
}

// wireForwardPipeline wires a chain[forward:configName -> forward:sink] ->
// function -> pipeline -> plain-device topology.
//
// The sinks publish through the backend. Each name in extraDevices gets
// its own input pipeline with a forward sink so packets re-routed via
// ModeIn reach the output stage. Must be called after applyRules.
func wireForwardPipeline(
	t *testing.T,
	harness *nativetest.Dataplane,
	agent *nativeagent.Agent,
	fwdBackend forward.Backend,
	primaryDevice, configName string,
	extraDevices []string,
) {
	t.Helper()

	// Primary device sink: appended after the test module in the chain so
	// packets that pass through (ModeNone/NoMatch) reach the output stage.
	primarySink := configName + "-sink"
	primarySinkHandle, err := fwdBackend.Update(primarySink, forward.RuleSet{Compiled: catchAllForwardRules(primaryDevice)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = primarySinkHandle.Free() })

	// Extra device sinks: each gets its own input pipeline with a forward
	// sink so packets re-routed via ModeIn reach the output stage.
	for _, dev := range extraDevices {
		sinkName := configName + "-sink-" + dev
		sinkHandle, err := fwdBackend.Update(sinkName, forward.RuleSet{Compiled: catchAllForwardRules(dev)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sinkHandle.Free() })

		require.NoError(t, harness.UpdateFunction(cpconfig.FunctionConfig{
			Name: sinkName,
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name: sinkName + "_chain",
					Modules: []cpconfig.ChainModuleConfig{
						{Type: "forward", Name: sinkName},
					},
				},
			}},
		}))
		require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{
			Name:      "sink_in_" + dev,
			Functions: []string{sinkName},
		}))
	}

	require.NoError(t, harness.UpdateFunction(cpconfig.FunctionConfig{
		Name: configName,
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{
				Name: configName + "_chain",
				Modules: []cpconfig.ChainModuleConfig{
					{Type: "forward", Name: configName},
					{Type: "forward", Name: primarySink},
				},
			},
		}},
	}))
	require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{
		Name:      configName,
		Functions: []string{configName},
	}))

	// A dummy pipeline with no functions passes packets straight through.
	require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{
		Name: "dummy",
	}))

	// Additional dummy output pipelines for extra devices — each output must
	// use a distinct pipeline name to avoid counter-key collisions.
	for _, dev := range extraDevices {
		require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{
			Name: "dummy_extra_out_" + dev,
		}))
	}

	// Wire the primary ingress device with the forward-module pipeline.
	primaryCfg := cpconfig.DeviceConfig{
		Name:   primaryDevice,
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	}

	allDevices := []cpconfig.DeviceConfig{primaryCfg}
	for _, dev := range extraDevices {
		allDevices = append(allDevices, cpconfig.DeviceConfig{
			Name:   dev,
			Input:  []cpconfig.DevicePipelineConfig{{Name: "sink_in_" + dev, Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "dummy_extra_out_" + dev, Weight: 1}},
		})
	}

	nativetest.UpdatePlainDevices(t, agent, harness.Deliver, allDevices...)
}

// fwdEtherLayers returns shared Ethernet, IPv4, IPv6, and ICMPv4 layer
// templates for forward functional tests.
func fwdEtherLayers() (layers.Ethernet, layers.IPv4, layers.IPv6, layers.ICMPv4) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("1.2.3.4"),
		DstIP:    net.ParseIP("10.0.0.5"),
	}
	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolICMPv6,
		SrcIP:      net.ParseIP("::1"),
		DstIP:      net.ParseIP("2001:db8::1"),
	}
	icmp := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}
	return eth, ip4, ip6, icmp
}

// TestForward_NoMatch verifies that a packet not matched by any rule passes
// through to the next module unchanged.
func TestForward_NoMatch(t *testing.T) {
	// A rule with only Dst4s and no Src4s is excluded from the ip4 filter
	// by check_has_ip4 (which requires both src and dst). Such a rule also
	// fails check_forward_rule_l2 (which rejects rules with any ip condition).
	// The rule therefore appears in no filter, so every packet misses it.
	noMatchRule := forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeNone,
		Counter: "unmatchable",
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
		// Src4s deliberately absent — makes the rule invisible to all filters.
	}

	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)

	h, agent, backend := setupForwardHarness(t, []string{"port0"})
	applyRules(t, backend, "test", []forwardshm.ForwardRule{noMatchRule})
	wireForwardPipeline(t, h, agent, backend, "port0", "test", nil)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "unmatched packet must pass through")
	require.Empty(t, result.Drop, "unmatched packet must not be dropped")
}

// TestForward_ModeNone_IPv4 verifies that an IPv4 packet matched by an ip4
// rule with ModeNone passes through to the next module without device redirect,
// and that the per-rule counter is incremented.
func TestForward_ModeNone_IPv4(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	rule := forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeNone,
		Counter: "rule0",
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
	}

	h, agent, backend := setupForwardHarness(t, []string{"port0"})
	applyRules(t, backend, "test", []forwardshm.ForwardRule{rule})
	wireForwardPipeline(t, h, agent, backend, "port0", "test", nil)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "ModeNone packet must pass through")
	require.Empty(t, result.Drop, "ModeNone packet must not be dropped")

	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "test",
		Function:   "test",
		Chain:      "test_chain",
		ModuleType: "forward",
		ModuleName: "test",
	}
	nativetest.RequireModuleCounter(t, h.Instance(), path, "rule0", 1, pktSize)
}

// TestForward_ModeOut_IPv4 verifies that an IPv4 packet matched by a ModeOut
// rule is re-queued for egress via the target device, and that the per-rule
// counter is incremented.
func TestForward_ModeOut_IPv4(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	rule := forwardshm.ForwardRule{
		Target:  "port1",
		Mode:    forwardshm.ModeOut,
		Counter: "rule0",
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
	}

	h, agent, backend := setupForwardHarness(t, []string{"port0", "port1"})
	applyRules(t, backend, "test", []forwardshm.ForwardRule{rule})
	wireForwardPipeline(t, h, agent, backend, "port0", "test", []string{"port1"})

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	// The packet is queued via pending_output -> device_ectx_process_output on
	// port1 -> dummy output pipeline -> packet_front.output.
	require.Len(t, result.Output, 1, "ModeOut packet must reach output after egress pipeline")
	require.Empty(t, result.Drop, "ModeOut packet with valid device must not be dropped")

	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "test",
		Function:   "test",
		Chain:      "test_chain",
		ModuleType: "forward",
		ModuleName: "test",
	}
	nativetest.RequireModuleCounter(t, h.Instance(), path, "rule0", 1, pktSize)
}

// TestForward_EmptyCounterMaterializesToTarget verifies that a rule applied
// through the real ForwardService with an empty counter runs the packet
// path under the materialised "to_"+target counter, and that no counter the
// module registers is left unnamed.
//
// Goes through ForwardService.UpdateConfig rather than a direct backend
// publish, so the service's materialisation runs end to end.
func TestForward_EmptyCounterMaterializesToTarget(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	h, agent, backend := setupForwardHarness(t, []string{"port0", "port1"})
	svc := forward.NewForwardService(backend)

	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name: "test",
		Rules: []*forwardpb.Rule{
			{
				Action: &forwardpb.Action{
					Target: "port1",
					Mode:   forwardpb.ForwardMode_OUT,
				},
				Sources4: []*commonpb.IPv4Network{
					commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("0.0.0.0/0")),
				},
				Destinations4: []*commonpb.IPv4Network{
					commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("10.0.0.0/24")),
				},
			},
		},
	})
	require.NoError(t, err)

	// The config is now applied and owned by the service. Wiring the
	// pipeline afterward matches applyRules's own ordering requirement.
	wireForwardPipeline(t, h, agent, backend, "port0", "test", []string{"port1"})

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "ModeOut packet must reach output after egress pipeline")
	require.Empty(t, result.Drop, "ModeOut packet with valid device must not be dropped")

	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "test",
		Function:   "test",
		Chain:      "test_chain",
		ModuleType: "forward",
		ModuleName: "test",
	}
	nativetest.RequireModuleCounter(t, h.Instance(), path, "to_port1", 1, pktSize)

	// A nil query returns every counter the module registers, including the
	// generic rx/tx/drop/pending_*/hist_* counters from cp_module_init. None
	// of those are empty either.
	registered := nativetest.ModuleCounters(
		t, h.Instance(),
		path,
		nil,
	)
	require.NotEmpty(t, registered)
	for _, counter := range registered {
		require.NotEmpty(t, counter.Name, "module must not register an unnamed counter")
	}
}

// Test_ForwardService_MetricsReadsRuleCountersAtEveryPosition verifies
// that the metrics read reports a configuration's rule counters per position.
//
// The configuration runs on two devices. An exact counter tag keeps the
// one counter, and a tag naming a counter outside the rules reads none.
func Test_ForwardService_MetricsReadsRuleCountersAtEveryPosition(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	h, agent, backend := setupForwardHarness(t, []string{"port0", "port1"})
	svc := forward.NewForwardService(backend)
	_, err := svc.UpdateConfig(t.Context(), &forwardpb.UpdateConfigRequest{
		Name: "test",
		Rules: []*forwardpb.Rule{
			{
				Action: &forwardpb.Action{Target: "port1", Mode: forwardpb.ForwardMode_OUT, Counter: "ip4"},
				Sources4: []*commonpb.IPv4Network{
					commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("0.0.0.0/0")),
				},
				Destinations4: []*commonpb.IPv4Network{
					commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("10.0.0.0/24")),
				},
			},
			{Action: &forwardpb.Action{Target: "port1", Mode: forwardpb.ForwardMode_OUT, Counter: "l2"}},
		},
	})
	require.NoError(t, err)
	wireForwardPipeline(t, h, agent, backend, "port0", "test", []string{"port1"})
	// The second device runs the configuration as well.
	nativetest.UpdatePlainDevices(t, agent, h.Deliver, cpconfig.DeviceConfig{
		Name:   "port1",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "test", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy_extra_out_port1", Weight: 1}},
	})

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)

	// counters returns the metric values keyed by name, device and counter.
	counters := func(tags ...*commonpb.MetricTag) map[string]uint64 {
		t.Helper()
		all, err := svc.Metrics(tags...)
		require.NoError(t, err)
		values := map[string]uint64{}
		for _, metric := range all {
			labels := map[string]string{}
			for _, label := range metric.GetLabels() {
				labels[label.GetName()] = label.GetValue()
			}
			require.Equal(t, "test", labels["config"])
			values[metric.GetName()+"/"+labels["device"]+"/"+labels["counter"]] = metric.GetCounter()
		}
		return values
	}

	require.Equal(t, map[string]uint64{
		"forward_rule_packets/port0/ip4": 1,
		"forward_rule_bytes/port0/ip4":   pktSize,
		"forward_rule_packets/port0/l2":  0,
		"forward_rule_bytes/port0/l2":    0,
		"forward_rule_packets/port1/ip4": 0,
		"forward_rule_bytes/port1/ip4":   0,
		"forward_rule_packets/port1/l2":  0,
		"forward_rule_bytes/port1/l2":    0,
	}, counters())
	require.Equal(t, map[string]uint64{
		"forward_rule_packets/port0/ip4": 1,
		"forward_rule_bytes/port0/ip4":   pktSize,
		"forward_rule_packets/port1/ip4": 0,
		"forward_rule_bytes/port1/ip4":   0,
	}, counters(&commonpb.MetricTag{Name: "counter", Value: "ip4"}))
	require.Empty(t, counters(&commonpb.MetricTag{Name: "counter", Value: "rx"}))
}

// updateConfig serves an update as the gateway does, request validation
// ahead of the handler, and returns the status the caller would see.
func updateConfig(
	t *testing.T,
	svc *forward.ForwardService,
	request *forwardpb.UpdateConfigRequest,
) error {
	t.Helper()

	_, err := xgrpc.ValidateUnaryInterceptor()(
		t.Context(),
		request,
		&grpc.UnaryServerInfo{},
		func(ctx context.Context, message any) (any, error) {
			return svc.UpdateConfig(ctx, message.(*forwardpb.UpdateConfigRequest))
		},
	)
	return err
}

// Test_Forward_LongestTargetRegistersDefaultCounter verifies that a target
// of the longest device name applies, and that the counter registry
// registers its default counter whole.
//
// The target need not name a real device: cp_module_link_device only
// records it in the module's own device table.
func Test_Forward_LongestTargetRegistersDefaultCounter(t *testing.T) {
	h, agent, backend := setupForwardHarness(t, []string{"port0"})
	svc := forward.NewForwardService(backend)

	target := strings.Repeat("a", commonpb.MaxDeviceNameLen-1)

	err := updateConfig(t, svc, &forwardpb.UpdateConfigRequest{
		Name:  "test",
		Rules: []*forwardpb.Rule{{Action: &forwardpb.Action{Target: target}}},
	})
	require.NoError(t, err)

	wireForwardPipeline(t, h, agent, backend, "port0", "test", nil)

	registered := nativetest.ModuleCounters(
		t, h.Instance(),
		zone.ModulePosition{
			Device:     "port0",
			Pipeline:   "test",
			Function:   "test",
			Chain:      "test_chain",
			ModuleType: "forward",
			ModuleName: "test",
		},
		nil,
	)

	names := make([]string, 0, len(registered))
	for _, counter := range registered {
		names = append(names, counter.Name)
	}
	require.Contains(t, names, "to_"+target)
}

// Test_Forward_TargetLongerThanDeviceNameRefused verifies that a target one
// byte longer than the longest device name is refused as an invalid argument
// and publishes nothing.
//
// Such a target can never name a device.
func Test_Forward_TargetLongerThanDeviceNameRefused(t *testing.T) {
	_, _, backend := setupForwardHarness(t, []string{"port0"})
	svc := forward.NewForwardService(backend)

	err := updateConfig(t, svc, &forwardpb.UpdateConfigRequest{
		Name: "test",
		Rules: []*forwardpb.Rule{{
			Action: &forwardpb.Action{
				Target: strings.Repeat("a", commonpb.MaxDeviceNameLen),
			},
		}},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = svc.ShowConfig(t.Context(), &forwardpb.ShowConfigRequest{Name: "test"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestForward_ModeIn_IPv4 verifies that an IPv4 packet matched by a ModeIn
// rule is re-queued for ingress via the target device, and that the per-rule
// counter is incremented.
func TestForward_ModeIn_IPv4(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	rule := forwardshm.ForwardRule{
		Target:  "port1",
		Mode:    forwardshm.ModeIn,
		Counter: "rule0",
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
	}

	h, agent, backend := setupForwardHarness(t, []string{"port0", "port1"})
	applyRules(t, backend, "test", []forwardshm.ForwardRule{rule})
	// Port 1 gets a dummy input pipeline — the re-routed packet passes through
	// it unchanged and ends up in packet_front.output.
	wireForwardPipeline(t, h, agent, backend, "port0", "test", []string{"port1"})

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	// The packet traverses: pending_input -> device_ectx_process_input on
	// port1 -> dummy_extra_in_port1 pipeline -> packet_front.output.
	require.Len(t, result.Output, 1, "ModeIn packet must reach output after ingress re-route")
	require.Empty(t, result.Drop, "ModeIn packet with valid device must not be dropped")

	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "test",
		Function:   "test",
		Chain:      "test_chain",
		ModuleType: "forward",
		ModuleName: "test",
	}
	nativetest.RequireModuleCounter(t, h.Instance(), path, "rule0", 1, pktSize)

	deviceCounters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "port1"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	require.Equal(t, []uint64{0, 0}, deviceCounters["input_recirc_drop"])
	require.Equal(t, []uint64{0, 0}, deviceCounters["output_recirc_drop"])
}

// verifies that a recurring ingress redirect spends its total limit.
func Test_Forward_ModeInSelfTargetStopsAtTotalLimit(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	rule := forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeIn,
		Counter: "self",
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
	}

	h, agent, backend := setupForwardHarnessWithLimit(t, []string{"port0"}, 4)
	applyRules(t, backend, "test", []forwardshm.ForwardRule{rule})
	wireForwardPipeline(t, h, agent, backend, "port0", "test", nil)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)

	deviceCounters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	require.Equal(
		t,
		[]uint64{1, pktSize},
		deviceCounters["input_recirc_drop"],
	)
	require.Equal(
		t,
		[]uint64{5, 5 * pktSize},
		deviceCounters["input_rx"],
	)
	require.Equal(t, []uint64{0, 0}, deviceCounters["output_recirc_drop"])
}

// verifies that an input recirculation drop is counted on the target device.
func Test_Forward_ModeInCrossDeviceLoopAttributesDropToTarget(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	type route struct {
		name   string
		device string
		target string
	}
	routes := []route{
		{name: "loop0", device: "port0", target: "port1"},
		{name: "loop1", device: "port1", target: "port0"},
	}

	h, agent, backend := setupForwardHarnessWithLimit(
		t, []string{"port0", "port1"}, 4,
	)
	for _, route := range routes {
		applyRules(t, backend, route.name, []forwardshm.ForwardRule{{
			Target:  route.target,
			Mode:    forwardshm.ModeIn,
			Counter: route.name,
			Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		}})
		require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
			Name: route.name,
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name:    route.name + "_chain",
					Modules: []cpconfig.ChainModuleConfig{{Type: "forward", Name: route.name}},
				},
			}},
		}))
		require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
			Name:      route.name,
			Functions: []string{route.name},
		}))
		require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
			Name: "dummy_out_" + route.device,
		}))
	}

	nativetest.UpdatePlainDevices(t, agent, h.Deliver,
		cpconfig.DeviceConfig{
			Name:   "port0",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "loop0", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "dummy_out_port0", Weight: 1}},
		},
		cpconfig.DeviceConfig{
			Name:   "port1",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "loop1", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "dummy_out_port1", Weight: 1}},
		},
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)

	port0Counters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	port1Counters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "port1"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	require.Equal(t, []uint64{0, 0}, port0Counters["input_recirc_drop"])
	require.Equal(t, []uint64{0, 0}, port0Counters["output_recirc_drop"])
	require.Equal(
		t,
		[]uint64{1, pktSize},
		port1Counters["input_recirc_drop"],
	)
	require.Equal(t, []uint64{0, 0}, port1Counters["output_recirc_drop"])
}

// verifies that input and output redirects share one packet-lineage limit.
func Test_Forward_MixedModeLoopSharesTotalLimit(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	h, agent, backend := setupForwardHarnessWithLimit(
		t, []string{"port0", "port1"}, 4,
	)
	applyRules(t, backend, "to_input", []forwardshm.ForwardRule{{
		Target:  "port1",
		Mode:    forwardshm.ModeIn,
		Counter: "to_input",
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
	}})
	applyRules(t, backend, "to_output", []forwardshm.ForwardRule{{
		Target:  "port0",
		Mode:    forwardshm.ModeOut,
		Counter: "to_output",
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
	}})

	for _, name := range []string{"to_input", "to_output"} {
		require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
			Name: name,
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name: name + "_chain",
					Modules: []cpconfig.ChainModuleConfig{{
						Type: "forward",
						Name: name,
					}},
				},
			}},
		}))
	}
	for _, pipeline := range []struct {
		name     string
		function string
	}{
		{name: "to_input_in", function: "to_input"},
		{name: "to_input_out", function: "to_input"},
		{name: "to_output_in", function: "to_output"},
	} {
		require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
			Name:      pipeline.name,
			Functions: []string{pipeline.function},
		}))
	}
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name: "dummy_out_port1",
	}))

	nativetest.UpdatePlainDevices(t, agent, h.Deliver,
		cpconfig.DeviceConfig{
			Name:   "port0",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "to_input_in", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "to_input_out", Weight: 1}},
		},
		cpconfig.DeviceConfig{
			Name:   "port1",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "to_output_in", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "dummy_out_port1", Weight: 1}},
		},
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)

	port0Counters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	port1Counters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "port1"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	require.Equal(t, []uint64{0, 0}, port0Counters["output_recirc_drop"])
	require.Equal(t, []uint64{0, 0}, port0Counters["input_recirc_drop"])
	require.Equal(t, []uint64{1, pktSize}, port0Counters["input_rx"])
	require.Equal(
		t, []uint64{2, 2 * pktSize}, port0Counters["output_rx"],
	)
	require.Equal(
		t, []uint64{2, 2 * pktSize}, port1Counters["input_rx"],
	)
	require.Equal(
		t,
		[]uint64{1, pktSize},
		port1Counters["input_recirc_drop"],
	)
	require.Equal(t, []uint64{0, 0}, port1Counters["output_recirc_drop"])
}

// verifies that a recurring egress redirect spends its total limit.
func Test_Forward_ModeOutSelfTargetStopsAtTotalLimit(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	h, agent, backend := setupForwardHarnessWithLimit(t, []string{"port0"}, 4)
	applyRules(t, backend, "feeder", catchAllForwardRules("port0"))
	applyRules(t, backend, "loop", catchAllForwardRules("port0"))

	for _, name := range []string{"feeder", "loop"} {
		require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
			Name: name,
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name: name + "_chain",
					Modules: []cpconfig.ChainModuleConfig{{
						Type: "forward",
						Name: name,
					}},
				},
			}},
		}))
		require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
			Name:      name,
			Functions: []string{name},
		}))
	}

	nativetest.UpdatePlainDevices(t, agent, h.Deliver, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "feeder", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "loop", Weight: 1}},
	})

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)

	deviceCounters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	require.Equal(
		t,
		[]uint64{1, pktSize},
		deviceCounters["output_recirc_drop"],
	)
	require.Equal(
		t,
		[]uint64{4, 4 * pktSize},
		deviceCounters["output_rx"],
	)
	require.Equal(t, []uint64{0, 0}, deviceCounters["input_recirc_drop"])
}

// verifies that an output recirculation failure is charged to the entry
// the packet tried to enter.
func Test_Forward_ModeOutCrossDeviceLoopAttributesDropToTarget(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	packet := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	packetSize := uint64(len(packet.Data()))

	h, agent, backend := setupForwardHarnessWithLimit(
		t, []string{"port0", "port1"}, 4,
	)
	routes := []struct {
		name   string
		target string
	}{
		{name: "feeder", target: "port1"},
		{name: "loop0", target: "port1"},
		{name: "loop1", target: "port0"},
	}
	for _, route := range routes {
		applyRules(t, backend, route.name, []forwardshm.ForwardRule{{
			Target:  route.target,
			Mode:    forwardshm.ModeOut,
			Counter: route.name,
			Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		}})
		require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
			Name: route.name,
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name: route.name + "_chain",
					Modules: []cpconfig.ChainModuleConfig{{
						Type: "forward",
						Name: route.name,
					}},
				},
			}},
		}))
		require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
			Name:      route.name,
			Functions: []string{route.name},
		}))
	}
	nativetest.UpdatePlainDevices(t, agent, h.Deliver,
		cpconfig.DeviceConfig{
			Name:   "port0",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "feeder", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "loop0", Weight: 1}},
		},
		cpconfig.DeviceConfig{
			Name:   "port1",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "feeder", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "loop1", Weight: 1}},
		},
	)

	result, err := h.HandlePackets(packet)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)

	port0Counters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	port1Counters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "port1"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	require.Equal(t, []uint64{0, 0}, port0Counters["output_recirc_drop"])
	require.Equal(
		t,
		[]uint64{1, packetSize},
		port1Counters["output_recirc_drop"],
	)
}

// TestForward_UnmappedDevice verifies that a rule whose target device is not
// registered in UpdatePlainDevices causes the matched packet to be dropped.
//
// The per-rule counter is incremented BEFORE the device translation check,
// so the counter must show 1 even though the packet is dropped.
func TestForward_UnmappedDevice(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	// The "phantom" target is never registered via UpdatePlainDevices. Its
	// mc_index entry stays at the initial sentinel value of -1.
	rule := forwardshm.ForwardRule{
		Target:  "phantom",
		Mode:    forwardshm.ModeOut,
		Counter: "rule0",
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
	}

	h, agent, backend := setupForwardHarness(t, []string{"port0"})
	applyRules(t, backend, "test", []forwardshm.ForwardRule{rule})
	// Only port0 is wired. "phantom" has no cp_device entry.
	wireForwardPipeline(t, h, agent, backend, "port0", "test", nil)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "packet with unmapped device must be dropped")
	require.Len(t, result.Drop, 1, "expected exactly one dropped packet")

	// Counter is bumped before the device translation check.
	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "test",
		Function:   "test",
		Chain:      "test_chain",
		ModuleType: "forward",
		ModuleName: "test",
	}
	nativetest.RequireModuleCounter(t, h.Instance(), path, "rule0", 1, pktSize)
}

// TestForward_IPv6_ModeOut verifies that an IPv6 packet matched by an ip6
// rule with ModeOut is re-queued for egress via the target device, and that
// the per-rule counter is incremented.
//
// Covers the filter_ip6 path through forward_handle_packets.
func TestForward_IPv6_ModeOut(t *testing.T) {
	eth, _, ip6, _ := fwdEtherLayers()
	eth.EthernetType = layers.EthernetTypeIPv6
	icmp6 := layers.ICMPv6{
		TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0),
	}
	icmp6.SetNetworkLayerForChecksum(&ip6)

	pkt := xpacket.LayersToPacket(t, &eth, &ip6, &icmp6)
	pktSize := uint64(len(pkt.Data()))

	rule := forwardshm.ForwardRule{
		Target:  "port1",
		Mode:    forwardshm.ModeOut,
		Counter: "rule0",
		Src6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:   []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8::/32")},
	}

	h, agent, backend := setupForwardHarness(t, []string{"port0", "port1"})
	applyRules(t, backend, "test", []forwardshm.ForwardRule{rule})
	wireForwardPipeline(t, h, agent, backend, "port0", "test", []string{"port1"})

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "IPv6 ModeOut packet must reach output after egress pipeline")
	require.Empty(t, result.Drop, "IPv6 ModeOut packet with valid device must not be dropped")

	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "test",
		Function:   "test",
		Chain:      "test_chain",
		ModuleType: "forward",
		ModuleName: "test",
	}
	nativetest.RequireModuleCounter(t, h.Instance(), path, "rule0", 1, pktSize)
}

// TestForward_NonIP verifies that a non-IP packet (ARP) is matched by a
// device-only rule that appears in the L2 (vlan) filter.
//
// Non-IP packets skip the ip4 and ip6 filter branches entirely. The vlan
// filter result is used as the final action. A device-only rule (no ip
// conditions) qualifies for the L2 filter via check_forward_rule_l2.
//
// Covers the path: vlan_result valid, neither IPv4 nor IPv6 branch taken,
// action = vlan_result -> target found -> mode == FORWARD_MODE_NONE -> passthrough.
func TestForward_NonIP(t *testing.T) {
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
		SourceHwAddress:   eth.SrcMAC,
		SourceProtAddress: net.ParseIP("10.0.0.1").To4(),
		DstHwAddress:      net.HardwareAddr{0, 0, 0, 0, 0, 0},
		DstProtAddress:    net.ParseIP("10.0.0.2").To4(),
	}
	pkt := xpacket.LayersToPacket(t, &eth, &arp)
	pktSize := uint64(len(pkt.Data()))

	// A rule with no ip conditions qualifies for the L2 filter only. An ARP
	// packet will match it because neither ip4 nor ip6 filter branches are
	// entered — the final action stays at vlan_result.
	rule := forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeNone,
		Counter: "l2rule",
		Devices: filter.Devices{{Name: "port0"}},
		// No Src4s/Dst4s/Src6s/Dst6s — L2-only rule.
	}

	h, agent, backend := setupForwardHarness(t, []string{"port0"})
	applyRules(t, backend, "test", []forwardshm.ForwardRule{rule})
	wireForwardPipeline(t, h, agent, backend, "port0", "test", nil)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "ARP packet matching L2 rule with ModeNone must pass through")
	require.Empty(t, result.Drop, "ARP packet must not be dropped")

	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "test",
		Function:   "test",
		Chain:      "test_chain",
		ModuleType: "forward",
		ModuleName: "test",
	}
	nativetest.RequireModuleCounter(t, h.Instance(), path, "l2rule", 1, pktSize)
}

// TestForward_MinAction verifies that when a packet matches both the L2 filter
// (rule 0) and the ip4 filter (rule 1), the handler picks the lower action
// value via min(vlan_result, ip4_result), so only rule 0's counter is bumped.
//
// Rule 0: device-only (L2 filter, action 0).
// Rule 1: ip4 prefix rule (ip4 filter, action 1).
// An IPv4 packet satisfies both filters. action = min(0, 1) = 0 -> rule 0 wins.
func TestForward_MinAction(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	rules := []forwardshm.ForwardRule{
		{
			// Rule 0: L2-only. Qualifies for filter_vlan (no ip conditions).
			// An IPv4 packet with device "port0" matches here -> vlan_result = 0.
			Target:  "port0",
			Mode:    forwardshm.ModeNone,
			Counter: "l2win",
			Devices: filter.Devices{{Name: "port0"}},
		},
		{
			// Rule 1: ip4-only. Qualifies for filter_ip4 (has both src and dst).
			// The same IPv4 packet matches here -> ip4_result = 1.
			// min(0, 1) = 0, so rule 1 never fires.
			Target:  "port0",
			Mode:    forwardshm.ModeNone,
			Counter: "ip4lose",
			Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:   []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
		},
	}

	h, agent, backend := setupForwardHarness(t, []string{"port0"})
	applyRules(t, backend, "test", rules)
	wireForwardPipeline(t, h, agent, backend, "port0", "test", nil)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "packet must pass through via rule 0 (ModeNone)")
	require.Empty(t, result.Drop, "packet must not be dropped")

	// Rule 0 counter must be 1 — rule 1 counter must be 0 (never selected).
	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "test",
		Function:   "test",
		Chain:      "test_chain",
		ModuleType: "forward",
		ModuleName: "test",
	}
	nativetest.RequireModuleCounter(t, h.Instance(), path, "l2win", 1, pktSize)
	nativetest.RequireModuleCounter(t, h.Instance(), path, "ip4lose", 0, 0)
}

// TestForwardConfigMemoryLeak verifies the block allocator returns memory once
// a superseded forward config generation is reclaimed.
//
// A published configuration's free is refused and parked; the next
// round's publish retires the previous generation and the test's retry of
// the parked free destroys that round's configuration. Each round below
// publishes and frees one "forward0" generation, so from round 1 the
// arena holds one published generation plus one parked configuration, and
// every round's free byte count must match the last.
func TestForwardConfigMemoryLeak(t *testing.T) {
	h, agent, _ := setupForwardHarness(t, []string{"port0"})

	rules := make([]forwardshm.ForwardRule, 8)
	for idx := range rules {
		rules[idx] = forwardshm.ForwardRule{
			Target:  "port0",
			Mode:    forwardshm.ModeIn,
			Counter: fmt.Sprintf("rule%d", idx),
		}
	}

	var parkedHandles modulePark
	var baseline uint64
	for round := range 4 {
		module, err := forwardshm.NewConfig(agent, "forward0", rules)
		require.NoErrorf(t, err, "round %d: build failed", round)
		require.NoErrorf(
			t,
			cpconfig.UpdateModules(
				agent.Instance,
				[]*layout.CpModule{module},
				cpconfig.WithDelivery(h.Deliver),
			),
			"round %d: publish failed", round,
		)
		// The publish retired the previous round's generation, so the
		// owner's retry of the parked handle destroys that round's
		// module; this round's handle is then freed — destroyed when
		// dangling, parked while the new generation references it.
		parkedHandles.retry()
		parkedHandles.freeOrPark(module)

		if round == 0 {
			// No superseded generation exists yet, so this round's
			// shape isn't comparable to later ones.
			continue
		}

		free := uint64(shmalloc.FreeSize(&agent.Agent.BlockAllocator))
		if round == 1 {
			baseline = free
		} else {
			require.Equalf(
				t, baseline, free,
				"round %d: free bytes drifted from the round-1 baseline", round,
			)
		}
	}
}

// modulePark holds the configurations whose free a live generation refused.
//
// The test retries them once the generations drain, as the module control
// plane keeps a refused handle and retries it.
type modulePark []*layout.CpModule

func (m *modulePark) freeOrPark(module *layout.CpModule) {
	if module == nil {
		return
	}
	if err := forwardshm.FreeConfig(module); errors.Is(err, cpconfig.ErrStillReferenced) {
		*m = append(*m, module)
	}
}

func (m *modulePark) retry() {
	kept := (*m)[:0]
	for _, module := range *m {
		if err := forwardshm.FreeConfig(module); errors.Is(err, cpconfig.ErrStillReferenced) {
			kept = append(kept, module)
		}
	}
	clear((*m)[len(kept):])
	*m = kept
}

// The burst kinds cycle through the ip4 and ip6 family filters and the
// device-only L2 filter, plus a source only the L2 rule covers.
const (
	fwdKindEcho4 = iota
	fwdKindEcho6
	fwdKindARP
	fwdKindOther4
	fwdKindCount
)

// fwdMultibatchCount exceeds three full handler batches and leaves the last
// batch partial, so both the batch boundary crossing and the tail are
// exercised in a single burst.
const fwdMultibatchCount = 3*64 + 5

// fwdMultibatchPacket builds one burst packet of the given kind; idx keeps
// every packet's addresses distinct.
func fwdMultibatchPacket(t *testing.T, kind, idx int) gopacket.Packet {
	t.Helper()

	srcLast := byte(1 + idx%200)
	switch kind {
	case fwdKindEcho4, fwdKindOther4:
		srcFmt := "192.0.2.%d"
		if kind == fwdKindOther4 {
			srcFmt = "198.51.100.%d"
		}
		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
		}
		ip4 := layers.IPv4{
			Version: 4, TTL: 64,
			Protocol: layers.IPProtocolICMPv4,
			SrcIP:    net.ParseIP(fmt.Sprintf(srcFmt, srcLast)),
			DstIP:    net.ParseIP("10.0.0.5"),
		}
		icmp := layers.ICMPv4{
			TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
		}
		return xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	case fwdKindEcho6:
		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv6,
		}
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
	case fwdKindARP:
		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
			EthernetType: layers.EthernetTypeARP,
		}
		arp := layers.ARP{
			AddrType:          layers.LinkTypeEthernet,
			Protocol:          layers.EthernetTypeIPv4,
			HwAddressSize:     6,
			ProtAddressSize:   4,
			Operation:         layers.ARPRequest,
			SourceHwAddress:   eth.SrcMAC,
			SourceProtAddress: net.ParseIP(fmt.Sprintf("10.0.0.%d", srcLast)).To4(),
			DstHwAddress:      net.HardwareAddr{0, 0, 0, 0, 0, 0},
			DstProtAddress:    net.ParseIP("10.0.0.2").To4(),
		}
		return xpacket.LayersToPacket(t, &eth, &arp)
	}
	t.Fatalf("unknown burst kind %d", kind)
	return nil
}

// Test_Forward_MultiBatchBurst verifies that a burst spanning several
// handler batches keeps every packet's verdict bound to its own packet:
// the output holds every burst packet exactly once by content, each rule
// counter holds exactly the packets and bytes of its kind, and nothing is
// dropped across the batch boundaries.
func Test_Forward_MultiBatchBurst(t *testing.T) {
	rule4 := forwardshm.ForwardRule{
		Target:  "port1",
		Mode:    forwardshm.ModeOut,
		Counter: "rule4",
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/255.255.255.0")},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
	}
	rule6 := forwardshm.ForwardRule{
		Target:  "port1",
		Mode:    forwardshm.ModeOut,
		Counter: "rule6",
		Src6s:   []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8::/ffff:ffff::")},
		Dst6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
	}
	ruleL2 := forwardshm.ForwardRule{
		Target:  "port0",
		Mode:    forwardshm.ModeNone,
		Counter: "rule_l2",
		Devices: filter.Devices{{Name: "port0"}},
	}

	h, agent, backend := setupForwardHarness(t, []string{"port0", "port1"})
	applyRules(t, backend, "multibatch", []forwardshm.ForwardRule{rule4, rule6, ruleL2})
	wireForwardPipeline(t, h, agent, backend, "port0", "multibatch", []string{"port1"})

	counts := make([]int, fwdKindCount)
	sizes := make([]int, fwdKindCount)
	packets := make([]gopacket.Packet, fwdMultibatchCount)
	wantOutput := map[string]int{}
	for idx := range packets {
		kind := idx % fwdKindCount
		packets[idx] = fwdMultibatchPacket(t, kind, idx)
		counts[kind]++
		sizes[kind] = len(packets[idx].Data())
		wantOutput[string(packets[idx].Data())]++
	}

	result, err := h.HandlePackets(packets...)
	require.NoError(t, err)
	require.Len(t, result.Output, fwdMultibatchCount, "every burst packet must reach output")
	require.Empty(t, result.Drop, "no burst packet may be dropped")

	gotOutput := map[string]int{}
	for _, pkt := range result.Output {
		gotOutput[string(pkt.RawData)]++
	}
	require.Equal(t, wantOutput, gotOutput, "output must hold every burst packet exactly once by content")

	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "multibatch",
		Function:   "multibatch",
		Chain:      "multibatch_chain",
		ModuleType: "forward",
		ModuleName: "multibatch",
	}
	nativetest.RequireModuleCounter(
		t, h.Instance(), path, "rule4",
		uint64(counts[fwdKindEcho4]), uint64(counts[fwdKindEcho4]*sizes[fwdKindEcho4]),
	)
	nativetest.RequireModuleCounter(
		t, h.Instance(), path, "rule6",
		uint64(counts[fwdKindEcho6]), uint64(counts[fwdKindEcho6]*sizes[fwdKindEcho6]),
	)
	l2Packets := counts[fwdKindARP] + counts[fwdKindOther4]
	l2Bytes := counts[fwdKindARP]*sizes[fwdKindARP] + counts[fwdKindOther4]*sizes[fwdKindOther4]
	nativetest.RequireModuleCounter(t, h.Instance(), path, "rule_l2", uint64(l2Packets), uint64(l2Bytes))
}

// Test_Forward_ModeOut_PortlessTargetCountsTerminalDrop verifies that a packet
// forwarded to a port-less device drops at the output-entry terminal.
//
// The drop is counted in that device's output_drop counter and never reaches
// the write stage: the target is registered by the wiring helper but
// deliberately absent from the harness topology, so its egress resolves to no
// port.
func Test_Forward_ModeOut_PortlessTargetCountsTerminalDrop(t *testing.T) {
	eth, ip4, _, icmp := fwdEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	pktSize := uint64(len(pkt.Data()))

	rule := forwardshm.ForwardRule{
		Target:  "sink",
		Mode:    forwardshm.ModeOut,
		Counter: "rule0",
		Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
	}

	h, agent, backend := setupForwardHarness(t, []string{"port0"})
	applyRules(t, backend, "test", []forwardshm.ForwardRule{rule})
	wireForwardPipeline(t, h, agent, backend, "port0", "test", []string{"sink"})

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "a port-less target must not reach the write stage")
	require.Len(t, result.Drop, 1, "the packet must drop at the output entry terminal")

	deviceCounters := nativetest.ValueCounters(
		nativetest.Counters(
			t, h.Instance(),
			[]zone.CounterTag{
				{Key: "device", Value: "sink"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	require.Equal(
		t,
		[]uint64{1, pktSize},
		deviceCounters["output_drop"],
		"the terminal drop must be counted on the port-less device",
	)
}
