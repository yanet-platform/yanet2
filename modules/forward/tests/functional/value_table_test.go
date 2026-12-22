package forward_test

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
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
)

// The rules of the tables past one block: one a VLAN, each with an IPv6
// source and destination network of its own.
const wideRuleCount = 4096

// wideName is the name of the configuration of the wide rules.
const wideName = "wide"

// wideRule returns the rule of an index, counted under its own name.
func wideRule(idx int) forwardshm.ForwardRule {
	return forwardshm.ForwardRule{
		Target:     "port0",
		Mode:       forwardshm.ModeNone,
		Counter:    wideCounter(idx),
		VlanRanges: filter.VlanRanges{{From: uint16(idx), To: uint16(idx)}},
		Src6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous(fmt.Sprintf("2001:db8:%x::/48", idx))},
		Dst6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous(fmt.Sprintf("2001:db9:%x::/48", idx))},
	}
}

// wideCounter returns the counter name of the rule of an index.
func wideCounter(idx int) string {
	return fmt.Sprintf("rule%d", idx)
}

// wideProbe is a packet tagged with the VLAN of one rule, from a host of
// the source of another and to a host of the destination of a third.
type wideProbe struct {
	Vlan int
	Src  int
	Dst  int
}

// Packet returns the probe as an echo request with a payload of the given
// length.
func (m wideProbe) Packet(t *testing.T, payload int) gopacket.Packet {
	t.Helper()
	eth, _, ip6, _ := fwdEtherLayers()
	eth.EthernetType = layers.EthernetTypeDot1Q
	tag := layers.Dot1Q{VLANIdentifier: uint16(m.Vlan), Type: layers.EthernetTypeIPv6}
	ip6.SrcIP = net.ParseIP(fmt.Sprintf("2001:db8:%x::1", m.Src))
	ip6.DstIP = net.ParseIP(fmt.Sprintf("2001:db9:%x::1", m.Dst))
	icmp6 := layers.ICMPv6{
		TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0),
	}
	icmp6.SetNetworkLayerForChecksum(&ip6)
	echo := layers.ICMPv6Echo{Identifier: 1, SeqNumber: 1}
	return xpacket.LayersToPacket(t, &eth, &tag, &ip6, &icmp6, &echo, gopacket.Payload(make([]byte, payload)))
}

// jointShape is what the test reads of a value table: its dimensions and
// the extents of its cells.
type jointShape struct {
	VDim    uint32
	HDim    uint32
	Extents int
}

// wideJoints returns the shapes of the published configuration's IPv6
// network joint and IPv6 root joint, read while a pin holds them.
func wideJoints(t *testing.T, h *nativetest.Dataplane) (jointShape, jointShape) {
	t.Helper()
	generation, err := h.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	module := generation.LookupModule("forward", wideName)
	require.NotNil(t, module)
	offset := unsafe.Offsetof(layout.ForwardModuleConfig{}.CpModule)
	config := (*layout.ForwardModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
	shape := func(table *layout.ValueTable) jointShape {
		cells := (*shm.VSlice[uint32])(unsafe.Pointer(&table.Values))
		return jointShape{VDim: table.VDim, HDim: table.HDim, Extents: len(cells.ExtentTable())}
	}
	return shape(&config.ClassifierNet6.Joint), shape(&config.FilterIp6.RootJoint)
}

// wideRound is the count of probes the test sends at once. Each probe of
// a round carries a payload of a length of its own, so the bytes a rule
// counts in the round name the probe it matched.
const wideRound = 256

// wideCounters returns the packets and bytes of every rule counter.
func wideCounters(t *testing.T, h *nativetest.Dataplane) map[string][2]uint64 {
	t.Helper()
	path := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   wideName,
		Function:   wideName,
		Chain:      wideName + "_chain",
		ModuleType: "forward",
		ModuleName: wideName,
	}
	counters := map[string][2]uint64{}
	for _, counter := range h.ModuleCounters(t, path, nil) {
		if strings.HasPrefix(counter.Name, "rule") {
			counters[counter.Name] = [2]uint64{counter.Values[0][0], counter.Values[0][1]}
		}
	}
	return counters
}

// Test_Forward_ValueTablesPastOneBlock verifies that the IPv6 joints of
// rules past one block's worth of cells build in several extents, and that
// a packet classifies through them across the whole table.
//
// Each rule takes a VLAN, a source and a destination of its own, so the
// network joint holds a row and a column for each rule, and the root joint
// a row for each VLAN and a column for each network class. Every rule is
// probed, in rounds whose probes differ in length, and each round must
// change the counter of each probed rule by exactly its probe and no other
// counter. So a probe that read the cell of another rule fails, whatever
// row an extent bound crosses. A probe whose source and destination belong
// to different rules matches none.
func Test_Forward_ValueTablesPastOneBlock(t *testing.T) {
	rules := make([]forwardshm.ForwardRule, wideRuleCount)
	for idx := range rules {
		rules[idx] = wideRule(idx)
	}

	h := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(1 * datasize.GB),
		DPMemory:    uint64(fwdDPSize),
		Workers:     1,
		Devices:     []string{"port0"},
		Modules:     []string{"forward"},
		DeviceTypes: []string{"plain"},
	})
	agent := h.AttachAgent(t, wideName, uint64(512*datasize.MB))
	backend := forward.NewBackend(agent, cpconfig.WithDelivery(h.Deliver))
	applyRules(t, backend, wideName, rules)
	forwardtest.WireRedirects(t, h, agent, "port0", "forward", wideName)

	nets, root := wideJoints(t, h)
	for _, joint := range []struct {
		name  string
		shape jointShape
	}{
		{name: "nets", shape: nets},
		{name: "root", shape: root},
	} {
		cells := uint64(joint.shape.VDim) * uint64(joint.shape.HDim) * uint64(unsafe.Sizeof(uint32(0)))
		t.Logf("%s joint: %d by %d cells, %d bytes in %d extents",
			joint.name, joint.shape.VDim, joint.shape.HDim, cells, joint.shape.Extents)
		require.Greater(t, cells, uint64(shmalloc.MaxSize), "the cells of the %s joint", joint.name)
		require.Greater(t, joint.shape.Extents, 1, "the extents of the %s joint", joint.name)
	}

	probes := make([]wideProbe, 0, wideRuleCount+1)
	// matches holds the rule each probe matches, or -1 for none.
	matches := make([]int, 0, wideRuleCount+1)
	for idx := range wideRuleCount {
		probes = append(probes, wideProbe{Vlan: idx, Src: idx, Dst: idx})
		matches = append(matches, idx)
	}
	// The last VLAN and source with the first destination: a cell off the
	// diagonal of the network joint.
	probes = append(probes, wideProbe{Vlan: wideRuleCount - 1, Src: wideRuleCount - 1, Dst: 0})
	matches = append(matches, -1)

	counters := wideCounters(t, h)
	for first := 0; first < len(probes); first += wideRound {
		last := min(first+wideRound, len(probes))
		packets := make([]gopacket.Packet, 0, last-first)
		want := map[string][2]uint64{}
		for idx := first; idx < last; idx++ {
			packet := probes[idx].Packet(t, idx-first)
			packets = append(packets, packet)
			if matches[idx] >= 0 {
				want[wideCounter(matches[idx])] = [2]uint64{1, uint64(len(packet.Data()))}
			}
		}
		result, err := h.HandlePackets(packets...)
		require.NoError(t, err)
		require.Len(t, result.Output, len(packets), "every probe goes on through the chain")
		require.Empty(t, result.Drop)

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
