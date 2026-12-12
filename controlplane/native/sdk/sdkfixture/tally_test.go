//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
)

// Test_NewTallyConfig_RefusesNameItsFieldCannotHold verifies that a name its
// field cannot hold is refused before the agent is touched.
//
// The owner has no agent, so a build that reaches for its memory panics,
// which fails the test.
func Test_NewTallyConfig_RefusesNameItsFieldCannotHold(t *testing.T) {
	var err error
	require.NotPanics(t, func() {
		_, err = sdkfixture.NewTallyConfig(&agent.Agent{}, strings.Repeat("n", len(layout.CpModule{}.Name)), 7, true)
	})

	require.ErrorIs(t, err, cpconfig.ErrInvalidName)
}

// Test_NewTallyConfig_RefusesOversizedSlots verifies that an impossible
// worker count is invalid, not exhaustion, and leaves no configuration.
func Test_NewTallyConfig_RefusesOversizedSlots(t *testing.T) {
	owner := newOwner(t, 1)
	free := owner.FreeSize()
	owner.Instance.Dp.WorkerCount = ^uint64(0)
	defer func() { owner.Instance.Dp.WorkerCount = 1 }()

	module, err := sdkfixture.NewTallyConfig(owner, "config", 7, true)

	require.ErrorIs(t, err, sdkfixture.ErrInvalidArgument)
	require.Nil(t, module)
	require.Equal(t, free, owner.FreeSize())
}

// Test_NewTallyConfig_PerWorkerFieldHoldsEveryWorker verifies that the slots
// per worker of a tally configuration hold one for each worker of the
// owner's dataplane, which the dataplane's handles trust unchecked.
func Test_NewTallyConfig_PerWorkerFieldHoldsEveryWorker(t *testing.T) {
	owner := newOwner(t, perWorkerWorkers)
	module, err := sdkfixture.NewTallyConfig(owner, "config", 7, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sdkfixture.FreeTallyConfig(module)) })

	seen := &sdkfixture.TallyBody(module).Seen

	require.Equal(t, owner.Instance.Dp.WorkerCount, seen.Workers)
	require.False(t, seen.Slots.IsNil(), "no slot block")
}
