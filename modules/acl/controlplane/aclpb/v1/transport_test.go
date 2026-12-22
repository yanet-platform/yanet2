package aclpb_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

// Test_Rule_ValidateTransports verifies that an IPv6 rule accepts a lone
// wildcard, invalid alternatives identify their position, and L2 rules
// reject transport conditions.
func Test_Rule_ValidateTransports(t *testing.T) {
	ipRule := func(transports ...*aclpb.Transport) *aclpb.Rule {
		return &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L4, Sources4: []*commonpb.IPv4Network{{}}, Transports: transports}
	}
	udp := &aclpb.Transport{Protocol: &aclpb.Transport_Udp{Udp: &aclpb.Udp{}}}
	wildcard := &aclpb.Transport{Protocol: &aclpb.Transport_Any{Any: &aclpb.AnyTransport{}}}
	t.Run("IPv6 rule with only any", func(t *testing.T) {
		rule := &aclpb.Rule{
			Kind: aclpb.RuleKind_RULE_KIND_L4, Sources6: []*commonpb.IPv6Network{{Addr: &commonpb.IPv6Address{}, Mask: &commonpb.IPv6Address{}}},
			Transports: []*aclpb.Transport{wildcard},
		}
		require.NoError(t, rule.Validate())
	})

	invalidProtocol := &aclpb.Transport{Protocol: &aclpb.Transport_IpProtocol{IpProtocol: 256}}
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
		{"nil Go oneof wrapper", ipRule(&aclpb.Transport{Protocol: (*aclpb.Transport_Any)(nil)}), "transports[0]: protocol is required"},
		{"wildcard after UDP", ipRule(udp, wildcard), "transports[1]: any must be the sole alternative"},
		{"invalid protocol after UDP", ipRule(udp, invalidProtocol), "transports[1]: ip_protocol must be in 0..255"},
		{"unknown TCP field", ipRule(unknownTCP), "transports[0]: tcp: unknown transport condition"},
		{"unknown ICMP type field", ipRule(unknownICMP), "transports[0]: icmp: types: unknown transport condition"},
		{
			"L2 rule with a transport",
			&aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L2, Transports: []*aclpb.Transport{udp}},
			"protocol, fragment and port conditions require an l4 rule",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.EqualError(t, tc.rule.Validate(), tc.message)
		})
	}
}

// Test_Transport_IPProtocol verifies that every IP protocol number is valid, including zero.
func Test_Transport_IPProtocol(t *testing.T) {
	for number := range uint32(256) {
		alt := &aclpb.Transport{Protocol: &aclpb.Transport_IpProtocol{IpProtocol: number}}
		require.NoError(t, alt.Validate())
	}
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
