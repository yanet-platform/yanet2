//go:build linux && (amd64 || arm64)

package route_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	route "github.com/yanet-platform/yanet2/modules/route/controlplane"
)

// A device name the module's table entry cannot hold whole is rejected
// instead of being stored truncated.
func Test_NewModule_RejectsOverlongDeviceName(t *testing.T) {
	backend := route.NewBackend(nativetest.NewModuleAgent("route", 2<<20))

	_, _, err := backend.NewModule("cfg", []string{strings.Repeat("p", len(layout.CpModuleDevice{}.Name))})
	require.ErrorIs(t, err, cpconfig.ErrInvalidName)
}
