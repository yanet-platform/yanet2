package commonfb_test

import (
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
)

// Test_IPNetwork_RoundTrip verifies that both families retain arbitrary masks
// and IPv4-mapped IPv6 addresses keep their original width.
func Test_IPNetwork_RoundTrip(t *testing.T) {
	for _, network := range []string{
		"192.0.2.1/255.0.255.0", "2001:db8:1::/ffff:0:ffff::", "::ffff:192.0.2.1/120",
	} {
		t.Run(network, func(t *testing.T) {
			expected := xnetip.MustParseNetwork(network)
			builder := flatbuffers.NewBuilder(0)
			builder.Finish(commonfb.NewIPNetwork(expected).Pack(builder))
			actual, err := commonfb.GetRootAsIPNetwork(builder.FinishedBytes(), 0).ToNetwork()
			require.NoError(t, err)
			require.Equal(t, expected, actual)
		})
	}
}

// Test_IPNetwork_RequiresOneFamily verifies that an empty or ambiguous
// tunnel network cannot silently select an address family.
func Test_IPNetwork_RequiresOneFamily(t *testing.T) {
	for _, network := range []commonfb.IPNetworkT{
		{},
		{
			V4: commonfb.NewIPv4Network(xnetip.MustParseNetwork4("192.0.2.0/24")),
			V6: commonfb.NewIPv6Network(xnetip.MustParseNetwork6("2001:db8::/32")),
		},
	} {
		builder := flatbuffers.NewBuilder(0)
		builder.Finish(network.Pack(builder))
		_, err := commonfb.GetRootAsIPNetwork(builder.FinishedBytes(), 0).ToNetwork()
		require.Error(t, err)
	}
}
