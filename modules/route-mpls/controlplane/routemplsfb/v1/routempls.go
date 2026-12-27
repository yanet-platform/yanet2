package routemplsfb

import (
	"errors"
	"fmt"
	"net"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// MaxMPLSLabel is the highest value representable by the 20-bit label.
const MaxMPLSLabel = 1<<20 - 1

func NewShowConfigRequest(name string) *xgrpc.FlatBuffer[ShowConfigRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&ShowConfigRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigRequest](builder)
}

// NewRulesBuilder reserves room per path for an IPv6 prefix, two IPv6
// endpoints, and the rule and nexthop tables. Counters can grow the buffer.
func NewRulesBuilder(count int) *flatbuffers.Builder {
	// Each table starts with a reference to a shared vtable.
	const address = flatbuffers.SizeSOffsetT + flatbuffers.SizeUOffsetT + flatbuffers.SizeUint32 + net.IPv6len
	const prefix = flatbuffers.SizeSOffsetT + commonfb.IPv6PrefixSize
	const nexthop = flatbuffers.SizeSOffsetT + flatbuffers.SizeInt32 + flatbuffers.SizeUint32 +
		3*flatbuffers.SizeUOffsetT + flatbuffers.SizeUint64
	const rule = flatbuffers.SizeSOffsetT + 2*flatbuffers.SizeUOffsetT
	const path = flatbuffers.SizeUOffsetT + rule + prefix + nexthop + 2*address
	return flatbuffers.NewBuilder(count * path)
}

// PutTunnelRule accepts offsets so ECMP paths can share a prefix and
// an operator can use one tunnel source per family across the table.
func PutTunnelRule(
	builder *flatbuffers.Builder,
	prefix, source flatbuffers.UOffsetT,
	destination netip.Addr, label uint32, weight uint64, counter string,
) flatbuffers.UOffsetT {
	address := commonfb.PutIPAddress(builder, destination)
	var name flatbuffers.UOffsetT
	if counter != "" {
		name = builder.CreateString(counter)
	}
	NextHopStart(builder)
	NextHopAddKind(builder, ActionKindACTION_KIND_TUNNEL)
	NextHopAddLabel(builder, label)
	NextHopAddSourceIp(builder, source)
	NextHopAddDestinationIp(builder, address)
	NextHopAddWeight(builder, weight)
	NextHopAddCounter(builder, name)
	nexthop := NextHopEnd(builder)
	RuleStart(builder)
	RuleAddPrefix(builder, prefix)
	RuleAddNexthop(builder, nexthop)
	return RuleEnd(builder)
}

func (m *CreateConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	var rule Rule
	for idx := range m.RulesLength() {
		m.Rules(&rule, idx)
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("rules[%d]: %w", idx, err)
		}
	}
	return nil
}

func (m *ShowConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	if m.Ipv4Only() && m.Ipv6Only() {
		return errors.New("ipv4_only and ipv6_only must not both be set")
	}
	return nil
}

func (m *DeleteConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}

func (m *Rule) Validate() error {
	var network commonfb.IPPrefix
	if m.Prefix(&network) == nil {
		return errors.New("prefix is required")
	}
	var nexthop NextHop
	if m.Nexthop(&nexthop) == nil {
		return errors.New("nexthop is required")
	}
	if err := nexthop.Validate(); err != nil {
		return fmt.Errorf("nexthop: %w", err)
	}
	return nil
}

func (m *NextHop) Validate() error {
	if label := m.Label(); label > MaxMPLSLabel {
		return fmt.Errorf("label %d must be in range 0..%d", label, MaxMPLSLabel)
	}
	if counter := m.Counter(); len(counter) != 0 {
		return commonfb.ValidateTargetName("counter", counter, commonfb.MaxCounterNameLen)
	}
	return nil
}

// TunnelEndpoints decodes the addresses used in the outer IP header.
func (m *NextHop) TunnelEndpoints() (netip.Addr, netip.Addr, error) {
	var address commonfb.IPAddress
	source, err := m.SourceIp(&address).ToAddr()
	if err != nil {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("source_ip: %w", err)
	}
	destination, err := m.DestinationIp(&address).ToAddr()
	if err != nil {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("destination_ip: %w", err)
	}
	if source.BitLen() != destination.BitLen() {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf(
			"source_ip %s and destination_ip %s belong to different address families", source, destination,
		)
	}
	return source, destination, nil
}
