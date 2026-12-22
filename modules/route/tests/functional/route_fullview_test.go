package route_test

// A full-view FIB: one table of a deterministic synthetic default-free
// zone, about 1.0M IPv4 and 230K IPv6 prefixes nested inside their
// aggregates, and packets to random hosts of random prefixes.
//
//	go test -run '^$' -bench 'BenchmarkRouteFullView' ./modules/route/tests/functional/

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	route "github.com/yanet-platform/yanet2/modules/route/controlplane"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
)

// fullViewShape is the count of prefixes of one length.
type fullViewShape struct {
	bits  int
	count int
}

// fullViewShape4 follows today's IPv4 default-free zone: mostly /24, then
// /22 and /23, with a long tail of shorter aggregates.
var fullViewShape4 = []fullViewShape{
	{8, 12}, {9, 20}, {10, 60}, {11, 150}, {12, 450}, {13, 800}, {14, 1300}, {15, 1800},
	{16, 14000}, {17, 9000}, {18, 15000}, {19, 30000}, {20, 40000}, {21, 48000},
	{22, 120000}, {23, 110000}, {24, 610000},
}

// fullViewShape6 follows today's IPv6 default-free zone: mostly /48, then
// /32 and /44.
var fullViewShape6 = []fullViewShape{
	{20, 150}, {22, 150}, {24, 300}, {28, 900},
	{29, 4000}, {30, 600}, {31, 500}, {32, 30000},
	{33, 3000}, {34, 2000}, {35, 3000}, {36, 6000}, {37, 1000}, {38, 1500}, {39, 1500}, {40, 12000},
	{41, 1000}, {42, 3000}, {43, 1000}, {44, 20000}, {45, 2500}, {46, 4000}, {47, 6000}, {48, 123000},
	{56, 1500}, {64, 1000},
}

// fullViewBlocks6 are the regional registry blocks the IPv6 prefixes
// outside any aggregate come from, each its leading bits and their count.
var fullViewBlocks6 = []struct {
	top  uint64
	bits int
}{
	{0x2001, 16}, {0x240, 12}, {0x260, 12}, {0x280, 12}, {0x2a0, 12}, {0x2c0, 12},
}

// fullViewNexthops is the count of uncounted nexthops the prefixes spread
// over, all on port0.
const fullViewNexthops = 32

// fullViewPrefix is a prefix of up to 64 bits, its address in the upper
// bits of a word.
type fullViewPrefix struct {
	addr uint64
	bits int
}

// fullViewMask returns the word of a prefix length's network bits.
func fullViewMask(bits int) uint64 {
	if bits == 0 {
		return 0
	}
	return ^uint64(0) << (64 - bits)
}

// generateFullView returns the prefixes of a shape in ascending length,
// each nested inside a random shorter one at the nesting percentage and
// otherwise placed by the random root.
func generateFullView(r *rand.Rand, shape []fullViewShape, nested int, root func() uint64) []fullViewPrefix {
	var prefixes []fullViewPrefix
	seen := map[fullViewPrefix]struct{}{}
	for _, group := range shape {
		shorter := len(prefixes)
		mask := fullViewMask(group.bits)
		for added := 0; added < group.count; {
			addr := root()
			if shorter != 0 && r.IntN(100) < nested {
				parent := prefixes[r.IntN(shorter)]
				addr = parent.addr | r.Uint64()&^fullViewMask(parent.bits)
			}
			prefix := fullViewPrefix{addr: addr & mask, bits: group.bits}
			if _, ok := seen[prefix]; ok {
				continue
			}
			seen[prefix] = struct{}{}
			prefixes = append(prefixes, prefix)
			added++
		}
	}
	return prefixes
}

// generateFullView4 returns the IPv4 prefixes, in the upper 32 bits.
func generateFullView4() []fullViewPrefix {
	r := rand.New(rand.NewPCG(4, 4))
	root := func() uint64 {
		for {
			addr := r.Uint64()
			if first := addr >> 56; first != 0 && first != 10 && first != 127 && first < 224 {
				return addr &^ (1<<32 - 1)
			}
		}
	}
	return generateFullView(r, fullViewShape4, 70, root)
}

// generateFullView6 returns the IPv6 prefixes, in the upper 64 bits.
func generateFullView6() []fullViewPrefix {
	r := rand.New(rand.NewPCG(6, 6))
	root := func() uint64 {
		block := fullViewBlocks6[r.IntN(len(fullViewBlocks6))]
		return block.top<<(64-block.bits) | r.Uint64()&^fullViewMask(block.bits)
	}
	return generateFullView(r, fullViewShape6, 85, root)
}

// fullViewAddr4 returns the IPv4 address of the upper bits of a word.
func fullViewAddr4(addr uint64) netip.Addr {
	var bytes [4]byte
	binary.BigEndian.PutUint32(bytes[:], uint32(addr>>32))
	return netip.AddrFrom4(bytes)
}

// fullViewAddr6 returns the IPv6 address of two words.
func fullViewAddr6(hi, lo uint64) netip.Addr {
	var bytes [16]byte
	binary.BigEndian.PutUint64(bytes[:8], hi)
	binary.BigEndian.PutUint64(bytes[8:], lo)
	return netip.AddrFrom16(bytes)
}

// fullViewNexthop returns the uncounted nexthop of an index.
func fullViewNexthop(idx int) *routepb.FIBNexthop {
	return &routepb.FIBNexthop{
		DstMac: commonpb.NewMACAddressEUI48(fullViewDstMAC(idx)),
		SrcMac: commonpb.NewMACAddressEUI48([6]byte{0xca, 0xfe, 0xba, 0xbe, 0x00, byte(idx)}),
		Device: "port0",
	}
}

// fullViewDstMAC returns the destination MAC address of a nexthop's
// index, by which a packet tells the nexthop it leaves through.
func fullViewDstMAC(idx int) [6]byte {
	return [6]byte{0xde, 0xad, 0xbe, 0xef, 0x00, byte(idx)}
}

// fullViewNexthopOf returns the index of the nexthop a prefix takes, by
// the prefix's position among the entries of both families.
func fullViewNexthopOf(entry int) int {
	return (entry * 2654435761) >> 7 % fullViewNexthops
}

// fullViewEntries returns the FIB entries of both families, each prefix
// on a nexthop its position picks, shorter prefixes first so that a
// longer one overwrites the range of its aggregate.
func fullViewEntries(tb testing.TB, v4, v6 []fullViewPrefix) []*routepb.FIBEntry {
	tb.Helper()

	nexthops := make([]*routepb.FIBNexthop, fullViewNexthops)
	for idx := range nexthops {
		nexthops[idx] = fullViewNexthop(idx)
	}
	entries := make([]*routepb.FIBEntry, 0, len(v4)+len(v6))
	add := func(idx int, first, last netip.Addr) {
		ipRange, err := commonpb.NewIPRange(first, last)
		require.NoError(tb, err)
		entries = append(entries, &routepb.FIBEntry{
			Range:    ipRange,
			Nexthops: []*routepb.FIBNexthop{nexthops[fullViewNexthopOf(idx)]},
		})
	}
	for idx, prefix := range v4 {
		last := prefix.addr | ^fullViewMask(prefix.bits)
		add(idx, fullViewAddr4(prefix.addr), fullViewAddr4(last))
	}
	for idx, prefix := range v6 {
		last := prefix.addr | ^fullViewMask(prefix.bits)
		add(len(v4)+idx, fullViewAddr6(prefix.addr, 0), fullViewAddr6(last, ^uint64(0)))
	}
	return entries
}

// fullViewPackets returns UDP packets to random hosts of random prefixes
// of a family.
func fullViewPackets(tb testing.TB, prefixes []fullViewPrefix, ipv6 bool, count int) []gopacket.Packet {
	tb.Helper()

	r := rand.New(rand.NewPCG(uint64(count), 7))
	packets := make([]gopacket.Packet, count)
	for idx := range packets {
		prefix := prefixes[r.IntN(len(prefixes))]
		hi := prefix.addr | r.Uint64()&^fullViewMask(prefix.bits)
		eth := layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
			DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
			EthernetType: layers.EthernetTypeIPv4,
		}
		udp := layers.UDP{SrcPort: layers.UDPPort(1024 + idx%60000), DstPort: 443}
		var network gopacket.SerializableLayer
		if ipv6 {
			eth.EthernetType = layers.EthernetTypeIPv6
			ip6 := &layers.IPv6{
				Version:    6,
				HopLimit:   64,
				NextHeader: layers.IPProtocolUDP,
				SrcIP:      net.ParseIP("2001:db8::1"),
				DstIP:      fullViewAddr6(hi, r.Uint64()).AsSlice(),
			}
			require.NoError(tb, udp.SetNetworkLayerForChecksum(ip6))
			network = ip6
		} else {
			ip4 := &layers.IPv4{
				Version:  4,
				TTL:      64,
				Protocol: layers.IPProtocolUDP,
				SrcIP:    net.IP{10, 0, 0, 1},
				DstIP:    fullViewAddr4(hi).AsSlice(),
			}
			require.NoError(tb, udp.SetNetworkLayerForChecksum(ip4))
			network = ip4
		}
		packet, err := xpacket.LayersToPacketChecked(&eth, network, &udp)
		require.NoError(tb, err)
		packets[idx] = packet
	}
	return packets
}

// fullViewReference is the longest-prefix match of one family's prefixes
// by Go maps, which the FIB's lookups are checked against.
type fullViewReference struct {
	// entries are the positions of the prefixes among the entries of
	// both families.
	entries map[fullViewPrefix]int
	// lengths are the family's prefix lengths, longest first.
	lengths []int
}

// newFullViewReference returns the reference of a family's prefixes,
// whose first entry takes the position first.
func newFullViewReference(prefixes []fullViewPrefix, first int) *fullViewReference {
	reference := &fullViewReference{entries: make(map[fullViewPrefix]int, len(prefixes))}
	for idx, prefix := range prefixes {
		reference.entries[prefix] = first + idx
		if !slices.Contains(reference.lengths, prefix.bits) {
			reference.lengths = append(reference.lengths, prefix.bits)
		}
	}
	slices.Sort(reference.lengths)
	slices.Reverse(reference.lengths)
	return reference
}

// Nexthop returns the index of the nexthop of the longest prefix that
// covers the upper bits of an address, or false when none does.
func (m *fullViewReference) Nexthop(addr uint64) (int, bool) {
	for _, bits := range m.lengths {
		if entry, ok := m.entries[fullViewPrefix{addr: addr & fullViewMask(bits), bits: bits}]; ok {
			return fullViewNexthopOf(entry), true
		}
	}
	return 0, false
}

// fullViewState is the harness of the full-view FIB, the packets of each
// family and the prefixes they go to.
type fullViewState struct {
	harness *nativetest.Dataplane
	v4      []fullViewPrefix
	v6      []fullViewPrefix
	ipv4    []gopacket.Packet
	ipv6    []gopacket.Packet
}

// fullViewPacketCount is the largest batch, whose leading packets make
// the smaller ones.
const fullViewPacketCount = 65536

// fullViewName is the name of the full-view route config.
const fullViewName = "fullview"

// setupFullView builds the harness, publishes the full-view FIB through
// the route service with uncounted nexthops, logs the prefix counts and
// the build time, and wires port0 through the route module.
func setupFullView(tb testing.TB) *fullViewState {
	tb.Helper()

	v4 := generateFullView4()
	v6 := generateFullView6()
	h := nativetest.NewDataplane(tb, nativetest.Config{
		CPMemory:    uint64(1 * datasize.GB),
		DPMemory:    uint64(64 * datasize.MB),
		Workers:     1,
		Devices:     []string{"port0"},
		Modules:     []string{"route"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{fibObjectType},
	})
	agent := h.AttachAgent(tb, fullViewName, uint64(768*datasize.MB))
	backend := route.NewBackend(agent, cpconfig.WithDelivery(h.Deliver))
	service := route.NewRouteService(backend, route.WithNexthopCountersDisabled())

	entries := fullViewEntries(tb, v4, v6)
	start := time.Now()
	_, err := service.UpdateFIB(tb.Context(), &routepb.UpdateFIBRequest{
		ModuleName: fullViewName,
		Entries:    entries,
	})
	require.NoError(tb, err)
	tb.Logf("full view: ipv4 prefixes=%d ipv6 prefixes=%d built in %s", len(v4), len(v6), time.Since(start).Round(time.Millisecond))

	wirePipeline(tb, h, agent, "port0", fullViewName)
	return &fullViewState{
		harness: h,
		v4:      v4,
		v6:      v6,
		ipv4:    fullViewPackets(tb, v4, false, fullViewPacketCount),
		ipv6:    fullViewPackets(tb, v6, true, fullViewPacketCount),
	}
}

// treeShape is how many pages a tree holds and how many extents they lie
// in.
type treeShape struct {
	Pages   uint64
	Extents int
}

// shapeOf returns the shape of a tree's pages.
func shapeOf(pages *layout.ShmVmapDesc) treeShape {
	slice := (*shm.VSlice[layout.LpmPage])(unsafe.Pointer(pages))
	return treeShape{Pages: slice.ElemLen, Extents: len(slice.ExtentTable())}
}

// fullViewTrees returns the shapes of the published table's IPv4 and IPv6
// trees, read while the generation holding them is pinned.
func fullViewTrees(t *testing.T, h *nativetest.Dataplane) (treeShape, treeShape) {
	t.Helper()

	generation, err := h.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	object := generation.LookupObject(fibObjectType, fullViewName)
	require.NotNil(t, object)
	offset := unsafe.Offsetof(layout.RouteFibObject{}.CpObject)
	fib := &(*layout.RouteFibObject)(unsafe.Add(unsafe.Pointer(object), -int(offset))).Fib
	return shapeOf(&fib.LpmV4.Pages), shapeOf(&fib.LpmV6.Pages)
}

// Test_RouteFullView verifies that a full view builds each tree as a slice
// of several extents, and that every packet to a host of it leaves
// through the nexthop of the longest prefix that covers the host.
//
// The IPv6 tree's 187 MiB exceed the largest block of 64 MiB. The IPv4
// tree's 55 MiB fit one, but that block would charge more pages than
// extents of whole pages, so the allocator splits it as well.
func Test_RouteFullView(t *testing.T) {
	state := setupFullView(t)

	tree4, tree6 := fullViewTrees(t, state.harness)
	t.Logf("full view ipv4 tree: %d pages in %d extents", tree4.Pages, tree4.Extents)
	t.Logf("full view ipv6 tree: %d pages in %d extents", tree6.Pages, tree6.Extents)
	require.Greater(t, tree4.Extents, 1, "IPv4 tree extents")
	require.Greater(t, tree6.Extents, 1, "IPv6 tree extents")

	families := []struct {
		name      string
		packets   []gopacket.Packet
		reference *fullViewReference
		key       func(net.IP) uint64
	}{
		{
			name:      "ipv4",
			packets:   state.ipv4,
			reference: newFullViewReference(state.v4, 0),
			key:       func(ip net.IP) uint64 { return uint64(binary.BigEndian.Uint32(ip.To4())) << 32 },
		},
		{
			name:      "ipv6",
			packets:   state.ipv6,
			reference: newFullViewReference(state.v6, len(state.v4)),
			key:       func(ip net.IP) uint64 { return binary.BigEndian.Uint64(ip.To16()) },
		},
	}
	// The packets go in rounds the packet zone holds.
	const round = 4096
	for _, family := range families {
		t.Run(family.name, func(t *testing.T) {
			for first := 0; first < len(family.packets); first += round {
				packets := family.packets[first:min(first+round, len(family.packets))]
				result, err := state.harness.HandlePackets(packets...)
				require.NoError(t, err)
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, len(packets))
				for _, packet := range result.Output {
					nexthop, ok := family.reference.Nexthop(family.key(packet.DstIP))
					require.True(t, ok, "no prefix covers %s", packet.DstIP)
					want := fullViewDstMAC(nexthop)
					require.Equal(t, net.HardwareAddr(want[:]), packet.DstMAC, "packet to %s", packet.DstIP)
				}
			}
		})
	}
}

// BenchmarkRouteFullView times full-view lookups per family at two
// working sets, one RX burst per worker call.
func BenchmarkRouteFullView(b *testing.B) {
	state := setupFullView(b)
	families := []struct {
		name    string
		packets []gopacket.Packet
	}{
		{name: "ipv4", packets: state.ipv4},
		{name: "ipv6", packets: state.ipv6},
	}
	for _, family := range families {
		for _, batch := range []int{4096, fullViewPacketCount} {
			b.Run(fmt.Sprintf("%s/batch=%d", family.name, batch), func(b *testing.B) {
				state.harness.Bench(b, family.packets[:batch], nativetest.BenchConfig{
					BurstSize:    32,
					ResetPayload: true,
				})
			})
		}
	}
}
