//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	forwardshm "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

type icmpFamily struct {
	name                         string
	client, vip, router, invalid string
	header                       int
	protocol, request, reply     byte
	errors                       []byte
}

var icmpFamilies = []icmpFamily{
	{"IPv4", "198.51.100.7", "192.0.2.20", "203.0.113.9", "0.0.0.0", 20, 1, 8, 0, []byte{3, 11, 12}},
	{"IPv6", "2001:db8:c::7", "2001:db8:a::20", "2001:db8:d::1", "::", 40, 58, 128, 129, []byte{1, 2, 3, 4}},
}

// echo builds a checksummed request with sequence 0x5678 and preserves the
// supplied code so tests can check that replies reset it to zero.
//
// The frame is a family-specific ICMP echo request from the supplied source to
// destination carrying the supplied payload; fixed inherited fields include
// ICMP identifier 0x1234 and TTL/hop limit 64.
func (m icmpFamily) echo(client, vip string, code byte, payload []byte) []byte {
	frame := classifyFrame(client, vip, 0, 0, m.protocol, m.request, payload)
	offset := ethHeaderLen + m.header
	frame[offset+1] = code
	binary.BigEndian.PutUint16(frame[offset+6:], 0x5678)
	sealClassifyICMP(frame, offset, m.protocol)
	return frame
}

// icmpPipeline returns the unrdup and L3B pipeline and its TCP and UDP
// services, in that order, on port 443 of the same VIP.
func icmpPipeline(t *testing.T, family icmpFamily, state string) (*nativetest.Dataplane, []*testService) {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		Modules:     []string{"unrdup", "l3b", "forward", "route"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership", "route_fib"},
	})
	owner := attachTestAgent(t, harness, "l3b-test", 2*l3bMemSize)
	vip := netip.MustParseAddr(family.vip)
	projection := unrdupconfig.Service{
		VIP: vip, Incarnation: [32]byte{3}, ModuleIncarnation: [32]byte{4},
		Peers:   []netip.Addr{netip.MustParseAddr("203.0.113.1")},
		Locals:  []netip.Addr{netip.MustParseAddr("203.0.113.2"), netip.MustParseAddr("2001:db8:f::2")},
		Ingress: "port0", FanoutRate: 1, FanoutBurst: 10,
	}
	var rules []moduleshm.DestinationFilterRule
	var services []*testService
	for idx, protocol := range []byte{6, 17} {
		name := []string{"tcp", "udp"}[idx]
		config := objectshm.VirtualServiceConfig{
			RingCapacity: 2, SchedulerFlags: objectshm.SchedulerCounter,
			SessionTimeouts: objectshm.SessionTimeouts{TCP: 60000, UDP: 60000, Other: 12345},
			SourceFilterRules: []objectshm.SourceFilterRule{{
				Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				Net6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
				PortRanges: filter.PortRanges{{From: 0, To: 65535}},
			}},
		}
		if state != "empty" && (idx == 1 || state == "active" || state == "routed") {
			for index, address := range []string{"192.0.2.1", "192.0.2.2"} {
				real := objectshm.RealServer{Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr(address),
					SourceNet: xnetip.MustParseNetwork("192.0.2.30/32"), Incarnation: [32]byte{byte(index + 1)}, EligibleUntilMs: ^uint64(0)}
				if state == "unhealthy" {
					real.EligibleUntilMs = 0
				}
				config.RealServers = append(config.RealServers, real)
			}
		}
		table, err := createSessionTable(owner, name, 1, 64)
		require.NoError(t, err)
		t.Cleanup(func() { _ = table.Free() })
		virtual, err := objectshm.NewVirtualService(owner.Native, name, config, table)
		require.NoError(t, err)
		require.NoError(t, allowPackets(owner, name, virtual))
		service := &testService{VirtualService: virtual, owner: owner, table: table}
		t.Cleanup(func() { _ = service.Free() })
		identity := [32]byte{protocol}
		(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).Incarnation = identity
		for index := range config.RealServers {
			require.NoError(t, service.SetRealServerState(uint32(index), state != "disabled"))
		}
		if state == "active" || state == "routed" {
			require.NoError(t, service.UpdateRing([]uint32{0}))
		}
		require.NoError(t, service.Publish())
		services = append(services, service)
		projection.Endpoints = append(projection.Endpoints, unrdupconfig.Endpoint{Port: 443, Proto: protocol, VSIncarnation: identity})
		rule := moduleshm.DestinationFilterRule{VirtualService: name, VIP: vip, Port: new(uint32(443)), Protocol: protocol,
			ProtoRanges: filter.ProtoRanges{filter.NewProtoRange(protocol, filter.AnySubtype()), filter.NewProtoRange(family.protocol, filter.ExactSubtype(family.request))}}
		if vip.Is4() {
			rule.Net4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(family.vip + "/32")}
		} else {
			rule.Net6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(family.vip + "/128")}
		}
		rules = append(rules, rule)
	}
	module, err := moduleshm.NewConfig(owner.Native, "test", rules)
	require.NoError(t, err)
	(*layout.ModuleConfig)(unsafe.Pointer(module)).Incarnation = projection.ModuleIncarnation
	reverse, err := unrdupshm.NewConfig(owner.Native, "reverse", unrdupconfig.Config{SourceV4: xnetip.MustParseNetwork4("203.0.113.2/32"), SourceV6: xnetip.MustParseNetwork6("2001:db8:f::2/128"), Services: []unrdupconfig.Service{projection}})
	require.NoError(t, err)
	sinkType := "forward"
	var sink *layout.CpModule
	if state == "routed" {
		sinkType = "route"
		var devices []string
		sink, devices, err = routeshm.NewModule(owner.Native, "sink", []string{"port0"})
		require.NoError(t, err)
		client := netip.MustParseAddr(family.client)
		fib, err := routeshm.NewFIB(owner.Native, "sink", devices, slices.Values([]routeshm.Entry{{
			Start: client, End: client, Nexthops: []routeshm.Nexthop{{Device: "port0", SrcMAC: [6]byte{2, 1}, DstMAC: [6]byte{2, 2}}},
		}}), nil)
		require.NoError(t, err)
		require.NoError(t, cpconfig.UpdateObjects(harness.Instance(), []*layout.CpObject{fib}, owner.Delivery))
	} else {
		sink, err = forwardshm.NewConfig(owner.Native, "sink", catchAllForwardRules("port0"))
		require.NoError(t, err)
	}
	for _, candidate := range []*layout.CpModule{reverse, module} {
		generation, err := owner.Native.Instance.Pin()
		require.NoError(t, err)
		err = objectshm.PublishLinked(t.Context(), owner.Native, generation, candidate, owner.Delivery)
		generation.Release()
		require.NoError(t, err)
	}
	require.NoError(t, owner.UpdateModules([]*layout.CpModule{sink}))
	harness.WireInput(t, owner.Native, "port0", "test", []cpconfig.ChainModuleConfig{
		{Type: "unrdup", Name: "reverse"}, {Type: "l3b", Name: "test"}, {Type: sinkType, Name: "sink"},
	})
	return harness, services
}

// Test_L3b_PacketEcho verifies that eligible echo requests receive local
// replies without creating sessions and rejected requests consume no reply.
func Test_L3b_PacketEcho(t *testing.T) {
	for _, family := range icmpFamilies {
		for _, state := range []string{"active", "disabled", "zero weight", "unhealthy", "empty", "routed"} {
			t.Run(family.name+"/"+state, func(t *testing.T) {
				harness, services := icmpPipeline(t, family, state)
				generation, err := harness.Instance().Pin()
				require.NoError(t, err)
				defer generation.Release()
				reverse := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse")))
				bucket := reverse.Services.Get()
				require.NotNil(t, bucket)
				require.EqualValues(t, 1, bucket.Active)
				require.NotZero(t, bucket.Credit)
				credit := bucket.Credit
				check := func(client, vip string, code byte, payload []byte, reason string) {
					t.Helper()
					frame := family.echo(client, vip, code, payload)
					before := moduleCounter(t, harness.Instance(), reason)
					replies := moduleCounter(t, harness.Instance(), "echo_replied")
					result, err := harness.Round(0, 0, frame)
					require.NoError(t, err)
					require.Equal(t, credit, bucket.Credit)
					require.Equal(t, before[0]+1, moduleCounter(t, harness.Instance(), reason)[0], reason)
					if reason != "echo_replied" {
						require.Empty(t, result.Output)
						require.Len(t, result.Drop, 1)
						require.Equal(t, replies, moduleCounter(t, harness.Instance(), "echo_replied"))
						return
					}
					require.Empty(t, result.Drop)
					require.Len(t, result.Output, 1)
					want := family.echo(vip, client, 0, payload)
					offset := ethHeaderLen + family.header
					want[offset] = family.reply
					hop := ethHeaderLen + 8
					if family.header == 40 {
						hop--
					}
					want[hop] = 65
					if state == "routed" {
						want[hop] = 64
					}
					sealClassifyICMP(want, offset, family.protocol)
					require.Equal(t, want[ethHeaderLen:], result.Output[0][ethHeaderLen:])
				}
				if state == "empty" {
					check(family.client, family.vip, 0, nil, "echo_inactive")
				} else {
					check(family.client, family.vip, 0, nil, "echo_replied")
					check(family.client, family.vip, 1, []byte("echo"), "echo_replied")
					check(family.client, family.vip, 255, []byte("odd"), "echo_replied")
				}
				if state == "active" {
					check(family.client, family.router, 0, nil, "no_match")
					check(family.client, family.invalid, 0, nil, "echo_vip")
					check(family.invalid, family.vip, 0, nil, "echo_client")
				}
				for idx, service := range services {
					count, _ := counterOf(t, harness, []string{"tcp", "udp"}[idx], "incoming")
					require.Zero(t, count)
					sessions, _ := readEchoSessions(t, service)
					require.Empty(t, sessions)
					table := (*layout.L3bSessionTableObject)(unsafe.Pointer(service.table.Object()))
					require.Zero(t, *table.WorkerCursors.Get())
				}
			})
		}
	}
}

// quotedError uses outer ICMP code 255 and quotes a reply for the supplied
// TCP/UDP protocol from VIP:443 to client:53001.
//
// Fragment quotes stop after the ports (24 bytes for IPv4, 52 for IPv6).
// The reply is built with a fixed "response" payload. The outer error runs
// router-to-VIP with the supplied type and a 1280 field; IPv4 first and
// noninitial variants set quoted fragment flags or offset, while IPv6 first,
// noninitial and atomic variants add a quoted fragment extension header.
func (m icmpFamily) quotedError(protocol, kind byte, variant string) []byte {
	reply := classifyFrame(m.vip, m.client, 443, 53001, protocol, 16, []byte("response"))
	quote := reply[ethHeaderLen:]
	if variant != "full" {
		if m.header == 20 {
			fragment := uint16(0x2000)
			if variant == "noninitial" {
				fragment = 1
			}
			binary.BigEndian.PutUint16(quote[6:], fragment)
			binary.BigEndian.PutUint16(quote[2:], uint16(20+(len(quote)-20)&^7))
			clear(quote[10:12])
			binary.BigEndian.PutUint16(quote[10:], echoChecksum(quote[:20]))
			quote = quote[:24]
		} else {
			fragment := make([]byte, 8)
			switch variant {
			case "first":
				fragment[3] = 1
			case "noninitial":
				fragment[3] = 8
			}
			fragment[7] = 1
			reply = withIPv6Extensions(reply, []l3bIPv6Extension{{kind: 44, header: fragment}}, protocol)
			quote = reply[ethHeaderLen:]
			if variant == "first" {
				binary.BigEndian.PutUint16(quote[4:], uint16((len(quote)-40)&^7))
			}
			quote = quote[:52]
		}
	}
	frame := classifyFrame(m.router, m.vip, 0, 0, m.protocol, kind, quote)
	offset := ethHeaderLen + m.header
	frame[offset+1] = 255
	binary.BigEndian.PutUint32(frame[offset+4:], 1280)
	sealClassifyICMP(frame, offset, m.protocol)
	return frame
}

// Test_L3b_PacketICMPPins verifies that accepted ICMP errors reach
// the pinned real server and refresh only the quoted flow's session.
func Test_L3b_PacketICMPPins(t *testing.T) {
	for _, family := range icmpFamilies {
		t.Run(family.name, func(t *testing.T) {
			harness, services := icmpPipeline(t, family, "active")
			generation, err := harness.Instance().Pin()
			require.NoError(t, err)
			defer generation.Release()
			positions := generation.NamedModulePositions("unrdup", "reverse")
			require.Len(t, positions, 1)
			bucket := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse"))).Services.Get()
			credit := bucket.Credit
			transports := []byte{6, 17}
			readPin := func(t *testing.T, idx int) layout.L3sValue {
				t.Helper()
				table := (*layout.L3bSessionTableObject)(unsafe.Pointer(services[idx].table.Object()))
				require.EqualValues(t, 1, *table.WorkerCursors.Get())
				front := table.Table.Head.Load()
				require.EqualValues(t, 1, front.KeyCursor)
				key, pin, err := objectshm.ReadSlot(front, 0)
				require.NoError(t, err)
				require.Equal(t, transports[idx], key.Transport)
				require.EqualValues(t, 53001, key.SrcPort)
				require.EqualValues(t, 443, key.DstPort)
				require.Equal(t, [32]byte{1}, pin.Incarnation)
				return pin
			}
			for idx, protocol := range transports {
				request := classifyFrame(family.client, family.vip, 53001, 443, protocol, 16, []byte("request"))
				result, err := harness.Round(0, 0, request)
				require.NoError(t, err)
				require.Len(t, result.Output, 1)
				require.Equal(t, []byte{192, 0, 2, 1}, result.Output[0][30:34])
				readPin(t, idx)
				require.NoError(t, services[idx].UpdateRing([]uint32{1}))
			}
			var drops, octets uint64
			variants := []string{"full", "first", "noninitial"}
			if family.header == 40 {
				variants = append(variants, "atomic")
			}
			for idx, protocol := range transports {
				for _, kind := range family.errors {
					for _, variant := range variants {
						t.Run(fmt.Sprintf("%s/type%d/%s", []string{"TCP", "UDP"}[idx], kind, variant), func(t *testing.T) {
							before, other := readPin(t, idx), readPin(t, 1-idx)
							frame := family.quotedError(protocol, kind, variant)
							start, err := objectshm.WorkerMillis(harness.Instance())
							require.NoError(t, err)
							result, err := harness.Round(0, 0, frame)
							require.NoError(t, err)
							end, err := objectshm.WorkerMillis(harness.Instance())
							require.NoError(t, err)
							require.Equal(t, credit, bucket.Credit)
							require.Equal(t, other, readPin(t, 1-idx))
							after := readPin(t, idx)
							if variant == "noninitial" {
								require.Empty(t, result.Output)
								require.Len(t, result.Drop, 1)
								require.Equal(t, before, after)
								drops++
								octets += uint64(len(frame))
								harness.RequireModuleCounter(t, positions[0], "unrdup_quote_fragment", drops, octets)
								return
							}
							require.Empty(t, result.Drop)
							require.Len(t, result.Output, 1)
							require.Len(t, result.Output[0], len(frame)+20)
							require.Equal(t, []byte{192, 0, 2, 1}, result.Output[0][30:34])
							require.Equal(t, frame[14:], result.Output[0][34:])
							require.GreaterOrEqual(t, after.ExpiresAt, start+12345)
							require.LessOrEqual(t, after.ExpiresAt, end+12345)
							before.Sequence += 2
							before.ExpiresAt = after.ExpiresAt
							require.Equal(t, before, after)
						})
					}
				}
				t.Run(fmt.Sprintf("deny_all/%d", protocol), func(t *testing.T) {
					record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(services[idx].Object()))
					allow := record.PolicyConfig.Get()
					require.NotNil(t, allow)
					record.PolicyConfig.Set(nil)
					defer record.PolicyConfig.Set(allow)
					before := readPin(t, idx)
					request := classifyFrame(family.client, family.vip, 53001, 443, protocol, 16, []byte("request"))
					result, err := harness.Round(0, 0, request)
					require.NoError(t, err)
					require.Empty(t, result.Output)
					require.Len(t, result.Drop, 1)
					require.Equal(t, before, readPin(t, idx))
					frame := family.quotedError(protocol, family.errors[0], "full")
					result, err = harness.Round(0, 0, frame)
					require.NoError(t, err)
					require.Empty(t, result.Drop)
					require.Len(t, result.Output, 1)
					require.Equal(t, []byte{192, 0, 2, 1}, result.Output[0][30:34])
					require.Equal(t, frame[14:], result.Output[0][34:])
					require.Equal(t, before.Sequence+2, readPin(t, idx).Sequence)
				})
			}
		})
	}
}

// Test_L3b_PacketICMPDirectDrops verifies that rejected ICMP packets remain
// intact and charge the matching reason for both packets and bytes.
func Test_L3b_PacketICMPDirectDrops(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	wireEcho(t, owner)
	for _, family := range icmpFamilies {
		t.Run(family.name, func(t *testing.T) {
			check := func(frame []byte, reason string) {
				t.Helper()
				before := moduleCounter(t, harness.Instance(), reason)
				result, err := harness.SegmentedRound(0, 0, [][]byte{frame})
				require.NoError(t, err)
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{frame}, result.Drop)
				require.Equal(t, [2]uint64{before[0] + 1, before[1] + uint64(len(frame))}, moduleCounter(t, harness.Instance(), reason), reason)
			}
			frame := family.quotedError(17, family.errors[0], "full")
			frame[len(frame)-1] ^= 1
			if family.header == 20 {
				check(frame, "icmp4_checksum")
				frame[24] ^= 1
				check(frame, "icmp_envelope_checksum")
				for _, kind := range []byte{4, 5} {
					check(family.quotedError(17, kind, "full"), "unsupported_icmp")
				}
			} else {
				check(frame, "icmp6_checksum")
			}
			short := family.echo(family.client, family.vip, 0, nil)
			short = short[:len(short)-1]
			if family.header == 20 {
				binary.BigEndian.PutUint16(short[16:], 27)
				clear(short[24:26])
				binary.BigEndian.PutUint16(short[24:], echoChecksum(short[14:34]))
			} else {
				binary.BigEndian.PutUint16(short[18:], 7)
			}
			check(short, "malformed_icmp")
		})
	}
}
