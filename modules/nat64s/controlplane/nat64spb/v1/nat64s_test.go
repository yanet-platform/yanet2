package nat64spb_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	nat64spb "github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64spb/v1"
)

// Test_Config_Validate_RefusesTooManyPrefixes verifies that the request
// boundary refuses more prefixes than a config holds, and keeps the
// largest set it holds.
func Test_Config_Validate_RefusesTooManyPrefixes(t *testing.T) {
	prefixes := make([]*commonpb.IPv6Prefix, 0, nat64spb.MaxPrefixes+1)
	for idx := range nat64spb.MaxPrefixes + 1 {
		var address [16]byte
		address[0], address[1], address[2], address[3] = 0x20, 0x01, 0x0d, 0xb8
		address[4] = byte(idx + 1)
		prefix, err := commonpb.NewIPv6PrefixFromPrefix(
			netip.PrefixFrom(netip.AddrFrom16(address), 96),
		)
		require.NoError(t, err)
		prefixes = append(prefixes, prefix)
	}

	atMost := &nat64spb.Config{
		Prefixes: prefixes[:nat64spb.MaxPrefixes],
		Map:      "sessions",
	}
	require.NoError(t, atMost.Validate())

	oneMore := &nat64spb.Config{Prefixes: prefixes, Map: "sessions"}
	require.EqualError(
		t,
		oneMore.Validate(),
		"prefixes: at most 16, got 17",
	)
}
