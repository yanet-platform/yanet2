package l3bpb

import (
	"encoding/binary"
	"errors"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
)

// CanonicalContent encodes validated F22 values, not their protobuf spelling.
// Lists are length-prefixed and retain every authored position.
func (m *PolicyBinding) CanonicalContent() ([]byte, error) {
	switch p := m.GetPolicy().(type) {
	case *PolicyBinding_Rules:
		if p == nil {
			return nil, errors.New("missing rules")
		}
	case *PolicyBinding_DenyAll:
		if p == nil || p.DenyAll == nil || len(p.DenyAll.ProtoReflect().GetUnknown()) != 0 {
			return nil, errors.New("invalid explicit empty")
		}
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if m.GetDenyAll() != nil {
		return []byte{1, 0}, nil
	}
	b := []byte{1, 1}
	put := func(v uint64) { b = binary.AppendUvarint(b, v) }
	size := func(n int) { put(uint64(n)) }
	rules := m.GetRules().GetRules()
	size(len(rules))
	for _, r := range rules {
		size(len(r.Counter))
		b = append(b, r.Counter...)
		size(len(r.Actions))
		for _, a := range r.Actions {
			put(uint64(a.Kind))
		}
		for _, list := range [][]*commonpb.IPv4Network{r.Sources4, r.Destinations4} {
			size(len(list))
			for _, n := range list {
				mask := n.Mask.Addr
				put(uint64(n.Addr.Addr & mask))
				put(uint64(mask))
			}
		}
		for _, list := range [][]*commonpb.IPv6Network{r.Sources6, r.Destinations6} {
			size(len(list))
			for _, n := range list {
				put(n.Addr.Hi & n.Mask.Hi)
				put(n.Addr.Lo & n.Mask.Lo)
				put(n.Mask.Hi)
				put(n.Mask.Lo)
			}
		}
		size(len(r.ProtoRanges))
		for _, v := range r.ProtoRanges {
			put(uint64(v.From))
			put(uint64(v.To))
		}
		for _, list := range [][]*filterpb.PortRange{r.SrcPortRanges, r.DstPortRanges} {
			size(len(list))
			for _, v := range list {
				put(uint64(v.From))
				put(uint64(v.To))
			}
		}
		put(uint64(r.GetFragment().GetKind()))
	}
	return b, nil
}
