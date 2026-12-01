package cacl_test

import (
	"net/netip"
	"testing"

	"github.com/yanet-platform/yanet2/modules/acl/bindings/go/cacl/internal/dstfixture"
)

func TestDestinationOnly(t *testing.T) {
	for _, tc := range []struct {
		src, dst string
		want     int64
	}{
		{"0.0.0.0", "192.0.2.1", 0}, {"198.51.100.1", "192.0.2.255", 0},
		{"192.0.2.1", "192.0.3.1", 3},
		{"::", "2001:db8::1", 1}, {"fd00::1", "2001:db8:ffff::", 1},
		{"2001:db8::1", "2001:db9::1", 3},
	} {
		if got := dstfixture.Match(netip.MustParseAddr(tc.src), netip.MustParseAddr(tc.dst)); got != tc.want {
			t.Errorf("%s -> %s: matched rule %d, want %d", tc.src, tc.dst, got, tc.want)
		}
	}
}
