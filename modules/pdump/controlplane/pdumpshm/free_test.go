//go:build linux && (amd64 || arm64)

package pdumpshm_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// Test_FreeConfig_RefusedWhilePublished verifies that the free of a
// published configuration is refused as still referenced until the
// configuration is deleted, and then gives the agent back every byte.
func Test_FreeConfig_RefusedWhilePublished(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Modules:     []string{pdumpshm.ModuleType},
		ObjectTypes: []string{ringshm.ObjectType},
	})
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	owner, err := agent.Attach(instance, "pdump", uint64(4*datasize.MB))
	require.NoError(t, err)
	ring, err := ringshm.NewRing(owner, "capture-ring", 4096, ringshm.DefaultPublishBatch)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{ring.Object()}, deliver))
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := pdumpshm.NewConfig(owner, "capture", captureConfig())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))

	require.ErrorIs(t, pdumpshm.FreeConfig(module), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteModule(instance, pdumpshm.ModuleType, "capture", deliver))
	require.NoError(t, pdumpshm.FreeConfig(module))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
	require.NoError(t, cpconfig.DeleteObject(instance, ringshm.ObjectType, "capture-ring", deliver))
	require.NoError(t, ring.Free())
}
