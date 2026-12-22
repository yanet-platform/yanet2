package aclshm

import (
	"fmt"

	"github.com/yanet-platform/yanet2/common/go/filter"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

// RuleKind declares which conditions participate in matching.
type RuleKind = aclpb.RuleKind

const (
	RuleKindUnspecified = aclpb.RuleKind_RULE_KIND_UNSPECIFIED
	RuleKindL2          = aclpb.RuleKind_RULE_KIND_L2
	RuleKindL3          = aclpb.RuleKind_RULE_KIND_L3
	RuleKindL4          = aclpb.RuleKind_RULE_KIND_L4
)

// ValidateKind rejects conditions outside the declared layers.
// Empty sets inside those layers are valid and match nothing.
func (m *ACLRule) ValidateKind() error {
	for idx, span := range m.ProtoRanges {
		if span.From > span.To || span.To > 255 {
			return fmt.Errorf("proto_ranges[%d]: expected an inclusive range in 0..255", idx)
		}
	}
	if m.Fragment > filter.FragmentFrag {
		return fmt.Errorf("unknown fragment kind %d", m.Fragment)
	}
	return m.Kind.ValidateLayers(
		len(m.Src4s)+len(m.Dst4s)+len(m.Src6s)+len(m.Dst6s) != 0,
		len(m.ProtoRanges) != 0 || m.Fragment != filter.FragmentAny,
		len(m.Transports)+len(m.SrcPortRanges)+len(m.DstPortRanges) != 0,
	)
}
