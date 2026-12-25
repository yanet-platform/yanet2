package acl_test

// Dataset-driven ACL benchmark: classification throughput on a large,
// production-shaped ruleset under flow-diverse traffic.
//
// Unlike the synthetic benchmarks in acl_bench_test.go, this one exercises tables of
// production scale (hundreds of megabytes, chunked value tables, deep
// tries) and sweeps the concurrent-flow working set via the batch size,
// which is what dominates real firewall performance. By default the
// ruleset and the traffic are synthesized deterministically with a
// production-like shape, so the benchmark runs standalone:
//
//	go test -run '^$' -bench 'BenchmarkACLDataset$' -benchtime 1s -count 6 \
//	    ./modules/acl/tests/functional/
//
// Real data can be supplied instead (never committed to the repo):
//
//	ACL_DATASET_RULES=/path/rules.json   ruleset dump {"rules": [...]}
//	ACL_DATASET_PCAP=/path/traffic.pcap  pcap or pcapng traffic sample
//	ACL_DATASET_RULE_COUNT=8192          synthetic ruleset size override
//
// The expensive compile runs once per benchmark family and is shared by
// its sub-benchmarks and -count repetitions. BenchmarkACLDatasetTopo
// replays the same dataset through the production-shaped device
// topology and builds a separate harness, so an unanchored -bench
// pattern selecting both families pays two compiles.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	nativeagent "github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
)

// datasetTransport keeps the single-key transport shape of rule files.
type datasetTransport aclshm.Transport

func (m *datasetTransport) UnmarshalJSON(data []byte) error {
	type icmp struct {
		Types *struct{ Values []uint32 }
	}
	var condition struct {
		TCP    *struct{ Fin, Syn, Rst, Psh, Ack, Urg, Ece, Cwr *bool }
		UDP    *struct{}
		ICMP   *icmp
		ICMPv6 *icmp
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&condition); err != nil {
		return err
	}
	count := 0
	for _, present := range [...]bool{condition.TCP != nil, condition.UDP != nil, condition.ICMP != nil, condition.ICMPv6 != nil} {
		if present {
			count++
		}
	}
	if count != 1 {
		return fmt.Errorf("expected a single transport protocol")
	}
	*m = datasetTransport{}
	switch {
	case condition.TCP != nil:
		m.Protocol = aclshm.TransportTCP
		flags := condition.TCP
		for bit, field := range [...]*bool{flags.Fin, flags.Syn, flags.Rst, flags.Psh, flags.Ack, flags.Urg, flags.Ece, flags.Cwr} {
			if field != nil {
				m.TCPFlags.Mask |= 1 << bit
				if *field {
					m.TCPFlags.Value |= 1 << bit
				}
			}
		}
	case condition.UDP != nil:
		m.Protocol = aclshm.TransportUDP
	default:
		header := condition.ICMP
		m.Protocol = aclshm.TransportICMPv4
		if condition.ICMPv6 != nil {
			header = condition.ICMPv6
			m.Protocol = aclshm.TransportICMPv6
		}
		if header.Types != nil {
			m.ICMPTypes = append([]uint32{}, header.Types.Values...)
		}
	}
	return nil
}

// Test_DatasetTransport_Conditions verifies that benchmark files preserve
// negative TCP flags and the distinction between absent and empty ICMP sets.
func Test_DatasetTransport_Conditions(t *testing.T) {
	var transports []datasetTransport
	err := json.Unmarshal([]byte(`[
		{"tcp":{"syn":true,"ack":false}},{"udp":{}},
		{"icmp":{"types":{"values":[]}}},{"icmpv6":{}}
	]`), &transports)
	require.NoError(t, err)
	require.Equal(t, []datasetTransport{
		{Protocol: aclshm.TransportTCP, TCPFlags: aclshm.TCPFlags{Mask: 0x12, Value: 0x02}},
		{Protocol: aclshm.TransportUDP},
		{Protocol: aclshm.TransportICMPv4, ICMPTypes: []uint32{}},
		{Protocol: aclshm.TransportICMPv6},
	}, transports)
	for _, input := range []string{`{}`, `{"tcp":{},"udp":{}}`, `{"tcp":{"unknown":true}}`} {
		var transport datasetTransport
		require.Error(t, json.Unmarshal([]byte(input), &transport), input)
	}
}

type datasetRange struct {
	From uint16 `json:"from"`
	To   uint16 `json:"to"`
}

// datasetRule mirrors the JSON schema of ruleset dumps accepted by the
// ACL CLI, so real dumps load without conversion.
type datasetRule struct {
	Kind          string   `json:"kind"`
	Sources4      []string `json:"sources4"`
	Sources6      []string `json:"sources6"`
	Destinations4 []string `json:"destinations4"`
	Destinations6 []string `json:"destinations6"`
	Actions       []struct {
		Kind string `json:"kind"`
	} `json:"actions"`
	Counter string `json:"counter"`
	Devices []struct {
		Name string `json:"name"`
	} `json:"devices"`
	Srcs          []string           `json:"srcs"`
	Dsts          []string           `json:"dsts"`
	Transports    []datasetTransport `json:"transports"`
	ProtoRanges   []datasetRange     `json:"proto_ranges"`
	SrcPortRanges []datasetRange     `json:"src_port_ranges"`
	DstPortRanges []datasetRange     `json:"dst_port_ranges"`
	Fragment      struct {
		Kind uint32 `json:"kind"`
	} `json:"fragment"`
}

func datasetActionKind(t testing.TB, kind string) uint32 {
	switch kind {
	case "ACTION_KIND_PASS":
		return uint32(aclshm.ActionAllow)
	case "ACTION_KIND_DENY":
		return uint32(aclshm.ActionDeny)
	case "ACTION_KIND_COUNT":
		return uint32(aclshm.ActionCount)
	case "ACTION_KIND_CHECK_STATE", "ACTION_KIND_CREATE_STATE":
		// Stateful actions are neutralized: the benchmark recycles one
		// packet list across rounds and wires no state backend, so
		// per-round state traffic would only distort the measurement.
		return uint32(aclshm.ActionCount)
	case "ACTION_KIND_LOG":
		return uint32(aclshm.ActionLog)
	default:
		t.Fatalf("unknown action kind %q", kind)
		return 0
	}
}

// datasetNet4 parses a dataset IPv4 network in CIDR, addr/mask, or bare
// address form.
func datasetNet4(t testing.TB, s string) xnetip.Contiguous[xnetip.Network4] {
	network, err := xnetip.ParseNetwork4(s)
	require.NoError(t, err)
	typed, ok := xnetip.ContiguousFrom(network)
	require.True(t, ok, "dataset IPv4 masks must be contiguous: %s", s)
	return typed
}

// datasetNet6 parses a dataset IPv6 network in CIDR, addr/mask, or bare
// address form.
func datasetNet6(t testing.TB, s string) xnetip.BiContiguous {
	network, err := xnetip.ParseNetwork6(s)
	require.NoError(t, err)
	typed, ok := xnetip.BiContiguousFrom6(network)
	require.True(t, ok, "dataset IPv6 masks must be bi-contiguous: %s", s)
	return typed
}

func convertDatasetRule(t testing.TB, raw datasetRule) aclshm.ACLRule {
	rule := aclshm.ACLRule{
		Counter:  raw.Counter,
		Fragment: filter.Fragment(raw.Fragment.Kind),
	}
	switch raw.Kind {
	case "RULE_KIND_L2":
		rule.Kind = aclshm.RuleKindL2
	case "RULE_KIND_L3":
		rule.Kind = aclshm.RuleKindL3
	case "RULE_KIND_L4":
		rule.Kind = aclshm.RuleKindL4
	default:
		t.Fatalf("invalid ACL rule kind %q", raw.Kind)
	}
	for _, action := range raw.Actions {
		rule.Actions = append(
			rule.Actions,
			aclshm.ACLAction{Kind: datasetActionKind(t, action.Kind)},
		)
	}
	for _, device := range raw.Devices {
		rule.Devices = append(
			rule.Devices, filter.Device{Name: device.Name},
		)
	}
	raw.Srcs = append(append(raw.Srcs, raw.Sources4...), raw.Sources6...)
	raw.Dsts = append(append(raw.Dsts, raw.Destinations4...), raw.Destinations6...)
	for _, address := range raw.Srcs {
		if strings.Contains(address, ":") {
			rule.Src6s = append(rule.Src6s, datasetNet6(t, address))
		} else {
			rule.Src4s = append(rule.Src4s, datasetNet4(t, address))
		}
	}
	for _, address := range raw.Dsts {
		if strings.Contains(address, ":") {
			rule.Dst6s = append(rule.Dst6s, datasetNet6(t, address))
		} else {
			rule.Dst4s = append(rule.Dst4s, datasetNet4(t, address))
		}
	}
	for _, transport := range raw.Transports {
		rule.Transports = append(rule.Transports, aclshm.Transport(transport))
	}
	for _, protoRange := range raw.ProtoRanges {
		rule.ProtoRanges = append(
			rule.ProtoRanges,
			filter.ProtoRange{
				From: protoRange.From, To: protoRange.To,
			},
		)
	}
	for _, portRange := range raw.SrcPortRanges {
		rule.SrcPortRanges = append(
			rule.SrcPortRanges,
			filter.PortRange{From: portRange.From, To: portRange.To},
		)
	}
	for _, portRange := range raw.DstPortRanges {
		rule.DstPortRanges = append(
			rule.DstPortRanges,
			filter.PortRange{From: portRange.From, To: portRange.To},
		)
	}
	return rule
}

func loadDatasetRules(t testing.TB, path string) []aclshm.ACLRule {
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc struct {
		Rules []datasetRule `json:"rules"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	rules := make([]aclshm.ACLRule, 0, len(doc.Rules))
	for _, raw := range doc.Rules {
		rules = append(rules, convertDatasetRule(t, raw))
	}
	return rules
}

// randomNet6 derives a nested IPv6 network: a subnet of a random
// supernet with a shape-weighted prefix length.
func randomNet6(r *rand.Rand, supernets []netip.Addr) xnetip.BiContiguous {
	base := supernets[r.IntN(len(supernets))].As16()
	bits := 48
	switch pick := r.IntN(100); {
	case pick < 45:
		bits = 48
	case pick < 75:
		bits = 64
	case pick < 90:
		bits = 56
	case pick < 95:
		bits = 40
	default:
		bits = 128
	}
	addr := base
	for idx := 4; idx < (bits+7)/8; idx++ {
		addr[idx] = byte(r.IntN(256))
	}
	net := xerror.Unwrap(xnetip.ContiguousFromCIDR6(netip.AddrFrom16(addr), bits))
	return xnetip.BiContiguousFromContiguous(net)
}

func randomNet4(r *rand.Rand) xnetip.Contiguous[xnetip.Network4] {
	bits := 16 + r.IntN(17)
	addr := [4]byte{10, byte(r.IntN(256)), byte(r.IntN(256)), byte(r.IntN(256))}
	return xerror.Unwrap(xnetip.ContiguousFromCIDR4(netip.AddrFrom4(addr), bits))
}

// generateDatasetRules synthesizes a deterministic ruleset whose shape
// follows the production profile this benchmark was calibrated against:
// the vast majority are IPv6 rules with port constraints, sources are
// far more diverse than destinations, prefixes nest inside a small set
// of supernets, and a catch-all deny terminates the set.
func generateDatasetRules(count int) []aclshm.ACLRule {
	r := rand.New(rand.NewPCG(42, 0))

	supernets := make([]netip.Addr, 64)
	for idx := range supernets {
		a := [16]byte{0x2a, 0x02, byte(r.IntN(256)), byte(r.IntN(256))}
		supernets[idx] = netip.AddrFrom16(a)
	}

	srcPool := make([]xnetip.BiContiguous, count*35/100+1)
	for idx := range srcPool {
		srcPool[idx] = randomNet6(r, supernets)
	}
	dstPool := make([]xnetip.BiContiguous, count*6/100+1)
	for idx := range dstPool {
		dstPool[idx] = randomNet6(r, supernets)
	}

	popularPorts := []uint16{80, 443, 22, 53, 123, 8080, 3128, 25}

	dstPorts := func() []filter.PortRange {
		switch pick := r.IntN(100); {
		case pick < 55:
			p := popularPorts[r.IntN(len(popularPorts))]
			return []filter.PortRange{{From: p, To: p}}
		case pick < 80:
			p := uint16(1 + r.IntN(65000))
			return []filter.PortRange{{From: p, To: p}}
		default:
			from := uint16(1 + r.IntN(60000))
			return []filter.PortRange{
				{From: from, To: from + uint16(r.IntN(1000))},
			}
		}
	}

	proto := func() []aclshm.Transport {
		if r.IntN(100) < 70 {
			return tcpProto
		}
		return udpProto
	}

	action := func() []aclshm.ACLAction {
		if r.IntN(100) < 70 {
			return []aclshm.ACLAction{{Kind: uint32(aclshm.ActionAllow)}}
		}
		return []aclshm.ACLAction{
			{Kind: uint32(aclshm.ActionCount)},
			{Kind: uint32(aclshm.ActionDeny)},
		}
	}

	// anyPorts is the explicit whole port domain of an unrestricted side:
	// an empty side matches nothing.
	var anyPorts = filter.PortRanges{{From: 0, To: 65535}}

	rules := make([]aclshm.ACLRule, 0, count+1)
	for idx := range count {
		rule := aclshm.ACLRule{
			Kind:       aclshm.RuleKindL4,
			Counter:    fmt.Sprintf("dataset_%d", idx),
			Actions:    action(),
			Transports: proto(),
		}

		// The source port side is unrestricted: the wildcard is
		// spelled explicitly, since an empty set matches nothing and
		// the dataset must keep exercising its matched paths.
		rule.SrcPortRanges = anyPorts

		switch pick := r.IntN(1000); {
		case pick < 2:
			rule.Src4s = []xnetip.Contiguous[xnetip.Network4]{randomNet4(r)}
			rule.Dst4s = []xnetip.Contiguous[xnetip.Network4]{randomNet4(r)}
		case pick < 30:
			rule.Src4s = []xnetip.Contiguous[xnetip.Network4]{randomNet4(r)}
			rule.Dst4s = []xnetip.Contiguous[xnetip.Network4]{randomNet4(r)}
			rule.DstPortRanges = dstPorts()
		case pick < 130:
			rule.Src6s = []xnetip.BiContiguous{
				srcPool[r.IntN(len(srcPool))],
			}
			rule.Dst6s = []xnetip.BiContiguous{
				dstPool[r.IntN(len(dstPool))],
			}
		default:
			for idx := 0; idx < 1+r.IntN(3); idx++ {
				rule.Src6s = append(
					rule.Src6s,
					srcPool[r.IntN(len(srcPool))],
				)
			}
			rule.Dst6s = []xnetip.BiContiguous{
				dstPool[r.IntN(len(dstPool))],
			}
			rule.DstPortRanges = dstPorts()
		}
		rules = append(rules, rule)
	}

	rules = append(rules, aclshm.ACLRule{
		Kind:    aclshm.RuleKindL3,
		Counter: "dataset_catch_all",
		Actions: []aclshm.ACLAction{
			{Kind: uint32(aclshm.ActionCount)},
			{Kind: uint32(aclshm.ActionDeny)},
		},
		Src4s:       []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:       []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:       []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:       []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		ProtoRanges: allProtos,
	})
	return rules
}

func loadDatasetPackets(path string, limit int) ([]gopacket.Packet, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var readPacket func() ([]byte, error)
	if reader, err := pcapgo.NewReader(file); err == nil {
		readPacket = func() ([]byte, error) {
			data, _, err := reader.ReadPacketData()
			return data, err
		}
	} else {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		ng, err := pcapgo.NewNgReader(file, pcapgo.DefaultNgReaderOptions)
		if err != nil {
			return nil, err
		}
		readPacket = func() ([]byte, error) {
			data, _, err := ng.ReadPacketData()
			return data, err
		}
	}

	seen := map[string]bool{}
	packets := make([]gopacket.Packet, 0, limit)
	for len(packets) < limit {
		data, err := readPacket()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		// Shorter than an Ethernet header plus a minimal IP header.
		if len(data) < 34 {
			continue
		}
		copied := make([]byte, len(data))
		copy(copied, data)
		packet := gopacket.NewPacket(
			copied, layers.LayerTypeEthernet, gopacket.Default,
		)
		network := packet.NetworkLayer()
		if network == nil {
			continue
		}
		key := network.NetworkFlow().String()
		if transport := packet.TransportLayer(); transport != nil {
			key += "|" + transport.TransportFlow().String()
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		packets = append(packets, packet)
	}
	if len(packets) == 0 {
		return nil, fmt.Errorf("no usable frames in %s", path)
	}
	return packets, nil
}

// setProtocol stamps the transport protocol into either IP version.
func setProtocol(network gopacket.NetworkLayer, proto layers.IPProtocol) {
	switch header := network.(type) {
	case *layers.IPv4:
		header.Protocol = proto
	case *layers.IPv6:
		header.NextHeader = proto
	}
}

// flowNet is an address and mask pair a flow seed samples host bits
// from, family-neutral on purpose: a seed only reads raw bytes.
type flowNet struct {
	addr netip.Addr
	mask netip.Addr
}

// flowNetFrom4 extracts the address and mask bytes of an IPv4 network.
func flowNetFrom4(network xnetip.Contiguous[xnetip.Network4]) flowNet {
	return flowNet{addr: network.Network().Addr(), mask: network.Network().Mask()}
}

// flowNetFrom6 extracts the address and mask bytes of an IPv6 network.
func flowNetFrom6(network xnetip.BiContiguous) flowNet {
	return flowNet{addr: network.Network().Addr(), mask: network.Network().Mask()}
}

// hostInNet4 is the IPv4 counterpart of hostInNet.
func hostInNet4(network flowNet, hostBits int) net.IP {
	addr := network.addr.As4()
	mask := network.mask.As4()
	pattern := [4]byte{
		0, byte(hostBits >> 16), byte(hostBits >> 8), byte(hostBits),
	}
	out := make(net.IP, 4)
	for idx := range out {
		out[idx] = addr[idx] | (^mask[idx] & pattern[idx])
	}
	return out
}

// hostInNet places index-derived host bits into the free (mask-zero)
// bits of a rule network, producing an address inside the rule's prefix.
func hostInNet(network flowNet, hostBits int) net.IP {
	addr := network.addr.As16()
	mask := network.mask.As16()
	pattern := [16]byte{}
	pattern[12] = byte(hostBits >> 24)
	pattern[13] = byte(hostBits >> 16)
	pattern[14] = byte(hostBits >> 8)
	pattern[15] = byte(hostBits)
	out := make(net.IP, 16)
	for idx := range out {
		out[idx] = addr[idx] | (^mask[idx] & pattern[idx])
	}
	return out
}

// synthesizeDatasetPackets builds flow-diverse IPv6 TCP packets whose
// addresses are sampled from the ruleset's own networks.
//
// This way a batch lands in many distinct classifier classes and table
// cells the way mixed real traffic does. Uniform sampling over rules is
// a worst-case-ish cache workload — real traffic is more skewed.
func synthesizeDatasetPackets(
	tb testing.TB, rules []aclshm.ACLRule, limit int,
) []gopacket.Packet {
	type flowSeed struct {
		src flowNet
		dst flowNet
		// Destination port and protocol picked from the rule when
		// constrained, so rule-specific table regions are exercised.
		dstPort uint16
		udp     bool
		ipv4    bool
	}
	seeds := make([]flowSeed, 0, limit)
	for _, rule := range rules {
		seed := flowSeed{dstPort: 443}
		switch {
		case len(rule.Src6s) > 0 && len(rule.Dst6s) > 0:
			seed.src = flowNetFrom6(rule.Src6s[0])
			seed.dst = flowNetFrom6(rule.Dst6s[0])
		case len(rule.Src4s) > 0 && len(rule.Dst4s) > 0:
			seed.src = flowNetFrom4(rule.Src4s[0])
			seed.dst = flowNetFrom4(rule.Dst4s[0])
			seed.ipv4 = true
		default:
			continue
		}
		if len(rule.DstPortRanges) > 0 {
			seed.dstPort = rule.DstPortRanges[0].From
		}
		if len(rule.Transports) > 0 && rule.Transports[0].Protocol == aclshm.TransportUDP {
			seed.udp = true
		}
		seeds = append(seeds, seed)
	}
	require.NotEmpty(tb, seeds)

	packets := make([]gopacket.Packet, 0, limit)
	for idx := 0; len(packets) < limit; idx++ {
		// Spread samples evenly over the whole seed list even when its
		// length is close to the requested packet count.
		seed := seeds[idx*len(seeds)/limit%len(seeds)]
		eth := layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
			DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
			EthernetType: layers.EthernetTypeIPv6,
		}
		var network gopacket.NetworkLayer
		if seed.ipv4 {
			eth.EthernetType = layers.EthernetTypeIPv4
			network = &layers.IPv4{
				Version:  4,
				TTL:      64,
				Protocol: layers.IPProtocolTCP,
				SrcIP:    hostInNet4(seed.src, idx),
				DstIP:    hostInNet4(seed.dst, idx*7),
			}
		} else {
			network = &layers.IPv6{
				Version:    6,
				HopLimit:   64,
				NextHeader: layers.IPProtocolTCP,
				SrcIP:      hostInNet(seed.src, idx),
				DstIP:      hostInNet(seed.dst, idx*7),
			}
		}
		var transport gopacket.SerializableLayer
		if seed.udp {
			setProtocol(network, layers.IPProtocolUDP)
			udp := &layers.UDP{
				SrcPort: layers.UDPPort(1024 + idx%60000),
				DstPort: layers.UDPPort(seed.dstPort),
			}
			require.NoError(
				tb, udp.SetNetworkLayerForChecksum(network),
			)
			transport = udp
		} else {
			tcp := &layers.TCP{
				SrcPort: layers.TCPPort(1024 + idx%60000),
				DstPort: layers.TCPPort(seed.dstPort),
				ACK:     true,
				Window:  1024,
			}
			require.NoError(
				tb, tcp.SetNetworkLayerForChecksum(network),
			)
			transport = tcp
		}
		packet, err := xpacket.LayersToPacketChecked(
			&eth,
			network.(gopacket.SerializableLayer),
			transport,
		)
		require.NoError(tb, err)
		packets = append(packets, packet)
	}
	return packets
}

// datasetBenchRules resolves the benchmark ruleset and the harness
// memory sizes it needs: a real dump from ACL_DATASET_RULES or the
// synthesized production-shaped set.
func datasetBenchRules(
	b *testing.B,
) ([]aclshm.ACLRule, datasize.ByteSize, datasize.ByteSize, error) {
	if path := os.Getenv("ACL_DATASET_RULES"); path != "" {
		rules := loadDatasetRules(b, path)
		return rules, 24 * datasize.GB, 16 * datasize.GB, nil
	}
	count := 8192
	if v := os.Getenv("ACL_DATASET_RULE_COUNT"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed <= 0 {
			return nil, 0, 0, fmt.Errorf(
				"invalid ACL_DATASET_RULE_COUNT %q", v,
			)
		}
		count = parsed
	}
	return generateDatasetRules(count), 8 * datasize.GB, 6 * datasize.GB, nil
}

// datasetBenchPackets resolves the benchmark traffic: a real capture
// from ACL_DATASET_PCAP or flows synthesized from the ruleset.
func datasetBenchPackets(
	b *testing.B, rules []aclshm.ACLRule,
) ([]gopacket.Packet, error) {
	if path := os.Getenv("ACL_DATASET_PCAP"); path != "" {
		return loadDatasetPackets(path, 4096)
	}
	return synthesizeDatasetPackets(b, rules, 4096), nil
}

// datasetBenchState holds the harness shared by every calibrated
// sub-benchmark in one family, so the expensive compile runs once.
type datasetBenchState struct {
	harness *nativetest.Dataplane
	agent   *nativeagent.Agent
	packets []gopacket.Packet
	device  string
}

// preferredDatasetDevice keeps rules scoped to the most common port matchable.
func preferredDatasetDevice(rules []aclshm.ACLRule) string {
	device := "port0"
	nameHits := map[string]int{}
	for _, rule := range rules {
		for _, ruleDevice := range rule.Devices {
			nameHits[ruleDevice.Name]++
			if nameHits[ruleDevice.Name] > nameHits[device] {
				device = ruleDevice.Name
			}
		}
	}
	return device
}

// datasetBenchSetup compiles once on the parent benchmark so every
// calibration and repetition of its children can use the same publication.
func datasetBenchSetup(b *testing.B, devices []string) *datasetBenchState {
	b.Helper()
	rules, cpMemory, agentMemory, err := datasetBenchRules(b)
	require.NoError(b, err)
	name := "acl-dataset-bench"
	if len(devices) == 0 {
		devices = []string{preferredDatasetDevice(rules)}
	} else {
		name = "acl-dataset-topo"
		assignDatasetTopoDevices(rules)
	}
	packets, err := datasetBenchPackets(b, rules)
	require.NoError(b, err)

	cfg := nativetest.Config{
		CPMemory:    uint64(cpMemory),
		DPMemory:    uint64(64 * datasize.MB),
		Workers:     1,
		Devices:     devices,
		Modules:     []string{"acl", "forward"},
		DeviceTypes: []string{"plain"},
	}
	harness := nativetest.NewDataplane(b, cfg)
	agent := harness.AttachAgent(b, name, uint64(agentMemory))
	backend := newBackend(b, harness, agent)

	handle, err := backend.NewModule("dataset", rules, "", "")
	require.NoError(b, err)
	require.NoError(b, backend.UpdateModule(handle))
	return &datasetBenchState{
		harness: harness,
		agent:   agent,
		packets: packets,
		device:  devices[0],
	}
}

// BenchmarkACLDataset drives flow-diverse traffic through the ACL module
// compiled from a production-shaped (or user-supplied) ruleset.
func BenchmarkACLDataset(b *testing.B) {
	state := datasetBenchSetup(b, nil)
	b.Logf("distinct flows loaded: %d", len(state.packets))

	wireACLPipeline(b, state.harness, state.agent, state.device, "dataset")

	for _, batchSize := range []int{32, 512, 4096} {
		if batchSize > len(state.packets) {
			continue
		}
		b.Run(fmt.Sprintf("batch=%d", batchSize), func(b *testing.B) {
			state.harness.Bench(b, state.packets[:batchSize], nativetest.BenchConfig{})
		})
	}
}

// datasetTopoDevices mirrors the production device topology: every rule
// in the production dumps is device-scoped and traffic reaches ACL
// through per-vlan devices sharing one pipeline, so a single-device run
// leaves most device classes cold and overstates batch locality.
var datasetTopoDevices = []string{
	"lp.kni0.802",
	"lp.kni0.1600",
	"lp.kni0.1619",
	"lp.kni0.1802",
	"lp.kni0.2000",
	"lp.kni0.2600",
	"lp.kni0.2619",
}

// datasetTopoACLDevices lists positions in datasetTopoDevices whose
// input pipeline runs ACL. The .2000 device carries the fwstate path in
// production and bypasses ACL.
var datasetTopoACLDevices = []uint16{0, 1, 2, 3, 5, 6}

// assignDatasetTopoDevices scopes device-less rules to the topology
// devices with a production-like skew.
//
// Production dumps scope every rule explicitly, so real rulesets pass
// through untouched. Synthesized rules carry no device scopes, which
// would collapse the device classifier column to a single class and
// reduce the topology benchmark to batch splitting. The catch-all rule
// spans every rule-bearing device the way per-device catch-alls do in
// production. The remaining replayed devices deliberately stay
// rule-free: in the production dump they carry traffic but no rules,
// so their share of the replay exercises the genuine no-match path.
func assignDatasetTopoDevices(rules []aclshm.ACLRule) {
	ruleBearing := []filter.Device{
		{Name: "lp.kni0.1619"},
		{Name: "lp.kni0.1600"},
		{Name: "lp.kni0.802"},
		{Name: "lp.kni0.2000"},
	}
	for idx := range rules {
		rule := &rules[idx]
		if len(rule.Devices) > 0 {
			continue
		}
		if rule.Counter == "dataset_catch_all" {
			rule.Devices = append(rule.Devices, ruleBearing...)
			continue
		}
		switch pick := idx % 10; {
		case pick < 4:
			rule.Devices = []filter.Device{ruleBearing[0]}
		case pick < 7:
			rule.Devices = []filter.Device{ruleBearing[1]}
		case pick < 8:
			rule.Devices = []filter.Device{ruleBearing[2]}
		case pick < 9:
			rule.Devices = []filter.Device{ruleBearing[3]}
		default:
			rule.Devices = []filter.Device{
				ruleBearing[0], ruleBearing[1],
			}
		}
	}
}

// wireACLTopoPipeline binds the ACL pipeline (with a forward sink) to the
// ACL-facing topology devices and a pass-through pipeline to the rest.
//
// The input entry point is not allowed to transmit directly, so a forward
// sink with per-device ModeOut rules routes allowed packets to their
// ingress device's output stage, which counts as a reschedule.
func wireACLTopoPipeline(tb testing.TB, h *nativetest.Dataplane, agent *nativeagent.Agent, configName string) {
	tb.Helper()

	sinkName := configName + "-sink"
	sinkRules := make([]forwardshm.ForwardRule, 0, len(datasetTopoACLDevices))
	for _, deviceIdx := range datasetTopoACLDevices {
		dev := datasetTopoDevices[deviceIdx]
		sinkRules = append(sinkRules, forwardshm.ForwardRule{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     dev,
			Mode:       forwardshm.ModeOut,
			Counter:    "sink_" + dev,
			Devices:    filter.Devices{{Name: dev}},
		})
	}
	forwardtest.PublishSink(tb, h, agent, sinkName, sinkRules)

	h.WireChain(tb, configName, configName, []cpconfig.ChainModuleConfig{
		{Type: "acl", Name: configName}, {Type: "forward", Name: sinkName},
	})
	require.NoError(tb, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name: "dummy-in",
	}))
	require.NoError(tb, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name: "dummy-out",
	}))

	aclInput := map[uint16]bool{}
	for _, deviceIdx := range datasetTopoACLDevices {
		aclInput[deviceIdx] = true
	}
	devices := make([]cpconfig.DeviceConfig, 0, len(datasetTopoDevices))
	for idx, name := range datasetTopoDevices {
		input := "dummy-in"
		if aclInput[uint16(idx)] {
			input = configName
		}
		devices = append(devices, cpconfig.DeviceConfig{
			Name:   name,
			Input:  []cpconfig.DevicePipelineConfig{{Name: input, Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "dummy-out", Weight: 1}},
		})
	}
	h.UpdatePlainDevices(tb, agent, devices...)
}

// BenchmarkACLDatasetTopo replays the dataset traffic through the
// production-shaped device topology.
//
// Flows spread round-robin across the ACL-facing vlan devices and the
// round dispatch splits every batch into per-device fronts the way the
// production vlan demux does, so per-device rule slices, the device
// classifier column and batch fragmentation all behave as in production.
func BenchmarkACLDatasetTopo(b *testing.B) {
	state := datasetBenchSetup(b, datasetTopoDevices)
	b.Logf("distinct flows loaded: %d", len(state.packets))

	wireACLTopoPipeline(b, state.harness, state.agent, "dataset")

	deviceIDs := make([]uint16, len(state.packets))
	for idx := range deviceIDs {
		deviceIDs[idx] =
			datasetTopoACLDevices[idx%len(datasetTopoACLDevices)]
	}

	for _, batchSize := range []int{32, 512, 4096} {
		if batchSize > len(state.packets) {
			continue
		}
		b.Run(fmt.Sprintf("batch=%d", batchSize), func(b *testing.B) {
			state.harness.Bench(
				b,
				state.packets[:batchSize],
				nativetest.BenchConfig{DeviceIDs: deviceIDs[:batchSize]},
			)
		})
	}
}
