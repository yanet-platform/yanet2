//go:build linux && (amd64 || arm64)

package routemplsshm_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsshm"
)

// Test_FreeConfig_ReturnsEveryByte verifies that freeing a route-mpls
// configuration gives its agent back every byte the build took, unlinks
// its memory contexts and returns the hold the free took on the agent.
func Test_FreeConfig_ReturnsEveryByte(t *testing.T) {
	owner := newOwner()
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := routemplsshm.NewConfig(owner, "mpls0", mixedRules())
	require.NoError(t, err)

	require.NoError(t, routemplsshm.FreeConfig(module))

	requireAgentAsFound(t, owner, free)
}

// Test_FreeConfig_RefusesHeldConfig verifies that a published route-mpls
// configuration is refused as still referenced, and once deleted from the
// published generation frees, giving its agent back every byte its build
// took.
func Test_FreeConfig_RefusesHeldConfig(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: uint64(64 * datasize.MB),
		Modules:  []string{"route_mpls"},
	})
	instance := dataplane.Instance()
	owner, err := agent.Attach(instance, "owner", uint64(16*datasize.MB))
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := routemplsshm.NewConfig(owner, "mpls0", mixedRules())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))

	require.ErrorIs(t, routemplsshm.FreeConfig(module), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteModule(instance, "route-mpls", "mpls0", deliver))
	require.NoError(t, routemplsshm.FreeConfig(module))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}
