package l3b_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3b_PacketAdmission_OrdinaryPriority verifies that competing rejection
// reasons charge only the first applicable reason and preserve the dropped frame.
func Test_L3b_PacketAdmission_OrdinaryPriority(t *testing.T) {
	h, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")
	publishClassifyService(t, agent, "svc", "172.16.0.10", []objectshm.SourceFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
	}})
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.1/32")},
		Net6s:          []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::1/128")},
		ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(6, filter.AnySubtype()), filter.NewProtoRange(17, filter.AnySubtype())},
		VirtualService: "svc",
	}})
	metrics := append(moduleshm.ReasonNames(&layout.ModuleConfig{}), "rx", "tx", "drop")
	const refused = "shared parser refusal"
	check := func(name string, frame []byte, reason string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			before := make(map[string][2]uint64, len(metrics))
			for _, metric := range metrics {
				before[metric] = moduleCounter(t, h.Instance(), metric)
			}
			packets, octets := counterOf(t, h, "svc", "incoming")
			result, err := h.SegmentedRound(0, 0, [][]byte{frame})
			size := uint64(len(frame))
			switch reason {
			case refused:
				require.ErrorIs(t, err, nativetest.ErrRefused)
				require.Nil(t, result)
			case "":
				require.NoError(t, err)
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, 1)
				require.Len(t, result.Output[0], len(frame)+20)
				require.Equal(t, frame[ethHeaderLen:], result.Output[0][ethHeaderLen+20:])
				packets++
				octets += size
			default:
				require.NoError(t, err)
				require.Contains(t, before, reason)
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{frame}, result.Drop)
			}
			for metric, want := range before {
				switch {
				case reason == refused:
					// The shared parser never dispatched this frame to l3b.
				case metric == "rx" || metric == reason || (reason != "" && metric == "drop"):
					want[0]++
					want[1] += size
				case reason == "" && metric == "tx":
					want[0]++
					want[1] += size + 20
				}
				require.Equal(t, want, moduleCounter(t, h.Instance(), metric), metric)
			}
			gotPackets, gotOctets := counterOf(t, h, "svc", "incoming")
			require.Equal(t, packets, gotPackets)
			require.Equal(t, octets, gotOctets)
		})
	}

	v4 := classifyFrame("10.0.0.1", "192.168.1.1", 12345, 80, 17, 0, []byte("data"))
	v6 := classifyFrame("2001:db8::1", "2001:db8:1::1", 12345, 80, 17, 0, []byte("data"))
	for _, family := range []struct {
		name     string
		udp, tcp []byte
		header   int
	}{
		{"v4", v4, classifyFrame("10.0.0.1", "192.168.1.1", 12345, 80, 6, 2, nil), 20},
		{"v6", v6, classifyFrame("2001:db8::1", "2001:db8:1::1", 12345, 80, 6, 2, nil), 40},
	} {
		for _, length := range []uint16{7, 8, 11, 12, 13} {
			frame := bytes.Clone(family.udp)
			binary.BigEndian.PutUint16(frame[ethHeaderLen+family.header+4:], length)
			reason := ""
			if length < 8 || length > 12 {
				reason = "malformed_transport"
			}
			check(fmt.Sprintf("%s UDP length %d", family.name, length), frame, reason)
		}
		for _, tc := range []struct {
			name   string
			base   []byte
			length int
		}{
			{"short TCP", family.tcp, 19}, {"short UDP", family.udp, 7},
			{"TCP ports in padding", family.tcp, 0}, {"UDP ports in padding", family.udp, 0},
		} {
			frame := bytes.Clone(tc.base)
			ip := frame[ethHeaderLen:]
			if family.header == 20 {
				binary.BigEndian.PutUint16(ip[2:], uint16(20+tc.length))
				frame = withIPv4Options(frame, nil)
			} else {
				binary.BigEndian.PutUint16(ip[4:], uint16(tc.length))
			}
			if tc.length != 0 {
				check(family.name+" "+tc.name+" on wire", frame[:ethHeaderLen+family.header+tc.length], refused)
			}
			check(family.name+" "+tc.name, frame, "malformed_transport")
		}
	}
	bad := bytes.Clone(v4)
	bad[ethHeaderLen+10] ^= 1
	check("bad IPv4 checksum", bad, "ipv4_checksum")
	binary.BigEndian.PutUint16(bad[ethHeaderLen+24:], 7)
	check("UDP length before IPv4 checksum", bad, "malformed_transport")
	miss := classifyFrame("10.0.0.1", "192.168.1.2", 12345, 80, 17, 0, nil)
	check("unmatched VIP", miss, "no_match")
	miss[ethHeaderLen+10] ^= 1
	check("IPv4 checksum before lookup", miss, "ipv4_checksum")
	for _, kind := range []byte{131, 137} {
		for _, tc := range []struct {
			pointer byte
			reason  string
		}{{4, "remaining_route"}, {5, "malformed_route"}, {8, ""}} {
			check(fmt.Sprintf("route %d pointer %d", kind, tc.pointer), withIPv4Options(v4, []byte{kind, 7, tc.pointer, 10, 0, 0, 1, 0}), tc.reason)
		}
	}
	for _, flags := range []uint16{0x2000, 1} {
		frame := bytes.Clone(v4)
		binary.BigEndian.PutUint16(frame[ethHeaderLen+6:], flags)
		check(fmt.Sprintf("IPv4 fragment %x", flags), withIPv4Options(frame, nil), "fragment")
	}
	chain := func(headers ...l3bIPv6Extension) []byte { return withIPv6Extensions(v6, headers, 17) }
	for _, bits := range []byte{1, 8} {
		check(fmt.Sprintf("IPv6 fragment %d", bits), chain(l3bIPv6Extension{44, []byte{0, 0, 0, bits, 0, 0, 0, 1}}), "fragment")
	}
	check("atomic IPv6", chain(l3bIPv6Extension{44, make([]byte, 8)}), "")
	check("eight extensions", chain(makeL3bIPv6Extensions(8)...), "")
	check("nine extensions", chain(makeL3bIPv6Extensions(9)...), "extension_limit")
	missing := withIPv6Extensions(v6[:ethHeaderLen+40], makeL3bIPv6Extensions(1), 60)
	binary.BigEndian.PutUint16(missing[ethHeaderLen+4:], 8)
	check("missing second extension", missing, "extension_length")
	hop := l3bIPv6Extension{0, make([]byte, 8)}
	check("first HBH", chain(hop), "")
	check("repeated HBH", chain(hop, hop), "repeated_hbh")
	check("late HBH", chain(makeL3bIPv6Extensions(1)[0], hop), "misplaced_hbh")
	check("short PadN", chain(l3bIPv6Extension{60, []byte{0, 0, 1, 5, 0, 0, 0, 0}}), "malformed_tlv")
	for action, reason := range []string{"", "option_action_01", "option_action_10", "option_action_11"} {
		check(fmt.Sprintf("HBH action %02b", action), chain(l3bIPv6Extension{0, []byte{0, 0, byte(action<<6) | 2, 0, 0, 0, 0, 0}}), reason)
	}
	check("routing exhausted", chain(l3bIPv6Extension{43, []byte{0, 0, 253, 0, 0, 0, 0, 0}}), "")
	check("routing active", chain(l3bIPv6Extension{43, []byte{0, 0, 253, 1, 0, 0, 0, 0}}), "segments_left")
	check("live AH", chain(l3bIPv6Extension{51, make([]byte, 12)}), "unsupported_ah")
	check("ESP", withIPv6Extensions(v6, nil, 50), "unsupported_esp")
	check("No Next Header", withIPv6Extensions(v6, nil, 59), "no_next_header")
	check("unknown protocol", withIPv6Extensions(v6, nil, 253), "unsupported_protocol")
}
