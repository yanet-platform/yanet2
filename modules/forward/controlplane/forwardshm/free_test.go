//go:build linux && (amd64 || arm64)

package forwardshm_test

import (
	"net/netip"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// Test_FreeConfig_ReturnsEveryByte verifies that freeing a forward
// configuration gives its agent back every byte the build took, unlinks
// its memory contexts and returns the hold the free took on the agent.
func Test_FreeConfig_ReturnsEveryByte(t *testing.T) {
	owner := newOwner()
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := forwardshm.NewConfig(owner, "forward0", mixedRules())
	require.NoError(t, err)

	require.NoError(t, forwardshm.FreeConfig(module))

	requireAgentAsFound(t, owner, free)
}

// Test_FreeConfig_RefusesHeldConfig verifies that a published forward
// configuration is refused as still referenced, and once deleted from the
// published generation frees, giving its agent back every byte its build
// took.
func Test_FreeConfig_RefusesHeldConfig(t *testing.T) {
	dataplane := newForwardDataplane(t)
	instance := dataplane.Instance()
	free := shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator)
	module, err := forwardshm.NewConfig(dataplane.owner, "forward0", mixedRules())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))

	require.ErrorIs(t, forwardshm.FreeConfig(module), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteModule(instance, "forward", "forward0", dataplane.deliver()))
	require.NoError(t, forwardshm.FreeConfig(module))
	require.Equal(t, free, shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator), "the agent's free bytes")
}

// Test_FreeConfig_FreesOnlyItsOwnModule verifies that the forward free of
// an agent that holds a decap configuration as well frees only its own.
//
// Both frees are refused while a generation holds the configurations.
// Once none does, the forward free gives back its own bytes alone and the
// decap configuration still frees through its own free.
func Test_FreeConfig_FreesOnlyItsOwnModule(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: uint64(128 * datasize.MB),
		Modules:  []string{"decap", "forward"},
	})
	instance := dataplane.Instance()
	owner, err := agent.Attach(instance, "owner", uint64(32*datasize.MB))
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	decap, err := decapshm.NewConfig(owner, "d0", []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})
	require.NoError(t, err)
	decapFree := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	forward, err := forwardshm.NewConfig(owner, "f0", mixedRules())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{decap, forward}, deliver))

	require.ErrorIs(t, decapshm.FreeConfig(decap), cpconfig.ErrStillReferenced)
	require.ErrorIs(t, forwardshm.FreeConfig(forward), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteModule(instance, "forward", "f0", deliver))
	require.NoError(t, cpconfig.DeleteModule(instance, "decap", "d0", deliver))
	require.NoError(t, forwardshm.FreeConfig(forward))
	require.Equal(t, decapFree, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes with decap left")
	require.NoError(t, decapshm.FreeConfig(decap))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}
