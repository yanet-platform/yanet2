package aclsnapshot

import (
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Each ACL vector element occupies at least one 32-bit word on the wire.
// Charge shared elements each time they need separate compiler storage.
type vectorBudget int

// Reserve permits a nil budget when comparing already validated snapshots.
func (m *vectorBudget) Reserve(count int) error {
	if m == nil {
		return nil
	}
	if count > int(*m) {
		return fmt.Errorf("%w: expanded vectors exceed the message size", aclshm.ErrInvalidRule)
	}
	*m -= vectorBudget(count)
	return nil
}

// Decoding checks the ACL constraints before returning working data for the
// compiler.
func (m *Snapshot) decodeRules() ([]aclshm.ACLRule, error) {
	ruleCount := m.root.RulesLength()
	budget := vectorBudget(len(m.root.Table().Bytes) / flatbuffers.SizeUint32)
	var source aclfb.Rule
	var actions, devices, transports, ports, protocols int
	for idx := range ruleCount {
		m.root.Rules(&source, idx)
		actionCount := source.ActionsLength()
		if err := aclshm.CheckActionCount(idx, actionCount); err != nil {
			return nil, err
		}
		deviceCount := source.DevicesLength()
		transportCount := source.TransportsLength()
		portCount := source.SrcPortRangesLength() + source.DstPortRangesLength()
		protocolCount := source.ProtoRangesLength()
		elements := 1 + actionCount + deviceCount + transportCount + portCount + protocolCount
		if err := budget.Reserve(elements); err != nil {
			return nil, fmt.Errorf("rules[%d]: %w", idx, err)
		}
		actions += actionCount
		devices += deviceCount
		transports += transportCount
		ports += portCount
		protocols += protocolCount
	}
	reader := ruleReader{
		budget:    budget,
		networks4: map[flatbuffers.UOffsetT][]xnetip.Contiguous[xnetip.Network4]{},
		networks6: map[flatbuffers.UOffsetT][]xnetip.BiContiguous{},
	}
	rules := make([]aclshm.ACLRule, ruleCount)
	actionStorage := make([]aclshm.ACLAction, actions)
	deviceStorage := make(filter.Devices, devices)
	transportStorage := make([]aclshm.Transport, transports)
	portStorage := make(filter.PortRanges, ports)
	protocolStorage := make(filter.ProtoRanges, protocols)
	for idx := range rules {
		m.root.Rules(&source, idx)
		rule := &rules[idx]
		rule.Actions, actionStorage = split(actionStorage, source.ActionsLength())
		rule.Devices, deviceStorage = split(deviceStorage, source.DevicesLength())
		rule.Transports, transportStorage = split(transportStorage, source.TransportsLength())
		rule.SrcPortRanges, portStorage = split(portStorage, source.SrcPortRangesLength())
		rule.DstPortRanges, portStorage = split(portStorage, source.DstPortRangesLength())
		rule.ProtoRanges, protocolStorage = split(protocolStorage, source.ProtoRangesLength())
		if err := reader.Read(&source, rule); err != nil {
			return nil, fmt.Errorf("rules[%d]: %w", idx, err)
		}
	}
	mapName4, mapName6 := m.MapNames()
	if err := checkConfig(m.Name(), rules, mapName4, mapName6); err != nil {
		return nil, err
	}
	return rules, nil
}

func split[T any](storage []T, count int) ([]T, []T) {
	if count == 0 {
		return nil, storage
	}
	return storage[:count:count], storage[count:]
}

// Keep the generated views in one place. Passing a new view to an indirect
// accessor for every vector would allocate it on the heap each time.
type ruleReader struct {
	budget    vectorBudget
	names     stringArena
	network4  commonfb.IPv4Network
	network6  commonfb.IPv6Network
	port      filterfb.PortRange
	networks4 map[flatbuffers.UOffsetT][]xnetip.Contiguous[xnetip.Network4]
	networks6 map[flatbuffers.UOffsetT][]xnetip.BiContiguous
}

func (m *ruleReader) Read(source *aclfb.Rule, rule *aclshm.ACLRule) error {
	rule.Kind = aclshm.RuleKind(source.Kind())
	counter := source.Counter()
	if len(counter) >= len(layout.Counter{}.Name) {
		return fmt.Errorf("%w: counter name too long", cpconfig.ErrInvalidName)
	}
	rule.Counter = m.names.Store(counter)
	for idx := range rule.Actions {
		var action aclfb.Action
		source.Actions(&action, idx)
		kind := slices.Index(actionKinds[:], action.Kind())
		if kind < 0 {
			return fmt.Errorf("actions[%d]: unknown kind %d", idx, action.Kind())
		}
		rule.Actions[idx].Kind = uint32(kind)
	}
	for idx := range rule.Devices {
		var device filterfb.Device
		source.Devices(&device, idx)
		name := device.Name()
		if len(name) >= len(layout.CpModuleDevice{}.Name) {
			return fmt.Errorf("%w: devices[%d]: name too long", cpconfig.ErrInvalidName, idx)
		}
		rule.Devices[idx].Name = m.names.Store(name)
	}
	var fragment filterfb.Fragment
	if source.Fragment(&fragment) != nil {
		if rule.Kind != aclshm.RuleKindL3 {
			return fmt.Errorf("fragment requires an l3 rule")
		}
		rule.Fragment = filter.Fragment(fragment.Kind())
	}
	for idx := range rule.ProtoRanges {
		var span filterfb.ProtoRange
		source.ProtoRanges(&span, idx)
		if span.From() > span.To() || span.To() > math.MaxUint8 {
			return fmt.Errorf("proto_ranges[%d]: expected an inclusive range in 0..255", idx)
		}
		rule.ProtoRanges[idx] = filter.ProtoRange{From: uint16(span.From()), To: uint16(span.To())}
	}
	var err error
	if rule.Transports, err = readTransports(source, rule.Transports, &m.budget); err != nil {
		return err
	}
	if err = m.readPorts(rule.SrcPortRanges, source.SrcPortRanges); err != nil {
		return fmt.Errorf("src_port_ranges: %w", err)
	}
	if err = m.readPorts(rule.DstPortRanges, source.DstPortRanges); err != nil {
		return fmt.Errorf("dst_port_ranges: %w", err)
	}
	if rule.Src4s, err = m.ipv4(source.Sources4Length(), source.Sources4); err != nil {
		return fmt.Errorf("sources4: %w", err)
	}
	if rule.Dst4s, err = m.ipv4(source.Destinations4Length(), source.Destinations4); err != nil {
		return fmt.Errorf("destinations4: %w", err)
	}
	if rule.Src6s, err = m.ipv6(source.Sources6Length(), source.Sources6); err != nil {
		return fmt.Errorf("sources6: %w", err)
	}
	if rule.Dst6s, err = m.ipv6(source.Destinations6Length(), source.Destinations6); err != nil {
		return fmt.Errorf("destinations6: %w", err)
	}
	return nil
}

func (m *ruleReader) readPorts(ports filter.PortRanges, get func(*filterfb.PortRange, int) bool) error {
	span := &m.port
	for idx := range ports {
		get(span, idx)
		if span.From() > span.To() || span.To() > math.MaxUint16 {
			return fmt.Errorf("range %d: expected an inclusive range in 0..65535", idx)
		}
		ports[idx] = filter.PortRange{From: uint16(span.From()), To: uint16(span.To())}
	}
	return nil
}

func (m *ruleReader) ipv4(count int, get func(*commonfb.IPv4Network, int) bool) ([]xnetip.Contiguous[xnetip.Network4], error) {
	if count == 0 {
		return nil, nil
	}
	source := &m.network4
	get(source, 0)
	start := source.Table().Pos
	if networks, ok := m.networks4[start]; ok {
		return networks, nil
	}
	if err := m.budget.Reserve(count); err != nil {
		return nil, err
	}
	networks := make([]xnetip.Contiguous[xnetip.Network4], count)
	var address, mask commonfb.IPv4Address
	for idx := range networks {
		get(source, idx)
		network, err := xnetip.Network4From(ipv4Address(source.Addr(&address)), ipv4Address(source.Mask(&mask)))
		if err != nil {
			return nil, fmt.Errorf("network %d: %w", idx, err)
		}
		block, ok := xnetip.ContiguousFrom(network)
		if !ok {
			return nil, fmt.Errorf("network %d: mask must be contiguous", idx)
		}
		networks[idx] = block
	}
	m.networks4[start] = networks
	return networks, nil
}

func ipv4Address(address *commonfb.IPv4Address) netip.Addr {
	var data [4]byte
	binary.BigEndian.PutUint32(data[:], address.Addr())
	return netip.AddrFrom4(data)
}

func (m *ruleReader) ipv6(count int, get func(*commonfb.IPv6Network, int) bool) ([]xnetip.BiContiguous, error) {
	if count == 0 {
		return nil, nil
	}
	source := &m.network6
	get(source, 0)
	start := source.Table().Pos
	if networks, ok := m.networks6[start]; ok {
		return networks, nil
	}
	if err := m.budget.Reserve(count); err != nil {
		return nil, err
	}
	networks := make([]xnetip.BiContiguous, count)
	var address, mask commonfb.IPv6Address
	for idx := range networks {
		get(source, idx)
		block, err := xnetip.BiContiguousFrom(ipv6Address(source.Addr(&address)), ipv6Address(source.Mask(&mask)))
		if err != nil {
			return nil, fmt.Errorf("network %d: %w", idx, err)
		}
		networks[idx] = block
	}
	m.networks6[start] = networks
	return networks, nil
}

func ipv6Address(address *commonfb.IPv6Address) netip.Addr {
	var data [16]byte
	binary.BigEndian.PutUint64(data[:], address.Hi())
	binary.BigEndian.PutUint64(data[8:], address.Lo())
	return netip.AddrFrom16(data)
}
