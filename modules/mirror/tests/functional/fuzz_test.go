package mirror_test

import (
	"net/netip"
	"testing"

	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
)

// FuzzMirror verifies that the mirror module puts out or drops every frame
// it receives, with any copies it makes, and gives back every mbuf.
//
// The rules cover the three filters, and the first rule a frame matches
// wins. IPv4 within 127.0.0.0/24 is copied in on the second port, IPv6
// within fe80::/96 is copied in on the first port again until the redirect
// limit drops the copies, and every other frame of the first port is
// copied out of the second.
func FuzzMirror(f *testing.F) {
	harness, agent, backend := setupMirrorHarness(f, []string{"port0", "port1"})
	applyRules(f, backend, "fuzz", []mirrorshm.MirrorRule{
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port1",
			Mode:       mirrorshm.ModeIn,
			Counter:    "cnt_v4",
			Src4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("127.0.0.0/24")},
			Dst4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("127.0.0.0/24")},
		},
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port0",
			Mode:       mirrorshm.ModeIn,
			Counter:    "cnt_v6",
			Src6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous("fe80::/96")},
			Dst6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous("fe80::/96")},
		},
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port1",
			Mode:       mirrorshm.ModeOut,
			Counter:    "cnt_l2",
			Devices:    filter.Devices{{Name: "port0"}},
		},
	})
	forwardtest.WireRedirects(f, harness, agent, "port0", "mirror", "fuzz", "port1")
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
