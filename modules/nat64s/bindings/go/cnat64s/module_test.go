package cnat64s_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/nat64s/bindings/go/cnat64s"
	nat64spb "github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64spb/v1"
)

// Test_TimeoutMax_MatchesTheRequestBound verifies that the request
// boundary refuses exactly the timeouts the session state cannot hold.
func Test_TimeoutMax_MatchesTheRequestBound(t *testing.T) {
	require.Equal(t, uint32(nat64spb.MaxTimeout), uint32(cnat64s.TimeoutMax))
}

// Test_PortHiMax_MatchesTheRequestBound verifies that the request boundary
// refuses exactly the port windows the dataplane cannot hold.
func Test_PortHiMax_MatchesTheRequestBound(t *testing.T) {
	require.Equal(t, uint32(nat64spb.PortRangeHiMax), uint32(cnat64s.PortHiMax))
}

// Test_MTUv6Max_MatchesTheRequestBound verifies that the request boundary
// refuses exactly the IPv6 MTU limits the translation cannot carry.
func Test_MTUv6Max_MatchesTheRequestBound(t *testing.T) {
	require.Equal(t, uint32(nat64spb.MaxIPv6MTU), uint32(cnat64s.MTUv6Max))
}
