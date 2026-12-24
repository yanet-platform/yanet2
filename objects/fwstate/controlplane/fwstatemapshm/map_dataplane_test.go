//go:build linux && (amd64 || arm64)

package fwstatemapshm_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// mapDataplane is a dataplane that loads the v4 and v6 map types and
// ACL, with the agent "fwstate" attached.
type mapDataplane struct {
	*nativetest.Dataplane
	owner *agent.Agent
}

// newMapDataplane returns a two-worker dataplane with the v4 and v6 map
// types and the acl module loaded.
//
// The agent "fwstate" is attached; nothing is published.
func newMapDataplane(t *testing.T) *mapDataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		CPMemory:    uint64(128 * datasize.MB),
		Modules:     []string{"acl"},
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "fwstate", uint64(32*datasize.MB))
	require.NoError(t, err)
	return &mapDataplane{Dataplane: dataplane, owner: owner}
}

// deliver returns the option that hands a publication to the workers.
func (m *mapDataplane) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// publish publishes the maps' objects.
func (m *mapDataplane) publish(t *testing.T, maps ...*fwstatemapshm.Map) {
	t.Helper()
	objects := make([]*layout.CpObject, 0, len(maps))
	for _, fwMap := range maps {
		objects = append(objects, fwMap.Object())
	}
	require.NoError(t, cpconfig.UpdateObjects(m.Instance(), objects, m.deliver()))
}

// Test_Map_Free_RefusedWhilePublished verifies that a published map's free
// is refused as still referenced until the map is deleted, and then gives
// its agent back every byte.
func Test_Map_Free_RefusedWhilePublished(t *testing.T) {
	dataplane := newMapDataplane(t)
	free := shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator)
	fwMap, err := fwstatemapshm.NewMap(dataplane.owner, "state", fwstatemapshm.KindV6, smallConfig(2))
	require.NoError(t, err)
	dataplane.publish(t, fwMap)

	require.ErrorIs(t, fwMap.Free(), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteObject(dataplane.Instance(), "fwstate_map_v6", "state", dataplane.deliver()))
	require.ErrorIs(t, fwMap.InsertLayer(2048, 64, 2, dataplane.deliver()), cpconfig.ErrNotFound)
	require.ErrorIs(t, cpconfig.RefreshObject(dataplane.Instance(), fwMap.Object(), nil, dataplane.deliver()), cpconfig.ErrNotFound)
	require.NoError(t, fwMap.Free())
	require.NoError(t, fwMap.Free(), "a freed map is not freed again")
	require.Equal(t, free, shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator))
}

// Test_Map_Free_ReplacedMap verifies that a map replaced by one of its
// name frees once the replacing generation runs, while the replacement
// stays published.
func Test_Map_Free_ReplacedMap(t *testing.T) {
	dataplane := newMapDataplane(t)
	replaced, err := fwstatemapshm.NewMap(dataplane.owner, "state", fwstatemapshm.KindV4, smallConfig(2))
	require.NoError(t, err)
	dataplane.publish(t, replaced)
	replacement := newMap(t, dataplane.owner, "state", fwstatemapshm.KindV4, smallConfig(2))

	dataplane.publish(t, replacement)

	before, head := held(objectContext(replaced)), replaced.Table().Head.Get()
	err = replaced.InsertLayer(2048, 64, 2, dataplane.deliver())
	require.ErrorIs(t, err, cpconfig.ErrObjectReplaced)
	err = cpconfig.RefreshObject(dataplane.Instance(), replaced.Object(), nil, dataplane.deliver())
	require.ErrorIs(t, err, cpconfig.ErrObjectReplaced)
	require.Same(t, head, replaced.Table().Head.Get())
	require.True(t, replaced.Table().Pending.IsNil())
	require.Equal(t, before, held(objectContext(replaced)))

	require.NoError(t, replaced.Free())
	require.ErrorIs(t, replacement.Free(), cpconfig.ErrStillReferenced)
	require.NoError(t, cpconfig.DeleteObject(dataplane.Instance(), "fwstate_map_v4", "state", dataplane.deliver()))
}

// Test_Map_Free_EachFamilyFreesOnlyItself verifies that a v4 and a v6 map
// one agent published together are each refused while published, and once
// deleted each free gives back its own memory alone.
func Test_Map_Free_EachFamilyFreesOnlyItself(t *testing.T) {
	dataplane := newMapDataplane(t)
	allocator := &dataplane.owner.Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)
	v4Map, err := fwstatemapshm.NewMap(dataplane.owner, "m0", fwstatemapshm.KindV4, smallConfig(2))
	require.NoError(t, err)
	v6Map, err := fwstatemapshm.NewMap(dataplane.owner, "m1", fwstatemapshm.KindV6, smallConfig(2))
	require.NoError(t, err)
	dataplane.publish(t, v4Map, v6Map)
	built := shmalloc.FreeSize(allocator)

	require.ErrorIs(t, v4Map.Free(), cpconfig.ErrStillReferenced)
	require.ErrorIs(t, v6Map.Free(), cpconfig.ErrStillReferenced)
	require.Equal(t, built, shmalloc.FreeSize(allocator), "a refused free keeps the map's memory")

	require.NoError(t, cpconfig.DeleteObject(dataplane.Instance(), "fwstate_map_v4", "m0", dataplane.deliver()))
	require.NoError(t, cpconfig.DeleteObject(dataplane.Instance(), "fwstate_map_v6", "m1", dataplane.deliver()))
	require.NoError(t, v6Map.Free())
	afterV6 := shmalloc.FreeSize(allocator)
	require.Greater(t, afterV6, built, "the v6 map gives its memory back")
	require.Less(t, afterV6, free, "the v4 map keeps its memory")

	require.NoError(t, v4Map.Free())
	require.Equal(t, free, shmalloc.FreeSize(allocator))
}

// Test_DeleteObject_RefusesLinkedMap verifies that the delete of a map a
// published module links is refused as linked, the map staying published.
func Test_DeleteObject_RefusesLinkedMap(t *testing.T) {
	dataplane := newMapDataplane(t)
	instance := dataplane.Instance()
	fwMap := newMap(t, dataplane.owner, "state", fwstatemapshm.KindV4, smallConfig(2))
	dataplane.publish(t, fwMap)
	any4 := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	module, err := aclshm.NewConfig(dataplane.owner, "acl0", []aclshm.ACLRule{{
		Kind:    aclshm.RuleKindL4,
		Actions: []aclshm.ACLAction{{Kind: aclshm.ActionAllow}}, Src4s: any4, Dst4s: any4,
	}}, "state", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))

	err = cpconfig.DeleteObject(instance, "fwstate_map_v4", "state", dataplane.deliver())

	require.ErrorIs(t, err, cpconfig.ErrObjectLinked)
	require.ErrorIs(t, fwMap.Free(), cpconfig.ErrStillReferenced)
	require.NoError(t, cpconfig.DeleteModule(instance, "acl", "acl0", dataplane.deliver()))
	require.NoError(t, aclshm.FreeConfig(module))
	require.NoError(t, cpconfig.DeleteObject(instance, "fwstate_map_v4", "state", dataplane.deliver()))
}

// Test_DeleteObject_ReclaimsSupersededAgent verifies that a map a
// superseded agent published keeps serving until it is deleted, and that
// the delete of its last map reclaims that agent.
//
// The agent's memory goes with it, so the earlier process's handle is
// never freed, as after a restart.
func Test_DeleteObject_ReclaimsSupersededAgent(t *testing.T) {
	dataplane := newMapDataplane(t)
	instance := dataplane.Instance()
	fwMap, err := fwstatemapshm.NewMap(dataplane.owner, "state", fwstatemapshm.KindV4, smallConfig(2))
	require.NoError(t, err)
	dataplane.publish(t, fwMap)
	_, err = agent.Attach(instance, "fwstate", uint64(32*datasize.MB))
	require.NoError(t, err)
	require.Equal(t, 1, supersededCount(dataplane, "fwstate"), "the published map holds its agent")

	require.NoError(t, cpconfig.DeleteObject(instance, "fwstate_map_v4", "state", dataplane.deliver()))

	require.Zero(t, supersededCount(dataplane, "fwstate"))
}

// supersededCount returns how many earlier agents of that name still hold
// memory.
func supersededCount(dataplane *mapDataplane, name string) int {
	for _, entry := range dataplane.Instance().Agents() {
		if entry.Name == name {
			return entry.Superseded
		}
	}
	return 0
}
