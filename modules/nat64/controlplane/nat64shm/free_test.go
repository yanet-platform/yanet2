//go:build linux && (amd64 || arm64)

package nat64shm_test

import (
	"fmt"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64shm"
)

// Test_FreeConfig_ReturnsEveryByte verifies that a free leaves the agent as
// the build found it.
//
// The sizes leave both arrays short of a power of two, so each must go
// back at the capacity it grew to. The agent gets back every byte, its
// memory contexts unlinked and the free's hold returned.
func Test_FreeConfig_ReturnsEveryByte(t *testing.T) {
	for _, size := range []struct{ Prefixes, Mappings int }{{0, 0}, {5, 9}, {17, 17}, {1, 4096}} {
		t.Run(fmt.Sprintf("%d prefixes and %d mappings", size.Prefixes, size.Mappings), func(t *testing.T) {
			owner := newOwner()
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			module, err := nat64shm.NewConfig(owner, "nat64-0", configOfSizes(size.Prefixes, size.Mappings))
			require.NoError(t, err)

			require.NoError(t, nat64shm.FreeConfig(module))

			requireAgentAsFound(t, owner, free)
		})
	}
}

// Test_FreeConfig_RefusesHeldConfig verifies that a published
// configuration is refused as still referenced until it is deleted.
//
// Once deleted from the published generation it frees, giving its agent
// back every byte its build took.
func Test_FreeConfig_RefusesHeldConfig(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"nat64"}})
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	owner, err := agent.Attach(instance, "owner", uint64(8*datasize.MB))
	require.NoError(t, err)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := nat64shm.NewConfig(owner, "nat64-0", configOfSizes(5, 9))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))

	require.ErrorIs(t, nat64shm.FreeConfig(module), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteModule(instance, "nat64", "nat64-0", deliver))
	require.NoError(t, nat64shm.FreeConfig(module))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}
