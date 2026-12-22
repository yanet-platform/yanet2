package acl_test

import (
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// TestACLModuleConfig_RepeatedCompileReturnsAgentCapacity verifies that every
// unpublished backend handle returns its full allocation, including the first.
func TestACLModuleConfig_RepeatedCompileReturnsAgentCapacity(t *testing.T) {
	allPorts := filter.PortRanges{{From: 0, To: 65535}}
	any4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	any6 := []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	baseRule := aclshm.ACLRule{
		Kind:          aclshm.RuleKindL4,
		VlanRanges:    filter.VlanRanges{{To: 4095}},
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Devices:       filter.Devices{{Name: "port0"}},
		SrcPortRanges: allPorts,
		DstPortRanges: allPorts,
		ProtoRanges:   filter.ProtoRanges{filter.NewProtoRange(uint8(layers.IPProtocolTCP), filter.AnySubtype())},
	}
	rule4, rule6 := baseRule, baseRule
	rule4.Src4s, rule4.Dst4s, rule4.Fragment = any4, any4, filter.FragmentAny
	rule6.Src6s, rule6.Dst6s = any6, any6
	cases := []struct {
		name  string
		rules []aclshm.ACLRule
	}{
		{"empty ruleset", nil},
		{"ipv4-only ruleset", []aclshm.ACLRule{rule4}},
		{"ipv6-only ruleset", []aclshm.ACLRule{rule6}},
		{"dual-family ruleset", []aclshm.ACLRule{rule4, rule6}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := nativetest.NewModuleAgent("acl", 8<<20)
			backend := acl.NewBackend(owner)
			baseline := owner.FreeSize()
			for range 4 {
				handle, err := backend.NewModule("capacity", tc.rules, "", "")
				require.NoError(t, err)
				require.NoError(t, handle.Free())
				require.Equal(t, baseline, owner.FreeSize())
			}
		})
	}
}
