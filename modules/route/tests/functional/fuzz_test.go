package route_test

import (
	"net/netip"
	"testing"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
)

// FuzzRoute verifies that the route module puts out or drops every frame
// it receives and gives back every mbuf.
//
// The FIB routes 127.0.0.0/24 and fe80::/96 through one nexthop.
func FuzzRoute(f *testing.F) {
	harness, agent, backend := setupRouteHarness(f, "port0")
	applyFIB(f, backend, "fuzz", []FIBEntry{
		{Prefix: netip.MustParsePrefix("127.0.0.0/24"), Nexthops: []FIBNexthop{routeNextHop}},
		{Prefix: netip.MustParsePrefix("fe80::/96"), Nexthops: []FIBNexthop{routeNextHop}},
	})
	wirePipeline(f, harness, agent, "port0", "fuzz")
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
