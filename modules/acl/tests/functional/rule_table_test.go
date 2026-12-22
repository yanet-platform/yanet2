package acl_test

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// The rules of the rule table past one block: each allows TCP from an IPv4
// network and to a destination port of its own.
const wideRuleCount = 4200

// wideName is the name of the configuration of the wide rules.
const wideName = "wide"

// widePortBase is the destination port of the first wide rule.
const widePortBase = 1024

// wideSource returns the source network of the rule of an index.
func wideSource(idx int) string {
	return fmt.Sprintf("10.%d.%d.0", idx>>8, idx&0xff)
}

// wideRule returns the rule of an index, counted under its own name.
func wideRule(idx int) aclshm.ACLRule {
	port := uint16(widePortBase + idx)
	return aclshm.ACLRule{
		Kind:          aclshm.RuleKindL4,
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: aclshm.ActionAllow}},
		Counter:       wideCounter(idx),
		Devices:       filter.Devices{{Name: "port0"}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(wideSource(idx) + "/255.255.255.0")},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{},
		Dst6s:         []xnetip.BiContiguous{},
		SrcPortRanges: allPorts,
		DstPortRanges: filter.PortRanges{{From: port, To: port}},
		Transports:    tcpProto,
		Fragment:      filter.FragmentAny,
	}
}

// wideCounter returns the counter name of the rule of an index.
func wideCounter(idx int) string {
	return fmt.Sprintf("rule%d", idx)
}

// wideProbe is a TCP packet from a host of the source of one rule to the
// destination port of another.
type wideProbe struct {
	Src  int
	Port int
}

// Packet returns the probe with a payload of the given length.
func (m wideProbe) Packet(t *testing.T, payload int) gopacket.Packet {
	t.Helper()
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP(strings.TrimSuffix(wideSource(m.Src), "0") + "1"),
		DstIP:    net.ParseIP("192.0.2.1"),
	}
	tcp := layers.TCP{SrcPort: 40000, DstPort: layers.TCPPort(widePortBase + m.Port), SYN: true}
	tcp.SetNetworkLayerForChecksum(&ip4)
	return xpacket.LayersToPacket(t, &eth, &ip4, &tcp, gopacket.Payload(make([]byte, payload)))
}

// ruleTableShape is what the test reads of a rule table: the classes its map
// holds, its stored rows, their length and the bytes of each extent of the
// map and the rows after it.
type ruleTableShape struct {
	VDim       uint32
	ClassCount uint32
	HDim       uint32
	Extents    []uint64
}

// wideRuleTables returns the shapes of the published configuration's IPv4
// TCP root joint and TCP vacuous joint, read while a pin holds them.
func wideRuleTables(t *testing.T, h *nativetest.Dataplane) (ruleTableShape, ruleTableShape) {
	t.Helper()
	generation, err := h.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	module := generation.LookupModule("acl", wideName)
	require.NotNil(t, module)
	offset := unsafe.Offsetof(layout.AclModuleConfig{}.CpModule)
	config := (*layout.AclModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
	shape := func(table *layout.RuleTable) ruleTableShape {
		cells := (*shm.VSlice[uint32])(unsafe.Pointer(&table.Cells))
		extentTable := cells.ExtentTable()
		var extents []uint64
		for idx := range extentTable {
			extents = append(extents, uint64(extentTable[idx].Bytes))
		}
		return ruleTableShape{VDim: table.VDim, ClassCount: table.ClassCount, HDim: table.HDim, Extents: extents}
	}
	return shape(&config.FilterIp4Tcp.RootJoint), shape(&config.FilterIp4Tcp.VacJoint)
}

// wideRound is the count of probes the test sends at once. Each probe of
// a round carries a payload of a length of its own, so the bytes a rule
// counts in the round name the probe it matched.
const wideRound = 1024

// wideCounters returns the packets and bytes of every rule counter.
func wideCounters(t *testing.T, h *nativetest.Dataplane) map[string][2]uint64 {
	t.Helper()
	counters := map[string][2]uint64{}
	for _, counter := range h.RuleCounters(t, aclCounterPath("port0", wideName), nil) {
		if strings.HasPrefix(counter.Name, "rule") {
			counters[counter.Name] = [2]uint64{counter.Values[0][0], counter.Values[0][1]}
		}
	}
	return counters
}

// Test_ACL_RuleTablePastOneBlock verifies that the TCP root joint of rules
// past one block's worth of cells builds in several extents, its class map
// crossing the bound of the first, and that a packet classifies through it
// across the whole table.
//
// Each rule takes a source network and a destination port of its own, so
// the joint stores a row for each rule's core class with a column for each
// destination port class. No rule leaves both port sides vacuous, so the
// TCP vacuous joint stays zeroed and unread. Every rule is probed, in
// rounds whose probes differ in length, and each round must change the
// counter of each probed rule by exactly its probe and no other counter.
// So a probe that read the cell of another rule fails, whatever row an
// extent bound crosses. A probe whose source and port belong to different
// rules matches none.
func Test_ACL_RuleTablePastOneBlock(t *testing.T) {
	rules := make([]aclshm.ACLRule, wideRuleCount)
	for idx := range rules {
		rules[idx] = wideRule(idx)
	}

	h, agent, backend := setupACLHarnessSized(t, []string{"port0"}, 1*datasize.GB, 512*datasize.MB)
	applyACLRules(t, backend, wideName, rules)
	wireACLPipeline(t, h, agent, "port0", wideName)

	root, vacuous := wideRuleTables(t, h)
	const cellSize = uint64(unsafe.Sizeof(uint32(0)))
	classMap := uint64(root.VDim) * cellSize
	rows := uint64(root.ClassCount) * uint64(root.HDim) * cellSize
	t.Logf("TCP root joint: a map of %d classes and %d rows of %d cells, %d bytes in %d extents", root.VDim, root.ClassCount, root.HDim, classMap+rows, len(root.Extents))
	require.Greater(t, rows, uint64(shmalloc.MaxSize), "the rows of the TCP root joint")
	require.Greater(t, len(root.Extents), 1, "the extents of the TCP root joint")
	require.Less(t, root.Extents[0], classMap, "the first extent ends inside the class map")
	require.Zero(t, vacuous, "the TCP vacuous joint")

	probes := make([]wideProbe, 0, wideRuleCount+1)
	// matches holds the rule each probe matches, or -1 for none.
	matches := make([]int, 0, wideRuleCount+1)
	for idx := range wideRuleCount {
		probes = append(probes, wideProbe{Src: idx, Port: idx})
		matches = append(matches, idx)
	}
	// The last source with the first port: a cell off the diagonal of the
	// joint.
	probes = append(probes, wideProbe{Src: wideRuleCount - 1, Port: 0})
	matches = append(matches, -1)

	path := aclCounterPath("port0", wideName)
	counters := wideCounters(t, h)
	for first := 0; first < len(probes); first += wideRound {
		last := min(first+wideRound, len(probes))
		packets := make([]gopacket.Packet, 0, last-first)
		want := map[string][2]uint64{}
		misses := 0
		for idx := first; idx < last; idx++ {
			packet := probes[idx].Packet(t, idx-first)
			packets = append(packets, packet)
			if matches[idx] < 0 {
				misses++
				continue
			}
			want[wideCounter(matches[idx])] = [2]uint64{1, uint64(len(packet.Data()))}
		}
		noMatch := nativetest.SingleValueCounters(h.ModuleCounters(t, path, []string{"acl_no_match"}))["acl_no_match"]
		result, err := h.HandlePackets(packets...)
		require.NoError(t, err)
		require.Equal(t, len(packets)-misses, len(result.Output), "the probes going on through the chain")
		require.Equal(t, misses, len(result.Drop), "the probes dropped")
		requireModuleCounterPackets(t, h, path, "acl_no_match", noMatch+uint64(misses))

		got := map[string][2]uint64{}
		after := wideCounters(t, h)
		for name, values := range after {
			delta := [2]uint64{values[0] - counters[name][0], values[1] - counters[name][1]}
			if delta != [2]uint64{} {
				got[name] = delta
			}
		}
		require.Equal(t, want, got, "the counts of the round from probe %d", first)
		counters = after
	}
}
