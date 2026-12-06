//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// Test_WireInput_InvalidTopologyPreservesGeneration verifies that an invalid
// input cannot leave a function or pipeline published before it is refused.
func Test_WireInput_InvalidTopologyPreservesGeneration(t *testing.T) {
	dataplane, owner := newDataplane(t)
	_, other := newDataplane(t)
	before, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		input string
		owner *agent.Agent
	}{
		{"reserved output name", "dummy", owner},
		{"owner from another dataplane", "input", other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := record(t, func(tb testing.TB) {
				dataplane.WireInput(tb, tc.owner, "port0", tc.input, nil)
			})
			require.True(t, attempt.Failed())
			after, err := dataplane.Instance().PublishedGeneration()
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// Test_RetainConfig_SubtestReplacement verifies that the first config can be
// freed after the subtest that published it ends and another replaces it.
func Test_RetainConfig_SubtestReplacement(t *testing.T) {
	var released bool
	t.Run("dataplane owner", func(t *testing.T) {
		dataplane, owner := newDataplane(t)
		publish := func(t *testing.T) *layout.CpModule {
			t.Helper()
			module, err := cpconfig.NewBlackhole(owner, "sink")
			require.NoError(t, err)
			require.NoError(t, cpconfig.UpdateModules(
				dataplane.Instance(), []*layout.CpModule{module}, cpconfig.WithDelivery(dataplane.Deliver),
			))
			return module
		}
		t.Run("first publisher", func(t *testing.T) {
			first := publish(t)
			dataplane.RetainConfig(func() error {
				err := cpconfig.FreeBlackhole(first)
				released = err == nil
				return err
			})
		})
		current := publish(t)
		dataplane.RetainConfig(func() error { return cpconfig.FreeBlackhole(current) })
	})
	require.True(t, released)
}
