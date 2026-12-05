package decap_test

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
)

// newLifetimeHarness starts a single worker without a packet topology.
func newLifetimeHarness(t *testing.T) *nativetest.Dataplane {
	t.Helper()

	return nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(datasize.MB * 16),
		DPMemory:    uint64(datasize.MB * 4),
		Workers:     1,
		Devices:     []string{"port0"},
		Modules:     []string{"decap"},
		DeviceTypes: []string{"plain"},
	})
}

// parked holds handles whose free was refused because a live generation
// still referenced them, mirroring what each module control plane keeps:
// the owner remembers the handle and retries it once the generations
// drain.
type parked []crud.Handle // owner: the test itself

// freeOrPark frees the handle when it is dangling and parks it when the
// free is refused.
func (m *parked) freeOrPark(t *testing.T, handle crud.Handle) {
	t.Helper()
	err := handle.Free()
	if errors.Is(err, cpconfig.ErrStillReferenced) {
		*m = append(*m, handle)
		return
	}
	require.NoError(t, err)
}

// retry re-frees every parked handle, dropping the ones whose
// generations have drained.
func (m *parked) retry(t *testing.T) {
	t.Helper()
	kept := (*m)[:0]
	for _, handle := range *m {
		err := handle.Free()
		if errors.Is(err, cpconfig.ErrStillReferenced) {
			kept = append(kept, handle)
		} else {
			require.NoError(t, err)
		}
	}
	clear((*m)[len(kept):])
	*m = kept
}

// rootMemoryCounts snapshots allocation and destruction of module headers.
type rootMemoryCounts struct {
	BAllocCount uint64
	BFreeCount  uint64
}

// agentRootMemoryNode reads the owner's root without counting child contexts.
//
// Module headers belong to this root, so a destruction advances its free
// count once. Generation references alone cannot witness destruction.
func agentRootMemoryNode(t *testing.T, owner *agent.Agent) rootMemoryCounts {
	t.Helper()
	name := shm.String(owner.Agent.Name[:])
	require.Len(t, agentInstances(t, owner.Instance, name), 1, "expected exactly one live agent instance")
	return rootMemoryCounts{
		BAllocCount: owner.Agent.MemoryContext.BallocCount,
		BFreeCount:  owner.Agent.MemoryContext.BfreeCount,
	}
}

// Test_ModuleLifetime_LiveGeneration_ReleaseDoesNotDestroy verifies that
// the owner's free attempt does not tear a module down while the
// currently published generation still references it.
//
// A regression that frees unconditionally would advance the agent's root
// context free count by one right after the attempt, even though nothing
// has yet superseded the generation this module is published in.
func Test_ModuleLifetime_LiveGeneration_ReleaseDoesNotDestroy(t *testing.T) {
	harness := newLifetimeHarness(t)

	owner, err := agent.Attach(harness.Instance(), "cpml-live", uint64(datasize.MB))
	require.NoError(t, err)

	handle, err := newBackend(t, harness, owner).Update(
		"decap0", decap.PrefixSets{Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}},
	)
	require.NoError(t, err)

	before := agentRootMemoryNode(t, owner)

	var parkedHandles parked
	parkedHandles.freeOrPark(t, handle)

	after := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, before.BFreeCount, after.BFreeCount,
		"the free attempt destroyed the module while the live generation still referenced it",
	)
	require.Len(t, parkedHandles, 1, "the refused handle must be parked with its owner")
}

// Test_ModuleLifetime_Superseded_DestroyedOnceGenerationRetires verifies
// that an owner destroys each superseded module exactly once.
//
// Publishing "decap0" a second time retires the generation that
// referenced the first module, leaving it dangling. The owner's pending
// free — refused while the module was still referenced — succeeds when
// the owner explicitly retries it after publication, and never before.
func Test_ModuleLifetime_Superseded_DestroyedOnceGenerationRetires(t *testing.T) {
	harness := newLifetimeHarness(t)

	owner, err := agent.Attach(harness.Instance(), "cpml-supersede", uint64(datasize.MB))
	require.NoError(t, err)

	backend := newBackend(t, harness, owner)

	first, err := backend.Update(
		"decap0", decap.PrefixSets{Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}},
	)
	require.NoError(t, err)
	var parkedHandles parked
	parkedHandles.freeOrPark(t, first)
	require.Len(t, parkedHandles, 1, "the live generation must keep the first module parked")

	mid := agentRootMemoryNode(t, owner)

	second, err := backend.Update(
		"decap0", decap.PrefixSets{Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db9::/32")}},
	)
	require.NoError(t, err)

	// The second publish retired the generation referencing the first
	// module, so the owner's retry of its parked free destroys it.
	parkedHandles.retry(t)
	require.Empty(t, parkedHandles, "the first module must be destroyed once its generation retired")

	afterPublish := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, mid.BFreeCount+1, afterPublish.BFreeCount,
		"the superseded module must be destroyed once the owner retries after the retiring update",
	)

	// The second module is the live generation's own entry: its free
	// attempt is refused, destroys nothing, and is parked with the owner.
	parkedHandles.freeOrPark(t, second)
	require.Len(t, parkedHandles, 1, "the live generation's module must be parked, not destroyed")

	afterSecondRelease := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, afterPublish.BFreeCount, afterSecondRelease.BFreeCount,
		"the live generation's own module must not be destroyed by its refused free",
	)

	_, err = backend.Update(
		"decap0", decap.PrefixSets{Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:dba::/32")}},
	)
	require.NoError(t, err)
	parkedHandles.retry(t)

	afterThirdCreate := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, afterSecondRelease.BFreeCount+1, afterThirdCreate.BFreeCount,
		"the second module must be destroyed once the owner retries after the retiring update",
	)
}

// Test_ModuleLifetime_PinnedGeneration_DefersDestruction verifies that
// a reader pin defers destruction until the owner retries after release.
//
// An unlocked counters reader's pin on a superseded generation defers that
// module's destruction until the pin drops. Dropping the pin releases the
// generation in the reader's own context, where no owner code runs, so
// destruction still waits for the owner to explicitly retry the pending
// frees after the next publication. Every superseded module of the round
// is then destroyed exactly once.
func Test_ModuleLifetime_PinnedGeneration_DefersDestruction(t *testing.T) {
	harness := newLifetimeHarness(t)

	owner, err := agent.Attach(harness.Instance(), "cpml-pinned", uint64(datasize.MB))
	require.NoError(t, err)

	backend := newBackend(t, harness, owner)

	first, err := backend.Update(
		"decap0", decap.PrefixSets{Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}},
	)
	require.NoError(t, err)

	var parkedHandles parked
	parkedHandles.freeOrPark(t, first)
	require.Len(t, parkedHandles, 1,
		"the pinned generation's module must be parked, not destroyed",
	)

	// Pin the generation that publishes the first module before superseding
	// it, the same way an unlocked counters reader would.
	pin, err := harness.Instance().Pin()
	require.NoError(t, err)
	t.Cleanup(pin.Release)

	mid := agentRootMemoryNode(t, owner)

	second, err := backend.Update(
		"decap0", decap.PrefixSets{Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db9::/32")}},
	)
	require.NoError(t, err)
	parkedHandles.freeOrPark(t, second)
	parkedHandles.retry(t)

	afterSecond := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, mid.BFreeCount, afterSecond.BFreeCount,
		"the pinned generation's module was destroyed while the pin was still held",
	)

	pin.Release()

	afterUnpin := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, mid.BFreeCount, afterUnpin.BFreeCount,
		"dropping the pin must not destroy the module directly: only its owner's free may",
	)

	_, err = backend.Update(
		"decap0", decap.PrefixSets{Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:dba::/32")}},
	)
	require.NoError(t, err)

	// The pin dropped and the third publish retired the second module's
	// generation, so the owner's retry destroys both parked handles.
	parkedHandles.retry(t)
	require.Empty(t, parkedHandles,
		"both parked modules must be destroyed once their generations drained",
	)

	afterThird := agentRootMemoryNode(t, owner)
	require.Equalf(
		t, mid.BFreeCount+2, afterThird.BFreeCount,
		"the superseded modules must be destroyed once the owner retries after their generations drained",
	)
}
