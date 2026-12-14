package l3b_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

const l3bMemSize = 16 * datasize.MB

// setupL3bHarness builds the harness with the l3b and forward modules loaded,
// attaches a control-plane agent, and publishes an empty l3b module config.
//
// The forward module is loaded so a catch-all sink can route pass-through
// packets to egress. Returns the harness and the agent. Cleanup is wired via
// t.Cleanup in LIFO order. Pipeline wiring must follow after calling this
// function.
func setupL3bHarness(
	t *testing.T,
	deviceName string,
	configName string,
) (*nativetest.Dataplane, *testAgent) {
	t.Helper()

	h := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{deviceName},
		Modules:     []string{"l3b", "forward"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})

	agent := attachTestAgent(t, h, "l3b-test", l3bMemSize)

	mod, err := newTestModule(agent, configName)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mod.Free() })

	require.NoError(t, agent.UpdateModules([]*layout.CpModule{mod.Module()}))

	return h, agent
}

// catchAllForwardRules returns forward rules with ModeOut that route every
// packet to the given device's output stage.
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
	}
}

// newForwardBackend returns a native forward backend on the agent's native
// view; it hands the workers their contexts, as the harness needs.
func newForwardBackend(agent *testAgent) forward.Backend {
	return forward.NewBackend(agent.Native, agent.Delivery)
}

// wirePipeline wires a chain[l3b:configName -> forward:sink] -> pipeline ->
// plain device topology. The forward sink routes pass-through packets to the
// device output; packets dropped by l3b never reach it.
func wirePipeline(
	t *testing.T,
	h *nativetest.Dataplane,
	agent *testAgent,
	deviceName, configName string,
) {
	t.Helper()

	sinkName := configName + "-sink"
	sinkBackend := newForwardBackend(agent)
	sinkHandle, err := sinkBackend.Update(sinkName, forward.RuleSet{Compiled: catchAllForwardRules(deviceName)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sinkHandle.Free() })

	h.WireInput(t, agent.Native, deviceName, configName, []cpconfig.ChainModuleConfig{
		{Type: "l3b", Name: configName},
		{Type: "forward", Name: sinkName},
	})
}

// Test_L3b_DropsHeaderlessICMP verifies that an absent ICMP header is rejected.
func Test_L3b_DropsHeaderlessICMP(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("10.0.0.1"),
		DstIP:    net.ParseIP("192.168.1.1"),
	}

	packetCount := 3
	pkt := xpacket.LayersToPacket(t, &eth, &ip4)
	packets := make([]gopacket.Packet, 0, packetCount)
	for range packetCount {
		packets = append(packets, pkt)
	}

	result, err := h.HandlePackets(packets...)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, packetCount)
}

// Test_L3b_UnmatchedEchoRequest verifies that an empty module counts
// valid unclaimed requests without forwarding them.
func Test_L3b_UnmatchedEchoRequest(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("10.0.0.1"),
		DstIP:    net.ParseIP("192.168.1.1"),
	}
	icmp := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}

	packetCount := 3
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	packets := make([]gopacket.Packet, 0, packetCount)
	for range packetCount {
		packets = append(packets, pkt)
	}

	result, err := h.HandlePackets(packets...)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, packetCount)
	require.Equal(t, [2]uint64{3, 3 * uint64(len(pkt.Data()))}, moduleCounter(t, h.Instance(), "no_match"))
}

// moduleCounter reads only the module's current packet and byte totals.
func moduleCounter(t *testing.T, instance *zone.Instance, metric string) [2]uint64 {
	t.Helper()
	values, err := readCounter(instance, []zone.CounterTag{{Key: "kind", Value: "module"}, {Key: "module_name", Value: "test"}}, metric)
	require.NoError(t, err)
	require.Len(t, values, 2)
	return [2]uint64(values)
}

// wireEcho installs both families so a valid packet produces a reply.
func wireEcho(t *testing.T, owner *testAgent) {
	t.Helper()
	publishClassifyService(t, owner, "svc", "172.16.0.10", nil)
	publishClassifyModule(t, owner, "test", []moduleshm.DestinationFilterRule{{
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s:          []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(1, filter.ExactSubtype(8)), filter.NewProtoRange(58, filter.ExactSubtype(128))},
		VirtualService: "svc",
	}})
}

// Test_L3b_EchoAddressRoles verifies that a forbidden VIP takes precedence over
// a forbidden client, drops preserve the frame and loopback permits a reply.
func Test_L3b_EchoAddressRoles(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	wireEcho(t, owner)
	metrics := []string{"echo_vip", "echo_client", "echo_replied", "echo_inactive", "no_match", "acquisition", "preparation"}
	for _, tc := range []struct {
		name, client, vip, metric string
	}{
		{"IPv4 unspecified VIP", "192.0.2.1", "0.0.0.0", "echo_vip"},
		{"IPv4 unspecified client", "0.0.0.0", "192.0.2.2", "echo_client"},
		{"IPv4 zero prefix VIP", "192.0.2.1", "0.1.2.3", "echo_vip"},
		{"IPv4 zero prefix client", "0.1.2.3", "192.0.2.2", "echo_client"},
		{"IPv4 multicast VIP", "192.0.2.1", "224.0.0.1", "echo_vip"},
		{"IPv4 multicast client", "239.255.255.255", "192.0.2.2", "echo_client"},
		{"IPv4 limited broadcast VIP", "192.0.2.1", "255.255.255.255", "echo_vip"},
		{"IPv4 limited broadcast client", "255.255.255.255", "192.0.2.2", "echo_client"},
		{"IPv4 VIP wins over client", "224.0.0.1", "0.1.2.3", "echo_vip"},
		{"IPv4 loopback VIP", "192.0.2.1", "127.0.0.1", "echo_replied"},
		{"IPv4 loopback client", "127.1.2.3", "192.0.2.2", "echo_replied"},
		{"IPv6 unspecified VIP", "2001:db8::1", "::", "echo_vip"},
		{"IPv6 unspecified client", "::", "2001:db8::2", "echo_client"},
		{"IPv6 mapped VIP", "2001:db8::1", "::ffff:192.0.2.2", "echo_vip"},
		{"IPv6 mapped client", "::ffff:192.0.2.1", "2001:db8::2", "echo_client"},
		{"IPv6 multicast VIP", "2001:db8::1", "ff00::1", "echo_vip"},
		{"IPv6 multicast client", "ff02::1", "2001:db8::2", "echo_client"},
		{"IPv6 VIP wins over client", "::ffff:192.0.2.1", "ff02::1", "echo_vip"},
		{"IPv6 loopback VIP", "2001:db8::1", "::1", "echo_replied"},
		{"IPv6 loopback client", "::1", "2001:db8::2", "echo_replied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protocol, requestType, replyType := byte(1), byte(8), byte(0)
			headerLength, hopOffset := 20, 8
			if netip.MustParseAddr(tc.client).Is6() {
				protocol, requestType, replyType = 58, 128, 129
				headerLength, hopOffset = 40, 7
			}
			payload := []byte{1, 2, 3}
			request := classifyFrame(tc.client, tc.vip, 0, 0, protocol, requestType, payload)
			before := make(map[string][2]uint64, len(metrics))
			for _, metric := range metrics {
				before[metric] = moduleCounter(t, harness.Instance(), metric)
			}
			result, err := harness.SegmentedRound(0, 0, [][]byte{bytes.Clone(request)})
			require.NoError(t, err)
			if tc.metric == "echo_replied" {
				reply := classifyFrame(tc.vip, tc.client, 0, 0, protocol, replyType, payload)
				reply[ethHeaderLen+hopOffset] = 65
				sealClassifyICMP(reply, ethHeaderLen+headerLength, protocol)
				require.Empty(t, result.Drop)
				require.Equal(t, [][]byte{reply}, result.Output)
			} else {
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{request}, result.Drop)
			}
			for _, metric := range metrics {
				want := before[metric]
				if metric == tc.metric {
					want[0]++
					want[1] += uint64(len(request))
				}
				require.Equal(t, want, moduleCounter(t, harness.Instance(), metric), metric)
			}
		})
	}
}

// Test_L3b_PacketAdmission_FirstFailure verifies that only the earliest fault
// counts, even when a later header would independently cause a drop.
func Test_L3b_PacketAdmission_FirstFailure(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	wireEcho(t, owner)
	metrics := append(moduleshm.ReasonNames(&layout.ModuleConfig{}), "echo_replied")
	// An empty reason denotes a refusal by the shared parser before module entry.
	check := func(name, reason string, segments ...[]byte) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			want := make(map[string][2]uint64, len(metrics))
			for _, metric := range metrics {
				want[metric] = moduleCounter(t, harness.Instance(), metric)
			}
			result, err := harness.SegmentedRound(0, 0, segments)
			if reason == "" {
				require.ErrorIs(t, err, nativetest.ErrRefused)
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{segments[0]}, result.Drop)
				require.Contains(t, want, reason)
				counts := want[reason]
				counts[0]++
				for _, segment := range segments {
					counts[1] += uint64(len(segment))
				}
				want[reason] = counts
			}
			for _, metric := range metrics {
				require.Equal(t, want[metric], moduleCounter(t, harness.Instance(), metric), metric)
			}
			packets, octets := counterOf(t, harness, "svc", "incoming")
			require.Zero(t, packets)
			require.Zero(t, octets)
		})
	}

	ipv4 := classifyFrame("10.0.0.1", "192.168.1.1", 0, 0, 1, 8, nil)
	remaining := []byte{131, 7, 4, 1, 2, 3, 4, 1}
	malformed := []byte{131, 7, 5, 1, 2, 3, 4, 1}
	fragment := bytes.Clone(ipv4)
	fragment[ethHeaderLen+6] = 0x20
	invalidLength := bytes.Clone(fragment)
	binary.BigEndian.PutUint16(invalidLength[ethHeaderLen+2:], 19)
	check("parser rejects invalid total length before MF", "", invalidLength)
	fragment[ethHeaderLen] = 0x65
	check("invalid IPv4 version before MF", "malformed_ip", fragment)
	options := withIPv4Options(ipv4, append(remaining, 0, 0, 0, 0))
	const boundary = ethHeaderLen + 20 + 8
	check("parser rejects truncated options before remaining route", "", options[:boundary])
	check("split option region before remaining route", "malformed_ip", options[:boundary], options[boundary:])
	fragment = withIPv4Options(ipv4, malformed)
	fragment[ethHeaderLen+6] = 0x20
	check("MF before malformed source route", "fragment", fragment)
	check("noninitial fragment before missing TCP", "fragment", ipv4TestFrame(false, false, 1, nil))
	check("remaining route first", "remaining_route", withIPv4Options(ipv4, append(remaining, malformed...)))
	check("malformed route first", "malformed_route", withIPv4Options(ipv4, append(malformed, remaining...)))
	route := withIPv4Options(ipv4, remaining)
	route[ethHeaderLen+9] = 51
	check("remaining route before AH", "remaining_route", route)

	ipv6 := classifyFrame("2001:db8:1::1", "2001:db8:2::1", 0, 0, 58, 128, nil)
	chain := func(headers ...l3bIPv6Extension) []byte { return withIPv6Extensions(ipv6, headers, 58) }
	badOption := l3bIPv6Extension{kind: 60, header: []byte{0, 0, 1, 5, 0, 0, 0, 0}}
	more := l3bIPv6Extension{kind: 44, header: []byte{0, 0, 0, 1, 0, 0, 0, 0}}
	check("malformed TLV before fragment", "malformed_tlv", chain(badOption, more))
	check("fragment before malformed TLV", "fragment", chain(more, badOption))
	hop := l3bIPv6Extension{kind: 0, header: make([]byte, 8)}
	check("repeated Hop-by-Hop", "repeated_hbh", chain(hop, hop))
	check("misplaced Hop-by-Hop", "misplaced_hbh", chain(makeL3bIPv6Extensions(1)[0], hop))
	for _, kind := range []byte{0, 60} {
		for _, action := range []byte{1, 2, 3} {
			name := fmt.Sprintf("header %d action %02b", kind, action)
			first := l3bIPv6Extension{kind: kind, header: []byte{0, 0, action << 6, 0, 1, 3, 0, 0}}
			last := l3bIPv6Extension{kind: kind, header: []byte{0, 0, 1, 5, action << 6, 0, 0, 0}}
			check(name+" before malformed PadN", fmt.Sprintf("option_action_%02b", action), chain(first))
			check(name+" after malformed PadN", "malformed_tlv", chain(last))
		}
	}
	auth := l3bIPv6Extension{kind: 51, header: make([]byte, 12)}
	routing := l3bIPv6Extension{kind: 43, header: []byte{0, 0, 0, 1, 0, 0, 0, 0}}
	check("AH before nonzero Segments Left", "unsupported_ah", chain(auth, routing))
	check("ninth extension before malformed TLV", "extension_limit", chain(append(makeL3bIPv6Extensions(8), badOption)...))
	// A ninth tag at the payload boundary reaches the module without a ninth body.
	missing := withIPv6Extensions(ipv6[:ethHeaderLen+40], makeL3bIPv6Extensions(8), 60)
	binary.BigEndian.PutUint16(missing[ethHeaderLen+4:], 8*8)
	check("ninth extension before missing body", "extension_limit", missing)
	overrun := chain(makeL3bIPv6Extensions(9)...)
	overrun[ethHeaderLen+40+8*8+1] = 2
	check("parser rejects ninth extension exceeding payload", "", overrun)

	forbidden := classifyFrame("0.1.2.3", "192.168.1.1", 0, 0, 1, 8, nil)
	forbidden[ethHeaderLen+10] ^= 1
	forbidden[ethHeaderLen+20+2] ^= 1
	check("IPv4 checksum before ICMP checksum and forbidden client", "icmp_envelope_checksum", forbidden)
	quote := classifyFrame("10.0.0.1", "192.168.1.1", 0, 0, 1, 3, nil)
	quote[ethHeaderLen+20+2] ^= 1
	check("ICMP checksum before missing quote", "icmp4_checksum", quote)
	ipv4[ethHeaderLen+20] = 0
	ipv6[ethHeaderLen+40] = 129
	check("ICMPv4 checksum before unsupported type", "icmp4_checksum", ipv4)
	check("ICMPv6 checksum before unsupported type", "icmp6_checksum", ipv6)
}

// Test_L3b_PacketAdmission_BoundsOptionsAndExtensions verifies that malformed
// or unsupported packet headers drop before classification, while exhausted
// source routes, EOL padding, and atomic fragments remain admissible.
func Test_L3b_PacketAdmission_BoundsOptionsAndExtensions(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	wireEcho(t, agent)
	ipv4Echo := classifyFrame("10.0.0.1", "192.168.1.1", 0, 0, 1, 8, nil)
	ipv6Echo := classifyFrame("2001:db8:1::1", "2001:db8:2::1", 0, 0, 58, 128, nil)
	fragment := func(flags uint16) l3bIPv6Extension {
		header := make([]byte, 8)
		binary.BigEndian.PutUint16(header[2:4], flags)
		return l3bIPv6Extension{kind: 44, header: header}
	}
	badTLV := make([]byte, 8)
	badTLV[2] = 0x40
	routing := make([]byte, 8)
	routing[3] = 1
	optionsHeader := make([]byte, 8)
	repeatedHBH := make([]byte, 8)
	ah := make([]byte, 12)
	cases := []struct {
		name  string
		frame []byte
		drop  bool
	}{
		{"remaining-LSRR", withIPv4Options(ipv4Echo, []byte{131, 7, 4, 1, 2, 3, 4, 0}), true},
		{"malformed-visited-SSRR", withIPv4Options(ipv4Echo, []byte{137, 7, 5, 1, 2, 3, 4, 0}), true},
		{"malformed-option-length", withIPv4Options(ipv4Echo, []byte{130, 1, 0, 0, 0, 0, 0, 0}), true},
		{"exhausted-route-pointer-12", withIPv4Options(ipv4Echo, []byte{131, 7, 12, 1, 2, 3, 4, 0}), false},
		{"EOL-stops-at-padding", withIPv4Options(ipv4Echo, []byte{0, 131, 0, 0, 4, 255, 255, 255}), false},
		{"IPv4-unsupported-protocol", classifyFrame("10.0.0.1", "192.168.1.1", 0, 0, 99, 0, nil), true},
		{"IPv6-atomic-fragment", withIPv6Extensions(ipv6Echo, []l3bIPv6Extension{fragment(0)}, 58), false},
		{"IPv6-more-fragments", withIPv6Extensions(ipv6Echo, []l3bIPv6Extension{fragment(1)}, 58), true},
		{"IPv6-misplaced-Hop-by-Hop", withIPv6Extensions(ipv6Echo, []l3bIPv6Extension{{kind: 60, header: optionsHeader}, {kind: 0, header: repeatedHBH}}, 58), true},
		{"IPv6-repeated-Hop-by-Hop", withIPv6Extensions(ipv6Echo, []l3bIPv6Extension{{kind: 0, header: optionsHeader}, {kind: 0, header: repeatedHBH}}, 58), true},
		{"IPv6-routing-Segments-Left", withIPv6Extensions(ipv6Echo, []l3bIPv6Extension{{kind: 43, header: routing}}, 58), true},
		{"IPv6-invalid-option-action", withIPv6Extensions(ipv6Echo, []l3bIPv6Extension{{kind: 60, header: badTLV}}, 58), true},
		{"IPv6-AH", withIPv6Extensions(ipv6Echo, []l3bIPv6Extension{{kind: 51, header: ah}}, 58), true},
		{"IPv6-ESP", withIPv6Extensions(ipv6Echo, nil, 50), true},
		{"IPv6-No-Next-Header", withIPv6Extensions(ipv6Echo, nil, 59), true},
		{"IPv6-unsupported-terminal", withIPv6Extensions(ipv6Echo, nil, 99), true},
		{"IPv6-eight-extensions", withIPv6Extensions(ipv6Echo, makeL3bIPv6Extensions(8), 58), false},
		{"IPv6-ninth-extension", withIPv6Extensions(ipv6Echo, makeL3bIPv6Extensions(9), 58), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := harness.SegmentedRound(0, 0, [][]byte{tc.frame})
			require.NoError(t, err)
			if tc.drop {
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{tc.frame}, result.Drop)
			} else {
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, 1)
				require.Len(t, result.Output[0], len(tc.frame))
				require.NotEqual(t, tc.frame, result.Output[0])
			}
		})
	}
}

// Test_L3b_PacketAdmission_Checksum verifies that otherwise identical complete
// ICMP packets reach the sink only with valid checksums.
func Test_L3b_PacketAdmission_Checksum(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	wireEcho(t, agent)
	ipv4 := classifyFrame("10.0.0.1", "192.168.1.1", 0, 0, 1, 8, nil)
	ipv6 := classifyFrame("2001:db8:1::1", "2001:db8:2::1", 0, 0, 58, 128, nil)
	for _, tc := range []struct {
		name   string
		frame  []byte
		offset int
	}{
		{"IPv4 header checksum", ipv4, ethHeaderLen + 10},
		{"ICMPv4 message checksum", ipv4, ethHeaderLen + 20 + 2},
		{"ICMPv6 message checksum", ipv6, ethHeaderLen + 40 + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := bytes.Clone(tc.frame)
			invalid[tc.offset] ^= 1
			result, err := harness.SegmentedRound(0, 0, [][]byte{tc.frame}, [][]byte{invalid})
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
			require.NotEqual(t, tc.frame, result.Output[0])
			require.Equal(t, [][]byte{invalid}, result.Drop)
		})
	}
}

// TestL3b_DropsTcpWithoutVirtualService verifies that TCP packets are dropped
// when no virtual service is configured: with no matching virtual service the
// scheduler has nowhere to send the packet.
func TestL3b_DropsTcpWithoutVirtualService(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP("10.0.0.1"),
		DstIP:    net.ParseIP("192.168.1.1"),
	}
	tcp := layers.TCP{
		SrcPort: 12345,
		DstPort: 80,
		Seq:     1,
		Window:  1024,
	}
	tcp.SetNetworkLayerForChecksum(&ip4)

	packetCount := 3
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	packets := make([]gopacket.Packet, 0, packetCount)
	for range packetCount {
		packets = append(packets, pkt)
	}

	result, err := h.HandlePackets(packets...)
	require.NoError(t, err)
	require.Empty(t, result.Output, "TCP packets must not be forwarded without a virtual service")
	require.Len(t, result.Drop, packetCount, "TCP packets must be dropped without a virtual service")
}

// ethHeaderLen is the Ethernet header length stripped when comparing the
// encapsulated inner packet with the original frame.
const ethHeaderLen = 14

// newVirtualService creates a session table and a virtual service with every
// configured real server enabled.
//
// The caller installs the scheduler ring and publishes the service. Teardown
// attempts to free the service before the session table it borrows.
func newVirtualService(
	t *testing.T,
	agent *testAgent,
	name string,
	config objectshm.VirtualServiceConfig,
) (*testService, *objectshm.SessionTable) {
	t.Helper()

	table, err := createSessionTable(agent, name, 1, 4096)
	require.NoError(t, err)
	t.Cleanup(func() { _ = table.Free() })

	service, err := createVirtualService(agent, name, config, table)
	require.NoError(t, err)
	t.Cleanup(func() { _ = service.Free() })
	for idx := range config.RealServers {
		require.NoError(t, service.SetRealServerState(uint32(idx), true))
	}

	return service, table
}

// publishVirtualService creates a named virtual service object with a single
// IPv4 real server, installs a one-slot scheduler ring and publishes it into
// the dataplane. The real server tunnels towards realDst deriving the outer
// source from sourceNet.
func publishVirtualService(
	t *testing.T,
	agent *testAgent,
	name string,
	sourceNet string,
	realDst string,
) *testService {
	t.Helper()

	serviceConfig := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 1, To: 65535}},
		}},
		RealServers: []objectshm.RealServer{{
			Type:               objectshm.IPv4,
			DestinationAddress: xerror.Unwrap(netip.ParseAddr(realDst)),
			SourceNet:          xnetip.MustParseNetwork(sourceNet),
		}},
		HashMask:     0,
		IndexMask:    0,
		RingCapacity: 1 * 1000,
	}

	object, _ := newVirtualService(t, agent, name, serviceConfig)
	require.NoError(t, object.UpdateRing([]uint32{0}))
	require.NoError(t, object.Publish())
	return object
}

// publishModuleConfig installs a module configuration whose destination filter
// routes TCP traffic to 192.168.1.0/24 to the named virtual service object.
func publishModuleConfig(
	t *testing.T,
	agent *testAgent,
	configName string,
	serviceName string,
) *testModule {
	t.Helper()

	module, err := newTestModule(agent, configName)
	require.NoError(t, err)

	rules := []moduleshm.DestinationFilterRule{{
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.0/24")},
		ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype())},
		VirtualService: serviceName,
	}}
	require.NoError(t, module.Update(rules))

	require.NoError(t, agent.UpdateModules([]*layout.CpModule{module.Module()}))
	return module
}

// Test_L3b_PerFrameHeadroom verifies that a one-byte shortage drops the
// original frame while exact and default headroom allow encapsulation.
func Test_L3b_PerFrameHeadroom(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	publishVirtualService(t, owner, "svc", "192.0.2.0/24", "172.16.0.10")
	module := publishModuleConfig(t, owner, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })
	frame := classifyFrame("10.0.0.1", "192.168.1.1", 12345, 80, 6, 2, nil)
	segments := [][]byte{frame}
	for _, invalid := range [][]uint16{{19, 65535}, {19, 20, 21}} {
		result, err := harness.SegmentedRoundWithHeadroom(0, 0, invalid, segments, segments)
		require.ErrorIs(t, err, nativetest.ErrRefused)
		require.Nil(t, result)
	}
	control, err := harness.SegmentedRound(0, 0, segments)
	require.NoError(t, err)
	require.Len(t, control.Output, 1)
	require.Len(t, control.Output[0], len(frame)+20)
	require.Equal(t, frame[14:], control.Output[0][34:])
	result, err := harness.SegmentedRoundWithHeadroom(0, 0, []uint16{19, 20}, segments, segments, segments)
	require.NoError(t, err)
	require.Equal(t, [][]byte{frame}, result.Drop)
	require.Equal(t, [][]byte{control.Output[0], control.Output[0]}, result.Output)
	require.Len(t, result.DropDescriptors, 1)
	require.EqualValues(t, 19, result.DropDescriptors[0].Headroom)
	require.Len(t, result.OutputDescriptors, 2)
	require.Zero(t, result.OutputDescriptors[0].Headroom)
	require.Equal(t, control.OutputDescriptors[0], result.OutputDescriptors[1])
	harness.RequireModuleCounter(t, l3bTestCounterPath, "rx", 4, uint64(4*len(frame)))
	harness.RequireModuleCounter(t, l3bTestCounterPath, "drop", 1, uint64(len(frame)))
}

// TestL3b_EncapsulatesTcpIntoIpip verifies the full object-linked path: a TCP
// packet matched by the module destination filter reaches the linked virtual
// service object and is encapsulated towards the real server with the derived
// outer source address.
func TestL3b_EncapsulatesTcpIntoIpip(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	service := publishVirtualService(t, agent, "svc", "192.0.2.0/24", "172.16.0.10")
	t.Cleanup(func() { _ = service.Free() })
	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	innerIP4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP("10.0.0.1"),
		DstIP:    net.ParseIP("192.168.1.1"),
	}
	tcp := layers.TCP{
		SrcPort: 12345,
		DstPort: 80,
		Seq:     1,
		Window:  1024,
	}
	tcp.SetNetworkLayerForChecksum(&innerIP4)

	pkt := xpacket.LayersToPacket(t, &eth, &innerIP4, &tcp)
	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Drop, "matched TCP packets must not be dropped")
	require.Len(t, result.Output, 1, "matched TCP packets must be forwarded")

	info, err := framework.NewPacketParser().ParsePacket(result.Output[0].RawData)
	require.NoError(t, err)

	require.True(t, info.IsTunneled, "the output must be an IP-in-IP encapsulation")
	require.Equal(t, "ip4in4", info.TunnelType)
	require.Equal(t, layers.IPProtocolIPv4, info.Protocol,
		"the outer protocol must be IPPROTO_IPIP")
	require.Equal(t, "172.16.0.10", info.DstIP.String(),
		"the outer destination is the real server address")
	require.Equal(t, "192.0.2.0", info.SrcIP.String(), "IPv4 uses the literal source")

	require.NotNil(t, info.InnerPacket)
	require.Equal(t, layers.IPProtocolTCP, info.InnerPacket.Protocol)
	require.Equal(t, "10.0.0.1", info.InnerPacket.SrcIP.String())
	require.Equal(t, "192.168.1.1", info.InnerPacket.DstIP.String())
	require.True(t, bytes.HasSuffix(result.Output[0].RawData, pkt.Data()[ethHeaderLen:]),
		"the inner packet must be carried byte-identical")

	tunnel := result.Output[0].RawData
	forwarded, err := h.SegmentedRound(0, 0, [][]byte{tunnel})
	require.NoError(t, err)
	require.Empty(t, forwarded.Drop)
	require.Equal(t, [][]byte{tunnel}, forwarded.Output)
}

// l3bTestCounterPath is the module-counter location of the "test" l3b
// configuration wired by wirePipeline.
var l3bTestCounterPath = zone.ModulePosition{
	Device:     "port0",
	Pipeline:   "test",
	Function:   "test",
	Chain:      "test_chain",
	ModuleType: "l3b",
	ModuleName: "test",
}

// ipv4TestFrame builds an unpadded Ethernet frame carrying an IPv4 TCP header
// set with the given DF and MF flags and the given 8-byte-unit fragment
// offset. The payload follows the IP header verbatim, so the frame length
// never hides a short fragment behind serializer padding.
func ipv4TestFrame(dontFragment, moreFragments bool, offsetUnits uint16, payload []byte) []byte {
	frame := make([]byte, ethHeaderLen+20+len(payload))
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
	frame[23] = 6
	copy(frame[26:30], net.ParseIP("10.0.0.1").To4())
	copy(frame[30:34], net.ParseIP("192.168.1.1").To4())
	binary.BigEndian.PutUint16(frame[24:26], echoChecksum(frame[14:34]))
	copy(frame[34:], payload)
	return frame
}

// ipv6TestFrame builds an unpadded Ethernet frame carrying an IPv6 header, a
// Fragment extension header with the given next header, More Fragments bit
// and 8-byte-unit offset, and the payload verbatim.
func ipv6TestFrame(
	nextHeader byte,
	moreFragments bool,
	offsetUnits uint16,
	payload []byte,
) []byte {
	src6 := net.ParseIP("2001:db8::1").To16()
	dst6 := net.ParseIP("2001:db8::2").To16()

	frame := make([]byte, ethHeaderLen+40+8+len(payload))
	copy(frame[0:6], []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66})
	copy(frame[6:12], []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
	binary.BigEndian.PutUint16(frame[12:14], 0x86dd)
	frame[14] = 0x60
	binary.BigEndian.PutUint16(frame[18:20], uint16(8+len(payload)))
	frame[20] = 44
	frame[21] = 64
	copy(frame[22:38], src6)
	copy(frame[38:54], dst6)
	frame[54] = nextHeader
	offsetFlag := offsetUnits << 3
	if moreFragments {
		offsetFlag |= 1
	}
	binary.BigEndian.PutUint16(frame[56:58], offsetFlag)
	copy(frame[62:], payload)
	return frame
}

// TestL3b_DropsRealFragments verifies that every real fragment — any packet
// with the More Fragments bit set or a nonzero offset, in both families — is
// counted and dropped before virtual-service lookup, with the frame bytes
// preserved in the drop list.
func TestL3b_DropsRealFragments(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	service := publishVirtualService(t, agent, "svc", "192.0.2.0/24", "172.16.0.10")
	t.Cleanup(func() { _ = service.Free() })
	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	tcpPayload := bytes.Repeat([]byte{0xAB}, 20)
	cases := []struct {
		name  string
		frame []byte
	}{
		{"ipv4 initial fragment", ipv4TestFrame(false, true, 0, tcpPayload)},
		{"ipv4 non-initial fragment", ipv4TestFrame(false, true, 1, make([]byte, 8))},
		{"ipv4 last fragment", ipv4TestFrame(false, false, 1, make([]byte, 8))},
		{"ipv4 DF+MF fragment", ipv4TestFrame(true, true, 0, tcpPayload)},
		{"ipv4 DF+offset fragment", ipv4TestFrame(true, false, 1, make([]byte, 8))},
		{"ipv6 initial fragment", ipv6TestFrame(6, true, 0, tcpPayload)},
		{"ipv6 non-initial fragment", ipv6TestFrame(6, true, 1, make([]byte, 8))},
		{"ipv6 last fragment", ipv6TestFrame(6, false, 1, make([]byte, 8))},
	}

	var wantPackets, wantBytes uint64
	for _, tc := range cases {
		result, err := h.SegmentedRound(0, 0, [][]byte{tc.frame})
		require.NoError(t, err)
		require.Empty(t, result.Output, "%s must not be forwarded", tc.name)
		require.Len(t, result.Drop, 1, "%s must be dropped", tc.name)
		require.True(t, bytes.Equal(result.Drop[0], tc.frame),
			"%s must be dropped byte-identical", tc.name)
		wantPackets += 1
		wantBytes += uint64(len(tc.frame))
	}

	h.RequireModuleCounter(t, l3bTestCounterPath, "drop", wantPackets, wantBytes)
}

// TestL3b_DropsSegmentedFragment verifies that a non-initial fragment whose
// transport-header region spans an mbuf segment boundary is counted and
// dropped. Both input and drop totals include the tail segment.
func TestL3b_DropsSegmentedFragment(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	service := publishVirtualService(t, agent, "svc", "192.0.2.0/24", "172.16.0.10")
	t.Cleanup(func() { _ = service.Free() })
	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	frame := ipv6TestFrame(6, false, 1, make([]byte, 8))
	require.Equal(t, 70, len(frame), "fixture frame length")

	result, err := h.SegmentedRound(0, 0,
		[][]byte{frame[:64], frame[64:]},
	)
	require.NoError(t, err)
	require.Empty(t, result.Output, "the segmented fragment must not be forwarded")
	require.Len(t, result.Drop, 1, "the segmented fragment must be dropped")

	h.RequireModuleCounter(t, l3bTestCounterPath, "rx", 1, uint64(len(frame)))
	h.RequireModuleCounter(t, l3bTestCounterPath, "drop", 1, uint64(len(frame)))
}

// TestL3b_ForwardsUnfragmentedControls verifies that unfragmented traffic
// keeps ordinary processing: a DF-only TCP packet is encapsulated towards the
// virtual service real, an unmatched TCP destination is dropped as before,
// and an unclaimed atomic IPv6 Echo request reaches destination lookup.
func TestL3b_ForwardsUnfragmentedControls(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	service := publishVirtualService(t, agent, "svc", "192.0.2.0/24", "172.16.0.10")
	t.Cleanup(func() { _ = service.Free() })
	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	dfOnly := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP("10.0.0.1"),
		DstIP:    net.ParseIP("192.168.1.1"),
		Flags:    layers.IPv4DontFragment,
	}
	tcp := layers.TCP{
		SrcPort: 12345,
		DstPort: 80,
		Seq:     1,
		Window:  1024,
	}
	tcp.SetNetworkLayerForChecksum(&dfOnly)

	pkt := xpacket.LayersToPacket(t, &eth, &dfOnly, &tcp)
	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Drop, "a DF-only TCP packet must not be dropped")
	require.Len(t, result.Output, 1, "a DF-only TCP packet must reach the virtual service")

	info, err := framework.NewPacketParser().ParsePacket(result.Output[0].RawData)
	require.NoError(t, err)
	require.True(t, info.IsTunneled, "the DF-only TCP packet must be encapsulated")
	require.Equal(t, "172.16.0.10", info.DstIP.String())

	unmatched := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP("10.0.0.1"),
		DstIP:    net.ParseIP("10.9.9.9"),
	}
	tcpUnmatched := layers.TCP{
		SrcPort: 12345,
		DstPort: 80,
		Seq:     1,
		Window:  1024,
	}
	tcpUnmatched.SetNetworkLayerForChecksum(&unmatched)

	pkt = xpacket.LayersToPacket(t, &eth, &unmatched, &tcpUnmatched)
	result, err = h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "an unmatched TCP destination must not be forwarded")
	require.Len(t, result.Drop, 1, "an unmatched TCP destination must be dropped as before")

	atomicEcho := ipv6TestFrame(58, false, 0, []byte{0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
	sealClassifyICMP(atomicEcho, ethHeaderLen+48, 58)
	result2, err := h.SegmentedRound(0, 0, [][]byte{atomicEcho})
	require.NoError(t, err)
	require.Equal(t, [][]byte{atomicEcho}, result2.Drop)
	require.Empty(t, result2.Output)
	require.EqualValues(t, 2, moduleCounter(t, h.Instance(), "no_match")[0])
	h.RequireModuleCounter(t, l3bTestCounterPath, "drop", 2, uint64(len(result.Drop[0].RawData)+len(atomicEcho)))
}

// TestL3b_DropsFragmentInMixedBatch verifies that a fragment is counted and
// dropped inside a mixed batch while unfragmented packets of the same batch
// keep their ordinary dispositions.
func TestL3b_DropsFragmentInMixedBatch(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	service := publishVirtualService(t, agent, "svc", "192.0.2.0/24", "172.16.0.10")
	t.Cleanup(func() { _ = service.Free() })
	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	fragment := ipv4TestFrame(false, true, 1, make([]byte, 8))
	dfTcp := ipv4TestFrame(true, false, 0, bytes.Repeat([]byte{0x51}, 20))
	atomicEcho := ipv6TestFrame(58, false, 0, []byte{0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
	sealClassifyICMP(atomicEcho, ethHeaderLen+48, 58)

	result, err := h.SegmentedRound(0, 0,
		[][]byte{fragment}, [][]byte{dfTcp}, [][]byte{atomicEcho},
	)
	require.NoError(t, err)
	require.Equal(t, [][]byte{fragment, atomicEcho}, result.Drop)
	require.Len(t, result.Output, 1)
	require.EqualValues(t, 1, moduleCounter(t, h.Instance(), "no_match")[0])
	h.RequireModuleCounter(t, l3bTestCounterPath, "drop", 2, uint64(len(fragment)+len(atomicEcho)))
}

// TestL3b_SessionSticksFlowToReal verifies the session table semantics: a
// flow keeps the real server it was pinned to even after the scheduler ring
// changes underneath, while a new flow follows the updated ring.
func TestL3b_SessionSticksFlowToReal(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	serviceConfig := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 1, To: 65535}},
		}},
		RealServers: []objectshm.RealServer{
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.10")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.11")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
		},
		HashMask:     0,
		IndexMask:    0,
		RingCapacity: 2 * 1000,
	}

	service, _ := newVirtualService(t, agent, "svc", serviceConfig)
	require.NoError(t, service.UpdateRing([]uint32{0}))
	require.NoError(t, service.Publish())

	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	packetOf := func(srcIP string, srcPort uint16) gopacket.Packet {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP(srcIP),
			DstIP:    net.ParseIP("192.168.1.1"),
		}
		tcp := layers.TCP{
			SrcPort: layers.TCPPort(srcPort),
			DstPort: 80,
			Seq:     1,
			Window:  1024,
		}
		tcp.SetNetworkLayerForChecksum(&ip4)
		return xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	}

	outerDstOf := func(packet gopacket.Packet) string {
		result, err := h.HandlePackets(packet)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		info, err := framework.NewPacketParser().ParsePacket(result.Output[0].RawData)
		require.NoError(t, err)
		require.True(t, info.IsTunneled)
		return info.DstIP.String()
	}

	// The first flow is pinned to real 0 by the initial ring.
	flowA := packetOf("10.0.0.1", 12345)
	require.Equal(t, "172.16.0.10", outerDstOf(flowA))

	// Retarget the ring at real 1 only; the pinned flow must stay on
	// real 0 while a new flow lands on real 1.
	require.NoError(t, service.UpdateRing([]uint32{1}))

	require.Equal(t, "172.16.0.10", outerDstOf(flowA),
		"an existing session must keep its real across a ring update")
	require.Equal(t, "172.16.0.11", outerDstOf(packetOf("10.0.0.2", 54321)),
		"a new session must follow the updated ring")
}

// TestL3b_SessionSurvivesServiceUpdate verifies that replacing a virtual
// service object keeps the table it pins into: flows pinned before the update keep
// their real servers while new flows follow the replacement's ring.
func TestL3b_SessionSurvivesServiceUpdate(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	serviceConfig := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 1, To: 65535}},
		}},
		RealServers: []objectshm.RealServer{
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.10")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.11")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
		},
		HashMask:     0,
		IndexMask:    0,
		RingCapacity: 2 * 1000,
	}

	service, table := newVirtualService(t, agent, "svc", serviceConfig)
	require.NoError(t, service.UpdateRing([]uint32{0}))
	require.NoError(t, service.Publish())

	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	packetOf := func(srcIP string, srcPort uint16) gopacket.Packet {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP(srcIP),
			DstIP:    net.ParseIP("192.168.1.1"),
		}
		tcp := layers.TCP{
			SrcPort: layers.TCPPort(srcPort),
			DstPort: 80,
			Seq:     1,
			Window:  1024,
		}
		tcp.SetNetworkLayerForChecksum(&ip4)
		return xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	}
	outerDstOf := func(packet gopacket.Packet) string {
		result, err := h.HandlePackets(packet)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		info, err := framework.NewPacketParser().ParsePacket(result.Output[0].RawData)
		require.NoError(t, err)
		require.True(t, info.IsTunneled)
		return info.DstIP.String()
	}

	// Pin the first flow to real 0 by the initial ring.
	flowA := packetOf("10.0.0.1", 12345)
	require.Equal(t, "172.16.0.10", outerDstOf(flowA))

	// Replace the service under the same name over the live session table,
	// retargeting the ring at real 1.
	replacement, err := createVirtualService(agent, "svc", serviceConfig, table)
	require.NoError(t, err)
	t.Cleanup(func() { _ = replacement.Free() })
	for idx := range serviceConfig.RealServers {
		require.NoError(t, replacement.SetRealServerState(uint32(idx), true))
	}
	require.NoError(t, replacement.UpdateRing([]uint32{1}))
	require.NoError(t, replacement.Publish())
	require.NoError(t, service.Free())

	require.Equal(t, "172.16.0.10", outerDstOf(flowA),
		"a session pinned before the update must keep its real")
	require.Equal(t, "172.16.0.11", outerDstOf(packetOf("10.0.0.2", 54321)),
		"a new session must follow the replacement's ring")

	// The inspection must report both real servers, live.
	info, err := replacement.Inspect()
	require.NoError(t, err)
	require.EqualValues(t, 0, info.HashMask)
	require.Len(t, info.RealServers, 2)
	require.Equal(t, "172.16.0.10", info.RealServers[0].DestinationAddress.String())
	require.Equal(t, "172.16.0.11", info.RealServers[1].DestinationAddress.String())
	require.True(t, info.RealServers[0].Enabled)
	require.True(t, info.RealServers[1].Enabled)

	// Both pinned flows must be visible through the session listing.
	sessions, next, _, err := replacement.ReadSessions(0, 100)
	require.NoError(t, err)
	require.Zero(t, next, "the listing must be complete")
	require.Len(t, sessions, 2)

	bySource := map[string]string{}
	for _, session := range sessions {
		bySource[fmt.Sprintf("%s:%d", session.SourceAddress, session.SourcePort)] =
			session.RealAddress.String()
	}
	require.Equal(t, map[string]string{
		"10.0.0.1:12345": "172.16.0.10",
		"10.0.0.2:54321": "172.16.0.11",
	}, bySource)

	// An established TCP flow cannot move to the replacement backend.
	replacementConfig := serviceConfig
	replacementConfig.RealServers = []objectshm.RealServer{
		{
			Type:               objectshm.IPv4,
			DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.20")),
			SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
		},
		{
			Type:               objectshm.IPv4,
			DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.21")),
			SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
		},
	}

	relisted, err := createVirtualService(agent, "svc", replacementConfig, table)
	require.NoError(t, err)
	t.Cleanup(func() { _ = relisted.Free() })
	for idx := range replacementConfig.RealServers {
		require.NoError(t, relisted.SetRealServerState(uint32(idx), true))
	}
	require.NoError(t, relisted.UpdateRing([]uint32{0}))
	require.NoError(t, relisted.Publish())
	require.NoError(t, replacement.Free())

	result, err := h.HandlePackets(flowA)
	require.NoError(t, err)
	require.Len(t, result.Drop, 1)
	require.Empty(t, result.Output)
	require.Equal(t, "172.16.0.20", outerDstOf(packetOf("10.0.0.3", 12345)))
}

// TestL3b_FailedReplacementKeepsSessionTable verifies the session table's
// independence from any single generation of a service: a replacement
// candidate discarded before it is published leaves the table of the live
// service intact, and the retry over that same table keeps every pinned flow.
func TestL3b_FailedReplacementKeepsSessionTable(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	serviceConfig := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 1, To: 65535}},
		}},
		RealServers: []objectshm.RealServer{
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.10")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.11")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
		},
		HashMask:     0,
		IndexMask:    0,
		RingCapacity: 2 * 1000,
	}

	service, table := newVirtualService(t, agent, "svc", serviceConfig)
	require.NoError(t, service.UpdateRing([]uint32{0}))
	require.NoError(t, service.Publish())

	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	packetOf := func(srcIP string, srcPort uint16) gopacket.Packet {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP(srcIP),
			DstIP:    net.ParseIP("192.168.1.1"),
		}
		tcp := layers.TCP{
			SrcPort: layers.TCPPort(srcPort),
			DstPort: 80,
			Seq:     1,
			Window:  1024,
		}
		tcp.SetNetworkLayerForChecksum(&ip4)
		return xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	}
	outerDstOf := func(packet gopacket.Packet) string {
		result, err := h.HandlePackets(packet)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		info, err := framework.NewPacketParser().ParsePacket(result.Output[0].RawData)
		require.NoError(t, err)
		require.True(t, info.IsTunneled)
		return info.DstIP.String()
	}

	// Pin the first flow to real 0 by the initial ring.
	flowA := packetOf("10.0.0.1", 12345)
	require.Equal(t, "172.16.0.10", outerDstOf(flowA))

	// An update that fails before its candidate reaches the dataplane:
	// the candidate borrows the live table and is then discarded exactly
	// the way the control plane discards one.
	candidate, err := createVirtualService(agent, "svc", serviceConfig, table)
	require.NoError(t, err)
	require.NoError(t, candidate.UpdateRing([]uint32{1}))
	require.NoError(t, candidate.Free(),
		"a candidate no generation ever referenced must be destroyable at once")

	require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced,
		"the live generation must still hold the session table")

	require.Equal(t, "172.16.0.10", outerDstOf(flowA),
		"a discarded candidate must leave the serving flow untouched")

	sessions, next, _, err := service.ReadSessions(0, 100)
	require.NoError(t, err)
	require.Zero(t, next, "the listing must be complete")
	require.Len(t, sessions, 1)
	require.Equal(t, "10.0.0.1", sessions[0].SourceAddress.String())
	require.EqualValues(t, 12345, sessions[0].SourcePort)
	require.Equal(t, "172.16.0.10", sessions[0].RealAddress.String())

	// The retry over the surviving table, retargeting the ring at real 1.
	replacement, err := createVirtualService(agent, "svc", serviceConfig, table)
	require.NoError(t, err)
	t.Cleanup(func() { _ = replacement.Free() })
	for idx := range serviceConfig.RealServers {
		require.NoError(t, replacement.SetRealServerState(uint32(idx), true))
	}
	require.NoError(t, replacement.UpdateRing([]uint32{1}))
	require.NoError(t, replacement.Publish())
	require.NoError(t, service.Free())

	require.Equal(t, "172.16.0.10", outerDstOf(flowA),
		"a session pinned before the failure must survive it and the retry")
	require.Equal(t, "172.16.0.11", outerDstOf(packetOf("10.0.0.2", 54321)),
		"a new session must follow the retried ring")

	sessions, next, _, err = replacement.ReadSessions(0, 100)
	require.NoError(t, err)
	require.Zero(t, next, "the listing must be complete")
	bySource := map[string]string{}
	for _, session := range sessions {
		bySource[fmt.Sprintf("%s:%d", session.SourceAddress, session.SourcePort)] =
			session.RealAddress.String()
	}
	require.Equal(t, map[string]string{
		"10.0.0.1:12345": "172.16.0.10",
		"10.0.0.2:54321": "172.16.0.11",
	}, bySource, "one table must carry the pins across the failure and the retry")
}

// TestL3b_WorkerCursor verifies cyclic selection independent of packet hashes.
func TestL3b_WorkerCursor(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	serviceConfig := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 1, To: 65535}},
		}},
		RealServers: []objectshm.RealServer{
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.10")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.11")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
		},
		HashMask:       0,
		IndexMask:      1,
		RingCapacity:   2 * 1000,
		SchedulerFlags: objectshm.SchedulerCounter,
	}

	service, _ := newVirtualService(t, agent, "svc", serviceConfig)
	require.NoError(t, service.UpdateRing([]uint32{0, 1}))
	require.NoError(t, service.Publish())

	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	packetOf := func(srcIP string, srcPort uint16) gopacket.Packet {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP(srcIP),
			DstIP:    net.ParseIP("192.168.1.1"),
		}
		tcp := layers.TCP{
			SrcPort: layers.TCPPort(srcPort),
			DstPort: 80,
			Seq:     1,
			Window:  1024,
		}
		tcp.SetNetworkLayerForChecksum(&ip4)
		return xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	}
	outerDstOf := func(packet gopacket.Packet) string {
		result, err := h.HandlePackets(packet)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		info, err := framework.NewPacketParser().ParsePacket(result.Output[0].RawData)
		require.NoError(t, err)
		require.True(t, info.IsTunneled)
		return info.DstIP.String()
	}

	// Distinct flows (fresh sessions) land on the reals in strict ring
	// order, independent of each packet's hash: the per-worker link
	// counter drives the slot, so the first packet of the worker takes
	// slot 1 % 2 = 1 and the rotation continues from there.
	require.Equal(t, "172.16.0.11", outerDstOf(packetOf("10.0.0.1", 1001)))
	require.Equal(t, "172.16.0.10", outerDstOf(packetOf("10.0.0.2", 1002)))
	require.Equal(t, "172.16.0.11", outerDstOf(packetOf("10.0.0.3", 1003)))
	require.Equal(t, "172.16.0.10", outerDstOf(packetOf("10.0.0.4", 1004)))
}

// TestL3b_ServiceAndRealCounters verifies the service object's counters:
// incoming, filter rejections, ring-empty and disabled-real drops, plus the
// per-real throughput pairs.
func TestL3b_ServiceAndRealCounters(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	// The source filter accepts only port 1000; ring [0, 1] over two
	// reals; hash masks zero so the scheduler always picks slot 0.
	serviceConfig := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 1000, To: 1000}},
		}},
		RealServers: []objectshm.RealServer{
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.10")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.11")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
		},
		HashMask:     0,
		IndexMask:    0,
		RingCapacity: 2 * 1000,
	}

	service, _ := newVirtualService(t, agent, "svc", serviceConfig)
	require.NoError(t, service.UpdateRing([]uint32{0, 1}))
	require.NoError(t, service.Publish())

	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	packetOf := func(srcIP string, srcPort, dstPort uint16, syn ...bool) gopacket.Packet {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP(srcIP),
			DstIP:    net.ParseIP("192.168.1.1"),
		}
		tcp := layers.TCP{
			SrcPort: layers.TCPPort(srcPort),
			DstPort: layers.TCPPort(dstPort),
			Seq:     1,
			Window:  1024,
		}
		if len(syn) > 0 && syn[0] {
			tcp.SYN = true
		}
		tcp.SetNetworkLayerForChecksum(&ip4)
		return xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	}

	send := func(packet gopacket.Packet) {
		result, err := h.HandlePackets(packet)
		require.NoError(t, err)
		_ = result
	}
	counter := func(name string) (uint64, uint64) {
		packets, bytes, err := readServiceCounter(h.Instance(), "svc", name)
		require.NoError(t, err)
		return packets, bytes
	}
	frameLen := func(packet gopacket.Packet) uint64 {
		return uint64(len(packet.Data()))
	}

	// Two accepted flows (destination port on the filter) land on real 0.
	accepted1 := packetOf("10.0.0.1", 1111, 1000)
	accepted2 := packetOf("10.0.0.2", 2222, 1000)
	send(accepted1)
	send(accepted2)

	// A repeat of the first flow rides the session pin straight to its
	// real: the pinned path counts on real 0 without consulting the ring.
	send(accepted1)

	// A flow outside the source filter's port range is rejected by it.
	filtered := packetOf("10.0.0.3", 3333, 80)
	send(filtered)

	inPackets, inBytes := counter("incoming")
	require.EqualValues(t, 4, inPackets)
	require.Equal(t, frameLen(accepted1)*3+frameLen(filtered), inBytes)

	filterPackets, filterBytes := counter("filter_rejected")
	require.EqualValues(t, 1, filterPackets)
	require.Equal(t, frameLen(filtered), filterBytes)

	realPackets, realBytes := counter("real/0")
	require.EqualValues(t, 3, realPackets)
	require.Equal(t, (frameLen(accepted1)+20)*3, realBytes)

	otherPackets, _ := counter("real/1")
	require.EqualValues(t, 0, otherPackets)

	// Empty the ring: the next fresh flow is rejected by the empty ring.
	require.NoError(t, service.UpdateRing(nil))
	ringEmptyFlow := packetOf("10.0.0.4", 4444, 1000)
	send(ringEmptyFlow)
	emptyPackets, emptyBytes := counter("ring_empty")
	require.EqualValues(t, 1, emptyPackets)
	require.Equal(t, frameLen(ringEmptyFlow), emptyBytes)

	// An established flow observes the disabled pin. Initial SYN bypasses it.
	require.NoError(t, service.SetRealServerState(0, false))
	require.NoError(t, service.UpdateRing([]uint32{1}))
	send(accepted1)
	pinnedFlow := packetOf("10.0.0.1", 1111, 1000, true)
	send(pinnedFlow)
	invalidPackets, invalidBytes := counter("invalid_pin")
	require.EqualValues(t, 1, invalidPackets)
	require.Equal(t, frameLen(accepted1), invalidBytes)

	// The re-pinned flow now counts on real 1.
	real1Packets, real1Bytes := counter("real/1")
	require.EqualValues(t, 1, real1Packets)
	require.Equal(t, frameLen(pinnedFlow)+20, real1Bytes)
}

type echoPCAPPair struct {
	name    string
	request gopacket.Packet
	reply   gopacket.Packet
}

// loadEchoPCAPPairs adapts pinned fixtures to the local Echo handoff contract.
//
// VLAN tags are removed; reply MACs follow the request in the local harness.
// Reply TTL/Hop Limit becomes 65, with the IPv4 header checksum corrected.
// The captures, not the upstream generator, define identifiers and payloads.
func loadEchoPCAPPairs(t *testing.T, batch string) []echoPCAPPair {
	t.Helper()
	fixture, ok := map[string]struct {
		lengths []int
		hashes  [2]string
	}{
		"001": {[]int{46, 82}, [2]string{
			"ba89034ae9c285a27e34c188f7dc0286f86b207ffe0fa109afb215ac0e02d1ce",
			"a271a431ec9f26099f18086de34c82c80b3009ddf83d1b86db3bb6f6170d9b3c",
		}},
		"002": {[]int{66, 102}, [2]string{
			"b216bdc0b291864cd4e714a7ed74b2b0fd004671e8fdf904d99b9fdce0516de3",
			"ba3dac9c4d206895e38411b113a11fef99011942b867cc379a9398f63efc611c",
		}},
		"003": {[]int{82}, [2]string{
			"d9e5883cbbfc5f147923a5e641e2e1fdf2a515e55a2ecfcbf25d4bee8b725bad",
			"a2be6d70d08e21c642403582bff4fb793eacb7bb1a618b00b06b4e293362ddaf",
		}},
	}[batch]
	require.True(t, ok, "unknown Echo fixture batch %q", batch)
	pairs := make([]echoPCAPPair, len(fixture.lengths))
	for direction, suffix := range []string{"send", "expect"} {
		data, err := os.ReadFile("testdata/056_balancer_vs_ping_reply/" + batch + "-" + suffix + ".pcap")
		require.NoError(t, err)
		require.Equal(t, fixture.hashes[direction], fmt.Sprintf("%x", sha256.Sum256(data)))
		reader, err := pcapgo.NewReader(bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, layers.LinkTypeEthernet, reader.LinkType())
		for idx, length := range fixture.lengths {
			frame, capture, err := reader.ReadPacketData()
			require.NoError(t, err)
			require.Len(t, frame, length)
			require.Equal(t, length, capture.CaptureLength)
			require.Equal(t, length, capture.Length)
			require.EqualValues(t, 0x8100, binary.BigEndian.Uint16(frame[12:14]))
			require.EqualValues(t, 100*(direction+1), binary.BigEndian.Uint16(frame[14:16]))
			adapted := append(bytes.Clone(frame[:12]), frame[16:]...)
			require.Len(t, adapted, length-4)
			if direction == 1 {
				copy(adapted[:12], pairs[idx].request.Data()[:12])
			}
			require.Equal(t, frame[18:], adapted[14:])
			if direction == 1 {
				if adapted[14]>>4 == 4 {
					require.EqualValues(t, 64, adapted[22])
					adapted[22] = 65
					adapted[24], adapted[25] = 0, 0
					binary.BigEndian.PutUint16(adapted[24:26], echoChecksum(adapted[14:14+int(adapted[14]&15)*4]))
				} else {
					require.EqualValues(t, 64, adapted[21])
					adapted[21] = 65
				}
			}
			packet := gopacket.NewPacket(adapted, layers.LayerTypeEthernet, gopacket.Default)
			require.Nil(t, packet.ErrorLayer())
			if direction == 0 {
				pairs[idx].name = fmt.Sprintf("legacy_%s_packet_%d", batch, idx+1)
				pairs[idx].request = packet
			} else {
				pairs[idx].reply = packet
			}
		}
		_, _, err = reader.ReadPacketData()
		require.ErrorIs(t, err, io.EOF)
	}
	return pairs
}

// readEchoSessions checks that each physical record is live at page time.
func readEchoSessions(t *testing.T, service *testService) ([]objectshm.Session, []uint64) {
	t.Helper()
	var sessions []objectshm.Session
	var cursors []uint64
	seen := map[uint64]bool{}
	var cursor uint64
	for {
		page, next, dataplaneNow, err := service.ReadSessions(cursor, 1)
		require.NoError(t, err)
		for _, row := range page {
			require.Greater(t, row.ExpiresAt, dataplaneNow)
		}
		sessions = append(sessions, page...)
		cursors = append(cursors, next)
		if next == 0 {
			require.Empty(t, page, "page size one requires an empty terminal page")
			return sessions, cursors
		}
		require.False(t, seen[next], "repeated nonterminal cursor %d", next)
		seen[next] = true
		cursor = next
	}
}

// Test_L3b_ConfiguredRealsGateEcho verifies that configured reals gate Echo
// replies without changing seeded sessions or scheduling counters.
func Test_L3b_ConfiguredRealsGateEcho(t *testing.T) {
	for _, family := range []string{"IPv4", "IPv6"} {
		t.Run(family, func(t *testing.T) {
			enabledBatch := "001"
			if family == "IPv6" {
				enabledBatch = "002"
			}
			type stateCase struct {
				name                    string
				restrictiveSourceFilter bool
				sessionFill             string
				weights                 []uint32
				legacy                  string
				disabled                bool
				unmatched               bool
				wantDrop                bool
				wantReply               uint64
			}
			cases := []stateCase{
				{name: "empty configured list drops unchanged", wantDrop: true},
				{name: "enabled configured reals reply", weights: []uint32{1}, legacy: enabledBatch, wantReply: 1},
				{name: "all configured reals disabled reply", weights: []uint32{1, 1}, disabled: true, wantReply: 1},
				{name: "all configured weights zero reply", weights: []uint32{0, 0}, wantReply: 1},
				{name: "unmatched destination drops", weights: []uint32{1, 1}, unmatched: true, wantDrop: true},
				{name: "restrictive_source_filter_does_not_block_echo", weights: []uint32{1}, restrictiveSourceFilter: true, wantReply: 1},
				{name: "empty_session_table_does_not_block_echo", weights: []uint32{1}, sessionFill: "empty", wantReply: 1},
				{name: "missing_session_key_does_not_block_echo", weights: []uint32{1}, sessionFill: "unrelated", wantReply: 1},
			}
			if family == "IPv4" {
				cases = append(cases, stateCase{
					name: "disabled_ipv6_real_replies_to_legacy_echo", weights: []uint32{1},
					legacy: "003", disabled: true, wantReply: 1,
				})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					harness, agent := setupL3bHarness(t, "port0", "test")
					wirePipeline(t, harness, agent, "port0", "test")
					reals := []objectshm.RealServer{
						{Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr("172.16.0.10"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")},
						{Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr("172.16.0.11"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")},
					}
					if family == "IPv6" {
						reals = []objectshm.RealServer{
							{Type: objectshm.IPv6, DestinationAddress: netip.MustParseAddr("2001:db8:2::10"), SourceNet: xnetip.MustParseNetwork("2001:db8:3::/64")},
							{Type: objectshm.IPv6, DestinationAddress: netip.MustParseAddr("2001:db8:2::11"), SourceNet: xnetip.MustParseNetwork("2001:db8:3::/64")},
						}
					}
					var pairs []echoPCAPPair
					if tc.legacy != "" {
						pairs = loadEchoPCAPPairs(t, tc.legacy)
						switch tc.legacy {
						case "001":
							reals = []objectshm.RealServer{{Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr("101.0.0.1"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")}}
						case "002":
							reals = []objectshm.RealServer{{Type: objectshm.IPv6, DestinationAddress: netip.MustParseAddr("2010::2"), SourceNet: xnetip.MustParseNetwork("2001:db8:3::/64")}}
						case "003":
							reals = []objectshm.RealServer{{Type: objectshm.IPv6, DestinationAddress: netip.MustParseAddr("2010::1"), SourceNet: xnetip.MustParseNetwork("2001:db8:3::/64")}}
						}
					}
					initialTime := time.Unix(1700000000, 0)
					require.NoError(t, harness.SetTime(initialTime))
					serviceConfig := objectshm.VirtualServiceConfig{
						RealServers: reals, RingCapacity: 1000,
						SourceFilterRules: []objectshm.SourceFilterRule{{
							Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
							Net6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
							PortRanges: filter.PortRanges{{From: 80, To: 80}},
						}},
						SessionTimeouts: objectshm.SessionTimeouts{UDP: 600_000, Other: 37_000},
					}
					seedService, table := newVirtualService(t, agent, "svc", serviceConfig)
					for idx := range reals {
						require.NoError(t, seedService.SetRealServerState(uint32(idx), true))
					}
					require.NoError(t, seedService.UpdateRing([]uint32{0}))
					require.NoError(t, seedService.Publish())
					seedModule, err := newTestModule(agent, "test")
					require.NoError(t, err)
					t.Cleanup(func() { _ = seedModule.Free() })
					require.NoError(t, seedModule.Update([]moduleshm.DestinationFilterRule{{
						Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
						Net6s:          []xnetip.BiContiguous{filter.UnspecifiedIPv6},
						ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(17, filter.AnySubtype())},
						VirtualService: "svc",
					}}))
					require.NoError(t, agent.UpdateModules([]*layout.CpModule{seedModule.Module()}))
					// ICMP type/code aliases this UDP port if Echo reaches session lookup.
					generatedSource := netip.MustParseAddr("10.0.0.1")
					sourcePort := uint16(2048)
					if family == "IPv6" {
						generatedSource = netip.MustParseAddr("2001:db8::1")
						sourcePort = 32768
					}
					var sources []netip.Addr
					seenSources := map[netip.Addr]bool{}
					if tc.legacy != "003" {
						sources = append(sources, generatedSource)
						seenSources[generatedSource] = true
					}
					for _, pair := range pairs {
						source, ok := netip.AddrFromSlice(pair.request.NetworkLayer().NetworkFlow().Src().Raw())
						require.True(t, ok)
						if !seenSources[source] {
							sources = append(sources, source)
							seenSources[source] = true
						}
					}
					switch tc.sessionFill {
					case "", "collision":
					case "empty":
						sources = nil
					case "unrelated":
						sources = []netip.Addr{netip.MustParseAddr("10.0.0.2")}
						if family == "IPv6" {
							sources = []netip.Addr{netip.MustParseAddr("2001:db8::2")}
						}
					default:
						t.Fatalf("unknown session fill mode %q", tc.sessionFill)
					}
					var expectedSessions []objectshm.Session
					start, err := objectshm.MonotonicMillis()
					require.NoError(t, err)
					for _, source := range sources {
						for _, port := range []uint16{sourcePort, sourcePort + 1} {
							seedEthernet := layers.Ethernet{
								SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
								DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
								EthernetType: layers.EthernetTypeIPv4,
							}
							udp := layers.UDP{SrcPort: layers.UDPPort(port), DstPort: 80}
							var seed gopacket.Packet
							if family == "IPv4" {
								network := layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.IP(source.AsSlice()), DstIP: net.ParseIP("192.168.1.1")}
								require.NoError(t, udp.SetNetworkLayerForChecksum(&network))
								seed = xpacket.LayersToPacket(t, &seedEthernet, &network, &udp, gopacket.Payload("session seed"))
							} else {
								seedEthernet.EthernetType = layers.EthernetTypeIPv6
								network := layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolUDP, SrcIP: net.IP(source.AsSlice()), DstIP: net.ParseIP("2001:db8:1::1")}
								require.NoError(t, udp.SetNetworkLayerForChecksum(&network))
								seed = xpacket.LayersToPacket(t, &seedEthernet, &network, &udp, gopacket.Payload("session seed"))
							}
							result, err := harness.HandlePackets(seed)
							require.NoError(t, err)
							require.Empty(t, result.Drop)
							require.Len(t, result.Output, 1)
							expectedSessions = append(expectedSessions, objectshm.Session{
								Transport: 17, PortsPresent: true, VIPPort: 80,
								VIPAddress:    netip.MustParseAddr(seed.NetworkLayer().NetworkFlow().Dst().String()),
								SourceAddress: source, SourcePort: port, RealAddress: reals[0].DestinationAddress,
							})
						}
					}
					seedSessions, seedCursors := readEchoSessions(t, seedService)
					if tc.sessionFill == "empty" {
						require.Len(t, seedSessions, 0)
						require.Equal(t, []uint64{0}, seedCursors)
					} else {
						require.GreaterOrEqual(t, len(seedSessions), 2)
					}
					end, err := objectshm.MonotonicMillis()
					require.NoError(t, err)
					observed := append([]objectshm.Session(nil), seedSessions...)
					for idx := range observed {
						require.GreaterOrEqual(t, observed[idx].ExpiresAt, start+600_000)
						require.LessOrEqual(t, observed[idx].ExpiresAt, end+600_000)
						observed[idx].ExpiresAt = 0
					}
					require.ElementsMatch(t, expectedSessions, observed)
					if tc.sessionFill == "unrelated" {
						for _, session := range seedSessions {
							require.False(t, session.SourceAddress == generatedSource && session.SourcePort == sourcePort, "Echo session key must be absent")
							require.Equal(t, sources[0], session.SourceAddress)
						}
					}
					reals = reals[:len(tc.weights)]
					serviceConfig.RealServers = reals
					if tc.restrictiveSourceFilter {
						serviceConfig.SourceFilterRules[0].Net4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")}
						serviceConfig.SourceFilterRules[0].Net6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:ffff::/64")}
					} else {
						serviceConfig.SourceFilterRules[0].PortRanges = filter.PortRanges{{From: 0, To: 65535}}
					}
					service, err := createVirtualService(agent, "svc",
						serviceConfig, table,
					)
					require.NoError(t, err)
					t.Cleanup(func() { _ = service.Free() })
					for idx := range reals {
						require.NoError(t, service.SetRealServerState(uint32(idx), !tc.disabled))
					}
					var ring []uint32
					for idx, weight := range tc.weights {
						for range weight {
							ring = append(ring, uint32(idx))
						}
					}
					if tc.disabled {
						ring = nil
					}
					require.NoError(t, service.UpdateRing(ring))
					require.NoError(t, service.Publish())
					require.NoError(t, seedService.Free())
					replacementSessions, replacementCursors := readEchoSessions(t, service)
					require.Equal(t, seedSessions, replacementSessions)
					require.Equal(t, seedCursors, replacementCursors)
					info, err := service.Inspect()
					require.NoError(t, err)
					require.Len(t, info.RealServers, len(reals))
					for idx, real := range info.RealServers {
						require.Equal(t, !tc.disabled, real.Enabled)
						require.Equal(t, reals[idx].Type, real.Family)
						require.Equal(t, reals[idx].DestinationAddress, real.DestinationAddress)
						require.Equal(t, reals[idx].SourceNet.Addr(), real.SourceAddress)
					}

					module, err := newTestModule(agent, "test")
					require.NoError(t, err)
					t.Cleanup(func() { _ = module.Free() })
					rules := []moduleshm.DestinationFilterRule{{
						Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.0/24")},
						ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(1, filter.ExactSubtype(8))},
						VirtualService: "svc",
					}, {
						Net6s:          []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::/64")},
						ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(58, filter.ExactSubtype(128))},
						VirtualService: "svc",
					}}
					switch tc.legacy {
					case "001", "003":
						vip := "10.0.0.20/32"
						if tc.legacy == "003" {
							vip = "10.0.0.21/32"
						}
						rules = append(rules, moduleshm.DestinationFilterRule{
							Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(vip)},
							ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(1, filter.ExactSubtype(8))},
							VirtualService: "svc",
						})
					case "002":
						rules = append(rules, moduleshm.DestinationFilterRule{
							Net6s:          []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2005:dead:beef::1/128")},
							ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(58, filter.ExactSubtype(128))},
							VirtualService: "svc",
						})
					}
					require.NoError(t, module.Update(rules))
					require.NoError(t, agent.UpdateModules([]*layout.CpModule{module.Module()}))

					if tc.legacy != "003" {
						ethernet := layers.Ethernet{
							SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
							DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
							EthernetType: layers.EthernetTypeIPv4,
						}
						payload := gopacket.Payload("configured-real echo payload")
						var request, reply gopacket.Packet
						if family == "IPv4" {
							destination := net.ParseIP("192.168.1.1")
							if tc.unmatched {
								destination = net.ParseIP("192.168.2.1")
							}
							request = xpacket.LayersToPacket(t, &ethernet,
								&layers.IPv4{Version: 4, TTL: 1, Protocol: layers.IPProtocolICMPv4, SrcIP: net.ParseIP("10.0.0.1"), DstIP: destination},
								&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0), Id: 0x1234, Seq: 7}, payload,
							)
							reply = xpacket.LayersToPacket(t, &ethernet,
								&layers.IPv4{Version: 4, TTL: 65, Protocol: layers.IPProtocolICMPv4, SrcIP: destination, DstIP: net.ParseIP("10.0.0.1")},
								&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoReply, 0), Id: 0x1234, Seq: 7}, payload,
							)
						} else {
							ethernet.EthernetType = layers.EthernetTypeIPv6
							destination := net.ParseIP("2001:db8:1::1")
							if tc.unmatched {
								destination = net.ParseIP("2001:db8:4::1")
							}
							requestIP := layers.IPv6{Version: 6, HopLimit: 1, NextHeader: layers.IPProtocolICMPv6, SrcIP: net.ParseIP("2001:db8::1"), DstIP: destination}
							requestICMP := layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0)}
							require.NoError(t, requestICMP.SetNetworkLayerForChecksum(&requestIP))
							request = xpacket.LayersToPacket(t, &ethernet, &requestIP, &requestICMP,
								&layers.ICMPv6Echo{Identifier: 0x1234, SeqNumber: 7}, payload,
							)
							replyIP := layers.IPv6{Version: 6, HopLimit: 65, NextHeader: layers.IPProtocolICMPv6, SrcIP: destination, DstIP: net.ParseIP("2001:db8::1")}
							replyICMP := layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoReply, 0)}
							require.NoError(t, replyICMP.SetNetworkLayerForChecksum(&replyIP))
							reply = xpacket.LayersToPacket(t, &ethernet, &replyIP, &replyICMP,
								&layers.ICMPv6Echo{Identifier: 0x1234, SeqNumber: 7}, payload,
							)
						}
						pairs = append([]echoPCAPPair{{name: "generated", request: request, reply: reply}}, pairs...)
					}
					for idx, pair := range pairs {
						t.Run(pair.name, func(t *testing.T) {
							request, reply := pair.request, pair.reply
							original := bytes.Clone(request.Data())
							instance := harness.Instance()
							counterNames := []string{"incoming", "filter_rejected", "ring_empty", "real_disabled"}
							before := moduleCounter(t, instance, "echo_replied")
							for idx := range reals {
								counterNames = append(counterNames, fmt.Sprintf("real/%d", idx))
							}
							baseline := map[string][2]uint64{}
							for _, name := range counterNames {
								packets, bytes, err := readServiceCounter(instance, "svc", name)
								require.NoError(t, err)
								baseline[name] = [2]uint64{packets, bytes}
							}
							now := initialTime.Add(time.Duration(idx+1) * time.Second)
							require.NoError(t, harness.SetTime(now))
							beforeSessions, beforeCursors := readEchoSessions(t, service)
							require.Equal(t, seedSessions, beforeSessions)
							require.Equal(t, seedCursors, beforeCursors)
							if tc.sessionFill == "empty" {
								require.Len(t, beforeSessions, 0)
								require.Equal(t, []uint64{0}, beforeCursors)
							}
							// Raw output preserves short captures without parser-added padding.
							result, err := harness.SegmentedRound(0, 0, [][]byte{original})
							require.NoError(t, err)
							if tc.wantDrop {
								require.Empty(t, result.Output)
								require.Len(t, result.Drop, 1)
								require.Equal(t, original, result.Drop[0])
							} else {
								require.Empty(t, result.Drop)
								require.Len(t, result.Output, 1)
								require.Equal(t, reply.Data(), result.Output[0])
							}
							afterSessions, afterCursors := readEchoSessions(t, service)
							require.Equal(t, beforeSessions, afterSessions)
							require.Equal(t, beforeCursors, afterCursors)
							if tc.sessionFill == "empty" {
								require.Len(t, afterSessions, 0)
								require.Equal(t, []uint64{0}, afterCursors)
							}
							after := moduleCounter(t, instance, "echo_replied")
							require.Equal(t, tc.wantReply, after[0]-before[0])
							require.Equal(t, tc.wantReply*uint64(len(original)), after[1]-before[1])
							for _, name := range counterNames {
								packets, bytes, err := readServiceCounter(instance, "svc", name)
								require.NoError(t, err)
								require.Equal(t, baseline[name], [2]uint64{packets, bytes}, name)
							}
						})
					}
				})
			}
		})
	}
}

// echoChecksum computes the Internet checksum over complete wire bytes.
func echoChecksum(data []byte) uint16 {
	var sum uint32
	for len(data) >= 2 {
		sum += uint32(binary.BigEndian.Uint16(data))
		data = data[2:]
	}
	if len(data) != 0 {
		sum += uint32(data[0]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// Test_L3b_EchoReplyRetainsBytes verifies that admitted Echo replies change only
// contracted fields, without enabling reals, seeding traffic or creating sessions.
func Test_L3b_EchoReplyRetainsBytes(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	now := time.Unix(1700000000, 0)
	require.NoError(t, harness.SetTime(now))
	service, _ := newVirtualService(t, agent, "svc", objectshm.VirtualServiceConfig{
		RealServers: []objectshm.RealServer{{
			Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr("172.16.0.10"),
			SourceNet: xnetip.MustParseNetwork("192.0.2.0/24"),
		}},
		RingCapacity: 1000,
	})
	require.NoError(t, service.SetRealServerState(0, false))
	require.NoError(t, service.UpdateRing(nil))
	require.NoError(t, service.Publish())
	info, err := service.Inspect()
	require.NoError(t, err)
	require.Len(t, info.RealServers, 1)
	require.False(t, info.RealServers[0].Enabled)
	module, err := newTestModule(agent, "test")
	require.NoError(t, err)
	t.Cleanup(func() { _ = module.Free() })
	require.NoError(t, module.Update([]moduleshm.DestinationFilterRule{{
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.1/32")},
		ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(1, filter.ExactSubtype(8))},
		VirtualService: "svc",
	}, {
		Net6s:          []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::1/128")},
		ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(58, filter.ExactSubtype(128))},
		VirtualService: "svc",
	}}))
	require.NoError(t, agent.UpdateModules([]*layout.CpModule{module.Module()}))
	instance := harness.Instance()
	for _, family := range []string{"IPv4", "IPv6"} {
		for _, code := range []byte{0, 1, 255} {
			for _, extended := range []bool{false, true} {
				for _, payload := range [][]byte{nil, {0, 0xff, 0x80, 0, 1, 2, 3}} {
					name := fmt.Sprintf("%s/code_%d/extended_%t/payload_%d", family, code, extended, len(payload))
					t.Run(name, func(t *testing.T) {
						request := classifyFrame("10.0.0.1", "192.168.1.1", 0, 0, 1, 8, payload)
						headerLength := 20
						replyType := byte(0)
						if family == "IPv6" {
							request = classifyFrame("2001:db8::1", "2001:db8:1::1", 0, 0, 58, 128, payload)
							headerLength, replyType = 40, 129
						}
						if extended {
							extensions := []byte{1, 1, 0, 0}
							if family == "IPv6" {
								// Hop-by-Hop, Routing SL0, Destination Options, atomic fragment.
								extensions = []byte{
									43, 0, 1, 4, 0, 0, 0, 0,
									60, 0, 253, 0, 0, 0, 0, 0,
									44, 0, 1, 4, 0, 0, 0, 0,
									58, 0, 0, 0, 0x12, 0x34, 0x56, 0x78,
								}
								request[20] = 0
							}
							request = append(request[:ethHeaderLen+headerLength], append(extensions, request[ethHeaderLen+headerLength:]...)...)
							headerLength += len(extensions)
						}
						network := request[ethHeaderLen:]
						message := network[headerLength:]
						message[1] = code
						if family == "IPv4" && code == 0 && len(payload) == 0 {
							clear(message[4:8])
						} else {
							binary.BigEndian.PutUint16(message[4:6], 0xa1b2)
							binary.BigEndian.PutUint16(message[6:8], 0xc3d4)
						}
						var pseudoHeader []byte
						if family == "IPv4" {
							network[0], network[1], network[8] = 0x40|byte(headerLength/4), 0xab, 1
							binary.BigEndian.PutUint16(network[2:4], uint16(len(network)))
							binary.BigEndian.PutUint16(network[4:6], 0x9876)
							binary.BigEndian.PutUint16(network[6:8], 0xc000)
							binary.BigEndian.PutUint16(network[10:12], 0)
							binary.BigEndian.PutUint16(network[10:12], echoChecksum(network[:headerLength]))
						} else {
							binary.BigEndian.PutUint32(network[:4], 0x6ab12345)
							binary.BigEndian.PutUint16(network[4:6], uint16(len(network)-40))
							network[7] = 1
							pseudoHeader = make([]byte, 40)
							copy(pseudoHeader, network[8:40])
							binary.BigEndian.PutUint32(pseudoHeader[32:36], uint32(len(message)))
							pseudoHeader[39] = 58
						}
						binary.BigEndian.PutUint16(message[2:4], 0)
						binary.BigEndian.PutUint16(message[2:4], echoChecksum(append(bytes.Clone(pseudoHeader), message...)))
						for _, split := range []string{"contiguous", "inside_echo_header"} {
							t.Run(split, func(t *testing.T) {
								segments := [][]byte{request}
								if split != "contiguous" {
									boundary := ethHeaderLen + headerLength + 7
									segments = [][]byte{request[:boundary], request[boundary:]}
								}
								repliedBefore := moduleCounter(t, instance, "echo_replied")[0]
								result, err := harness.SegmentedRound(0, 0, segments)
								require.NoError(t, err)
								repliedAfter := moduleCounter(t, instance, "echo_replied")[0]
								if split == "inside_echo_header" {
									require.Empty(t, result.Output)
									// Chained drop observations expose only the head segment.
									require.Equal(t, [][]byte{segments[0]}, result.Drop)
									require.Equal(t, repliedBefore, repliedAfter)
								} else {
									require.Empty(t, result.Drop)
									require.Len(t, result.Output, 1)
									require.Equal(t, repliedBefore+1, repliedAfter)
									reply := result.Output[0]
									require.Len(t, reply, len(request))
									expected := bytes.Clone(request)
									replyNetwork := reply[ethHeaderLen:]
									if family == "IPv4" {
										require.Zero(t, echoChecksum(replyNetwork[:headerLength]))
										require.Zero(t, binary.BigEndian.Uint16(replyNetwork[6:8])&0x8000, "IPv4 reserved flag is cleared")
										binary.BigEndian.PutUint16(expected[20:22], binary.BigEndian.Uint16(expected[20:22])&^0x8000)
										expected[22] = 65
										copy(expected[26:30], request[30:34])
										copy(expected[30:34], request[26:30])
										copy(expected[24:26], reply[24:26])
									} else {
										expected[21] = 65
										copy(expected[22:38], request[38:54])
										copy(expected[38:54], request[22:38])
										copy(pseudoHeader, replyNetwork[8:40])
									}
									require.Zero(t, echoChecksum(append(bytes.Clone(pseudoHeader), replyNetwork[headerLength:]...)))
									offset := ethHeaderLen + headerLength
									expected[offset], expected[offset+1] = replyType, 0
									copy(expected[offset+2:offset+4], reply[offset+2:offset+4])
									require.Equal(t, expected, reply)
								}
								sessions, cursors := readEchoSessions(t, service)
								require.Empty(t, sessions)
								require.Equal(t, []uint64{0}, cursors)
								for _, counter := range []string{"real/0", "ring_empty", "real_disabled"} {
									packets, bytes, err := readServiceCounter(instance, "svc", counter)
									require.NoError(t, err)
									require.Zero(t, packets, counter)
									require.Zero(t, bytes, counter)
								}
							})
						}
					})
				}
			}
		}
	}
}

// TestL3b_PreservesMssAndAppliesSessionPolicy checks that the VS does not
// rewrite SYN options or reschedule an established flow on a disabled real.
func TestL3b_PreservesMssAndAppliesSessionPolicy(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	service, _ := newVirtualService(t, agent, "svc", objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 1, To: 65535}},
		}},
		RealServers: []objectshm.RealServer{{
			Type:               objectshm.IPv4,
			DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.10")),
			SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
		}},
		HashMask:     0,
		IndexMask:    0,
		RingCapacity: 1000,
	})
	require.NoError(t, service.UpdateRing([]uint32{0}))
	require.NoError(t, service.Publish())

	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	packetOf := func(syn, ack bool, mss uint16) gopacket.Packet {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP("10.0.0.1"),
			DstIP:    net.ParseIP("192.168.1.1"),
		}
		tcp := layers.TCP{
			SrcPort: 1000,
			DstPort: 80,
			Seq:     1,
			Window:  1024,
			SYN:     syn,
			ACK:     ack,
			Options: []layers.TCPOption{
				{OptionType: layers.TCPOptionKindMSS, OptionLength: 4, OptionData: []byte{byte(mss >> 8), byte(mss)}},
			},
		}
		tcp.SetNetworkLayerForChecksum(&ip4)
		return xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	}
	// This chain has no set_mss step.
	syn := packetOf(true, false, 9000)
	result, err := h.HandlePackets(syn)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	outputDecoded := gopacket.NewPacket(
		result.Output[0].RawData, layers.LayerTypeEthernet, gopacket.Default,
	)
	// The output decodes as eth > outer ip > inner ip > tcp; gopacket
	// decapsulates IPIP automatically.
	tcpLayer := outputDecoded.Layer(layers.LayerTypeTCP)
	require.NotNil(t, tcpLayer, "the encapsulated TCP header must be decodable")
	tcpOut := tcpLayer.(*layers.TCP)
	var outMss uint16
	found := false
	for _, option := range tcpOut.Options {
		if option.OptionType == layers.TCPOptionKindMSS && len(option.OptionData) >= 2 {
			outMss = uint16(option.OptionData[0])<<8 | uint16(option.OptionData[1])
			found = true
		}
	}
	require.True(t, found, "the SYN must still carry an MSS option")
	require.EqualValues(t, 9000, outMss)

	// An established flow (ACK) on the now-disabled real must be dropped
	// rather than rescheduled.
	require.NoError(t, service.SetRealServerState(0, false))
	require.NoError(t, service.UpdateRing(nil))
	ack := packetOf(false, true, 1400)
	result, err = h.HandlePackets(ack)
	require.NoError(t, err)
	require.NotEmpty(t, result.Drop, "an established flow must not move between reals")
	require.Empty(t, result.Output)
}

// TestL3b_PureL3SharesOnePinPerSource verifies pure L3 balancing: with the
// flag set, flows from one source address with different ports share a
// single session pin, exactly like the first-generation l3_balancing key.
func TestL3b_PureL3SharesOnePinPerSource(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	service, _ := newVirtualService(t, agent, "svc", objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			// Pure L3 classification: the full port range.
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 0, To: 65535}},
		}},
		RealServers: []objectshm.RealServer{
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.10")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
			{
				Type:               objectshm.IPv4,
				DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.11")),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
		},
		HashMask:     0,
		IndexMask:    1,
		RingCapacity: 2 * 1000,
		Flags:        objectshm.PureL3,
		// One-packet scheduling rotates per packet, so only the shared
		// session keeps both flows on one real.
		SchedulerFlags: objectshm.SchedulerCounter,
	})
	require.NoError(t, service.UpdateRing([]uint32{0, 1}))
	require.NoError(t, service.Publish())

	module := publishModuleConfig(t, agent, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	packetOf := func(srcIP string, srcPort uint16) gopacket.Packet {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP(srcIP),
			DstIP:    net.ParseIP("192.168.1.1"),
		}
		tcp := layers.TCP{
			SrcPort: layers.TCPPort(srcPort),
			DstPort: 80,
			Seq:     1,
			Window:  1024,
		}
		tcp.SetNetworkLayerForChecksum(&ip4)
		return xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	}
	outerDstOf := func(packet gopacket.Packet) string {
		result, err := h.HandlePackets(packet)
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		info, err := framework.NewPacketParser().ParsePacket(result.Output[0].RawData)
		require.NoError(t, err)
		return info.DstIP.String()
	}

	first := outerDstOf(packetOf("10.0.0.1", 1111))
	// A different port of the same source reuses the pin even though the
	// counter scheduler would rotate to the other real.
	require.Equal(t, first, outerDstOf(packetOf("10.0.0.1", 2222)),
		"a pure L3 service must share one pin across the source's ports")
	require.Equal(t, first, outerDstOf(packetOf("10.0.0.1", 3333)))

	// A different source address still gets its own pin.
	other := outerDstOf(packetOf("10.0.0.2", 1111))
	require.NotEqual(t, first, other,
		"a different source address must get its own pin")
}

// dscpFlagsOf packs a 6-bit DSCP value with an outer-header marking mode.
func dscpFlagsOf(mode uint32, dscp uint8) uint32 {
	return mode | uint32(dscp)<<2
}

// TestL3b_MarksOuterDscp verifies the outer-header DSCP marking modes: always
// rewrites the outer DSCP, onlyDefault marks only a zero DSCP and the
// default inherits the inner value.
func TestL3b_MarksOuterDscp(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	realServer := objectshm.RealServer{
		Type:               objectshm.IPv4,
		DestinationAddress: xerror.Unwrap(netip.ParseAddr("172.16.0.10")),
		SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
	}
	sourceRule := objectshm.SourceFilterRule{
		Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		PortRanges: filter.PortRanges{{From: 1, To: 65535}},
	}

	publish := func(name string, dscpFlags uint32) {
		service, _ := newVirtualService(t, agent, name, objectshm.VirtualServiceConfig{
			SourceFilterRules: []objectshm.SourceFilterRule{sourceRule},
			RealServers:       []objectshm.RealServer{realServer},
			HashMask:          0,
			IndexMask:         0,
			RingCapacity:      1000,
			DSCPFlags:         dscpFlags,
		})
		require.NoError(t, service.UpdateRing([]uint32{0}))
		require.NoError(t, service.Publish())

		// The chained module config is always "test"; the service it
		// routes to is swapped by the re-publish.
		module, err := newTestModule(agent, "test")
		require.NoError(t, err)
		t.Cleanup(func() { _ = module.Free() })
		rules := []moduleshm.DestinationFilterRule{{
			Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.0/24")},
			ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype())},
			VirtualService: name,
		}}
		require.NoError(t, module.Update(rules))
		require.NoError(t, agent.UpdateModules([]*layout.CpModule{module.Module()}))
	}
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	packetWithTOS := func(tos byte) gopacket.Packet {
		ip4 := layers.IPv4{
			Version:  4,
			TTL:      64,
			TOS:      tos,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP("10.0.0.1"),
			DstIP:    net.ParseIP("192.168.1.1"),
		}
		tcp := layers.TCP{SrcPort: 1000, DstPort: 80, Seq: 1, Window: 1024}
		tcp.SetNetworkLayerForChecksum(&ip4)
		return xpacket.LayersToPacket(t, &eth, &ip4, &tcp)
	}
	outerTOS := func(packet gopacket.Packet, srcPort uint16) byte {
		result, err := h.HandlePackets(packet)
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		decoded := gopacket.NewPacket(
			result.Output[0].RawData, layers.LayerTypeEthernet, gopacket.Lazy,
		)
		outer := decoded.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
		return outer.TOS
	}

	// Both services route through the chained "test" module config, one
	// at a time: re-publishing the module swaps the active service.
	// always: the outer DSCP is rewritten to 40 (0x28 << 2 = 0xA0)
	// regardless of the inner value.
	publish("always", dscpFlagsOf(objectshm.DSCPMarkAlways, 40))
	require.EqualValues(t, 0xA0, outerTOS(packetWithTOS(0x04), 1000))
	require.EqualValues(t, 0xA0, outerTOS(packetWithTOS(0x88), 1001))

	// onlyDefault: a zero inner DSCP is marked, a set one is inherited.
	publish("default", dscpFlagsOf(objectshm.DSCPMark, 40))
	require.EqualValues(t, 0xA0, outerTOS(packetWithTOS(0x00), 2000))
	require.EqualValues(t, 0x88, outerTOS(packetWithTOS(0x88), 2001))
}

// newCapacityAgent returns an initially unpublished harness agent with
// the l3b objects loaded for capacity accounting.
//
// Callers may publish services when checking destination links.
func newCapacityAgent(t *testing.T) *testAgent {
	t.Helper()

	harness := nativetest.NewDataplane(t, nativetest.Config{
		Modules:     []string{"l3b"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})

	return attachTestAgent(t, harness, "l3b-capacity-test", 16*datasize.MB)
}

// Test_L3bVirtualService_RepeatedCreateReturnsAgentCapacity verifies that
// alternating compiled and rule-less services preserve post-warm-up capacity.
//
// Each round creates and frees a dual-family service, then a rule-less service.
func Test_L3bVirtualService_RepeatedCreateReturnsAgentCapacity(t *testing.T) {
	agent := newCapacityAgent(t)

	dualFamily := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			PortRanges: filter.PortRanges{{From: 1, To: 65535}},
		}},
		RingCapacity: 4,
	}

	createAndFree := func(config objectshm.VirtualServiceConfig) {
		table, err := createSessionTable(
			agent, "capacity", 1, 64,
		)
		require.NoError(t, err)

		service, err := createVirtualService(
			agent, "capacity", config, table,
		)
		require.NoError(t, err)

		// The service borrows the table, so it must go away first.
		require.NoError(t, service.Free())
		require.NoError(t, table.Free())
	}

	// The capacity reference is measured after one compiled/rule-less warm-up round.
	createAndFree(dualFamily)
	createAndFree(objectshm.VirtualServiceConfig{})

	base := agent.BlockAllocatorFreeSize()
	for range 3 {
		createAndFree(dualFamily)
		createAndFree(objectshm.VirtualServiceConfig{})
	}
	require.Equal(
		t,
		base,
		agent.BlockAllocatorFreeSize(),
		"repeated create and free cycles lost agent capacity",
	)
}

// classifyFrame builds an unpadded frame with declared transport and IP lengths.
//
// Compute the IP and ICMP checksums that admission validates.
func classifyFrame(
	source, destination string,
	sourcePort, destinationPort uint16,
	protocol, subtype byte,
	payload []byte,
) []byte {
	transportLength := 8
	if protocol == 6 {
		transportLength = 20
	}
	header := make([]byte, transportLength)
	switch protocol {
	case 6, 17:
		binary.BigEndian.PutUint16(header[0:2], sourcePort)
		binary.BigEndian.PutUint16(header[2:4], destinationPort)
		if protocol == 6 {
			header[12] = 5 << 4
			header[13] = subtype
			binary.BigEndian.PutUint16(header[14:16], 1024)
		} else {
			binary.BigEndian.PutUint16(header[4:6], uint16(transportLength+len(payload)))
		}
	case 1, 58:
		header[0] = subtype
		binary.BigEndian.PutUint16(header[4:6], 0x1234)
		binary.BigEndian.PutUint16(header[6:8], 7)
	}
	sourceAddress := netip.MustParseAddr(source)
	destinationAddress := netip.MustParseAddr(destination)
	networkLength := 20
	if sourceAddress.Is6() {
		networkLength = 40
	}
	frame := make([]byte, ethHeaderLen+networkLength+transportLength+len(payload))
	copy(frame[0:6], []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66})
	copy(frame[6:12], []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
	if sourceAddress.Is4() {
		binary.BigEndian.PutUint16(frame[12:14], 0x0800)
		frame[14] = 0x45
		binary.BigEndian.PutUint16(frame[16:18], uint16(networkLength+transportLength+len(payload)))
		frame[22], frame[23] = 64, protocol
		copy(frame[26:30], sourceAddress.AsSlice())
		copy(frame[30:34], destinationAddress.AsSlice())
	} else {
		binary.BigEndian.PutUint16(frame[12:14], 0x86dd)
		frame[14] = 0x60
		binary.BigEndian.PutUint16(frame[18:20], uint16(transportLength+len(payload)))
		frame[20], frame[21] = protocol, 64
		copy(frame[22:38], sourceAddress.AsSlice())
		copy(frame[38:54], destinationAddress.AsSlice())
	}
	copy(frame[ethHeaderLen+networkLength:], header)
	copy(frame[ethHeaderLen+networkLength+transportLength:], payload)
	if protocol == 1 || protocol == 58 {
		sealClassifyICMP(frame, ethHeaderLen+networkLength, protocol)
	} else if sourceAddress.Is4() {
		ip := frame[ethHeaderLen : ethHeaderLen+networkLength]
		binary.BigEndian.PutUint16(ip[10:12], echoChecksum(ip))
	}
	return frame
}

func sealClassifyICMP(frame []byte, offset int, protocol byte) {
	ip := frame[ethHeaderLen:offset]
	message := frame[offset:]
	binary.BigEndian.PutUint16(message[2:4], 0)
	if protocol == 1 {
		binary.BigEndian.PutUint16(ip[10:12], 0)
		binary.BigEndian.PutUint16(ip[10:12], echoChecksum(ip))
		binary.BigEndian.PutUint16(message[2:4], echoChecksum(message))
		return
	}
	pseudo := make([]byte, 40, 40+len(message))
	copy(pseudo, ip[8:40])
	binary.BigEndian.PutUint32(pseudo[32:36], uint32(len(message)))
	pseudo[39] = protocol
	binary.BigEndian.PutUint16(message[2:4], echoChecksum(append(pseudo, message...)))
}

// withIPv4Options inserts an aligned option block into a complete Ethernet frame.
func withIPv4Options(frame, options []byte) []byte {
	ipOffset := ethHeaderLen
	headerLength := 20 + len(options)
	updated := make([]byte, len(frame)+len(options))
	copy(updated[:ipOffset+20], frame[:ipOffset+20])
	copy(updated[ipOffset+20:], options)
	copy(updated[ipOffset+headerLength:], frame[ipOffset+20:])
	updated[ipOffset] = 0x40 | byte(headerLength/4)
	binary.BigEndian.PutUint16(
		updated[ipOffset+2:ipOffset+4],
		binary.BigEndian.Uint16(frame[ipOffset+2:ipOffset+4])+uint16(len(options)),
	)
	binary.BigEndian.PutUint16(updated[ipOffset+10:ipOffset+12], 0)
	binary.BigEndian.PutUint16(updated[ipOffset+10:ipOffset+12], echoChecksum(updated[ipOffset:ipOffset+headerLength]))
	return updated
}

type l3bIPv6Extension struct {
	kind   byte
	header []byte
}

// withIPv6Extensions adds a wire-ordered extension chain to an IPv6 frame.
func withIPv6Extensions(
	frame []byte,
	extensions []l3bIPv6Extension,
	terminal byte,
) []byte {
	var extensionBytes []byte
	for idx, extension := range extensions {
		header := append([]byte(nil), extension.header...)
		if idx+1 == len(extensions) {
			header[0] = terminal
		} else {
			header[0] = extensions[idx+1].kind
		}
		if extension.kind == 51 {
			header[1] = byte(len(header)/4 - 2)
		} else if extension.kind != 44 {
			header[1] = byte(len(header)/8 - 1)
		}
		extensionBytes = append(extensionBytes, header...)
	}

	updated := make([]byte, len(frame)+len(extensionBytes))
	copy(updated[:ethHeaderLen+40], frame[:ethHeaderLen+40])
	copy(updated[ethHeaderLen+40:], extensionBytes)
	copy(updated[ethHeaderLen+40+len(extensionBytes):], frame[ethHeaderLen+40:])
	if len(extensions) == 0 {
		updated[ethHeaderLen+6] = terminal
	} else {
		updated[ethHeaderLen+6] = extensions[0].kind
	}
	binary.BigEndian.PutUint16(
		updated[ethHeaderLen+4:ethHeaderLen+6],
		binary.BigEndian.Uint16(frame[ethHeaderLen+4:ethHeaderLen+6])+uint16(len(extensionBytes)),
	)
	return updated
}

// makeL3bIPv6Extensions returns well-formed eight-byte Destination Options headers.
func makeL3bIPv6Extensions(count int) []l3bIPv6Extension {
	extensions := make([]l3bIPv6Extension, count)
	for idx := range extensions {
		extensions[idx] = l3bIPv6Extension{kind: 60, header: make([]byte, 8)}
	}
	return extensions
}

// publishClassifyService publishes a service with one usable IPv4 real and ring.
func publishClassifyService(
	t *testing.T,
	agent *testAgent,
	name, realIP string,
	rules []objectshm.SourceFilterRule,
) *testService {
	t.Helper()
	object, _ := newVirtualService(t, agent, name, objectshm.VirtualServiceConfig{
		SourceFilterRules: rules,
		RealServers: []objectshm.RealServer{{
			Type:               objectshm.IPv4,
			DestinationAddress: xerror.Unwrap(netip.ParseAddr(realIP)),
			SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
		}},
		HashMask:     0,
		IndexMask:    0,
		RingCapacity: 1000,
	})
	require.NoError(t, object.UpdateRing([]uint32{0}))
	require.NoError(t, object.Publish())
	return object
}

// publishClassifyModule installs destination rules in the published pipeline.
func publishClassifyModule(
	t *testing.T,
	agent *testAgent,
	configName string,
	rules []moduleshm.DestinationFilterRule,
) *testModule {
	t.Helper()
	module, err := newTestModule(agent, configName)
	require.NoError(t, err)
	require.NoError(t, module.Update(rules))
	require.NoError(t, agent.UpdateModules([]*layout.CpModule{module.Module()}))
	t.Cleanup(func() { _ = module.Free() })
	return module
}

// counterOf reads a published service's packet and byte counter pair.
func counterOf(t *testing.T, harness *nativetest.Dataplane, service, name string) (uint64, uint64) {
	t.Helper()
	packets, byteCount, err := readServiceCounter(harness.Instance(), service, name)
	require.NoError(t, err)
	return packets, byteCount
}

// Test_L3b_PacketAdmission_TransportLengths verifies that transport lengths
// cannot extend past the declared IP extent even when the frame has padding.
func Test_L3b_PacketAdmission_TransportLengths(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	publishClassifyService(t, agent, "svc", "172.16.0.10", []objectshm.SourceFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
	}})
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.0/24")},
		ProtoRanges: filter.ProtoRanges{
			filter.NewProtoRange(6, filter.AnySubtype()),
			filter.NewProtoRange(17, filter.AnySubtype()),
		},
		VirtualService: "svc",
	}})
	const transport = ethHeaderLen + 20
	for _, tc := range []struct {
		name     string
		protocol byte
		change   func([]byte)
	}{
		{"TCP offset extends beyond IP", 6, func(frame []byte) { frame[transport+12] = 6 << 4 }},
		{"UDP length extends beyond IP", 17, func(frame []byte) { binary.BigEndian.PutUint16(frame[transport+4:], 9) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			valid := classifyFrame("10.0.0.1", "192.168.1.1", 12345, 80, tc.protocol, 2, nil)
			invalid := append(bytes.Clone(valid), 0, 0, 0, 0)
			tc.change(invalid)
			result, err := harness.SegmentedRound(0, 0, [][]byte{valid}, [][]byte{invalid})
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
			require.Equal(t, [][]byte{invalid}, result.Drop)
		})
	}
	t.Run("IPv4 header checksum covers options", func(t *testing.T) {
		frame := classifyFrame("10.0.0.1", "192.168.1.1", 12345, 80, 17, 0, nil)
		valid := withIPv4Options(frame, []byte{1, 0, 0, 0})
		invalid := bytes.Clone(valid)
		invalid[ethHeaderLen+23] ^= 1
		result, err := harness.SegmentedRound(0, 0, [][]byte{valid}, [][]byte{invalid})
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		require.Equal(t, [][]byte{invalid}, result.Drop)
	})
}

// Test_L3b_ClassifyOmittedSourcePortRanges verifies that omitted ports admit
// every service port while restrictive source networks still reject outsiders.
func Test_L3b_ClassifyOmittedSourcePortRanges(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	publishClassifyService(t, agent, "svc", "172.16.0.10", []objectshm.SourceFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
		Net6s: []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::/48")},
	}})
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.0/24")},
		Net6s: []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:2::/48")},
		ProtoRanges: filter.ProtoRanges{
			filter.NewProtoRange(6, filter.AnySubtype()),
			filter.NewProtoRange(17, filter.AnySubtype()),
		},
		VirtualService: "svc",
	}})
	for _, tc := range []struct {
		name, allowed, foreign, destination string
	}{
		{"IPv4", "10.0.0.1", "10.9.9.1", "192.168.1.1"},
		{"IPv6", "2001:db8:1::1", "2001:db8:9::1", "2001:db8:2::1"},
	} {
		for _, protocol := range []byte{6, 17} {
			for _, port := range []uint16{0, 80, 40000, 65535} {
				t.Run(fmt.Sprintf("%s/protocol%d/servicePort%d", tc.name, protocol, port), func(t *testing.T) {
					allowed := classifyFrame(tc.allowed, tc.destination, 12345, port, protocol, 2, nil)
					foreign := classifyFrame(tc.foreign, tc.destination, 12345, port, protocol, 2, nil)
					before, _ := counterOf(t, harness, "svc", "filter_rejected")
					result, err := harness.SegmentedRound(0, 0, [][]byte{allowed}, [][]byte{foreign})
					require.NoError(t, err)
					require.Len(t, result.Output, 1)
					require.Equal(t, [][]byte{foreign}, result.Drop)
					info, err := framework.NewPacketParser().ParsePacket(result.Output[0])
					require.NoError(t, err)
					require.True(t, info.IsTunneled)
					require.Equal(t, "172.16.0.10", info.DstIP.String())
					after, _ := counterOf(t, harness, "svc", "filter_rejected")
					require.Equal(t, before+1, after)
				})
			}
		}
	}
}

// Test_L3b_ClassifyRestrictedSourcePortRanges verifies that source admission
// restricts the destination service port, not the client's source port.
func Test_L3b_ClassifyRestrictedSourcePortRanges(t *testing.T) {
	for _, tc := range []struct {
		name, source, destination string
	}{
		{"IPv4", "10.0.0.1", "192.168.1.1"},
		{"IPv6", "2001:db8:1::1", "2001:db8:2::1"},
	} {
		for _, protocol := range []byte{6, 17} {
			t.Run(fmt.Sprintf("%s/protocol%d", tc.name, protocol), func(t *testing.T) {
				harness, agent := setupL3bHarness(t, "port0", "test")
				wirePipeline(t, harness, agent, "port0", "test")
				publishClassifyService(t, agent, "svc", "172.16.0.10", []objectshm.SourceFilterRule{{
					Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
					Net6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
					PortRanges: filter.PortRanges{{From: 80, To: 80}},
				}})
				publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
					Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
					Net6s:          []xnetip.BiContiguous{filter.UnspecifiedIPv6},
					ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(protocol, filter.AnySubtype())},
					VirtualService: "svc",
				}})
				allowed := classifyFrame(tc.source, tc.destination, 12345, 80, protocol, 2, nil)
				foreign := classifyFrame(tc.source, tc.destination, 80, 12345, protocol, 2, nil)
				result, err := harness.SegmentedRound(0, 0, [][]byte{allowed}, [][]byte{foreign})
				require.NoError(t, err)
				require.Len(t, result.Output, 1)
				require.Equal(t, [][]byte{foreign}, result.Drop)
				packets, _ := counterOf(t, harness, "svc", "filter_rejected")
				require.EqualValues(t, 1, packets)
			})
		}
	}
}

// Test_L3b_DirectPathPortRanges verifies that reversed ranges cover nothing
// and do not interfere with valid ranges through the direct binding.
func Test_L3b_DirectPathPortRanges(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ranges   filter.PortRanges
		admitted bool
	}{
		{"mixed valid and reversed", filter.PortRanges{{From: 100, To: 200}, {From: 100, To: 50}}, true},
		{"reversed only", filter.PortRanges{{From: 100, To: 50}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, agent := setupL3bHarness(t, "port0", "test")
			wirePipeline(t, harness, agent, "port0", "test")
			publishClassifyService(t, agent, "svc", "172.16.0.10", []objectshm.SourceFilterRule{{
				Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				Net6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
				PortRanges: tc.ranges,
			}})
			publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
				Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				Net6s:          []xnetip.BiContiguous{filter.UnspecifiedIPv6},
				ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype()), filter.NewProtoRange(17, filter.AnySubtype())},
				VirtualService: "svc",
			}})
			for _, family := range []struct{ source, destination string }{
				{"10.0.0.1", "192.168.1.1"}, {"2001:db8:1::1", "2001:db8:2::1"},
			} {
				for _, protocol := range []byte{6, 17} {
					for _, port := range []uint16{0, 50, 60, 99, 100, 150, 200, 201, 65535} {
						frame := classifyFrame(family.source, family.destination, 12345, port, protocol, 2, nil)
						result, err := harness.SegmentedRound(0, 0, [][]byte{frame})
						require.NoError(t, err)
						if tc.admitted && port >= 100 && port <= 200 {
							require.Len(t, result.Output, 1)
							require.Empty(t, result.Drop)
						} else {
							require.Empty(t, result.Output)
							require.Equal(t, [][]byte{frame}, result.Drop)
						}
					}
				}
			}
		})
	}
}

// Test_L3b_ClassifyEmptyPredicates verifies that missing networks and empty
// destination protocols match no traffic.
//
// Rule-less services reject ordinary transport at source admission.
func Test_L3b_ClassifyEmptyPredicates(t *testing.T) {
	for _, tc := range []struct {
		name             string
		sourceRules      []objectshm.SourceFilterRule
		destination      moduleshm.DestinationFilterRule
		filterRejections uint64
	}{
		{"rule-less source service", nil, moduleshm.DestinationFilterRule{
			Net4s:       []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s:       []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			ProtoRanges: filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype()), filter.NewProtoRange(17, filter.AnySubtype())},
		}, 4},
		{"empty destination protocols", []objectshm.SourceFilterRule{{
			Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		}}, moduleshm.DestinationFilterRule{
			Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		}, 0},
		{"missing destination families", []objectshm.SourceFilterRule{{
			Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		}}, moduleshm.DestinationFilterRule{
			ProtoRanges: filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype()), filter.NewProtoRange(17, filter.AnySubtype())},
		}, 0},
		{"missing source families", []objectshm.SourceFilterRule{{PortRanges: filter.PortRanges{{From: 0, To: 65535}}}}, moduleshm.DestinationFilterRule{
			Net4s:       []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s:       []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			ProtoRanges: filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype()), filter.NewProtoRange(17, filter.AnySubtype())},
		}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, agent := setupL3bHarness(t, "port0", "test")
			wirePipeline(t, harness, agent, "port0", "test")
			publishClassifyService(t, agent, "svc", "172.16.0.10", tc.sourceRules)
			tc.destination.VirtualService = "svc"
			publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{tc.destination})
			for _, family := range []struct{ source, destination string }{
				{"10.0.0.1", "192.168.1.1"}, {"2001:db8:1::1", "2001:db8:2::1"},
			} {
				for _, protocol := range []byte{6, 17} {
					frame := classifyFrame(family.source, family.destination, 12345, 80, protocol, 2, nil)
					result, err := harness.SegmentedRound(0, 0, [][]byte{frame})
					require.NoError(t, err)
					require.Empty(t, result.Output)
					require.Equal(t, [][]byte{frame}, result.Drop)
				}
			}
			packets, _ := counterOf(t, harness, "svc", "filter_rejected")
			require.Equal(t, tc.filterRejections, packets)
		})
	}
}

// Test_L3b_FirstMatchBatchBoundary verifies that first-match service decoding
// survives the 256-packet family boundary in an interleaved dual-family batch.
func Test_L3b_FirstMatchBatchBoundary(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	for _, tc := range []struct{ name, real string }{{"narrow", "172.16.0.10"}, {"broad", "172.16.0.11"}} {
		publishClassifyService(t, agent, tc.name, tc.real, []objectshm.SourceFilterRule{{
			Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		}})
	}
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{
		{
			Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.1/32")},
			Net6s:          []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:2::1/128")},
			ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype())},
			VirtualService: "narrow",
		},
		{
			Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.0/24")},
			Net6s:          []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:2::/48")},
			ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype())},
			VirtualService: "broad",
		},
	})
	packets := make([][][]byte, 0, 514)
	for idx := range 257 {
		destination4, destination6 := "192.168.1.1", "2001:db8:2::1"
		if idx%2 != 0 || idx == 256 {
			destination4, destination6 = "192.168.1.2", "2001:db8:2::2"
		}
		packets = append(packets,
			[][]byte{classifyFrame("10.0.0.1", destination4, uint16(10000+idx), 80, 6, 2, nil)},
			[][]byte{classifyFrame("2001:db8:1::1", destination6, uint16(10000+idx), 80, 6, 2, nil)},
		)
	}
	result, err := harness.SegmentedRound(0, 0, packets...)
	require.NoError(t, err)
	require.Empty(t, result.Drop)
	require.Len(t, result.Output, 514)
	for idx, frame := range result.Output {
		info, err := framework.NewPacketParser().ParsePacket(frame)
		require.NoError(t, err)
		require.True(t, info.IsTunneled)
		// Packet order identifies the service expected at each family boundary.
		expected := "172.16.0.10"
		if (idx/2)%2 != 0 || idx/2 == 256 {
			expected = "172.16.0.11"
		}
		require.Equal(t, expected, info.DstIP.String(), "packet %d", idx)
	}
}

// Test_L3b_TCPFlagsSubtypeMatching verifies that readable SYN and ACK flags
// select distinct services while flags zero match neither rule.
func Test_L3b_TCPFlagsSubtypeMatching(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	for _, tc := range []struct{ name, real string }{{"syn", "172.16.0.10"}, {"ack", "172.16.0.11"}} {
		publishClassifyService(t, agent, tc.name, tc.real, []objectshm.SourceFilterRule{{
			Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		}})
	}
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{
		{Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}, ProtoRanges: filter.ProtoRanges{filter.NewProtoRange(6, filter.ExactSubtype(2))}, VirtualService: "syn"},
		{Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}, ProtoRanges: filter.ProtoRanges{filter.NewProtoRange(6, filter.ExactSubtype(16))}, VirtualService: "ack"},
	})
	for _, family := range []struct{ source, destination string }{
		{"10.0.0.1", "192.168.1.1"}, {"2001:db8:1::1", "2001:db8:2::1"},
	} {
		for _, tc := range []struct {
			name, real string
			flags      byte
		}{
			{"SYN", "172.16.0.10", 2}, {"ACK", "172.16.0.11", 16}, {"zero flags", "", 0},
		} {
			t.Run(family.source+"/"+tc.name, func(t *testing.T) {
				frame := classifyFrame(family.source, family.destination, 12345+uint16(tc.flags), 80, 6, tc.flags, nil)
				result, err := harness.SegmentedRound(0, 0, [][]byte{frame})
				require.NoError(t, err)
				if tc.real == "" {
					require.Empty(t, result.Output)
					require.Equal(t, [][]byte{frame}, result.Drop)
				} else {
					require.Empty(t, result.Drop)
					require.Len(t, result.Output, 1)
					info, err := framework.NewPacketParser().ParsePacket(result.Output[0])
					require.NoError(t, err)
					require.Equal(t, tc.real, info.DstIP.String())
				}
			})
		}
	}
}

// Test_L3b_SegmentedHeadersFailClosed verifies that nonresident headers reject
// while full-header controls retain their dispositions in the same batch.
//
// Raw observations expose only the head segment, not chained tail bytes.
func Test_L3b_SegmentedHeadersFailClosed(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	publishClassifyService(t, agent, "svc", "172.16.0.10", []objectshm.SourceFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
	}})
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		ProtoRanges: filter.ProtoRanges{
			filter.NewProtoRange(6, filter.AnySubtype()), filter.NewProtoRange(17, filter.AnySubtype()),
			filter.NewProtoRange(1, filter.ExactSubtype(8)), filter.NewProtoRange(58, filter.ExactSubtype(128)),
		},
		VirtualService: "svc",
	}})
	for _, tc := range []struct {
		name, source, destination string
		protocol, subtype         byte
		splitOffset               int
	}{
		{"IPv4 TCP IP header", "10.0.0.1", "192.168.1.1", 6, 2, 24},
		{"IPv6 TCP IP header", "2001:db8:1::1", "2001:db8:2::1", 6, 2, 24},
		{"IPv4 TCP flags", "10.0.0.1", "192.168.1.1", 6, 2, 47},
		{"IPv6 TCP flags", "2001:db8:1::1", "2001:db8:2::1", 6, 2, 67},
		{"IPv4 TCP fixed header 19 of 20 bytes", "10.0.0.1", "192.168.1.1", 6, 2, 53},
		{"IPv6 TCP fixed header 19 of 20 bytes", "2001:db8:1::1", "2001:db8:2::1", 6, 2, 73},
		{"IPv4 UDP ports", "10.0.0.1", "192.168.1.1", 17, 0, 36},
		{"IPv6 UDP ports", "2001:db8:1::1", "2001:db8:2::1", 17, 0, 56},
		{"IPv4 UDP fixed header 7 of 8 bytes", "10.0.0.1", "192.168.1.1", 17, 0, 41},
		{"IPv6 UDP fixed header 7 of 8 bytes", "2001:db8:1::1", "2001:db8:2::1", 17, 0, 61},
		{"IPv4 ICMP echo", "10.0.0.1", "192.168.1.1", 1, 8, 36},
		{"IPv6 ICMP echo", "2001:db8:1::1", "2001:db8:2::1", 58, 128, 56},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := classifyFrame(tc.source, tc.destination, 12345, 80, tc.protocol, tc.subtype, nil)
			result, err := harness.SegmentedRound(0, 0, [][]byte{frame[:tc.splitOffset], frame[tc.splitOffset:]}, [][]byte{frame})
			require.NoError(t, err)
			require.Equal(t, [][]byte{frame[:tc.splitOffset]}, result.Drop)
			require.Len(t, result.Output, 1)
			info, err := framework.NewPacketParser().ParsePacket(result.Output[0])
			require.NoError(t, err)
			if tc.protocol == 1 || tc.protocol == 58 {
				require.Equal(t, tc.destination, info.SrcIP.String())
			} else {
				require.True(t, info.IsTunneled)
				require.Equal(t, "172.16.0.10", info.DstIP.String())
			}
		})
	}
	// Echo only rewrites resident headers, making its payload chain a safe control.
	for _, tc := range []struct {
		name, source, destination string
		protocol, subtype         byte
		headerLength              int
	}{
		{"IPv4 echo payload", "10.0.0.1", "192.168.1.1", 1, 8, 42},
		{"IPv6 echo payload", "2001:db8:1::1", "2001:db8:2::1", 58, 128, 62},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte{0xab, 0xcd, 1, 2}
			frame := classifyFrame(tc.source, tc.destination, 0, 0, tc.protocol, tc.subtype, payload)
			result, err := harness.SegmentedRound(0, 0, [][]byte{frame[:tc.headerLength], frame[tc.headerLength:]})
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			outputHead := result.Output[0]
			require.Len(t, outputHead, tc.headerLength)
			if tc.protocol == 1 {
				require.Equal(t, netip.MustParseAddr(tc.destination).AsSlice(), outputHead[26:30])
				require.Equal(t, netip.MustParseAddr(tc.source).AsSlice(), outputHead[30:34])
				require.EqualValues(t, 0, outputHead[34])
				require.EqualValues(t, len(frame)-ethHeaderLen, binary.BigEndian.Uint16(outputHead[16:18]))
			} else {
				require.Equal(t, netip.MustParseAddr(tc.destination).AsSlice(), outputHead[22:38])
				require.Equal(t, netip.MustParseAddr(tc.source).AsSlice(), outputHead[38:54])
				require.EqualValues(t, 129, outputHead[54])
				require.EqualValues(t, 8+len(payload), binary.BigEndian.Uint16(outputHead[18:20]))
			}
			require.Zero(t, outputHead[tc.headerLength-7])
			require.Equal(t, frame[tc.headerLength-4:tc.headerLength], outputHead[tc.headerLength-4:])
		})
	}
}

// Test_L3b_SegmentedICMPErrorsPassthrough verifies that readable non-Echo types
// pass unchanged, absent types drop, and following TCP still tunnels.
//
// Chained packet comparisons cover only the observable head bytes.
func Test_L3b_SegmentedICMPErrorsPassthrough(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	publishClassifyService(t, agent, "svc", "172.16.0.10", []objectshm.SourceFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
	}})
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		ProtoRanges: filter.ProtoRanges{
			filter.NewProtoRange(1, filter.AnySubtype()),
			filter.NewProtoRange(58, filter.AnySubtype()),
			filter.NewProtoRange(6, filter.AnySubtype()),
		},
		VirtualService: "svc",
	}})
	for _, tc := range []struct {
		name, source, destination string
		protocol, subtype, code   byte
		networkLength             int
	}{
		{"IPv4 fragmentation needed", "10.0.0.1", "192.168.1.1", 1, 3, 4, 20},
		{"IPv6 packet too big", "2001:db8:1::1", "2001:db8:2::1", 58, 2, 0, 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quoted := classifyFrame(tc.destination, tc.source, 80, 12345, 6, 2, nil)
			frame := classifyFrame(
				tc.source, tc.destination, 0, 0, tc.protocol, tc.subtype,
				quoted[ethHeaderLen:],
			)
			transportOffset := ethHeaderLen + tc.networkLength
			frame[transportOffset+1] = tc.code
			binary.BigEndian.PutUint32(frame[transportOffset+4:transportOffset+8], 1280)
			sealClassifyICMP(frame, transportOffset, tc.protocol)
			packets := [][][]byte{}
			for _, headBytes := range []int{1, 4, 7} {
				splitOffset := transportOffset + headBytes
				packets = append(packets, [][]byte{frame[:splitOffset], frame[splitOffset:]})
			}
			control := classifyFrame(tc.source, tc.destination, 12345, 80, 6, 2, nil)
			packets = append(packets,
				[][]byte{frame[:transportOffset], frame[transportOffset:]},
				[][]byte{frame},
				[][]byte{control},
			)
			result, err := harness.SegmentedRound(0, 0, packets...)
			require.NoError(t, err)
			require.Equal(t, [][]byte{frame[:transportOffset]}, result.Drop)
			require.Len(t, result.Output, 5)
			for idx, headBytes := range []int{1, 4, 7} {
				require.Equal(t, frame[:transportOffset+headBytes], result.Output[idx], "ICMP bytes in head: %d", headBytes)
			}
			require.Equal(t, frame, result.Output[3])
			info, err := framework.NewPacketParser().ParsePacket(result.Output[4])
			require.NoError(t, err)
			require.True(t, info.IsTunneled)
			require.Equal(t, "172.16.0.10", info.DstIP.String())
		})
	}
}

// Test_L3b_RejectsShortICMP verifies that incomplete ICMP messages drop
// before a matching service observes them.
//
// Admitted TCP and UDP tunnel to the real, and a readable Echo request is
// answered locally.
func Test_L3b_RejectsShortICMP(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	publishClassifyService(t, agent, "svc", "172.16.0.10", []objectshm.SourceFilterRule{{
		Net4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/24")},
		Net6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::/48")},
		PortRanges: filter.PortRanges{{From: 0, To: 65535}},
	}})
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		ProtoRanges: filter.ProtoRanges{
			filter.NewProtoRange(1, filter.AnySubtype()),
			filter.NewProtoRange(58, filter.AnySubtype()),
			filter.NewProtoRange(47, filter.AnySubtype()),
			filter.NewProtoRange(6, filter.AnySubtype()),
			filter.NewProtoRange(17, filter.AnySubtype()),
		},
		VirtualService: "svc",
	}})
	for _, tc := range []struct {
		name, source, destination string
		protocol, subtype         byte
		networkLength             int
		transportLength           int
		splitOffset               int
	}{
		{"IPv4 short ICMP", "10.0.0.1", "192.168.1.1", 1, 0, 20, 0, 0},
		{"IPv6 short ICMP", "2001:db8:1::1", "2001:db8:2::1", 58, 0, 40, 0, 0},
		{"IPv4 truncated Echo", "10.0.0.1", "192.168.1.1", 1, 8, 20, 1, 0},
		{"IPv6 truncated Echo", "2001:db8:1::1", "2001:db8:2::1", 58, 128, 40, 1, 0},
		{"IPv4 one-byte non-Echo", "10.0.0.1", "192.168.1.1", 1, 3, 20, 1, 0},
		{"IPv6 one-byte non-Echo", "2001:db8:1::1", "2001:db8:2::1", 58, 2, 40, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := classifyFrame(tc.source, tc.destination, 0, 0, tc.protocol, tc.subtype, nil)
			frame = frame[:ethHeaderLen+tc.networkLength+tc.transportLength]
			if tc.networkLength == 20 {
				binary.BigEndian.PutUint16(frame[16:18], uint16(tc.networkLength+tc.transportLength))
			} else {
				binary.BigEndian.PutUint16(frame[18:20], uint16(tc.transportLength))
			}
			input := [][][]byte{{frame}}
			if tc.splitOffset != 0 {
				input = append(input, [][]byte{frame[:tc.splitOffset], frame[tc.splitOffset:]})
			}
			incomingBefore, incomingBytesBefore := counterOf(t, harness, "svc", "incoming")
			rejectedBefore, rejectedBytesBefore := counterOf(t, harness, "svc", "filter_rejected")
			result, err := harness.SegmentedRound(0, 0, input...)
			require.NoError(t, err)
			require.Empty(t, result.Output)
			require.Equal(t, [][]byte{frame}, result.Drop)
			incomingAfter, incomingBytesAfter := counterOf(t, harness, "svc", "incoming")
			rejectedAfter, rejectedBytesAfter := counterOf(t, harness, "svc", "filter_rejected")
			require.Equal(t, incomingBefore, incomingAfter)
			require.Equal(t, incomingBytesBefore, incomingBytesAfter)
			require.Equal(t, rejectedBefore, rejectedAfter)
			require.Equal(t, rejectedBytesBefore, rejectedBytesAfter)
		})
	}
	for _, tc := range []struct {
		name, source, destination string
		protocol, subtype         byte
	}{
		{"IPv4 TCP tunnels to real", "10.0.0.1", "192.168.1.1", 6, 2},
		{"IPv6 TCP tunnels to real", "2001:db8:1::1", "2001:db8:2::1", 6, 2},
		{"IPv4 UDP tunnels to real", "10.0.0.1", "192.168.1.1", 17, 0},
		{"IPv6 UDP tunnels to real", "2001:db8:1::1", "2001:db8:2::1", 17, 0},
		{"IPv4 Echo replies locally", "10.0.0.1", "192.168.1.1", 1, 8},
		{"IPv6 Echo replies locally", "2001:db8:1::1", "2001:db8:2::1", 58, 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := classifyFrame(tc.source, tc.destination, 12345, 80, tc.protocol, tc.subtype, nil)
			// Request lifetime stays below the reply value to pin a restart, not a copy.
			if tc.protocol == 1 {
				frame[22] = 1
				sealClassifyICMP(frame, ethHeaderLen+20, 1)
			} else if tc.protocol == 58 {
				frame[21] = 1
			}
			incomingBefore, incomingBytesBefore := counterOf(t, harness, "svc", "incoming")
			repliedBefore := moduleCounter(t, harness.Instance(), "echo_replied")
			result, err := harness.SegmentedRound(0, 0, [][]byte{frame})
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			info, err := framework.NewPacketParser().ParsePacket(result.Output[0])
			require.NoError(t, err)
			incomingAfter, incomingBytesAfter := counterOf(t, harness, "svc", "incoming")
			if tc.protocol == 6 || tc.protocol == 17 {
				require.Equal(t, incomingBefore+1, incomingAfter)
				require.Equal(t, incomingBytesBefore+uint64(len(frame)), incomingBytesAfter)
				require.True(t, info.IsTunneled)
				require.Equal(t, "172.16.0.10", info.DstIP.String())
				return
			}
			require.False(t, info.IsTunneled)
			require.Equal(t, tc.destination, info.SrcIP.String())
			require.Equal(t, tc.source, info.DstIP.String())
			require.Len(t, result.Output[0], len(frame))
			if tc.protocol == 1 {
				require.EqualValues(t, 0, result.Output[0][34])
				require.EqualValues(t, 65, result.Output[0][22])
			} else {
				require.EqualValues(t, 129, result.Output[0][54])
				require.EqualValues(t, 65, result.Output[0][21])
			}
			require.Equal(t, incomingBefore, incomingAfter)
			require.Equal(t, incomingBytesBefore, incomingBytesAfter)
			repliedAfter := moduleCounter(t, harness.Instance(), "echo_replied")
			require.Equal(t, repliedBefore[0]+1, repliedAfter[0])
			require.Equal(t, repliedBefore[1]+uint64(len(result.Output[0])), repliedAfter[1])
		})
	}
}

// Test_L3b_ClassifyMatchesByDestination verifies that reversing source and
// destination networks does not select a service for outbound traffic.
func Test_L3b_ClassifyMatchesByDestination(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	publishClassifyService(t, agent, "svc", "172.16.0.10", []objectshm.SourceFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
	}})
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.0/24")},
		Net6s:          []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:2::/48")},
		ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype())},
		VirtualService: "svc",
	}})
	for _, tc := range []struct{ source, destination string }{
		{"10.0.0.1", "192.168.1.1"}, {"2001:db8:1::1", "2001:db8:2::1"},
	} {
		inbound := classifyFrame(tc.source, tc.destination, 12345, 80, 6, 2, nil)
		outbound := classifyFrame(tc.destination, tc.source, 12345, 80, 6, 2, nil)
		result, err := harness.SegmentedRound(0, 0, [][]byte{inbound}, [][]byte{outbound})
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		require.Equal(t, [][]byte{outbound}, result.Drop)
	}
}

// Test_L3b_RulelessConfigDropsTcp verifies that an empty destination config
// drops ordinary transport without querying an uninitialized classifier.
func Test_L3b_RulelessConfigDropsTcp(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	publishClassifyModule(t, agent, "test", nil)
	frame := classifyFrame("10.0.0.1", "192.168.1.1", 12345, 80, 6, 2, nil)
	result, err := harness.SegmentedRound(0, 0, [][]byte{frame})
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{frame}, result.Drop)
}
