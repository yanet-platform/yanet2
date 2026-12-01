package l3bpb_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_ServicePolicy_NativeRules verifies that both writes admit only the Service ACL subset.
func Test_ServicePolicy_NativeRules(t *testing.T) {
	cases := []struct {
		name   string
		change func(rules *l3bpb.NativeRules)
		want   string
	}{
		{name: "paired explicit zero IPv4 and contiguous IPv6, ordered actions and port zero"},
		{"state action after terminal action", func(rules *l3bpb.NativeRules) {
			rule := rules.Rules[0]
			rule.Actions = append(rule.Actions, &aclpb.Action{Kind: aclpb.ActionKind_ACTION_KIND_CREATE_STATE})
		}, "actions[2]"},
		{"null native action", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].Actions[0] = nil
		}, "actions[0]: message is required"},
		{"unknown nested field", func(rules *l3bpb.NativeRules) {
			mask := rules.Rules[0].GetSources6()[0].GetMask()
			mask.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
		}, "sources6[0]: mask: message carries unknown fields"},
		{"empty counter", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].Counter = ""
		}, "counter must be nonempty UTF-8"},
		{"duplicate counter", func(rules *l3bpb.NativeRules) {
			rules.Rules = append(rules.Rules, &aclpb.Rule{Counter: rules.Rules[0].GetCounter()})
		}, "counter duplicates"},
		{"device", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].Devices = []*filterpb.Device{{Name: "device"}}
		}, "devices and vlan_ranges must be empty"},
		{"VLAN", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].VlanRanges = []*filterpb.VlanRange{{}}
		}, "devices and vlan_ranges must be empty"},
		{"unpaired family", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].Destinations6 = nil
		}, "paired within each network family"},
		{"empty families with nonempty port predicate", func(rules *l3bpb.NativeRules) {
			rules.Rules[0] = &aclpb.Rule{Counter: "port-only", SrcPortRanges: []*filterpb.PortRange{{}}}
		}, "must be unconditional"},
		{"unconditional rule with no actions", func(rules *l3bpb.NativeRules) {
			rules.Rules[0] = &aclpb.Rule{Counter: "catch-all"}
		}, ""},
		{"protocol range reversed", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].ProtoRanges = []*filterpb.ProtoRange{{From: 12, To: 1}}
		}, "proto_ranges[0]"},
		{"protocol range above 255", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].ProtoRanges = []*filterpb.ProtoRange{{To: 256}}
		}, "ordered 0..255"},
		{"port range too large", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].DstPortRanges = []*filterpb.PortRange{{To: 65536}}
		}, "dst_port_ranges[0]"},
		{"unknown fragment", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].Fragment = &filterpb.Fragment{Kind: 3}
		}, "fragment kind"},
		{"missing nested address", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].Sources4[0].Addr = nil
		}, "IPv4 network requires addr and mask"},
		{"holey IPv4 mask", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].Sources4[0].Mask.Addr = 0xff00ff00
		}, "IPv4 mask must be a contiguous prefix"},
		{"holey IPv6 mask", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].Sources6[0].Mask.Lo = 0xffff0000ffff0000
		}, "IPv6 mask must be a contiguous 128-bit prefix"},
		{"IPv6 mask hole across halves", func(rules *l3bpb.NativeRules) {
			rules.Rules[0].Sources6[0].Mask.Hi = 0xffffffff00000000
		}, "IPv6 mask must be a contiguous 128-bit prefix"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			network4 := &commonpb.IPv4Network{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}
			network6 := &commonpb.IPv6Network{
				Addr: &commonpb.IPv6Address{Hi: 0x20010db800000001, Lo: 7},
				Mask: &commonpb.IPv6Address{Hi: 0xffffffffffffffff, Lo: 0xffff000000000000},
			}
			rules := &l3bpb.NativeRules{Rules: []*aclpb.Rule{{
				Counter:       "service",
				Actions:       []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}, {}},
				Sources4:      []*commonpb.IPv4Network{network4},
				Destinations4: []*commonpb.IPv4Network{proto.CloneOf(network4)},
				Sources6:      []*commonpb.IPv6Network{network6},
				Destinations6: []*commonpb.IPv6Network{proto.CloneOf(network6)},
				SrcPortRanges: []*filterpb.PortRange{{}},
			}}}
			if tc.change != nil {
				tc.change(rules)
			}
			policy := &l3bpb.PolicyBinding{
				Source: []byte("source"), Key: []byte("key"), Revision: []byte("revision"),
				Policy: &l3bpb.PolicyBinding_Rules{Rules: rules},
			}
			create := &l3bpb.CreateServiceRequest{Name: "svc", Permit: []byte("permit"), Policy: policy}
			update := &l3bpb.UpdateServiceRequest{Name: "svc", ExpectedToken: testToken(1, 1), Policy: policy}
			if tc.want != "" {
				err := create.Validate()
				require.ErrorContains(t, err, "policy: rules[")
				require.ErrorContains(t, err, tc.want)
				require.ErrorContains(t, update.Validate(), tc.want)
			} else {
				before := proto.CloneOf(policy)
				require.NoError(t, create.Validate())
				require.NoError(t, update.Validate())
				require.True(t, proto.Equal(before, policy), "validation must not rewrite native intent")
			}
		})
	}
}
