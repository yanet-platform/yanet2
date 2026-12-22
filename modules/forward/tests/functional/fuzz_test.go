package forward_test

import (
	"net/netip"
	"testing"

	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
)

// FuzzForward verifies that the forward module puts out or drops every
// frame it receives and gives back every mbuf.
//
// The rules cover the three filters, and the first rule a frame matches
// wins. IPv4 within 127.0.0.0/24 comes in on the second port, IPv6 within
// fe80::/96 comes in on the first port again until the redirect limit
// drops it, and every other frame of the first port goes out of the
// second.
func FuzzForward(f *testing.F) {
	harness, agent, backend := setupForwardHarness(f, []string{"port0", "port1"})
	applyRules(f, backend, "fuzz", []forwardshm.ForwardRule{
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port1",
			Mode:       forwardshm.ModeIn,
			Counter:    "cnt_v4",
			Src4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("127.0.0.0/24")},
			Dst4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("127.0.0.0/24")},
		},
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port0",
			Mode:       forwardshm.ModeIn,
			Counter:    "cnt_v6",
			Src6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous("fe80::/96")},
			Dst6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous("fe80::/96")},
		},
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port1",
			Mode:       forwardshm.ModeOut,
			Counter:    "cnt_l2",
			Devices:    filter.Devices{{Name: "port0"}},
		},
	})
	forwardtest.WireRedirects(f, harness, agent, "port0", "forward", "fuzz", "port1")
	for _, seed := range nativetest.FuzzSeeds(
		nativetest.FuzzFlow{
			Source:      netip.MustParseAddr("127.0.0.1"),
			Destination: netip.MustParseAddr("127.0.0.2"),
		},
		nativetest.FuzzFlow{
			Source:      netip.MustParseAddr("fe80::1"),
			Destination: netip.MustParseAddr("fe80::2"),
		},
	) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, frame []byte) {
		harness.FuzzRound(t, 0, 0, frame)
	})
}
