//go:build linux && (amd64 || arm64)

package nat64shm_test

import (
	"fmt"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64shm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// Test_FreeConfig_ReturnsEveryByte verifies that a free leaves the agent as
// the build found it.
func Test_FreeConfig_ReturnsEveryByte(t *testing.T) {
	for _, size := range []struct{ Prefixes, Pool int }{{0, 0}, {1, 1}, {5, 9}, {16, 205}} {
		t.Run(fmt.Sprintf("%d prefixes and %d pool addresses", size.Prefixes, size.Pool), func(t *testing.T) {
			owner := newOwner()
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			module, err := nat64shm.NewConfig(owner, "nat64s-0", configOfSizes(size.Prefixes, size.Pool))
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
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Modules:     []string{"nat64s"},
		ObjectTypes: []string{"nat64state_map"},
	})
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	owner := dataplane.AttachAgent(t, "owner", uint64(8*datasize.MB))
	sessions, err := fwstatemapshm.NewMap(owner, "sessions", fwstatemapshm.KindNAT64,
		fwstatemapshm.Config{IndexSize: 1024, ExtraBucketCount: 64, WorkerCount: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sessions.Free() })
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{sessions.Object()}, deliver))
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := nat64shm.NewConfig(owner, "nat64s-0", configOfSizes(5, 9))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))

	require.ErrorIs(t, nat64shm.FreeConfig(module), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteModule(instance, "nat64s", "nat64s-0", deliver))
	require.NoError(t, nat64shm.FreeConfig(module))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}
