//go:build linux && (amd64 || arm64)

package dscpshm_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpshm"
)

// Test_FreeConfig_ReturnsEveryByte verifies that a free leaves the agent as
// the build found it.
//
// The agent gets back every byte, its memory contexts unlinked and the
// free's hold returned.
func Test_FreeConfig_ReturnsEveryByte(t *testing.T) {
	owner := newOwner()
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	config := fullConfig()
	config.SourcePrefixes4 = manyPrefixes(40)
	module, err := dscpshm.NewConfig(owner, "dscp0", config)
	require.NoError(t, err)

	require.NoError(t, dscpshm.FreeConfig(module))

	requireAgentAsFound(t, owner, free)
}

// Test_FreeConfig_RefusesHeldConfig verifies that a published
// configuration is refused as still referenced until it is deleted.
//
// Once deleted from the published generation it frees, giving its agent
// back every byte its build took.
func Test_FreeConfig_RefusesHeldConfig(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"dscp"}})
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	owner, err := agent.Attach(instance, "owner", uint64(8*datasize.MB))
	require.NoError(t, err)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := dscpshm.NewConfig(owner, "dscp0", fullConfig())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))

	require.ErrorIs(t, dscpshm.FreeConfig(module), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteModule(instance, "dscp", "dscp0", deliver))
	require.NoError(t, dscpshm.FreeConfig(module))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}

// Test_UpdateModules_RefusesSlicePastItsExtents verifies that the dataplane
// refuses a configuration when any one of its trees
// is longer than its extents hold.
func Test_UpdateModules_RefusesSlicePastItsExtents(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		Modules:     []string{"dscp"},
		DeviceTypes: []string{"plain"},
	})
	owner := dataplane.AttachAgent(t, "owner", uint64(8*datasize.MB))
	module, err := dscpshm.NewConfig(owner, "dscp0", fullConfig())
	require.NoError(t, err)

	dataplane.RequireModuleSliceChecks(t, owner, module, 4)
}
