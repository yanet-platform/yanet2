package commonfb_test

import (
	"net/netip"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
)

// Test_IPPrefix_RoundTrip verifies that writing a prefix clears host bits
// and preserves the family, including mapped IPv6 addresses.
func Test_IPPrefix_RoundTrip(t *testing.T) {
	for _, cidr := range []string{"192.0.2.1/24", "2001:db8::1/48", "::ffff:192.0.2.1/120"} {
		t.Run(cidr, func(t *testing.T) {
			prefix := netip.MustParsePrefix(cidr)
			builder := flatbuffers.NewBuilder(0)
			offset, err := commonfb.PutIPPrefix(builder, prefix)
			require.NoError(t, err)
			builder.Finish(offset)
			decoded, err := commonfb.GetRootAsIPPrefix(builder.FinishedBytes(), 0).ToPrefix()
			require.NoError(t, err)
			require.Equal(t, prefix.Masked(), decoded)
		})
	}
}

// Test_IPPrefix_RequiresOneFamily verifies that an empty or ambiguous
// table cannot turn into a default route.
func Test_IPPrefix_RequiresOneFamily(t *testing.T) {
	for _, prefix := range []commonfb.IPPrefixT{
		{},
		{
			V4: &commonfb.IPv4PrefixT{Addr: &commonfb.IPv4AddressT{}},
			V6: &commonfb.IPv6PrefixT{Addr: &commonfb.IPv6AddressT{}},
		},
	} {
		builder := flatbuffers.NewBuilder(0)
		builder.Finish(prefix.Pack(builder))
		_, err := commonfb.GetRootAsIPPrefix(builder.FinishedBytes(), 0).ToPrefix()
		require.Error(t, err)
	}
}
