package aclpb_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

// Test_Rule_ValidateTransports verifies that invalid alternatives identify their position.
func Test_Rule_ValidateTransports(t *testing.T) {
	ipRule := func(transports ...*aclpb.Transport) *aclpb.Rule {
		return &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L4, Sources4: []*commonpb.IPv4Network{{}}, Transports: transports}
	}
	udp := &aclpb.Transport{Protocol: &aclpb.Transport_Udp{Udp: &aclpb.Udp{}}}
	unknownField := []byte{0x78, 0x01} // Field 15, varint value 1.
	tcp := &aclpb.Tcp{}
	tcp.ProtoReflect().SetUnknown(unknownField)
	icmpTypes := &aclpb.IcmpTypes{Values: []uint32{8}}
	icmpTypes.ProtoReflect().SetUnknown(unknownField)
	unknownTCP := &aclpb.Transport{Protocol: &aclpb.Transport_Tcp{Tcp: tcp}}
	unknownICMP := &aclpb.Transport{Protocol: &aclpb.Transport_Icmp{Icmp: &aclpb.Icmp{Types: icmpTypes}}}

	cases := []struct {
		name    string
		rule    *aclpb.Rule
		message string
	}{
		{"missing protocol", ipRule(&aclpb.Transport{}), "transports[0]: protocol is required"},
		{"nil Go oneof wrapper", ipRule(&aclpb.Transport{Protocol: (*aclpb.Transport_Udp)(nil)}), "transports[0]: protocol is required"},
		{"unknown TCP field", ipRule(unknownTCP), "transports[0]: tcp: unknown transport condition"},
		{"unknown ICMP type field", ipRule(unknownICMP), "transports[0]: icmp: types: unknown transport condition"},
		{
			"L2 rule with a transport",
			&aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L2, Transports: []*aclpb.Transport{udp}},
			"transport and port conditions require an l4 rule",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.EqualError(t, tc.rule.Validate(), tc.message)
		})
	}
}

// Test_Rule_IPConditions verifies range boundaries and layer exclusivity.
func Test_Rule_IPConditions(t *testing.T) {
	r := &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L3, Fragment: &filterpb.Fragment{Kind: filterpb.FragmentKind_Frag}}
	for _, span := range []*filterpb.ProtoRange{{From: 0, To: 255}, {From: 6, To: 6}, {From: 255, To: 255}} {
		r.ProtoRanges = []*filterpb.ProtoRange{span}
		require.NoError(t, r.Validate())
	}
	for _, span := range []*filterpb.ProtoRange{nil, {From: 9, To: 8}, {To: 256}} {
		r.ProtoRanges = []*filterpb.ProtoRange{span}
		require.Error(t, r.Validate())
	}
	r.ProtoRanges = nil
	r.Kind = aclpb.RuleKind_RULE_KIND_L4
	require.Error(t, r.Validate())
	r.Kind = aclpb.RuleKind_RULE_KIND_L2
	require.Error(t, r.Validate())
}

// Test_Icmp_Validate verifies that an omitted type filter is valid and a
// supplied filter may be empty but each type must fit in a byte.
func Test_Icmp_Validate(t *testing.T) {
	require.NoError(t, (&aclpb.Icmp{}).Validate())
	require.NoError(t, (&aclpb.Icmp{Types: &aclpb.IcmpTypes{}}).Validate())
	icmp := &aclpb.Icmp{Types: &aclpb.IcmpTypes{Values: []uint32{0, 255}}}
	require.NoError(t, icmp.Validate())
	icmp.Types.Values = append(icmp.Types.Values, 256)
	require.ErrorContains(t, icmp.Validate(), "types.values[2]")
}
