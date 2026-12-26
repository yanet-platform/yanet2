package acl_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
)

// Embedded ACL callers can bypass request validation.
func TestConvertRules_RejectsMalformedRules(t *testing.T) {
	for name, rule := range map[string]*aclfb.RuleT{
		"missing rule":      nil,
		"missing transport": {Transports: []*aclfb.TransportT{nil}},
		"missing protocol":  {Transports: []*aclfb.TransportT{{}}},
		"nil wrapper":       {Transports: []*aclfb.TransportT{{Protocol: &aclfb.ProtocolT{Type: aclfb.ProtocolTcp, Value: (*aclfb.TcpT)(nil)}}}},
		"missing condition": {Transports: []*aclfb.TransportT{{Protocol: &aclfb.ProtocolT{Type: aclfb.ProtocolTcp}}}},
	} {
		t.Run(name, func(t *testing.T) {
			rules, err := acl.ConvertRules([]*aclfb.RuleT{rule})
			require.Error(t, err)
			require.Nil(t, rules)
		})
	}
}
