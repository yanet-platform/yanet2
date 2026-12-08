package aclpb_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

// Test_Transport_IPProtocol verifies that every IP protocol number is valid, including zero.
func Test_Transport_IPProtocol(t *testing.T) {
	for number := range uint32(256) {
		alt := &aclpb.Transport{Protocol: &aclpb.Transport_IpProtocol{IpProtocol: number}}
		require.NoError(t, alt.Validate())
	}
}

// Test_Icmp_Validate verifies that an omitted type filter is valid and a
// supplied filter requires at least one type, each within a byte.
func Test_Icmp_Validate(t *testing.T) {
	require.NoError(t, (&aclpb.Icmp{}).Validate())
	require.ErrorContains(t, (&aclpb.Icmp{Types: &aclpb.IcmpTypes{}}).Validate(), "types.values")
	icmp := &aclpb.Icmp{Types: &aclpb.IcmpTypes{Values: []uint32{0, 255}}}
	require.NoError(t, icmp.Validate())
	icmp.Types.Values = append(icmp.Types.Values, 256)
	require.ErrorContains(t, icmp.Validate(), "types.values[2]")
}
