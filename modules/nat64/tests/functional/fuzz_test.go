package nat64_test

import (
	"net/netip"
	"testing"

	"github.com/gopacket/gopacket/layers"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	nat64fb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64fb/v1"
)

// FuzzNAT64 verifies that the nat64 module puts out or drops every frame
// it receives and gives back every mbuf.
//
// The configuration maps 198.51.100.1 to 198.51.100.4 to 2001:db8::4 down
// to 2001:db8::1 under the 2001:db8::/96 prefix, with an IPv4 MTU of 1450
// and an IPv6 MTU of 1280. The seeds travel through a mapping in each
// direction, and they add an ICMP error of each family quoting a datagram
// of the first mapping and the first fragment of an IPv6 datagram from it.
func FuzzNAT64(f *testing.F) {
	harness, service := setupNAT64Harness(f)
	config := nat64Config(f,
		nat64Mapping("198.51.100.1", "2001:db8::4"),
		nat64Mapping("198.51.100.2", "2001:db8::3"),
		nat64Mapping("198.51.100.3", "2001:db8::2"),
		nat64Mapping("198.51.100.4", "2001:db8::1"),
	)
	config.Mtu = &nat64fb.MTUConfigT{Ipv4Mtu: 1450, Ipv6Mtu: 1280}
	mustUpdateConfig(f, service, "nat64-test", config)
	seeds := nativetest.FuzzSeeds(
		nativetest.FuzzFlow{
			Source:      netip.MustParseAddr("192.0.2.20"),
			Destination: netip.MustParseAddr("198.51.100.1"),
		},
		nativetest.FuzzFlow{
			Source:      netip.MustParseAddr("2001:db8::1"),
			Destination: netip.MustParseAddr("2001:db8::c000:214"),
		},
	)
	firstFragment := &layers.IPv6Fragment{
		NextHeader:     layers.IPProtocolUDP,
		MoreFragments:  true,
		Identification: fragmentIdentification,
	}
	seeds = append(seeds,
		fromIPv4.timeExceededOverIPv4(f, quotedV4(f, layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4, 8)),
		fromIPv6.timeExceededOverIPv6(f, quotedV6(f, layers.IPProtocolUDP, quoteOuter6, quoteHost6, nil, 8)),
		datagram6(f, layers.IPProtocolUDP, quoteHost6, quoteOuter6, firstFragment, udpHeader(), quotePayload(32)),
	)
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, frame []byte) {
		harness.FuzzRound(t, 0, 0, frame)
	})
}
