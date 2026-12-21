package acl

import (
	"fmt"

	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// toActions converts proto actions into backend ACL actions.
//
// Returns an error if any action carries an unrecognized kind so the caller
// can reject the request rather than silently mapping the action to ALLOW.
func toActions(protoActions []*aclpb.Action) ([]aclshm.ACLAction, error) {
	out := make([]aclshm.ACLAction, len(protoActions))
	for idx, action := range protoActions {
		kind, err := toCACLKind(action)
		if err != nil {
			return nil, fmt.Errorf("action %d: %w", idx, err)
		}

		out[idx].Kind = kind
	}

	return out, nil
}

// toCACLKind maps the proto kind enum to the backend action kind.
func toCACLKind(action *aclpb.Action) (uint32, error) {
	switch action.GetKind() {
	case aclpb.ActionKind_ACTION_KIND_PASS:
		return uint32(aclshm.ActionAllow), nil
	case aclpb.ActionKind_ACTION_KIND_DENY:
		return uint32(aclshm.ActionDeny), nil
	case aclpb.ActionKind_ACTION_KIND_COUNT:
		return uint32(aclshm.ActionCount), nil
	case aclpb.ActionKind_ACTION_KIND_CHECK_STATE:
		return uint32(aclshm.ActionCheckState), nil
	case aclpb.ActionKind_ACTION_KIND_CREATE_STATE:
		return uint32(aclshm.ActionCreateState), nil
	case aclpb.ActionKind_ACTION_KIND_LOG:
		return uint32(aclshm.ActionLog), nil
	default:
		return 0, fmt.Errorf("unknown action kind %d", action.GetKind())
	}
}

// ruleKind maps the proto rule kind enum to the builder kind. An
// unknown number travels on, so the kind validation rejects it
// instead of reading it as the historical inference.
func ruleKind(kind aclpb.RuleKind) aclshm.RuleKind {
	switch kind {
	case aclpb.RuleKind_RULE_KIND_UNSPECIFIED:
		return aclshm.RuleKindUnspecified
	case aclpb.RuleKind_RULE_KIND_L2:
		return aclshm.RuleKindL2
	case aclpb.RuleKind_RULE_KIND_L3:
		return aclshm.RuleKindL3
	case aclpb.RuleKind_RULE_KIND_L4:
		return aclshm.RuleKindL4
	default:
		return aclshm.RuleKind(kind)
	}
}
