package dscp_test

import (
	"net/netip"
	"testing"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
)

// FuzzDSCP verifies that the dscp module puts out or drops every frame it
// receives and gives back every mbuf.
//
// The configuration selects sources in the lower half of both address
// spaces and destinations in 127.0.0.0/24 and fe80::/96, and marks a
// selected frame whose class is unset.
func FuzzDSCP(f *testing.F) {
	harness := setupDSCPSelectionHarness(f, dscpMarkDefault, 46, dscpSelection{
		sources: []netip.Prefix{
			netip.MustParsePrefix("0.0.0.0/1"),
			netip.MustParsePrefix("::/1"),
		},
		destinations: []netip.Prefix{
			netip.MustParsePrefix("127.0.0.0/24"),
			netip.MustParsePrefix("fe80::/96"),
		},
	})
	for _, seed := range nativetest.FuzzSeeds(
		nativetest.FuzzFlow{
			Source:      netip.MustParseAddr("10.0.0.1"),
			Destination: netip.MustParseAddr("127.0.0.1"),
		},
		nativetest.FuzzFlow{
			Source:      netip.MustParseAddr("2001:db8::1"),
			Destination: netip.MustParseAddr("fe80::1"),
		},
	) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, frame []byte) {
		harness.FuzzRound(t, 0, 0, frame)
	})
}
