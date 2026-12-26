//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"cmp"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

// Test_Unrdup_RefusesInvalidUpdates verifies that the backend refuses an
// update it cannot build as an invalid argument.
func Test_Unrdup_RefusesInvalidUpdates(t *testing.T) {
	cases := []struct {
		name     string
		config   string
		services []unrdupconfig.Service
		want     error
	}{
		{name: "vip of no family", services: []unrdupconfig.Service{{Peers: []netip.Addr{netip.MustParseAddr("10.0.0.10")}}}, want: unrdupshm.ErrInvalidService},
		{name: "peer of no family", services: []unrdupconfig.Service{{VIP: netip.MustParseAddr("192.0.2.1"), Peers: []netip.Addr{{}}}}, want: unrdupshm.ErrInvalidService},
		{
			name:   "module name without room for its terminator",
			config: strings.Repeat("n", len(layout.CpModule{}.Name)),
			want:   cpconfig.ErrInvalidName,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := unrdup.NewBackend(nativetest.NewModuleAgent("unrdup", 16<<20))

			_, err := backend.Update(cmp.Or(tc.config, "test"), &unrdupconfig.Config{Services: tc.services})

			require.ErrorIs(t, err, tc.want)
		})
	}
}
