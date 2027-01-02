//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"encoding/binary"
	"math"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
	"github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// reverseDeliveryPipeline binds a single quoted endpoint to the L3B service.
func reverseDeliveryPipeline(t *testing.T, config objectshm.VirtualServiceConfig, vip netip.Addr, protocol layers.IPProtocol, options ...func(*unrdupconfig.Service)) (*nativetest.Dataplane, *objectshm.VirtualService, *layout.L3bSessionTableObject) {
	t.Helper()
	dataplane := nativeDataplane(t)
	service, table := installReverseService(t, dataplane, config, vip, protocol, options...)
	nativePipeline(t, dataplane, cpconfig.ChainModuleConfig{Type: "unrdup", Name: "reverse"})
	return dataplane, service, table
}

func installReverseService(t *testing.T, dataplane *nativetest.Dataplane, config objectshm.VirtualServiceConfig, vip netip.Addr, protocol layers.IPProtocol, options ...func(*unrdupconfig.Service)) (*objectshm.VirtualService, *layout.L3bSessionTableObject) {
	t.Helper()
	instance := dataplane.Instance()
	owner := dataplane.AttachAgent(t, "l3b", 32<<20)
	table, err := objectshm.NewSessionTable(owner, "pins", 1, 64, 16)
	require.NoError(t, err)
	service, err := objectshm.NewVirtualService(owner, "pins", config, table)
	require.NoError(t, err)
	allowNativePackets(t, owner, service)
	virtual := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object()))
	virtual.Incarnation = [32]byte{5}
	for idx := range uint32(2) {
		require.NoError(t, service.SetRealServerState(idx, true))
	}
	require.NoError(t, service.UpdateRing([]uint32{0}))
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{service.Object(), table.Object()}, delivery))

	base := uint16(protocol) << 8
	rule := moduleshm.DestinationFilterRule{
		VirtualService: "pins",
		VIP:            vip,
		Port:           new(uint32(443)),
		Protocol:       uint8(protocol),
		ProtoRanges:    filter.ProtoRanges{{From: base, To: base | 255}},
	}
	if vip.Is4() {
		network, err := xnetip.ContiguousFromCIDR4(vip, 32)
		require.NoError(t, err)
		rule.Net4s = []xnetip.Contiguous[xnetip.Network4]{network}
	} else {
		network, err := xnetip.ContiguousFromCIDR6(vip, 128)
		require.NoError(t, err)
		rule.Net6s = []xnetip.BiContiguous{xnetip.BiContiguousFromContiguous(network)}
	}
	module, err := moduleshm.NewConfig(owner, "test", []moduleshm.DestinationFilterRule{rule})
	require.NoError(t, err)
	balancer := (*layout.ModuleConfig)(unsafe.Pointer(module))
	balancer.Incarnation = [32]byte{4}
	projected := unrdupconfig.Service{
		VIP:               vip,
		Incarnation:       [32]byte{3},
		ModuleIncarnation: balancer.Incarnation,
		Peers:             []netip.Addr{},
		Locals:            []netip.Addr{netip.MustParseAddr("203.0.113.2"), netip.MustParseAddr("2001:db8:f::2")},
		Ingress:           "port0", FanoutRate: 10, FanoutBurst: 10,
		Endpoints: []unrdupconfig.Endpoint{{
			Port:          443,
			Proto:         uint8(protocol),
			VSIncarnation: virtual.Incarnation,
		}},
	}
	for _, option := range options {
		option(&projected)
	}
	distributor, err := unrdupshm.NewConfig(owner, "reverse", unrdupconfig.Config{SourceV4: xnetip.MustParseNetwork4("203.0.113.2/32"), SourceV6: xnetip.MustParseNetwork6("2001:db8:f::2/128"), Services: []unrdupconfig.Service{projected}})
	require.NoError(t, err)
	for _, candidate := range []*layout.CpModule{distributor, module} {
		generation, err := owner.Instance.Pin()
		require.NoError(t, err)
		err = objectshm.PublishLinked(t.Context(), owner, generation, candidate, delivery)
		generation.Release()
		require.NoError(t, err)
	}
	return service, (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
}

// Test_L3B_ReverseICMPAdmission verifies that integrity precedes type and quote checks on both inputs.
func Test_L3B_ReverseICMPAdmission(t *testing.T) {
	for _, family := range []struct {
		name, client, vip, router string
	}{
		{"IPv4", "198.51.100.7", "192.0.2.20", "203.0.113.9"},
		{"IPv6", "2001:db8:c::7", "2001:db8:a::20", "2001:db8:d::1"},
	} {
		vip := netip.MustParseAddr(family.vip)
		client := netip.MustParseAddr(family.client)
		router := netip.MustParseAddr(family.router)
		peer := netip.MustParseAddr("203.0.113.1")
		local := netip.MustParseAddr("203.0.113.2")
		for _, path := range []string{"direct", "tunnel"} {
			t.Run(family.name+"/"+path, func(t *testing.T) {
				dataplane, _, table := reverseDeliveryPipeline(t, sessionConfig(), vip, layers.IPProtocolUDP, func(service *unrdupconfig.Service) {
					service.Peers = []netip.Addr{peer}
				})
				generation, err := dataplane.Instance().Pin()
				require.NoError(t, err)
				defer generation.Release()
				positions := generation.NamedModulePositions("unrdup", "reverse")
				require.Len(t, positions, 1)
				balancer := generation.NamedModulePositions("l3b", "test")
				require.Len(t, balancer, 1)
				module := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse")))
				bucket := module.Services.Get()
				credit, last := bucket.Credit, bucket.LastMs
				var packets, bytes uint64
				want := map[string][]uint64{}
				check := func(frame []byte, reason string) {
					t.Helper()
					if path == "tunnel" {
						frame = reverseICMPClone(t, frame, peer, local)
					}
					result, err := dataplane.Round(0, 0, frame)
					require.NoError(t, err)
					require.Empty(t, result.Output)
					require.Len(t, result.Drop, 1)
					require.Equal(t, credit, bucket.Credit)
					require.Equal(t, last, bucket.LastMs)
					require.Zero(t, table.Table.Head.Load().KeyCursor)
					require.Zero(t, *table.WorkerCursors.Get())
					dataplane.RequireModuleCounter(t, balancer[0], "rx", 0, 0)
					packets++
					bytes += uint64(len(frame))
					want["rx"], want["drop"] = []uint64{packets, bytes}, []uint64{packets, bytes}
					add := func(name string) {
						if want[name] == nil {
							want[name] = []uint64{0, 0}
						}
						want[name][0]++
						want[name][1] += uint64(len(frame))
					}
					add(reason)
					// The trusted envelope is accepted before its quote is parsed.
					if path == "tunnel" && (reason == "unrdup_quote_ports" || reason == "unrdup_malformed_quote" || reason == "unrdup_quote_fragment") {
						add("unrdup_tunneled_received")
					}
					counts, err := generation.ModuleCounters(positions[0], nil)
					require.NoError(t, err)
					actual := map[string][]uint64{}
					for _, counter := range counts {
						for _, value := range counter.Values[0] {
							if value != 0 {
								actual[counter.Name] = counter.Values[0]
							}
						}
					}
					require.Equal(t, want, actual, reason)
				}
				_, frame := reverseICMPVariant(t, client, vip, router, layers.IPProtocolUDP, 53001, 443, "partial second port")
				offset, unsupported, badChecksum := 34, byte(4), "unrdup_bad_icmp4_checksum"
				if vip.Is6() {
					offset, unsupported, badChecksum = 54, 100, "unrdup_bad_icmp6_checksum"
				}
				message := frame[offset:]
				original := append([]byte(nil), message...)
				seal := func() {
					clear(message[2:4])
					sum := reverseChecksum(message)
					if vip.Is6() {
						pseudo := binary.BigEndian.AppendUint32(nil, uint32(len(message)))
						sum = reverseChecksum(frame[22:54], binary.BigEndian.AppendUint32(pseudo, 58), message)
					}
					binary.BigEndian.PutUint16(message[2:4], sum)
				}
				message[0] = unsupported
				clear(message[1:8])
				seal()
				check(frame, "unrdup_unsupported_icmp")
				message[2] ^= 1
				check(frame, badChecksum)
				if vip.Is4() {
					frame[24] ^= 1
					check(frame, "unrdup_bad_ipv4_checksum")
					frame[24] ^= 1
					message[0] = 5
					copy(message[4:8], router.AsSlice())
					seal()
					check(frame, "unrdup_unsupported_icmp")
				}
				copy(message, original)
				check(frame, "unrdup_quote_ports")
				message[8] = 0
				seal()
				check(frame, "unrdup_malformed_quote")
				_, frame = reverseICMPVariant(t, client, vip, router, layers.IPProtocolUDP, 53001, 443, "first fragment")
				message = frame[offset:]
				quote := message[8:]
				if vip.Is4() {
					binary.BigEndian.PutUint16(quote[6:8], 1)
					clear(quote[10:12])
					binary.BigEndian.PutUint16(quote[10:12], reverseChecksum(quote[:20]))
				} else {
					binary.BigEndian.PutUint16(quote[42:44], 8)
				}
				seal()
				check(frame, "unrdup_quote_fragment")
				_, frame = reverseICMPFrames(t, client, vip, router, layers.IPProtocolUDP, 53001, 443)
				message = frame[offset:]
				message[0] = unsupported
				clear(message[1:8])
				seal()
				check(frame, "unrdup_unsupported_icmp")
				if vip.Is4() {
					message[0] = 5
					copy(message[4:8], router.AsSlice())
					seal()
					check(frame, "unrdup_unsupported_icmp")
				}
			})
		}
	}
}

// Test_L3B_ReverseICMPRevalidation verifies that an ownership verdict cannot
// revive an expired pin, force reselection or bypass a failed commit.
func Test_L3B_ReverseICMPRevalidation(t *testing.T) {
	client := netip.MustParseAddr("198.51.100.7")
	vip := netip.MustParseAddr("192.0.2.20")
	router := netip.MustParseAddr("203.0.113.9")
	for _, tc := range []struct {
		name, reason string
	}{
		{"expired", "unrdup_not_owned"},
		{"health expired", "invalid_pin"},
		{"disabled", "invalid_pin"},
		{"failed refresh", "session_refresh"},
		{"OPS suppresses UDP refresh", ""},
		{"OPS copies UDP pin", ""},
		{"OPS refuses failed copy", "session_copy"},
		{"OPS retains TCP refresh", ""},
		{"different port", "unrdup_not_owned"},
		{"portless", ""},
		{"both ports", ""},
		{"first fragment", ""},
		{"partial second port", "unrdup_quote_ports"},
		{"other VIP", "unrdup_misaddressed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := sessionConfig()
			config.SessionTimeouts.Other = 12345
			if tc.name == "health expired" {
				config.RealServers[0].EligibleUntilMs = 1003
			}
			protocol := layers.IPProtocolUDP
			if tc.name == "OPS retains TCP refresh" {
				protocol = layers.IPProtocolTCP
			}
			port, variant := uint16(53001), "full"
			switch tc.name {
			case "portless", "different port":
				port++
			case "both ports", "first fragment", "partial second port", "other VIP":
				variant = tc.name
			}
			if tc.name == "portless" || tc.name == "partial second port" {
				config.Flags = objectshm.PureL3
			}
			dataplane, service, table := reverseDeliveryPipeline(t, config, vip, protocol)
			request, _ := reverseICMPFrames(t, client, vip, router, protocol, 53001, 443)
			_, message := reverseICMPVariant(t, client, vip, router, protocol, port, 443, variant)
			setWorkerMillis(t, dataplane, 1000)
			first, err := dataplane.TimedSegmentedRound(0, 0, []uint64{}, nil, [][]byte{request})
			require.NoError(t, err)
			require.Len(t, first.Output, 1)
			require.NoError(t, service.UpdateRing([]uint32{1}))
			front := table.Table.Head.Load()
			pin := (*layout.L3sValue)(statemap.Value(front, 0))
			switch tc.name {
			case "disabled":
				require.NoError(t, service.SetRealServerState(0, false))
			case "failed refresh":
				pin.Sequence = math.MaxUint64 - 1
			case "OPS suppresses UDP refresh", "OPS retains TCP refresh", "OPS copies UDP pin", "OPS refuses failed copy":
				(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).VirtualService.Flags |= objectshm.UDPOps
			}
			if tc.name == "OPS copies UDP pin" || tc.name == "OPS refuses failed copy" {
				layer := prependSessionFront(t, table)
				if tc.reason == "session_copy" {
					defer atomic.StoreUint32(&layer.KeyCursor, layer.KeyCursor)
					atomic.StoreUint32(&layer.KeyCursor, layer.IndexSize)
				}
			}
			before := *pin
			now := uint64(1003)
			if tc.name == "expired" {
				now = before.ExpiresAt
			}
			setWorkerMillis(t, dataplane, now)
			result, err := dataplane.TimedSegmentedRound(0, 0, []uint64{}, nil, [][]byte{message})
			require.NoError(t, err)
			require.EqualValues(t, 1, front.KeyCursor)
			require.EqualValues(t, 1, *table.WorkerCursors.Get())
			generation, err := dataplane.Instance().Pin()
			require.NoError(t, err)
			defer generation.Release()
			positions := generation.NamedModulePositions("unrdup", "reverse")
			require.Len(t, positions, 1)
			if tc.reason != "" {
				require.Empty(t, result.Output)
				distributor := strings.HasPrefix(tc.reason, "unrdup_")
				if tc.reason == "unrdup_not_owned" {
					require.Equal(t, [][]byte{message}, result.Drop)
					dataplane.RequireModuleCounter(t, positions[0], "drop", 0, 0)
				} else if !distributor {
					require.Len(t, result.Drop, 1)
					if tc.reason == "session_refresh" || tc.reason == "session_copy" {
						require.Len(t, result.Drop[0], len(message)+20)
						require.Equal(t, message[14:], result.Drop[0][34:])
					} else {
						require.Equal(t, message, result.Drop[0])
					}
					dataplane.RequireModuleCounter(t, positions[0], "drop", 0, 0)
					balancer := generation.NamedModulePositions("l3b", "test")
					require.Len(t, balancer, 1)
					dataplane.RequireModuleCounter(t, balancer[0], "drop", 1, uint64(len(result.Drop[0])))
				} else {
					require.Len(t, result.Drop, 1)
					dataplane.RequireModuleCounter(t, positions[0], "drop", 1, uint64(len(message)))
				}
				require.Equal(t, before, *pin)
				if distributor {
					counts, err := generation.ModuleCounters(positions[0], []string{tc.reason})
					require.NoError(t, err)
					require.Len(t, counts, 1)
					values := []uint64{1}
					if tc.reason == "unrdup_quote_ports" {
						values = append(values, uint64(len(message)))
					}
					require.Equal(t, [][]uint64{values}, counts[0].Values)
				} else {
					require.Equal(t, [2]uint64{1, uint64(len(message))}, nativeServiceAmounts(t, dataplane.Instance(), "pins", tc.reason))
				}
				return
			}
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			require.Equal(t, message[14:], result.Output[0][34:])
			if tc.name == "OPS copies UDP pin" {
				layer := table.Table.Head.Load()
				require.EqualValues(t, 1, layer.KeyCursor)
				key, copied, err := objectshm.ReadSlot(layer, 0)
				require.NoError(t, err)
				require.Equal(t, *(*layout.L3sKey)(statemap.Key(front, 0)), key)
				require.Equal(t, before, copied)
				before.Suppressed = 1
			} else if tc.name != "OPS suppresses UDP refresh" {
				before.Sequence += 2
				before.ExpiresAt = 1003 + 12345
			}
			require.Equal(t, before, *pin)
		})
	}
}

// Test_L3B_ReversePinLoss verifies that the second owned error cannot use
// a pin expired by delivery of the first error in the same front.
func Test_L3B_ReversePinLoss(t *testing.T) {
	client := netip.MustParseAddr("198.51.100.7")
	vip := netip.MustParseAddr("192.0.2.20")
	router := netip.MustParseAddr("203.0.113.9")
	request, first := reverseICMPFrames(t, client, vip, router, layers.IPProtocolUDP, 53001, 443)
	_, second := reverseICMPFrames(t, client, vip, router.Next(), layers.IPProtocolUDP, 53001, 443)
	config := sessionConfig()
	config.SessionTimeouts.Resolved = true
	config.SessionTimeouts.Other = 0
	dataplane, service, table := reverseDeliveryPipeline(t, config, vip, layers.IPProtocolUDP)
	setWorkerMillis(t, dataplane, 1000)
	initial, err := dataplane.Round(0, 0, request)
	require.NoError(t, err)
	require.Len(t, initial.Output, 1)
	require.NoError(t, service.UpdateRing([]uint32{1}))

	setWorkerMillis(t, dataplane, 1001)
	result, err := dataplane.TimedSegmentedRound(0, 0, []uint64{}, nil, [][]byte{first}, [][]byte{second})
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	require.Equal(t, first[14:], result.Output[0][34:])
	require.Equal(t, config.RealServers[0].DestinationAddress.AsSlice(), result.Output[0][30:34])
	require.Equal(t, [][]byte{second}, result.Drop)
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	positions := generation.NamedModulePositions("unrdup", "reverse")
	require.Len(t, positions, 1)
	counts, err := generation.ModuleCounters(positions[0], []string{"unrdup_owned"})
	require.NoError(t, err)
	require.Len(t, counts, 1)
	require.Equal(t, [][]uint64{{2}}, counts[0].Values)
	dataplane.RequireModuleCounter(t, positions[0], "drop", 0, 0)
	balancer := generation.NamedModulePositions("l3b", "test")
	require.Len(t, balancer, 1)
	dataplane.RequireModuleCounter(t, balancer[0], "drop", 1, uint64(len(second)))
	require.Equal(t, [2]uint64{1, uint64(len(second))}, nativeServiceAmounts(t, dataplane.Instance(), "pins", "reverse_expired"))

	front := table.Table.Head.Load()
	_, pin, err := objectshm.ReadSlot(front, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1001, pin.ExpiresAt)
	require.EqualValues(t, 4, pin.Sequence)
	require.EqualValues(t, 61000, statemap.MaxDeadline(front))
	setWorkerMillis(t, dataplane, 1000)
	late, err := dataplane.Round(0, 0, first)
	require.NoError(t, err)
	require.Empty(t, late.Output)
	require.Equal(t, [][]byte{first}, late.Drop)
	misses, err := generation.ModuleCounters(positions[0], []string{"unrdup_not_owned"})
	require.NoError(t, err)
	require.Len(t, misses, 1)
	require.Equal(t, [][]uint64{{1}}, misses[0].Values)
	_, unchanged, err := objectshm.ReadSlot(front, 0)
	require.NoError(t, err)
	require.Equal(t, pin, unchanged)
	require.EqualValues(t, 1, front.KeyCursor)
	require.EqualValues(t, 1, *table.WorkerCursors.Get())
}

// Test_L3B_ReverseSegments verifies that the distributor counts complete frames even on a late delivery failure.
func Test_L3B_ReverseSegments(t *testing.T) {
	client := netip.MustParseAddr("198.51.100.7")
	vip := netip.MustParseAddr("192.0.2.20")
	router := netip.MustParseAddr("203.0.113.9")
	dataplane, _, table := reverseDeliveryPipeline(t, sessionConfig(), vip, layers.IPProtocolUDP, func(service *unrdupconfig.Service) {
		service.Peers = []netip.Addr{netip.MustParseAddr("203.0.113.1")}
	})
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	positions := generation.NamedModulePositions("unrdup", "reverse")
	require.Len(t, positions, 1)
	balancer := generation.NamedModulePositions("l3b", "test")
	require.Len(t, balancer, 1)
	bucket := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse"))).Services.Get()
	credit, last := bucket.Credit, bucket.LastMs
	request, message := reverseICMPFrames(t, client, vip, router, layers.IPProtocolUDP, 53001, 443)
	setWorkerMillis(t, dataplane, 1000)
	first, err := dataplane.TimedSegmentedRound(0, 0, []uint64{}, nil, [][]byte{request})
	require.NoError(t, err)
	require.Len(t, first.Output, 1)
	front := table.Table.Head.Load()
	key, pin, err := objectshm.ReadSlot(front, 0)
	require.NoError(t, err)
	const limit = math.MaxUint16 - int(helperproto.MbufHeadroom)
	var drops, dropped uint64
	for _, tc := range []struct {
		length int
		room   uint16
		reason string
		now    uint64
	}{
		{limit, 19, "encap_buffer", 1002},
		{limit, 20, "", 1007},
	} {
		frame := make([]byte, tc.length)
		copy(frame, message)
		binary.BigEndian.PutUint16(frame[16:18], uint16(len(frame)-14))
		clear(frame[24:26])
		binary.BigEndian.PutUint16(frame[24:26], reverseChecksum(frame[14:34]))
		clear(frame[36:38])
		binary.BigEndian.PutUint16(frame[36:38], reverseChecksum(frame[34:]))
		setWorkerMillis(t, dataplane, tc.now)
		result, err := dataplane.TimedSegmentedRound(0, 0, []uint64{}, []uint16{tc.room}, [][]byte{frame})
		require.NoError(t, err)
		require.Equal(t, credit, bucket.Credit)
		require.Equal(t, last, bucket.LastMs)
		require.EqualValues(t, 1, *table.WorkerCursors.Get())
		if tc.reason == "" {
			require.Len(t, result.Output, 1)
			require.Len(t, result.Output[0], len(frame)+20)
			dataplane.RequireModuleCounter(t, balancer[0], "tx", 2, uint64(len(first.Output[0])+len(frame)+20))
		} else {
			require.Empty(t, result.Output)
			require.Equal(t, [][]byte{frame}, result.Drop)
			currentKey, current, err := objectshm.ReadSlot(front, 0)
			require.NoError(t, err)
			require.Equal(t, key, currentKey)
			require.Equal(t, pin, current)
			require.Equal(t, [2]uint64{1, uint64(len(frame))}, nativeServiceAmounts(t, dataplane.Instance(), "pins", tc.reason))
			drops++
			dropped += uint64(len(frame))
		}
		dataplane.RequireModuleCounter(t, balancer[0], "drop", drops, dropped)
		dataplane.RequireModuleCounter(t, positions[0], "drop", 0, 0)
	}
	total := uint64(len(request)) + dropped + uint64(limit)
	dataplane.RequireModuleCounter(t, positions[0], "rx", 3, total)
	dataplane.RequireModuleCounter(t, positions[0], "tx", 3, total)
	dataplane.RequireModuleCounter(t, balancer[0], "rx", 3, total)
}

// Test_L3B_ReverseICMPDelivery verifies that only the matching client's error reaches the pin and refreshes it with Other.
func Test_L3B_ReverseICMPDelivery(t *testing.T) {
	for _, tc := range []struct{ family, client, vip, router string }{
		{"IPv4", "198.51.100.7", "192.0.2.20", "203.0.113.9"},
		{"IPv6", "2001:db8:c::7", "2001:db8:a::20", "2001:db8:d::1"},
	} {
		for _, protocol := range []layers.IPProtocol{layers.IPProtocolTCP, layers.IPProtocolUDP} {
			t.Run(tc.family+"/"+protocol.String(), func(t *testing.T) {
				client := netip.MustParseAddr(tc.client)
				vip := netip.MustParseAddr(tc.vip)
				router := netip.MustParseAddr(tc.router)
				request, message := reverseICMPFrames(t, client, vip, router, protocol, 53001, 443)
				_, other := reverseICMPVariant(t, client, vip, router, protocol, 53001, 443, "other client")
				config := sessionConfig()
				config.SessionTimeouts.Other = 12345
				config.SourceFilterRules[0].Net6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
				dataplane, service, table := reverseDeliveryPipeline(t, config, vip, protocol)
				generation, err := dataplane.Instance().Pin()
				require.NoError(t, err)
				defer generation.Release()
				positions := generation.NamedModulePositions("unrdup", "reverse")
				require.Len(t, positions, 1)
				checkOwnership := func(owned, missed uint64) {
					t.Helper()
					counts, err := generation.ModuleCounters(positions[0], []string{"unrdup_owned", "unrdup_not_owned", "unrdup_indeterminate"})
					require.NoError(t, err)
					got := map[string]uint64{}
					for _, counter := range counts {
						require.Len(t, counter.Values, 1)
						require.Len(t, counter.Values[0], 1)
						got[counter.Name] = counter.Values[0][0]
					}
					require.Equal(t, map[string]uint64{"unrdup_owned": owned, "unrdup_not_owned": missed, "unrdup_indeterminate": 0}, got)
				}
				position := table.WorkerCursors.Get()
				require.NotNil(t, position)
				front := table.Table.Head.Load()
				require.NotNil(t, front)
				wantKey := layout.L3sKey{Family: 4, Transport: uint8(protocol), SrcPort: 53001, DstPort: 443, PortsPresent: 1}
				tunnelProtocol := byte(4)
				if vip.Is6() {
					wantKey.Family, tunnelProtocol = 6, 41
				}
				copy(wantKey.SrcAddr[:], client.AsSlice())
				copy(wantKey.DstAddr[:], vip.AsSlice())
				readPin := func() layout.L3sValue {
					t.Helper()
					require.EqualValues(t, 1, atomic.LoadUint64(position))
					require.EqualValues(t, 1, front.KeyCursor)
					key, value, err := objectshm.ReadSlot(front, 0)
					require.NoError(t, err)
					require.Equal(t, wantKey, key)
					require.Equal(t, config.RealServers[0].Incarnation, value.Incarnation)
					require.Zero(t, value.Suppressed)
					return value
				}

				first, err := dataplane.Round(0, 0, request)
				require.NoError(t, err)
				require.Empty(t, first.Drop)
				require.Len(t, first.Output, 1)
				require.Len(t, first.Output[0], len(request)+20)
				require.Equal(t, config.RealServers[0].DestinationAddress.AsSlice(), first.Output[0][30:34])
				original := readPin()
				checkOwnership(0, 0)
				// Only a lookup can still reach A. Any new selection would pick B.
				require.NoError(t, service.UpdateRing([]uint32{1}))
				before, err := objectshm.WorkerMillis(dataplane.Instance())
				require.NoError(t, err)
				result, err := dataplane.Round(0, 0, message)
				require.NoError(t, err)
				after, err := objectshm.WorkerMillis(dataplane.Instance())
				require.NoError(t, err)
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, 1)
				frame := result.Output[0]
				require.Len(t, frame, len(message)+20)
				require.Equal(t, []byte{0x08, 0x00, 0x45}, frame[12:15])
				require.EqualValues(t, len(frame)-14, binary.BigEndian.Uint16(frame[16:18]))
				require.Equal(t, tunnelProtocol, frame[23])
				requireReverseChecksum(t, frame[14:34])
				require.Equal(t, []byte{198, 51, 100, 1}, frame[26:30])
				require.Equal(t, config.RealServers[0].DestinationAddress.AsSlice(), frame[30:34])
				require.Equal(t, message[14:], frame[34:])
				refreshed := readPin()
				lifetime := uint64(config.SessionTimeouts.Other)
				require.GreaterOrEqual(t, refreshed.ExpiresAt, before+lifetime)
				require.LessOrEqual(t, refreshed.ExpiresAt, after+lifetime)
				require.Less(t, refreshed.ExpiresAt, original.ExpiresAt)
				original.ExpiresAt = refreshed.ExpiresAt
				original.Sequence += 2
				require.Equal(t, original, refreshed)
				checkOwnership(1, 0)

				miss, err := dataplane.Round(0, 0, other)
				require.NoError(t, err)
				require.Empty(t, miss.Output)
				require.Equal(t, refreshed, readPin())
				checkOwnership(1, 1)
			})
		}
	}
}

// Test_L3B_ReverseCloneLabel verifies that both peer copies inherit the last
// removed label across redirects while a new IPv6 envelope starts at zero.
func Test_L3B_ReverseCloneLabel(t *testing.T) {
	vip := netip.MustParseAddr("192.0.2.20")
	local4, peer4 := netip.MustParseAddr("203.0.113.2"), netip.MustParseAddr("203.0.113.1")
	local6, peer6 := netip.MustParseAddr("2001:db8:f::2"), netip.MustParseAddr("2001:db8:e::1")
	_, message := reverseICMPFrames(t, netip.MustParseAddr("198.51.100.7"), vip, netip.MustParseAddr("203.0.113.9"), layers.IPProtocolUDP, 53001, 443)
	want4 := reverseICMPClone(t, message, local4, peer4)
	want6 := reverseICMPClone(t, message, local6, peer6)
	config := nativeWorkerConfig(1)
	config.Devices = append(config.Devices, "port1")
	config.Modules = append(config.Modules, "decap")
	dataplane := nativetest.NewDataplane(t, config)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	_, table := installReverseService(t, dataplane, sessionConfig(), vip, layers.IPProtocolUDP, func(service *unrdupconfig.Service) {
		service.Peers = []netip.Addr{peer4, peer6}
		service.FanoutRate, service.FanoutBurst = 1, 8
	})
	topology := dataplane.AttachAgent(t, "redirect", 32<<20)
	strip, err := decapshm.NewConfig(topology, "strip", []netip.Prefix{netip.MustParsePrefix("2001:db8::2/128")})
	require.NoError(t, err)
	all := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	redirect, err := forwardshm.NewConfig(topology, "hop", []forwardshm.ForwardRule{
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeIn, Src4s: all, Dst4s: all},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{strip, redirect}, delivery))
	decap := cpconfig.ChainModuleConfig{Type: "decap", Name: "strip"}
	nativePipeline(t, dataplane, decap, cpconfig.ChainModuleConfig{Type: "unrdup", Name: "reverse"})
	dataplane.WireChain(t, "hop", "hop", []cpconfig.ChainModuleConfig{
		decap, {Type: "forward", Name: "hop"},
	})
	dataplane.UpdatePlainDevices(t, topology, cpconfig.DeviceConfig{
		Name:   "port1",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "hop", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	})
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	positions := generation.NamedModulePositions("unrdup", "reverse")
	require.Len(t, positions, 1)
	module := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse")))
	require.NotNil(t, module)
	bucket := module.Services.Get()
	require.NotNil(t, bucket)
	start := bucket.LastMs
	require.EqualValues(t, 8000, bucket.Credit)
	for idx, tc := range []struct {
		name   string
		device uint16
		label  uint32
	}{
		{"direct", 0, 0xabcde},
		{"redirected", 1, 0x13579},
		{"redirected zero", 1, 0},
		{"direct again", 0, 0xfffff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := reverseICMPClone(t, message, netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("2001:db8::2"))
			binary.BigEndian.PutUint32(frame[14:18], 6<<28|0xb9<<20|tc.label)
			result, err := dataplane.TimedSegmentedRound(0, tc.device, []uint64{start}, nil, [][]byte{frame})
			require.NoError(t, err)
			require.Equal(t, [][]byte{message}, result.Drop)
			require.Len(t, result.DropDescriptors, 1)
			require.Equal(t, tc.label, result.DropDescriptors[0].FlowLabel)
			require.Len(t, result.Output, 2)
			require.Len(t, result.OutputDescriptors, 2)
			var outer6 int
			for position, clone := range result.Output {
				descriptor := result.OutputDescriptors[position]
				require.Equal(t, tc.label, descriptor.FlowLabel, "clone %d metadata", position)
				require.EqualValues(t, 14, descriptor.NetworkOffset)
				require.GreaterOrEqual(t, len(clone), 18)
				switch layers.EthernetType(binary.BigEndian.Uint16(clone[12:14])) {
				case layers.EthernetTypeIPv6:
					outer6++
					require.EqualValues(t, 54, descriptor.TransportOffset)
					require.Zero(t, binary.BigEndian.Uint32(clone[14:18])&0xfffff, "wire label")
				case layers.EthernetTypeIPv4:
					require.EqualValues(t, 34, descriptor.TransportOffset)
				default:
					t.Fatalf("unexpected peer envelope: %x", clone[12:14])
				}
			}
			require.Equal(t, 1, outer6)
			require.ElementsMatch(t, [][]byte{want4, want6}, result.Output)
			require.EqualValues(t, 8000-2000*(idx+1), bucket.Credit)
			require.Zero(t, result.OutstandingMbufs)
			require.Zero(t, table.Table.Head.Load().KeyCursor)
		})
	}
	dataplane.RequireModuleCounter(t, positions[0], "unrdup_clones_sent", 8, 4*uint64(len(want4)+len(want6)))
}

// Test_L3B_ReverseACL checks that ownership alone cannot refresh a pin or encapsulate the error.
func Test_L3B_ReverseACL(t *testing.T) {
	cfg := nativeWorkerConfig(1)
	cfg.Modules = append(cfg.Modules, "acl")
	dp := nativetest.NewDataplane(t, cfg)
	vip := netip.MustParseAddr("192.0.2.20")
	peer := netip.MustParseAddr("203.0.113.1")
	_, table := installReverseService(t, dp, sessionConfig(), vip, layers.IPProtocolUDP, func(s *unrdupconfig.Service) { s.Peers = []netip.Addr{peer} })
	owner := dp.AttachAgent(t, "filter", 16<<20)
	setACL := func(action uint32) {
		t.Helper()
		acl, err := aclshm.NewConfig(owner, "filter", []aclshm.ACLRule{{Kind: aclshm.RuleKindL2, Actions: []aclshm.ACLAction{{Kind: action}}}}, "", "")
		require.NoError(t, err)
		require.NoError(t, cpconfig.UpdateModules(dp.Instance(), []*layout.CpModule{acl}, cpconfig.WithDelivery(dp.Deliver)))
	}
	setACL(aclshm.ActionAllow)
	nativePipeline(t, dp, cpconfig.ChainModuleConfig{Type: "unrdup", Name: "reverse"}, cpconfig.ChainModuleConfig{Type: "acl", Name: "filter"})
	request, message := reverseICMPFrames(t, netip.MustParseAddr("198.51.100.7"), vip, netip.MustParseAddr("203.0.113.9"), layers.IPProtocolUDP, 53001, 443)
	first, err := dp.Round(0, 0, request)
	require.NoError(t, err)
	require.Len(t, first.Output, 1)
	_, before, err := objectshm.ReadSlot(table.Table.Head.Load(), 0)
	require.NoError(t, err)
	setACL(aclshm.ActionDeny)
	clone := reverseICMPClone(t, message, peer, netip.MustParseAddr("203.0.113.2"))
	blocked, err := dp.Round(0, 0, message, clone)
	require.NoError(t, err)
	require.Empty(t, blocked.Output)
	require.Equal(t, [][]byte{message, message}, blocked.Drop)
	_, after, err := objectshm.ReadSlot(table.Table.Head.Load(), 0)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, [2]uint64{1, uint64(len(request))}, nativeServiceAmounts(t, dp.Instance(), "pins", "incoming"))
	setACL(aclshm.ActionAllow)
	allowed, err := dp.Round(0, 0, message, clone)
	require.NoError(t, err)
	require.Empty(t, allowed.Drop)
	require.Len(t, allowed.Output, 2)
	for _, frame := range allowed.Output {
		require.Equal(t, message[14:], frame[34:])
	}
	require.Equal(t, [2]uint64{3, uint64(len(request) + 2*len(message))}, nativeServiceAmounts(t, dp.Instance(), "pins", "incoming"))
}

// Test_L3B_ReverseRedirect verifies that only the marked original can cross
// a VLAN redirect and a second distributor without losing its destination.
func Test_L3B_ReverseRedirect(t *testing.T) {
	config := nativeWorkerConfig(1)
	config.Modules = append(config.Modules, "mirror", "vlan")
	config.PacketRecircLimit = 9
	dataplane := nativetest.NewDataplane(t, config)
	vip := netip.MustParseAddr("192.0.2.20")
	peer := netip.MustParseAddr("203.0.113.1")
	settings := sessionConfig()
	withPeer := func(projected *unrdupconfig.Service) {
		projected.Peers = []netip.Addr{peer}
	}
	service, table := installReverseService(t, dataplane, settings, vip, layers.IPProtocolUDP, withPeer)
	distributor := cpconfig.ChainModuleConfig{Type: "unrdup", Name: "reverse"}
	nativePipeline(t, dataplane, distributor)
	client := netip.MustParseAddr("198.51.100.7")
	router := netip.MustParseAddr("203.0.113.9")
	request, message := reverseICMPFrames(t, client, vip, router, layers.IPProtocolUDP, 53001, 443)
	first, err := dataplane.Round(0, 0, request)
	require.NoError(t, err)
	require.Len(t, first.Output, 1)
	require.NoError(t, service.UpdateRing([]uint32{1}))

	owner := dataplane.AttachAgent(t, "redirect", 32<<20)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	vlans := filter.VlanRanges{{To: 4095}}
	hop, err := forwardshm.NewConfig(owner, "hop", []forwardshm.ForwardRule{
		{VlanRanges: vlans, Target: "tag", Mode: forwardshm.ModeOut},
	})
	require.NoError(t, err)
	mirror, err := mirrorshm.NewConfig(owner, "copy", []mirrorshm.MirrorRule{
		{VlanRanges: vlans, Target: "tag", Mode: mirrorshm.ModeOut},
	})
	require.NoError(t, err)
	other, err := moduleshm.NewConfig(owner, "other", []moduleshm.DestinationFilterRule{
		{VirtualService: "pins", VIP: vip, Protocol: uint8(layers.IPProtocolUDP), Port: new(uint32(443))},
	})
	require.NoError(t, err)
	vlan, err := vlanshm.NewConfig(owner, "tag", new(uint16(7)), nil)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{hop, mirror, other, vlan}, delivery))
	wireDelivery := func(function, target string) {
		t.Helper()
		dataplane.WireChain(t, "deliver", function, []cpconfig.ChainModuleConfig{
			{Type: "vlan", Name: "tag"}, distributor,
			{Type: "l3b", Name: target}, {Type: "forward", Name: "sink"},
		})
	}
	wireDelivery("deliver", "test")
	dataplane.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name:   "tag",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "deliver", Weight: 1}},
	})
	redirect := cpconfig.ChainModuleConfig{Type: "forward", Name: "hop"}
	dataplane.WireChain(t, "test", "distribute", []cpconfig.ChainModuleConfig{distributor, redirect})
	tagged := func(frame []byte) []byte {
		return slices.Concat(frame[:12], []byte{0x81, 0, 0, 7}, frame[12:])
	}

	_, missed := reverseICMPFrames(t, client.Next(), vip, router, layers.IPProtocolUDP, 53001, 443)
	tunnel := tagged(reverseICMPClone(t, missed, netip.MustParseAddr("203.0.113.2"), peer))
	plain, err := dataplane.Round(0, 0, message, missed)
	require.NoError(t, err)
	require.Equal(t, [][]byte{missed}, plain.Drop)
	require.Zero(t, plain.OutstandingMbufs)
	require.Len(t, plain.Output, 2)
	frame, peerFrame := plain.Output[0], plain.Output[1]
	if slices.Equal(frame, tunnel) {
		frame, peerFrame = peerFrame, frame
	}
	require.Equal(t, tunnel, peerFrame)
	require.Len(t, frame, len(message)+24)
	require.Equal(t, settings.RealServers[0].DestinationAddress.AsSlice(), frame[34:38])
	require.Equal(t, message[14:], frame[38:])

	dataplane.WireChain(t, "test", "distribute", []cpconfig.ChainModuleConfig{
		distributor, {Type: "mirror", Name: "copy"}, redirect,
	})
	result, err := dataplane.Round(0, 0, message, missed)
	require.NoError(t, err)
	require.ElementsMatch(t, plain.Output, result.Output)
	require.ElementsMatch(t, [][]byte{missed, tagged(message), tunnel}, result.Drop)
	require.Zero(t, result.OutstandingMbufs)
	requireReverseDrops(t, dataplane, "test", 2, len(tagged(message))+len(tunnel))

	dataplane.WireChain(t, "test", "distribute", []cpconfig.ChainModuleConfig{distributor, redirect})
	_, before, err := objectshm.ReadSlot(table.Table.Head.Load(), 0)
	require.NoError(t, err)
	reject := func(target string, headroom []uint16) {
		t.Helper()
		wireDelivery("reject", target)
		result, err := dataplane.SegmentedRoundWithHeadroom(0, 0, headroom, [][]byte{message})
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{tagged(message)}, result.Drop)
		requireReverseDrops(t, dataplane, target, 1, len(tagged(message)))
		_, after, err := objectshm.ReadSlot(table.Table.Head.Load(), 0)
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
	reject("other", nil)
	reject("test", []uint16{19}) // The VLAN tag displaces the last proof byte.
}

// requireReverseDrops checks that the balancer accounts for each rejected handoff.
func requireReverseDrops(t *testing.T, dataplane *nativetest.Dataplane, target string, packets, size int) {
	t.Helper()
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	balancer := generation.NamedModulePositions("l3b", target)
	require.Len(t, balancer, 1)
	for _, counter := range []string{"acquisition", "drop"} {
		dataplane.RequireModuleCounter(t, balancer[0], counter, uint64(packets), uint64(size))
	}
}

// Test_L3B_ReverseStrippedPeer rejects a peer copy after decap removes its envelope.
func Test_L3B_ReverseStrippedPeer(t *testing.T) {
	cfg := nativeWorkerConfig(1)
	cfg.Modules = append(cfg.Modules, "decap")
	dp := nativetest.NewDataplane(t, cfg)
	vip := netip.MustParseAddr("192.0.2.20")
	peer := netip.MustParseAddr("203.0.113.1")
	_, table := installReverseService(t, dp, sessionConfig(), vip, layers.IPProtocolUDP, func(s *unrdupconfig.Service) { s.Peers = []netip.Addr{peer} })
	owner := dp.AttachAgent(t, "strip", 16<<20)
	strip, err := decapshm.NewConfig(owner, "strip", []netip.Prefix{netip.PrefixFrom(peer, 32)})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dp.Instance(), []*layout.CpModule{strip}, cpconfig.WithDelivery(dp.Deliver)))
	distributor := cpconfig.ChainModuleConfig{Type: "unrdup", Name: "reverse"}
	nativePipeline(t, dp, distributor)
	dp.WireChain(t, "test", "strip", []cpconfig.ChainModuleConfig{distributor, {Type: "decap", Name: "strip"}})
	require.NoError(t, dp.UpdatePipeline(cpconfig.PipelineConfig{Name: "test", Functions: []string{"strip", "test"}}))
	_, message := reverseICMPFrames(t, netip.MustParseAddr("198.51.100.7"), vip, netip.MustParseAddr("203.0.113.9"), layers.IPProtocolUDP, 53001, 443)
	result, err := dp.Round(0, 0, message)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{message, message}, result.Drop)
	require.Zero(t, table.Table.Head.Load().KeyCursor)
	requireReverseDrops(t, dp, "test", 1, len(message))

	dp.WireChain(t, "out", "redistribute", []cpconfig.ChainModuleConfig{distributor})
	require.NoError(t, dp.UpdatePipeline(cpconfig.PipelineConfig{Name: "test", Functions: []string{"test"}}))
	intact, err := dp.Round(0, 0, message)
	require.NoError(t, err)
	tunnel := reverseICMPClone(t, message, netip.MustParseAddr("203.0.113.2"), peer)
	require.Equal(t, [][]byte{tunnel}, intact.Output)
	require.Equal(t, [][]byte{message}, intact.Drop)
}
