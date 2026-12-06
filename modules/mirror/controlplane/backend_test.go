//go:build linux && (amd64 || arm64)

package mirror_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	mirror "github.com/yanet-platform/yanet2/modules/mirror/controlplane"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
)

// Test_MirrorBackend_UpdateWithEmptyRules verifies that an empty ruleset
// is rejected as an invalid rule.
func Test_MirrorBackend_UpdateWithEmptyRules(t *testing.T) {
	backend := mirror.NewBackend(nativetest.NewModuleAgent("mirror", 16<<20))

	_, err := backend.Update("test", mirror.RuleSet{})
	require.ErrorIs(t, err, mirrorshm.ErrInvalidRule)
}
