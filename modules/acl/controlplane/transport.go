package acl

import (
	"google.golang.org/protobuf/proto"

	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

func rulesForShow(rules []*aclpb.Rule) []*aclpb.Rule {
	shown := make([]*aclpb.Rule, len(rules))
	for idx, rule := range rules {
		shown[idx] = ruleForShow(rule)
	}
	return shown
}

// ruleForShow returns an independent copy with the exact legacy ranges
// a client can edit and resubmit.
func ruleForShow(rule *aclpb.Rule) *aclpb.Rule {
	shown := proto.CloneOf(rule)
	if len(rule.GetTransports()) == 0 {
		return shown
	}
	ranges := aclshm.LegacyProtoRanges(rule.Transports)
	shown.Transports = nil
	shown.ProtoRanges = make([]*filterpb.ProtoRange, len(ranges))
	for idx, span := range ranges {
		shown.ProtoRanges[idx] = &filterpb.ProtoRange{From: span.From, To: span.To}
	}
	return shown
}

// equalRule also recognizes a typed rule resubmitted in its ShowConfig form.
func equalRule(left, right *aclpb.Rule) bool {
	if proto.Equal(left, right) {
		return true
	}
	if left == nil || right == nil || left.Counter != right.Counter {
		return false
	}
	if len(left.Transports) == 0 && len(right.Transports) == 0 {
		return false
	}
	if len(left.Transports) != 0 {
		left = ruleForShow(left)
	}
	if len(right.Transports) != 0 {
		right = ruleForShow(right)
	}
	return proto.Equal(left, right)
}
