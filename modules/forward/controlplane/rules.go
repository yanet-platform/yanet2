package forward

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// readRules produces the compiler input and the read snapshot together.
// Only the compiler clears host bits. Both see the same effective counters.
func readRules(request *forwardfb.UpdateConfigRequest) (RuleSet, error) {
	// Each vector element occupies at least one word. Bound the expanded
	// size before allocating storage for repeated references.
	budget := len(request.Table().Bytes) / flatbuffers.SizeUint32
	var source forwardfb.Rule
	var devices, maxDevices, vlans, count4, count6 int
	for idx := range request.RulesLength() {
		request.Rules(&source, idx)
		devices += source.DevicesLength()
		maxDevices = max(maxDevices, source.DevicesLength())
		vlans += source.VlanRangesLength()
		count4 += source.Sources4Length() + source.Destinations4Length()
		count6 += source.Sources6Length() + source.Destinations6Length()
		if devices+vlans+count4+count6 > budget {
			return RuleSet{}, fmt.Errorf("rules[%d]: expanded vectors exceed the message size", idx)
		}
	}

	builder := flatbuffers.NewBuilder(len(request.Table().Bytes) + 16*request.RulesLength())
	reader := ruleReader{
		builder:       builder,
		devices:       make(filter.Devices, devices),
		deviceOffsets: make([]flatbuffers.UOffsetT, maxDevices),
		vlans:         make(filter.VlanRanges, vlans),
		networks4:     make([]xnetip.Contiguous[xnetip.Network4], count4),
		networks6:     make([]xnetip.BiContiguous, count6),
	}
	rules := make([]forwardshm.ForwardRule, request.RulesLength())
	offsets := make([]flatbuffers.UOffsetT, len(rules))
	for idx := range rules {
		request.Rules(&source, idx)
		offset, err := reader.Read(&source, &rules[idx])
		if err != nil {
			return RuleSet{}, fmt.Errorf("rules[%d]: %w", idx, err)
		}
		offsets[idx] = offset
	}
	name := builder.CreateByteString(request.Name())
	vector := builder.CreateVectorOfTables(offsets)
	forwardfb.ShowConfigResponseStart(builder)
	forwardfb.ShowConfigResponseAddName(builder, name)
	forwardfb.ShowConfigResponseAddRules(builder, vector)
	builder.Finish(forwardfb.ShowConfigResponseEnd(builder))
	return RuleSet{Compiled: rules, Response: xgrpc.TakeFlatBuffer[forwardfb.ShowConfigResponse](builder)}, nil
}

// One allocation per vector type serves the whole document. Views passed to
// indirect accessors also live here so each rule can reuse them.
type ruleReader struct {
	builder       *flatbuffers.Builder
	names         strings.Builder
	devices       []filter.Device
	deviceOffsets []flatbuffers.UOffsetT
	vlans         []filter.VlanRange
	networks4     []xnetip.Contiguous[xnetip.Network4]
	networks6     []xnetip.BiContiguous
	network4      commonfb.IPv4Network
	network6      commonfb.IPv6Network
}

func take[T any](storage *[]T, count int) []T {
	values := *storage
	*storage = values[count:]
	return values[:count:count]
}

func (m *ruleReader) name(prefix string, value []byte) string {
	start := m.names.Len()
	m.names.WriteString(prefix)
	m.names.Write(value)
	return m.names.String()[start:]
}

func (m *ruleReader) Read(source *forwardfb.Rule, rule *forwardshm.ForwardRule) (flatbuffers.UOffsetT, error) {
	var action forwardfb.Action
	if source.Action(&action) == nil {
		return 0, fmt.Errorf("action is required")
	}
	rule.Target = m.name("", action.Target())
	rule.Mode = forwardshm.ForwardMode(action.Mode())
	if counter := action.Counter(); len(counter) == 0 {
		rule.Counter = m.name("to_", action.Target())
	} else {
		rule.Counter = m.name("", counter)
	}
	builder := m.builder
	actionOffset := (&forwardfb.ActionT{Target: rule.Target, Mode: action.Mode(), Counter: rule.Counter}).Pack(builder)

	rule.Devices = take(&m.devices, source.DevicesLength())
	var devices flatbuffers.UOffsetT
	if len(rule.Devices) != 0 {
		offsets := m.deviceOffsets[:len(rule.Devices)]
		for idx := range rule.Devices {
			var device filterfb.Device
			source.Devices(&device, idx)
			name := m.name("", device.Name())
			rule.Devices[idx].Name = name
			offsets[idx] = (&filterfb.DeviceT{Name: name}).Pack(builder)
		}
		devices = builder.CreateVectorOfTables(offsets)
	}

	rule.VlanRanges = take(&m.vlans, source.VlanRangesLength())
	var vlans flatbuffers.UOffsetT
	if len(rule.VlanRanges) != 0 {
		forwardfb.RuleStartVlanRangesVector(builder, len(rule.VlanRanges))
		for idx := range slices.Backward(rule.VlanRanges) {
			var span filterfb.VlanRange
			source.VlanRanges(&span, idx)
			if span.From() > 4095 || span.To() > 4095 {
				return 0, fmt.Errorf("vlan_ranges[%d]: endpoints must be in 0..4095", idx)
			}
			rule.VlanRanges[idx] = filter.VlanRange{From: uint16(span.From()), To: uint16(span.To())}
			filterfb.CreateVlanRange(builder, span.From(), span.To())
		}
		vlans = builder.EndVector(len(rule.VlanRanges))
	}

	rule.Src4s = take(&m.networks4, source.Sources4Length())
	rule.Dst4s = take(&m.networks4, source.Destinations4Length())
	rule.Src6s = take(&m.networks6, source.Sources6Length())
	rule.Dst6s = take(&m.networks6, source.Destinations6Length())
	source4, err := m.ipv4(rule.Src4s, source.Sources4)
	if err != nil {
		return 0, fmt.Errorf("sources4: %w", err)
	}
	destination4, err := m.ipv4(rule.Dst4s, source.Destinations4)
	if err != nil {
		return 0, fmt.Errorf("destinations4: %w", err)
	}
	source6, err := m.ipv6(rule.Src6s, source.Sources6)
	if err != nil {
		return 0, fmt.Errorf("sources6: %w", err)
	}
	destination6, err := m.ipv6(rule.Dst6s, source.Destinations6)
	if err != nil {
		return 0, fmt.Errorf("destinations6: %w", err)
	}
	forwardfb.RuleStart(builder)
	forwardfb.RuleAddAction(builder, actionOffset)
	forwardfb.RuleAddDevices(builder, devices)
	forwardfb.RuleAddVlanRanges(builder, vlans)
	forwardfb.RuleAddSources4(builder, source4)
	forwardfb.RuleAddSources6(builder, source6)
	forwardfb.RuleAddDestinations4(builder, destination4)
	forwardfb.RuleAddDestinations6(builder, destination6)
	return forwardfb.RuleEnd(builder), nil
}

func (m *ruleReader) ipv4(
	networks []xnetip.Contiguous[xnetip.Network4], read func(*commonfb.IPv4Network, int) bool,
) (flatbuffers.UOffsetT, error) {
	if len(networks) == 0 {
		return 0, nil
	}
	forwardfb.RuleStartSources4Vector(m.builder, len(networks))
	for idx := range slices.Backward(networks) {
		read(&m.network4, idx)
		var address, mask commonfb.IPv4Address
		m.network4.Addr(&address)
		m.network4.Mask(&mask)
		network, err := xnetip.Network4From(address4(address.Addr()), address4(mask.Addr()))
		if err != nil {
			return 0, fmt.Errorf("network %d: %w", idx, err)
		}
		block, ok := xnetip.ContiguousFrom(network)
		if !ok {
			return 0, fmt.Errorf("network %d: mask must be contiguous", idx)
		}
		networks[idx] = block
		commonfb.CreateIPv4Network(m.builder, address.Addr(), mask.Addr())
	}
	return m.builder.EndVector(len(networks)), nil
}

func address4(value uint32) netip.Addr {
	var data [4]byte
	binary.BigEndian.PutUint32(data[:], value)
	return netip.AddrFrom4(data)
}

func (m *ruleReader) ipv6(
	networks []xnetip.BiContiguous, read func(*commonfb.IPv6Network, int) bool,
) (flatbuffers.UOffsetT, error) {
	if len(networks) == 0 {
		return 0, nil
	}
	forwardfb.RuleStartSources6Vector(m.builder, len(networks))
	for idx := range slices.Backward(networks) {
		read(&m.network6, idx)
		var address, mask commonfb.IPv6Address
		m.network6.Addr(&address)
		m.network6.Mask(&mask)
		network, err := xnetip.Network6From(address6(&address), address6(&mask))
		if err != nil {
			return 0, fmt.Errorf("network %d: %w", idx, err)
		}
		block, ok := xnetip.BiContiguousFrom6(network)
		if !ok {
			return 0, fmt.Errorf("network %d: mask must be bi-contiguous", idx)
		}
		networks[idx] = block
		commonfb.CreateIPv6Network(m.builder, address.Hi(), address.Lo(), mask.Hi(), mask.Lo())
	}
	return m.builder.EndVector(len(networks)), nil
}

func address6(value *commonfb.IPv6Address) netip.Addr {
	var data [16]byte
	binary.BigEndian.PutUint64(data[:], value.Hi())
	binary.BigEndian.PutUint64(data[8:], value.Lo())
	return netip.AddrFrom16(data)
}
