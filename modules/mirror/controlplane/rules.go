package mirror

import (
	"fmt"
	"strings"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	mirrorfb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorfb/v1"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
)

func readRules(request *mirrorfb.UpdateConfigRequest) (RuleSet, error) {
	// Shared vectors can expand into many copies. Count their elements
	// before allocating one backing slice per filter type.
	budget := len(request.Table().Bytes) / flatbuffers.SizeUint32
	var source mirrorfb.Rule
	var devices, vlans, count4, count6 int
	for idx := range request.RulesLength() {
		request.Rules(&source, idx)
		devices += source.DevicesLength()
		vlans += source.VlanRangesLength()
		count4 += source.Sources4Length() + source.Destinations4Length()
		count6 += source.Sources6Length() + source.Destinations6Length()
		if devices+vlans+count4+count6 > budget {
			return RuleSet{}, fmt.Errorf("rules[%d]: expanded vectors exceed the message size", idx)
		}
	}

	reader := ruleReader{
		devices:   make([]filter.Device, devices),
		vlans:     make([]filter.VlanRange, vlans),
		networks4: make([]xnetip.Contiguous[xnetip.Network4], count4),
		networks6: make([]xnetip.BiContiguous, count6),
	}
	rules := make([]mirrorshm.MirrorRule, request.RulesLength())
	for idx := range rules {
		request.Rules(&source, idx)
		if err := reader.Read(&source, &rules[idx]); err != nil {
			return RuleSet{}, fmt.Errorf("rules[%d]: %w", idx, err)
		}
	}

	// Reads echo the accepted bytes. Only the classifier masks host bits.
	return RuleSet{
		Compiled: rules,
		Response: xgrpc.WrapFlatBuffer[mirrorfb.ShowConfigResponse](request.Table().Bytes),
	}, nil
}

type ruleReader struct {
	names     strings.Builder
	devices   []filter.Device
	vlans     []filter.VlanRange
	networks4 []xnetip.Contiguous[xnetip.Network4]
	networks6 []xnetip.BiContiguous
	network4  commonfb.IPv4Network
	network6  commonfb.IPv6Network
}

func take[T any](storage *[]T, count int) []T {
	values := *storage
	*storage = values[count:]
	return values[:count:count]
}

func (m *ruleReader) name(value []byte) string {
	start := m.names.Len()
	m.names.Write(value)
	return m.names.String()[start:]
}

func (m *ruleReader) Read(source *mirrorfb.Rule, rule *mirrorshm.MirrorRule) error {
	var action mirrorfb.Action
	if source.Action(&action) == nil {
		return fmt.Errorf("action is required")
	}
	rule.Target = m.name(action.Target())
	rule.Mode = mirrorshm.MirrorMode(action.Mode())
	rule.Counter = m.name(action.Counter())
	rule.Devices = take(&m.devices, source.DevicesLength())
	for idx := range rule.Devices {
		var device filterfb.Device
		source.Devices(&device, idx)
		rule.Devices[idx].Name = m.name(device.Name())
	}
	rule.VlanRanges = take(&m.vlans, source.VlanRangesLength())
	for idx := range rule.VlanRanges {
		var span filterfb.VlanRange
		source.VlanRanges(&span, idx)
		if span.From() > 4095 || span.To() > 4095 {
			return fmt.Errorf("vlan_ranges[%d]: endpoints must be in 0..4095", idx)
		}
		rule.VlanRanges[idx] = filter.VlanRange{From: uint16(span.From()), To: uint16(span.To())}
	}
	rule.Src4s = take(&m.networks4, source.Sources4Length())
	rule.Dst4s = take(&m.networks4, source.Destinations4Length())
	rule.Src6s = take(&m.networks6, source.Sources6Length())
	rule.Dst6s = take(&m.networks6, source.Destinations6Length())
	if err := m.ipv4(rule.Src4s, source.Sources4); err != nil {
		return fmt.Errorf("sources4: %w", err)
	}
	if err := m.ipv4(rule.Dst4s, source.Destinations4); err != nil {
		return fmt.Errorf("destinations4: %w", err)
	}
	if err := m.ipv6(rule.Src6s, source.Sources6); err != nil {
		return fmt.Errorf("sources6: %w", err)
	}
	if err := m.ipv6(rule.Dst6s, source.Destinations6); err != nil {
		return fmt.Errorf("destinations6: %w", err)
	}
	return nil
}

func (m *ruleReader) ipv4(
	networks []xnetip.Contiguous[xnetip.Network4], read func(*commonfb.IPv4Network, int) bool,
) error {
	for idx := range networks {
		read(&m.network4, idx)
		block, err := m.network4.ToContiguous()
		if err != nil {
			return fmt.Errorf("network %d: %w", idx, err)
		}
		networks[idx] = block
	}
	return nil
}

func (m *ruleReader) ipv6(networks []xnetip.BiContiguous, read func(*commonfb.IPv6Network, int) bool) error {
	for idx := range networks {
		read(&m.network6, idx)
		block, err := m.network6.ToBiContiguous()
		if err != nil {
			return fmt.Errorf("network %d: %w", idx, err)
		}
		networks[idx] = block
	}
	return nil
}
