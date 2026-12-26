package unrdup_test

import (
	"net"
	"net/netip"
	"testing"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
)

// FuzzUnrdup verifies that the unrdup module puts out or drops every frame
// it receives, with any clones it makes, and gives back every mbuf.
//
// The configuration serves TCP port 443 of 192.0.2.1 and 2001:db8::1 with
// a peer of each family over both sources, and the seeds add an ICMP
// error of each family quoting a served segment.
func FuzzUnrdup(f *testing.F) {
	vip6 := netip.MustParseAddr("2001:db8::1")
	peers := []netip.Addr{peerV4, peerV6}
	endpoints := []unrdupconfig.Endpoint{{Port: servicePort, Proto: ipprotoTCP}}
	harness := setupServices(f, bothSources(), []unrdupconfig.Service{
		{VIP: vip, Peers: peers, Endpoints: endpoints},
		{VIP: vip6, Peers: peers, Endpoints: endpoints},
	})
	seeds := nativetest.FuzzSeeds(
		nativetest.FuzzFlow{
			Source:      netip.AddrFrom4([4]byte(router.To4())),
			Destination: vip,
		},
		nativetest.FuzzFlow{
			Source:      netip.MustParseAddr("2001:db8::2"),
			Destination: vip6,
		},
	)
	seeds = append(seeds,
		icmpError(f, net.IP(vip.AsSlice()), servicePort).Data(),
		icmp6ErrorWithQuote(vip6).Data(),
	)
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, frame []byte) {
		harness.FuzzRound(t, 0, 0, frame)
	})
}
