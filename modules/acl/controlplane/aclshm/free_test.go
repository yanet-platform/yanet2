//go:build linux && (amd64 || arm64)

package aclshm_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Test_FreeConfig_ReturnsEveryByte verifies that freeing an ACL
// configuration gives its agent back every byte the build took, unlinks
// its memory contexts and returns the hold the free took on the agent.
func Test_FreeConfig_ReturnsEveryByte(t *testing.T) {
	owner := newOwner()
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := aclshm.NewConfig(owner, "acl0", mixedRules(), "fw4", "fw6")
	require.NoError(t, err)

	require.NoError(t, aclshm.FreeConfig(module))

	requireAgentAsFound(t, owner, free)
}

// Test_FreeConfig_RefusesHeldConfig verifies that a published ACL
// configuration is refused as still referenced, and once deleted from the
// published generation frees, giving its agent back every byte its build
// took.
func Test_FreeConfig_RefusesHeldConfig(t *testing.T) {
	dataplane := newACLDataplane(t)
	instance := dataplane.Instance()
	free := shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator)
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", mixedRules(), "", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))

	require.ErrorIs(t, aclshm.FreeConfig(module), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteModule(instance, "acl", "acl0", dataplane.deliver()))
	require.NoError(t, aclshm.FreeConfig(module))
	require.Equal(t, free, shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator), "the agent's free bytes")
}
