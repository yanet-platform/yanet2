//go:build sdk_rust_fixtures

package dataplane_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
)

// startHarness starts a harness that loads the requested modules from the
// plugins of the directory, and frees it when the test ends.
func startHarness(t *testing.T, pluginDir string, modules ...string) (*nativetest.Dataplane, error) {
	t.Helper()

	return nativetest.StartDataplane(t, nativetest.Config{
		CPMemory:  uint64(16 * datasize.MB),
		DPMemory:  uint64(4 * datasize.MB),
		Workers:   1,
		Modules:   modules,
		PluginDir: pluginDir,
	})
}

// moduleNames returns the names of the modules the harness has registered.
func moduleNames(t *testing.T, harness *nativetest.Dataplane) []string {
	t.Helper()

	modules := harness.Instance().DataplaneModules()
	names := make([]string, 0, len(modules))
	for _, module := range modules {
		names = append(names, module.Name)
	}
	return names
}

// Test_PluginDir_RequestedModule_IsRegistered verifies that a module the
// harness is asked for is loaded from the plugin of the directory and
// registered.
func Test_PluginDir_RequestedModule_IsRegistered(t *testing.T) {
	harness, err := startHarness(t, sdkfixture.PluginDir, "fixture")
	require.NoError(t, err, "load fixture plugins:\n%s", sdkfixture.PluginHashes)

	require.Contains(t, moduleNames(t, harness), "fixture")
}

// Test_PluginDir_UnrequestedModule_IsNotRegistered verifies that a plugin in
// the directory is not loaded when its module is not asked for.
func Test_PluginDir_UnrequestedModule_IsNotRegistered(t *testing.T) {
	harness, err := startHarness(t, sdkfixture.PluginDir)
	require.NoError(t, err)

	require.NotContains(t, moduleNames(t, harness), "fixture")
}

// Test_PluginDir_RequestedModuleWithoutPlugin_RefusesToStart verifies that the
// harness does not start when a module it is asked for has no plugin in the
// directory.
func Test_PluginDir_RequestedModuleWithoutPlugin_RefusesToStart(t *testing.T) {
	_, err := startHarness(t, t.TempDir(), "fixture")

	require.ErrorIs(t, err, nativetest.ErrRefused)
	failure, ok := errors.AsType[*nativetest.HelperError](err)
	require.True(t, ok)
	require.Equal(t, 1, failure.State.ExitCode())
	require.Contains(t, failure.Stderr, "fixture")
}

// onlyJoinedPlugin returns an adjust that starts a bed's harness from a
// directory holding, as the stash module's plugin, the fixture plugin that
// exports the stash module with the state object type, and asks it for that
// module and type alone.
func onlyJoinedPlugin(t *testing.T) func(*nativetest.Config) {
	t.Helper()

	dir := t.TempDir()
	joined := filepath.Join(sdkfixture.PluginDir, "libstash_state_plugin.so")
	require.NoError(t, os.Symlink(joined, filepath.Join(dir, "libstash_dp.so")))
	return func(config *nativetest.Config) {
		config.PluginDir = dir
		config.Modules = []string{"stash"}
		config.ObjectTypes = []string{sdkfixture.StateType}
	}
}

// Test_PluginDir_ModuleWithItsObjectType_ServesBoth verifies that a plugin
// exporting a module with the object type it links, alone in its directory,
// registers both: an object of the type is built and published, and the
// module writes it.
func Test_PluginDir_ModuleWithItsObjectType_ServesBoth(t *testing.T) {
	bed := newBed(t, onlyJoinedPlugin(t))
	object := bed.state("state", 10)
	bed.publishObjects(object)
	bed.serve([]*instance{bed.stashInstance("stash", "state")}, nil)

	bed.run(0, arpFrames(6)...)

	require.Equal(t, []uint64{30, 31, 22, 23}, slots(t, object))
}
