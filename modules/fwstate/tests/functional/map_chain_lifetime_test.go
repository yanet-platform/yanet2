package fwstate_test

import (
	"math"
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
)

// mapChainAgentRootMemoryNode returns the named agent's own root
// memory-context node.
//
// A config's outer structure is allocated and freed directly against this
// root context, so its free count advances once and only once per config
// actually torn down.
func mapChainAgentRootMemoryNode(t *testing.T, instance *zone.Instance, name string) zone.MemoryNode {
	t.Helper()

	for _, agentInfo := range instance.AgentMemory() {
		if agentInfo.Name != name {
			continue
		}
		require.Lenf(t, agentInfo.Instances, 1, "agent %q: expected exactly one live instance", name)

		for _, node := range agentInfo.Instances[0].MemoryTree {
			if node.ParentIdx == math.MaxUint32 {
				return node
			}
		}
		t.Fatalf("agent %q: no root memory-context node in its snapshot", name)
	}

	t.Fatalf("agent %q not found in dataplane config", name)
	return zone.MemoryNode{}
}

// newMapChainConfig builds and publishes an fwstate config under the given
// name, linked to the given published map objects.
//
// Unlike the package's shared setup helper, it returns the handle instead
// of freeing it at test end, because this test frees each generation
// itself, in the same order the production update path does.
func newMapChainConfig(
	t *testing.T,
	h *dataplaneut.Harness,
	agent *ffi.Agent,
	name, fw4MapName, fw6MapName string,
) *layout.CpModule {
	t.Helper()

	syncConfig := fwstateTestSyncConfig()
	return publishFWStateModule(t, h, agent, name, &syncConfig, fw4MapName, fw6MapName)
}

// TestFWStateUpdate_SecondUpdateKeepsLiveMaps pins the map-chain ownership
// contract: a state entry survives a republish under the same name.
//
// The map objects own the tables, so republishing the module config keeps
// the linked objects' chains and the entry in them. Between the publish
// and the old generation's free, it constructs and frees a module of this
// type on an unrelated name, modeling a concurrent update racing this
// one. The unrelated module was never published, so it is dangling and
// its owner's free destroys it on the spot — and must touch nothing else:
// no code path other than each config's own owner may destroy it, so the
// entry must still be live when the new config takes over.
func TestFWStateUpdate_SecondUpdateKeepsLiveMaps(t *testing.T) {
	h, agent := setupFWStateHarness(t)
	instance := h.NativeInstance(t)
	const agentName = "fwstate-test"

	mapV4, mapV6 := newPublishedFWStateMaps(t, h, agent, "maps", 1024)

	v1 := newMapChainConfig(t, h, agent, "fw0", mapV4.Name(), mapV6.Name())

	// The state arrives as an external sync frame fw0 receives in one
	// harness round.
	wireFWSPipeline(t, h, agent, "fw0")
	srcAddr := net.IP{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01}
	dstAddr := net.IP{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x02}
	_, err := h.HandlePackets(xpacket.LayersToPacket(t, buildSyncPacketLayers(srcAddr, buildSyncFrame(srcAddr, dstAddr))...))
	require.NoError(t, err)

	statsBefore := mapV6.Stats()
	require.Equal(
		t, uint64(1), statsBefore.TotalElements,
		"one state entry must be live before the second update",
	)

	entriesBefore, _, _, err := mapV6.ReadForward(0, 0, true, 1, 10)
	require.NoError(t, err)
	require.Len(t, entriesBefore, 1)
	keyBefore := entriesBefore[0].Key

	v2 := newMapChainConfig(t, h, agent, "fw0", mapV4.Name(), mapV6.Name())

	afterPublish := mapChainAgentRootMemoryNode(t, instance, agentName)

	// Construct a module of this type on an unrelated name and free it
	// right away. It was never published, so it is dangling: the free
	// must destroy exactly this one config and nothing else.
	native := h.NativeAgent(t, agent)
	other, err := fwstateshm.NewModule(native, "fw1", nil, "", "")
	require.NoError(t, err)

	afterUnrelatedCreate := mapChainAgentRootMemoryNode(t, instance, agentName)
	require.Equalf(
		t, afterPublish.BFreeCount, afterUnrelatedCreate.BFreeCount,
		"creating the unrelated config must not destroy anything by itself",
	)

	require.NoError(t, fwstateshm.FreeModule(other))

	afterUnrelatedFree := mapChainAgentRootMemoryNode(t, instance, agentName)
	require.Equalf(
		t, afterUnrelatedCreate.BFreeCount+1, afterUnrelatedFree.BFreeCount,
		"the unrelated config is dangling, so its owner's free must destroy it",
	)

	// v1 lost its last generation reference when v2 was published, so it
	// is dangling here too: its owner's free destroys it, and the map
	// objects it was linked to stay untouched.
	require.NoError(t, fwstateshm.FreeModule(v1))
	t.Cleanup(func() { _ = fwstateshm.FreeModule(v2) })

	afterV1Free := mapChainAgentRootMemoryNode(t, instance, agentName)
	require.Equalf(
		t, afterUnrelatedFree.BFreeCount+1, afterV1Free.BFreeCount,
		"v1 is dangling, so its owner's free must destroy it",
	)

	// One more construction of this type must find nothing left to
	// destroy: each earlier config was already destroyed by its own
	// owner, and the linked map objects were never theirs to destroy.
	other2, err := fwstateshm.NewModule(native, "fw2", nil, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = fwstateshm.FreeModule(other2) })

	afterDrain := mapChainAgentRootMemoryNode(t, instance, agentName)
	require.Equalf(
		t, afterV1Free.BFreeCount, afterDrain.BFreeCount,
		"a new construction must destroy nothing: every earlier config "+
			"was already destroyed by its own owner",
	)

	statsAfter := mapV6.Stats()
	require.Equalf(
		t, statsBefore.TotalElements, statsAfter.TotalElements,
		"the entry inserted before the second update must still be live "+
			"in the map objects the new config relinked to, not a fresh empty map",
	)

	entriesAfter, _, _, err := mapV6.ReadForward(0, 0, true, 1, 10)
	require.NoError(t, err)
	require.Len(t, entriesAfter, 1)
	require.Equalf(
		t, keyBefore, entriesAfter[0].Key,
		"the surviving entry must be the exact one inserted before the "+
			"update, not a coincidentally-sized fresh map",
	)
}
