package decap_test

import (
	"net/netip"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
)

// Memory sizes for the failed-publish regression harness.
const (
	failedPublishCPSize    = 32 * datasize.MB
	failedPublishDPSize    = 4 * datasize.MB
	failedPublishAgentSize = 2 * datasize.MB
)

// Test_FailedPublish_LeavesCallersModuleIntact verifies that a failed
// upsert preserves the prior generation and the caller's usable handle.
//
// A module whose publish failed was never registered in a live
// generation, so it is dangling until a later publish: only its owner's
// free may destroy it, and that free succeeds at once. The checkpoints
// below prove the failed publish itself destroyed nothing, that such a
// module's free destroys it at once, and that the module stayed a valid
// config a later publish takes.
func Test_FailedPublish_LeavesCallersModuleIntact(t *testing.T) {
	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(failedPublishCPSize),
		DPMemory:    uint64(failedPublishDPSize),
		Workers:     1,
		Devices:     []string{"port0"},
		Modules:     []string{"decap"},
		DeviceTypes: []string{"plain"},
	})
	instance := harness.Instance()
	const agentName = "cpml-failed-publish"

	owner, err := agent.Attach(instance, agentName, uint64(failedPublishAgentSize))
	require.NoError(t, err)

	previous, err := decapshm.NewConfig(owner, "decap0", nil)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{previous}, cpconfig.WithDelivery(harness.Deliver)))
	published, err := instance.Pin()
	require.NoError(t, err)
	defer published.Release()
	require.Same(t, previous, published.LookupModule("decap", "decap0"))
	publishedGeneration := published.Gen
	published.Release()

	beforeCreate := agentRootMemoryNode(t, owner)

	mod, err := decapshm.NewConfig(owner, "decap0", []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")})
	require.NoError(t, err)

	afterCreate := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, beforeCreate.BAllocCount+1, afterCreate.BAllocCount,
		"module creation must allocate its config struct on the agent's root context",
	)

	// Zeroing the worker count fails the execution-context build
	// deterministically, in the exact phase this test targets.
	failPublish := func(module *layout.CpModule) error {
		originalWorkerCount := instance.Dp.WorkerCount
		defer func() { instance.Dp.WorkerCount = originalWorkerCount }()
		instance.Dp.WorkerCount = 0
		return cpconfig.UpdateModules(instance, []*layout.CpModule{module}, cpconfig.WithDelivery(harness.Deliver))
	}
	err = failPublish(mod)
	require.Error(
		t, err,
		"a zero worker count must fail the execution-context build",
	)
	require.ErrorContains(t, err, "execution context")
	current, err := instance.Pin()
	require.NoError(t, err)
	defer current.Release()
	require.Same(t, publishedGeneration, current.Gen, "a failed publish must preserve the prior generation")
	require.Same(t, previous, current.LookupModule("decap", "decap0"))
	current.Release()
	require.ErrorIs(t, decapshm.FreeConfig(previous), cpconfig.ErrStillReferenced)

	afterFailedPublish := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, afterCreate.BFreeCount, afterFailedPublish.BFreeCount,
		"a failed publish must not destroy the module: only its owner's free may",
	)

	// Create an unrelated config and free it: never published, so it is
	// dangling, and its owner's free destroys exactly this one config.
	other, err := decapshm.NewConfig(owner, "decap1", nil)
	require.NoError(t, err)

	afterUnrelatedCreate := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, afterFailedPublish.BFreeCount, afterUnrelatedCreate.BFreeCount,
		"creating the unrelated config must not destroy anything by itself",
	)

	require.NoError(t, decapshm.FreeConfig(other))

	afterUnrelatedFree := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, afterUnrelatedCreate.BFreeCount+1, afterUnrelatedFree.BFreeCount,
		"the unrelated config is dangling, so its owner's free must destroy it",
	)

	// A failed publish leaves no hold: a second module whose publish fails
	// the same way is destroyed at once by its owner's free.
	failed, err := decapshm.NewConfig(owner, "decap0", []netip.Prefix{netip.MustParsePrefix("2001:dba::/32")})
	require.NoError(t, err)
	require.ErrorContains(t, failPublish(failed), "execution context")
	require.NoError(t, decapshm.FreeConfig(failed))
	afterFailedFree := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, afterUnrelatedFree.BFreeCount+1, afterFailedFree.BFreeCount,
		"the failed-publish module is dangling, so its owner's free must destroy it",
	)

	// The module must still be a valid, uncorrupted config, not merely an
	// untouched reference count: publish it as a caller going on with it
	// would.
	require.NoError(
		t, cpconfig.UpdateModules(instance, []*layout.CpModule{mod}, cpconfig.WithDelivery(harness.Deliver)),
		"the caller must still be able to publish the module after the failed publish",
	)
	republished, err := instance.Pin()
	require.NoError(t, err)
	defer republished.Release()
	require.Same(t, mod, republished.LookupModule("decap", "decap0"))
	republished.Release()

	// The publish released the predecessor, so its owner's free destroys
	// it, while the live module's free is refused.
	require.NoError(t, decapshm.FreeConfig(previous))
	afterPreviousFree := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, afterFailedFree.BFreeCount+1, afterPreviousFree.BFreeCount,
		"the replaced predecessor is dangling, so its owner's free must destroy it",
	)
	require.ErrorIs(t, decapshm.FreeConfig(mod), cpconfig.ErrStillReferenced)

	// Constructing another config must not destroy the live module or
	// repeat a prior destruction.
	_, err = decapshm.NewConfig(owner, "decap2", nil)
	require.NoError(t, err)

	afterDrain := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, afterPreviousFree.BFreeCount, afterDrain.BFreeCount,
		"a new construction must neither destroy the live module nor repeat a prior destruction",
	)
}
