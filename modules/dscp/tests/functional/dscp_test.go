package dscp_test

import (
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/dynamic"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	dscp "github.com/yanet-platform/yanet2/modules/dscp/controlplane"
	dscpfb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpfb/v1"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpshm"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

const (
	dscpMarkNever   uint8 = 0
	dscpMarkDefault uint8 = 1
	dscpMarkAlways  uint8 = 2
)

// ECN codepoints of RFC 3168 section 5, held in the two low bits of the IPv4
// TOS octet and of the IPv6 traffic class.
const (
	ecnNotECT uint8 = 0b00
	ecnECT1   uint8 = 0b01
	ecnECT0   uint8 = 0b10
	ecnCE     uint8 = 0b11
)

// setupDSCPHarness publishes marking and unchanged egress for both IP families.
func setupDSCPHarness(t *testing.T, flag, mark uint8) *nativetest.Dataplane {
	t.Helper()

	return setupDSCPSelectionHarness(t, flag, mark, dscpSelection{
		destinations: []netip.Prefix{
			netip.MustParsePrefix("1:2:3:4::/64"),
			netip.MustParsePrefix("1.1.0.0/32"),
		},
	})
}

type dscpSelection struct {
	sources      []netip.Prefix
	destinations []netip.Prefix
}

// setupDSCPSelectionHarness publishes both prefix sets with unchanged egress.
func setupDSCPSelectionHarness(
	t testing.TB,
	flag, mark uint8,
	selection dscpSelection,
) *nativetest.Dataplane {
	t.Helper()

	harness, owner := newDSCPHarness(t)
	module, err := dscpshm.NewConfig(owner, "mark", selection.config(flag, mark))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(
		owner.Instance,
		[]*layout.CpModule{module},
		cpconfig.WithDelivery(harness.Deliver),
	))
	wireDSCPPipeline(t, harness, owner)
	return harness
}

// config returns the configuration of the selection, each prefix in the
// list of its direction and family, with the marking.
func (m dscpSelection) config(flag, mark uint8) dscpshm.Config {
	config := dscpshm.Config{Flag: flag, Mark: mark}
	for _, prefix := range m.sources {
		if prefix.Addr().Is4() {
			config.SourcePrefixes4 = append(config.SourcePrefixes4, prefix)
		} else {
			config.SourcePrefixes6 = append(config.SourcePrefixes6, prefix)
		}
	}
	for _, prefix := range m.destinations {
		if prefix.Addr().Is4() {
			config.DestinationPrefixes4 = append(config.DestinationPrefixes4, prefix)
		} else {
			config.DestinationPrefixes6 = append(config.DestinationPrefixes6, prefix)
		}
	}
	return config
}

// newDSCPHarness returns a one-worker harness of port0 loading dscp and
// forward, with an agent attached and nothing published.
func newDSCPHarness(t testing.TB) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()

	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(64 * datasize.MB),
		DPMemory:    uint64(4 * datasize.MB),
		Workers:     1,
		Devices:     []string{"port0"},
		Modules:     []string{"dscp", "forward"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(harness.Instance(), "dscp-test", uint64(8*datasize.MB))
	require.NoError(t, err)
	return harness, owner
}

// wireDSCPPipeline runs the published dscp module mark, then a sink
// sending every packet out of port0, on port0's input.
func wireDSCPPipeline(t testing.TB, harness *nativetest.Dataplane, owner *agent.Agent) {
	t.Helper()

	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Counter:    "egress",
		Devices:    filter.Devices{{Name: "port0"}},
	}})
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(harness.Deliver)
	require.NoError(t, cpconfig.UpdateModules(
		owner.Instance,
		[]*layout.CpModule{sink},
		deliver,
	))
	require.NoError(t, cpconfig.UpdateFunctions(owner.Instance, []cpconfig.FunctionConfig{{
		Name: "mark",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{
				Name: "mark",
				Modules: []cpconfig.ChainModuleConfig{
					{Type: "dscp", Name: "mark"},
					{Type: "forward", Name: "sink"},
				},
			},
		}},
	}}, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(owner.Instance, []cpconfig.PipelineConfig{
		{Name: "input", Functions: []string{"mark"}},
		{Name: "output"},
	}, deliver))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, deliver))
}

// BenchmarkDSCPIPv6PrefixRewriting measures remarking 32 matching frames
// whose incoming traffic classes change before each worker pass.
func BenchmarkDSCPIPv6PrefixRewriting(b *testing.B) {
	const mark = 46
	prefix := netip.MustParsePrefix("2001:db8:1::/64")
	harness := setupDSCPSelectionHarness(b, dscpMarkAlways, mark, dscpSelection{
		destinations: []netip.Prefix{prefix},
	})
	packets := make([]gopacket.Packet, 32)
	source := net.ParseIP("2001:db8:2::1")
	destination := prefix.Addr()
	for idx := range packets {
		destination = destination.Next()
		frame := framework.CreateTCPIPv6Packet(source, destination.AsSlice(), nil, nil)
		packets[idx] = xpacket.ParseEtherPacket(frame)
	}

	rewrite := func(round int, frames [][]byte) {
		for idx, frame := range frames {
			// The traffic class straddles the version and flow label.
			ipv6 := frame[14:]
			trafficClass := byte(round+idx) & 0x7f
			ipv6[0] = ipv6[0]&0xf0 | trafficClass>>4
			ipv6[1] = ipv6[1]&0x0f | trafficClass<<4
		}
	}

	frames := xpacket.PacketsGoPayload(packets...)
	rewrite(0, frames)
	result, err := harness.Round(0, 0, frames...)
	require.NoError(b, err)
	require.Len(b, result.Output, len(packets))
	for idx, frame := range result.Output {
		ipv6 := xpacket.ParseEtherPacket(frame).Layer(layers.LayerTypeIPv6).(*layers.IPv6)
		require.Equal(b, byte(mark<<2)|byte(idx&3), ipv6.TrafficClass)
	}
	harness.BenchRewriting(b, packets, rewrite, nativetest.BenchConfig{})
	path := zone.ModulePosition{
		Device: "port0", Pipeline: "input", Function: "mark", Chain: "mark",
		ModuleType: "forward", ModuleName: "sink",
	}
	// The preflight sends the same batch once before the timed rounds.
	total := uint64(len(packets)) * (uint64(b.N) + 1)
	harness.RequireModuleCounter(b, path, "egress", total, total*uint64(len(frames[0])))
}

// markPacket returns a copy carrying the given DSCP and ECN codepoint, with
// recalculated lengths and checksums.
func markPacket(t *testing.T, packet gopacket.Packet, dscp, ecn uint8) gopacket.Packet {
	t.Helper()

	packet = gopacket.NewPacket(packet.Data(), layers.LayerTypeEthernet, gopacket.Default)
	network := packet.NetworkLayer()
	// A DSCP above six bits wraps, and the ECN codepoint takes the two bits
	// below it.
	trafficClass := dscp<<2 | ecn
	switch network.LayerType() {
	case layers.LayerTypeIPv4:
		network.(*layers.IPv4).TOS = trafficClass
	case layers.LayerTypeIPv6:
		network.(*layers.IPv6).TrafficClass = trafficClass
	default:
		t.Fatalf("unexpected network layer type: %v", network.LayerType())
	}
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{
		FixLengths:       true,
		ComputeChecksums: true,
	}
	require.NoError(t, gopacket.SerializePacket(buffer, options, packet))

	packet = gopacket.NewPacket(buffer.Bytes(), layers.LayerTypeEthernet, gopacket.Default)
	require.Empty(t, packet.ErrorLayer())
	return packet
}

type dscpFrame struct {
	name   string
	packet gopacket.Packet
}

// dscpFrames returns IPv4 and IPv6 ICMP fixtures with and without VLAN 100.
func dscpFrames(t *testing.T, destination4, destination6 string) []dscpFrame {
	t.Helper()

	return dscpFramesWithAddresses(t, "0.0.0.0", destination4, "::", destination6)
}

// dscpFramesWithAddresses returns both IP families, tagged and untagged,
// with independently selected source and destination addresses.
func dscpFramesWithAddresses(
	t *testing.T,
	source4, destination4, source6, destination6 string,
) []dscpFrame {
	t.Helper()

	ethernet := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
		EthernetType: layers.EthernetTypeDot1Q,
	}
	ethernet4 := ethernet
	ethernet4.EthernetType = layers.EthernetTypeIPv4
	ethernet6 := ethernet
	ethernet6.EthernetType = layers.EthernetTypeIPv6

	vlan4 := layers.Dot1Q{
		VLANIdentifier: 100,
		Type:           layers.EthernetTypeIPv4,
	}
	vlan6 := vlan4
	vlan6.Type = layers.EthernetTypeIPv6

	ipv6 := layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolICMPv4,
		HopLimit:   64,
		SrcIP:      net.ParseIP(source6),
		DstIP:      net.ParseIP(destination6),
	}
	ipv4 := layers.IPv4{
		Version:  4,
		Id:       1,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP(source4),
		DstIP:    net.ParseIP(destination4),
	}
	icmp := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(
			layers.ICMPv4TypeEchoRequest,
			layers.ICMPv4CodeNet,
		),
	}

	return []dscpFrame{
		{"v4", xpacket.LayersToPacket(t, &ethernet4, &ipv4, &icmp)},
		{"v6", xpacket.LayersToPacket(t, &ethernet6, &ipv6, &icmp)},
		{"vlan>v4", xpacket.LayersToPacket(t, &ethernet, &vlan4, &ipv4, &icmp)},
		{"vlan>v6", xpacket.LayersToPacket(t, &ethernet, &vlan6, &ipv6, &icmp)},
	}
}

// requireDSCPOutput checks every decoded layer after native packet reclamation.
func requireDSCPOutput(
	t *testing.T,
	result *nativetest.RoundResult,
	expected gopacket.Packet,
) {
	t.Helper()

	require.Len(t, result.Output, 1)
	require.Empty(t, result.Drop)
	require.Zero(t, result.OutstandingMbufs)
	actual := xpacket.ParseEtherPacket(result.Output[0])
	require.Empty(t, actual.ErrorLayer())
	diff := cmp.Diff(expected.Layers(), actual.Layers(),
		cmpopts.IgnoreUnexported(layers.IPv6{}, layers.ICMPv6{}),
	)
	require.Empty(t, diff)
	require.Equal(t, expected.Data(), result.Output[0])
}

// Test_DSCP_MarkingPolicies verifies that marking changes only DSCP and the
// IPv4 checksum, preserving every other layer and VLAN header.
func Test_DSCP_MarkingPolicies(t *testing.T) {
	frames := dscpFrames(t, "1.1.0.0", "1:2:3:4::abcd")
	cases := []struct {
		name     string
		flag     uint8
		mark     uint8
		from     uint8
		expected uint8
	}{
		{"Never remark 0->10=10", dscpMarkNever, 0, 10, 10},
		{"Never remark 0-> 0= 0", dscpMarkNever, 0, 0, 0},
		{"Never remark 7->60=60", dscpMarkNever, 7, 60, 60},
		{"Never remark 7->70=70", dscpMarkNever, 7, 70, 70},

		{"Always mark 40-> 0=40", dscpMarkAlways, 40, 0, 40},
		{"Always mark 7 ->16= 7", dscpMarkAlways, 7, 16, 7},
		{"Always mark 10->26=10", dscpMarkAlways, 10, 26, 10},
		{"Always mark 0 ->36= 0", dscpMarkAlways, 0, 36, 0},

		{"Default mark 7 ->13=13", dscpMarkDefault, 7, 13, 13},
		{"Default mark 7 -> 0= 7", dscpMarkDefault, 7, 0, 7},
		{"Default mark 0 -> 1= 1", dscpMarkDefault, 0, 1, 1},
		{"Default mark 0 -> 0= 0", dscpMarkDefault, 0, 0, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := setupDSCPHarness(t, tc.flag, tc.mark)
			for _, frame := range frames {
				t.Run(frame.name, func(t *testing.T) {
					packet := markPacket(t, frame.packet, tc.from, ecnNotECT)
					result, err := harness.Round(0, 0, packet.Data())
					require.NoError(t, err)
					expected := markPacket(t, frame.packet, tc.expected, ecnNotECT)
					requireDSCPOutput(t, result, expected)
				})
			}
		})
	}
}

// Test_DSCP_MarkingKeepsECN verifies that marking rewrites only the DSCP and
// keeps the ECN codepoint of either family as it arrived.
//
// RFC 3260 section 4 gives Diffserv the six most significant bits of the IPv4
// TOS octet and of the IPv6 traffic class, and RFC 3168 section 5 defines the
// two least significant ones as the ECN field, the same in both families.
// Clearing an ECN-capable codepoint disables ECN for the packet (RFC 3168
// section 18.1.3), and clearing congestion experienced also erases the signal
// of a congested router upstream (RFC 3168 section 18.1.1).
func Test_DSCP_MarkingKeepsECN(t *testing.T) {
	frames := dscpFrames(t, "1.1.0.0", "1:2:3:4::abcd")
	codepoints := []struct {
		name string
		ecn  uint8
	}{
		{"ECT(1)", ecnECT1},
		{"ECT(0)", ecnECT0},
		{"CE", ecnCE},
	}
	cases := []struct {
		name     string
		flag     uint8
		mark     uint8
		from     uint8
		expected uint8
	}{
		{"Always mark 40-> 0=40", dscpMarkAlways, 40, 0, 40},
		{"Always mark 40->26=40", dscpMarkAlways, 40, 26, 40},
		{"Default mark 40-> 0=40", dscpMarkDefault, 40, 0, 40},
		{"Default mark 40->26=26", dscpMarkDefault, 40, 26, 26},
		{"Never remark 40->26=26", dscpMarkNever, 40, 26, 26},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := setupDSCPHarness(t, tc.flag, tc.mark)
			for _, codepoint := range codepoints {
				t.Run(codepoint.name, func(t *testing.T) {
					for _, frame := range frames {
						t.Run(frame.name, func(t *testing.T) {
							packet := markPacket(t, frame.packet, tc.from, codepoint.ecn)
							result, err := harness.Round(0, 0, packet.Data())
							require.NoError(t, err)
							expected := markPacket(t, frame.packet, tc.expected, codepoint.ecn)
							requireDSCPOutput(t, result, expected)
						})
					}
				})
			}
		})
	}
}

// Test_DSCP_PrefixMissPreservesBytes verifies that unmatched destinations
// bypass unconditional marking and reach egress byte for byte.
func Test_DSCP_PrefixMissPreservesBytes(t *testing.T) {
	harness := setupDSCPHarness(t, dscpMarkAlways, 40)
	for _, tc := range dscpFrames(t, "1.1.0.1", "1:2:3:5::abcd") {
		t.Run(tc.name, func(t *testing.T) {
			packet := markPacket(t, tc.packet, 7, ecnNotECT)
			result, err := harness.Round(0, 0, packet.Data())
			require.NoError(t, err)
			requireDSCPOutput(t, result, packet)
		})
	}
}

// Test_DSCP_ResultsSurviveNextRound verifies that returned bytes remain valid
// after native packet reclamation and a subsequent round with different DSCP.
func Test_DSCP_ResultsSurviveNextRound(t *testing.T) {
	harness := setupDSCPHarness(t, dscpMarkNever, 0)
	for _, tc := range dscpFrames(t, "1.1.0.0", "1:2:3:4::abcd") {
		t.Run(tc.name, func(t *testing.T) {
			first := markPacket(t, tc.packet, 10, ecnNotECT)
			firstResult, err := harness.Round(0, 0, first.Data())
			require.NoError(t, err)
			require.Zero(t, firstResult.OutstandingMbufs)

			second := markPacket(t, tc.packet, 20, ecnNotECT)
			secondResult, err := harness.Round(0, 0, second.Data())
			require.NoError(t, err)
			requireDSCPOutput(t, secondResult, second)
			requireDSCPOutput(t, firstResult, first)
		})
	}
}

// setupDSCPYAMLHarness loads the generic operator's request and publishes its
// prefix sets and marking through the native module binding.
func setupDSCPYAMLHarness(t *testing.T, document string) *nativetest.Dataplane {
	t.Helper()

	schema, err := dynamic.Parse([]byte(dscpfb.DscpService_BinarySchema))
	require.NoError(t, err)
	method, err := schema.Lookup(dscpfb.DscpService_UpdateConfig_FullMethodName)
	require.NoError(t, err)
	require.NotNil(t, method)
	values, err := xcfg.DecodeDocument([]byte(document))
	require.NoError(t, err)
	builder, err := method.Build(values.(map[string]any))
	require.NoError(t, err)
	request := fbtest.Receive(xgrpc.TakeFlatBuffer[dscpfb.UpdateConfigRequest](builder))
	require.NoError(t, request.Validate())
	harness, owner := newDSCPHarness(t)
	service := newDSCPService(harness, owner)
	_, err = service.UpdateConfig(t.Context(), request)
	require.NoError(t, err)
	wireDSCPPipeline(t, harness, owner)
	return harness
}

// Test_DSCP_ConfigWithoutSourcesMatchesOnlyDestinations verifies that legacy
// YAML marks matching destinations independently of the source address and
// preserves packets whose destination misses, including empty selections.
func Test_DSCP_ConfigWithoutSourcesMatchesOnlyDestinations(t *testing.T) {
	cases := []struct {
		name   string
		config string
		marks4 bool
		marks6 bool
	}{
		{
			name: "IPv4 destinations",
			config: `config:
  prefixes4: [1.1.0.0/32]
  dscp_config: {flag: 2, mark: 40}
`,
			marks4: true,
		},
		{
			name: "IPv6 destinations",
			config: `config:
  prefixes6: ["1:2:3:4::/64"]
  dscp_config: {flag: 2, mark: 40}
`,
			marks6: true,
		},
		{
			name: "both destination families",
			config: `config:
  prefixes4: [1.1.0.0/32]
  prefixes6: ["1:2:3:4::/64"]
  dscp_config: {flag: 2, mark: 40}
`,
			marks4: true,
			marks6: true,
		},
		{
			name: "explicit empty destinations",
			config: `config:
  prefixes4: []
  prefixes6: []
  dscp_config: {flag: 2, mark: 40}
`,
		},
		{
			name:   "omitted destinations",
			config: "config: {dscp_config: {flag: 2, mark: 40}}\n",
		},
		{
			name:   "empty config",
			config: "config: {}\n",
		},
		{
			name: "omitted marking",
			config: `config:
  prefixes4: [1.1.0.0/32]
  prefixes6: ["1:2:3:4::/64"]
`,
		},
	}
	addresses := []struct {
		name     string
		address4 string
		address6 string
		matches  bool
	}{
		{"inside destination prefixes", "1.1.0.0", "1:2:3:4::abcd", true},
		{"outside destination prefixes", "203.0.113.7", "2001:db8::7", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := setupDSCPYAMLHarness(t, "name: mark\n"+tc.config)
			for _, source := range addresses {
				for _, destination := range addresses {
					t.Run("source "+source.name+"/destination "+destination.name, func(t *testing.T) {
						for _, frame := range dscpFramesWithAddresses(t,
							source.address4, destination.address4,
							source.address6, destination.address6,
						) {
							t.Run(frame.name, func(t *testing.T) {
								packet := markPacket(t, frame.packet, 7, ecnCE)
								marks := tc.marks4
								if packet.NetworkLayer().LayerType() == layers.LayerTypeIPv6 {
									marks = tc.marks6
								}
								expected := packet
								if destination.matches && marks {
									expected = markPacket(t, frame.packet, 40, ecnCE)
								}
								result, err := harness.Round(0, 0, packet.Data())
								require.NoError(t, err)
								requireDSCPOutput(t, result, expected)
							})
						}
					})
				}
			}
		})
	}
}

// Test_DSCP_SourceSelection verifies that source-only filters ignore the
// destination, combined filters require both directions, and a populated
// direction without prefixes for the packet's family never matches.
func Test_DSCP_SourceSelection(t *testing.T) {
	cases := []struct {
		name     string
		prefixes string
		marks4   [4]bool
		marks6   [4]bool
	}{
		{
			name:     "IPv4 source only",
			prefixes: "  source_prefixes4: [192.0.2.0/24]\n",
			marks4:   [4]bool{false, false, true, true},
		},
		{
			name:     "IPv6 source only",
			prefixes: "  source_prefixes6: ['2001:db8:1::/48']\n",
			marks6:   [4]bool{false, false, true, true},
		},
		{
			name: "both source families",
			prefixes: `  source_prefixes4: [192.0.2.0/24]
  source_prefixes6: ["2001:db8:1::/48"]
`,
			marks4: [4]bool{false, false, true, true},
			marks6: [4]bool{false, false, true, true},
		},
		{
			name: "both directions and families",
			prefixes: `  source_prefixes4: [192.0.2.0/24]
  source_prefixes6: ["2001:db8:1::/48"]
  destination_prefixes4: [198.51.100.0/24]
  destination_prefixes6: ["2001:db8:2::/48"]
`,
			marks4: [4]bool{false, false, false, true},
			marks6: [4]bool{false, false, false, true},
		},
		{
			name: "directions with different address families",
			prefixes: `  source_prefixes4: [192.0.2.0/24]
  destination_prefixes6: ["2001:db8:2::/48"]
`,
		},
	}
	packets := []struct {
		name         string
		source4      string
		destination4 string
		source6      string
		destination6 string
	}{
		{"neither matches", "203.0.113.7", "203.0.113.9", "2001:db8:3::7", "2001:db8:4::9"},
		{"destination matches", "203.0.113.7", "198.51.100.7", "2001:db8:3::7", "2001:db8:2::7"},
		{"source matches", "192.0.2.7", "203.0.113.9", "2001:db8:1::7", "2001:db8:4::9"},
		{"both match", "192.0.2.7", "198.51.100.7", "2001:db8:1::7", "2001:db8:2::7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := setupDSCPYAMLHarness(t,
				"name: mark\nconfig:\n"+tc.prefixes+"  dscp_config: {flag: 2, mark: 40}\n",
			)
			for idx, addresses := range packets {
				t.Run(addresses.name, func(t *testing.T) {
					for _, frame := range dscpFramesWithAddresses(t,
						addresses.source4, addresses.destination4,
						addresses.source6, addresses.destination6,
					) {
						t.Run(frame.name, func(t *testing.T) {
							marks := tc.marks4[idx]
							if frame.packet.NetworkLayer().LayerType() == layers.LayerTypeIPv6 {
								marks = tc.marks6[idx]
							}
							packet := markPacket(t, frame.packet, 7, ecnECT0)
							expected := packet
							if marks {
								expected = markPacket(t, frame.packet, 40, ecnECT0)
							}
							result, err := harness.Round(0, 0, packet.Data())
							require.NoError(t, err)
							requireDSCPOutput(t, result, expected)
						})
					}
				})
			}
		})
	}
}

// Test_DSCP_SourceMarkingPoliciesKeepECN verifies that source-selected packets
// obey every marking mode while preserving ECN and updating IPv4 checksums.
func Test_DSCP_SourceMarkingPoliciesKeepECN(t *testing.T) {
	cases := []struct {
		name     string
		flag     uint8
		from     uint8
		expected uint8
	}{
		{"never preserves unmarked packets", dscpMarkNever, 0, 0},
		{"never preserves marked packets", dscpMarkNever, 7, 7},
		{"default marks unmarked packets", dscpMarkDefault, 0, 40},
		{"default preserves marked packets", dscpMarkDefault, 7, 7},
		{"always marks unmarked packets", dscpMarkAlways, 0, 40},
		{"always remarks marked packets", dscpMarkAlways, 7, 40},
	}
	codepoints := []struct {
		name string
		ecn  uint8
	}{
		{"not ECT", ecnNotECT},
		{"ECT1", ecnECT1},
		{"ECT0", ecnECT0},
		{"CE", ecnCE},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := setupDSCPSelectionHarness(t, tc.flag, 40, dscpSelection{
				sources: []netip.Prefix{
					netip.MustParsePrefix("192.0.2.0/24"),
					netip.MustParsePrefix("2001:db8:1::/48"),
				},
			})
			for _, codepoint := range codepoints {
				t.Run(codepoint.name, func(t *testing.T) {
					for _, frame := range dscpFramesWithAddresses(t,
						"192.0.2.7", "198.51.100.7", "2001:db8:1::7", "2001:db8:2::7",
					) {
						t.Run(frame.name, func(t *testing.T) {
							packet := markPacket(t, frame.packet, tc.from, codepoint.ecn)
							expected := markPacket(t, frame.packet, tc.expected, codepoint.ecn)
							result, err := harness.Round(0, 0, packet.Data())
							require.NoError(t, err)
							requireDSCPOutput(t, result, expected)
						})
					}
				})
			}
		})
	}
}

// newDSCPService returns a dscp service publishing natively through the
// agent, delivering each generation to the harness's workers.
func newDSCPService(harness *nativetest.Dataplane, owner *agent.Agent) *dscp.DscpService {
	backend := dscp.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))
	return dscp.NewDscpService(backend)
}

// updateRequest returns the request replacing the configuration name with
// one marking the destinations 1.1.0.0/32 and 1:2:3:4::/64.
func updateRequest(t *testing.T, name string, flag, mark uint32) *dscpfb.UpdateConfigRequest {
	t.Helper()

	request, err := dscpfb.NewUpdateConfigRequest(name, dscpfb.Settings{
		DestinationPrefixes4: []netip.Prefix{netip.MustParsePrefix("1.1.0.0/32")},
		DestinationPrefixes6: []netip.Prefix{netip.MustParsePrefix("1:2:3:4::/64")},
		Flag:                 flag, Mark: mark,
	})
	require.NoError(t, err)
	return fbtest.Receive(request)
}

// Test_DSCP_RefusesInvalidUpdates verifies that the service refuses an
// update its backend cannot build as an invalid argument.
//
// The requests skip the API's validation, so only the build refuses them,
// and the refused build leaves the agent's memory as it was.
func Test_DSCP_RefusesInvalidUpdates(t *testing.T) {
	cases := []struct {
		name   string
		config string
		flag   uint32
		mark   uint32
	}{
		{name: "mode past always", config: "mark", flag: uint32(dscpMarkAlways) + 1, mark: 40},
		{name: "mark past six bits", config: "mark", flag: uint32(dscpMarkAlways), mark: 64},
		{
			name:   "module name without room for its terminator",
			config: strings.Repeat("n", len(layout.CpModule{}.Name)),
			flag:   uint32(dscpMarkAlways),
			mark:   40,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, owner := newDSCPHarness(t)
			service := newDSCPService(harness, owner)
			allocator := &owner.Agent.BlockAllocator
			free := shmalloc.FreeSize(allocator)

			_, err := service.UpdateConfig(t.Context(), updateRequest(t, tc.config, tc.flag, tc.mark))

			require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
			require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes")
		})
	}
}

// Test_DSCP_FailedUpdateKeepsThePublishedConfig verifies that an update
// the agent's memory cannot hold fails as exhausted and changes nothing.
//
// The update gives back every byte it took, and the published
// configuration keeps marking.
func Test_DSCP_FailedUpdateKeepsThePublishedConfig(t *testing.T) {
	harness, owner := newDSCPHarness(t)
	service := newDSCPService(harness, owner)
	_, err := service.UpdateConfig(t.Context(), updateRequest(t, "mark", uint32(dscpMarkAlways), 40))
	require.NoError(t, err)
	wireDSCPPipeline(t, harness, owner)
	allocator := &owner.Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)

	restore := nativetest.LeaveOnly(t, allocator)
	_, err = service.UpdateConfig(t.Context(), updateRequest(t, "mark", uint32(dscpMarkAlways), 10))
	restore()

	require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes")
	for _, frame := range dscpFrames(t, "1.1.0.0", "1:2:3:4::abcd") {
		t.Run(frame.name, func(t *testing.T) {
			packet := markPacket(t, frame.packet, 0, ecnNotECT)
			result, err := harness.Round(0, 0, packet.Data())
			require.NoError(t, err)
			requireDSCPOutput(t, result, markPacket(t, frame.packet, 40, ecnNotECT))
		})
	}
}
