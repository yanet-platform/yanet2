package acl_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

// Embedded ACL callers can bypass request validation.
func TestConvertRules_RejectsMalformedRules(t *testing.T) {
	for name, rule := range map[string]*aclpb.Rule{
		"missing rule":      nil,
		"missing transport": {Transports: []*aclpb.Transport{nil}},
		"missing protocol":  {Transports: []*aclpb.Transport{{}}},
		"nil wrapper":       {Transports: []*aclpb.Transport{{Protocol: (*aclpb.Transport_Tcp)(nil)}}},
		"missing condition": {Transports: []*aclpb.Transport{{Protocol: &aclpb.Transport_Tcp{}}}},
	} {
		t.Run(name, func(t *testing.T) {
			rules, err := acl.ConvertRules([]*aclpb.Rule{rule})
			require.Error(t, err)
			require.Nil(t, rules)
		})
	}
}
