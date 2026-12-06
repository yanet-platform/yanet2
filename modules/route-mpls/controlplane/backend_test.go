package route_mpls_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	routempls "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsshm"
)

// tunnel returns a weighted tunnel nexthop between the addresses,
// counted under the counter.
func tunnel(source, destination string, label uint32, weight uint64, counter string) routemplsshm.Nexthop {
	return routemplsshm.Nexthop{
		Kind:        routemplsshm.KindTun,
		Source:      netip.MustParseAddr(source),
		Destination: netip.MustParseAddr(destination),
		MPLSLabel:   label,
		Weight:      weight,
		Counter:     counter,
	}
}

// Test_RouteMPLS_WrappingWeights_Refused verifies that a rule whose nexthop
// weights sum past 64 bits is refused without a crash.
//
// The selection map takes one slot per unit of weight, so a wrapped sum
// would size it at no slots while the fill wrote every slot of the real sum.
// The refusal comes before the build allocates anything.
func Test_RouteMPLS_WrappingWeights_Refused(t *testing.T) {
	backend := routempls.NewBackend(nativetest.NewModuleAgent("route-mpls", 16<<20))

	_, err := backend.UpdateModule("test", []routemplsshm.Rule{
		{
			Dst4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/8")},
			Nexthops: []routemplsshm.Nexthop{
				tunnel("4.2.4.2", "10.12.1.1", 45, 1<<63, "tun4"),
				tunnel("4.2.4.2", "10.12.1.2", 46, 1<<63, "tun4alt"),
			},
		},
	})
	require.ErrorIs(t, err, routemplsshm.ErrInvalidRule)
}

// Test_RouteMPLS_OversizedSelectionMap_ResourceExhausted verifies that a
// selection map larger than the agent's memory is refused as exhausted.
func Test_RouteMPLS_OversizedSelectionMap_ResourceExhausted(t *testing.T) {
	backend := routempls.NewBackend(nativetest.NewModuleAgent("route-mpls", 16<<20))

	// Three million slots take 24 MB, above the 16 MB agent but within one
	// allocator block.
	_, err := backend.UpdateModule("test", []routemplsshm.Rule{
		{
			Dst4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/8")},
			Nexthops: []routemplsshm.Nexthop{
				tunnel("4.2.4.2", "10.12.1.1", 45, 3_000_000, "tun4"),
			},
		},
	})
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
}

// Test_RouteMPLS_NothingToInstall_InvalidArgument verifies that an empty
// ruleset and a rule without nexthops are refused as invalid, not as
// exhausted memory.
func Test_RouteMPLS_NothingToInstall_InvalidArgument(t *testing.T) {
	cases := []struct {
		name  string
		rules []routemplsshm.Rule
	}{
		{
			name:  "empty ruleset",
			rules: []routemplsshm.Rule{},
		},
		{
			name: "rule without nexthops after a valid one",
			rules: []routemplsshm.Rule{
				{
					Dst4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/8")},
					Nexthops: []routemplsshm.Nexthop{
						tunnel("4.2.4.2", "10.12.1.1", 45, 1, "tun4"),
					},
				},
				{Dst6s: []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8::/32")}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := routempls.NewBackend(nativetest.NewModuleAgent("route-mpls", 16<<20))

			_, err := backend.UpdateModule("test", tc.rules)
			require.ErrorIs(t, err, routemplsshm.ErrInvalidRule)
		})
	}
}
