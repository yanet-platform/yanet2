//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// grownCounters are the counters of an object replacing one that counts
// "hits": a new name before the one it continues, so their slots move.
var grownCounters = []string{"misses", "hits"}

// objectRegistries returns an object's own counter registry and the one
// its module links spawn theirs from.
func objectRegistries(object *layout.CpObject) []*layout.CounterRegistry {
	return []*layout.CounterRegistry{&object.CounterRegistry, &object.LinkCounterRegistry}
}

// newObject builds a ring object of the test object size in the agent's
// memory, with two-value counters in both of its registries.
func newObject(t testing.TB, memory *publishedFixture, owner *layout.Agent, name string, counters ...string) *layout.CpObject {
	t.Helper()
	object := (*layout.CpObject)(shmalloc.ContextAlloc(&owner.MemoryContext, objectSize))
	require.NotNil(t, object)
	require.NoError(t, cpconfig.InitObject(object, &agent.Agent{Instance: memory.Instance(), Agent: owner}, "ring", name))
	for _, counter := range counters {
		for _, registry := range objectRegistries(object) {
			_, err := cpconfig.RegisterCounter(registry, counter, 2)
			require.NoError(t, err)
		}
	}
	return object
}

// publishObject builds a ring object of the fixture's agent counting
// "hits" and publishes it.
func publishObject(t testing.TB, memory *publishedFixture, name string) *layout.CpObject {
	t.Helper()
	object := newObject(t, memory, memory.owner.Agent, name, "hits")
	require.NoError(t, updateObjects(t, memory, object))
	return object
}

// updateObjects publishes the objects, delivering the contexts to the
// workers.
func updateObjects(t testing.TB, memory *publishedFixture, objects ...*layout.CpObject) error {
	t.Helper()
	return cpconfig.UpdateObjects(memory.Instance(), objects, memory.deliver())
}

// deleteObject deletes the ring object and delivers the contexts to the
// workers when the delete publishes a generation.
func deleteObject(t *testing.T, memory *publishedFixture, name string) error {
	t.Helper()
	return cpconfig.DeleteObject(memory.Instance(), "ring", name, memory.deliver())
}

// publishedObject returns the object of a name the published generation
// holds, or nil.
func publishedObject(memory *publishedFixture, name string) *layout.CpObject {
	gen := memory.Instance().Cp.CpConfigGen.Get()
	for _, item := range registry.Items(&gen.ObjectRegistry.EntityRegistry.Registry) {
		if object := (*layout.CpObject)(unsafe.Pointer(item)); shm.String(object.Name[:]) == name {
			return object
		}
	}
	return nil
}

// workerObjects returns the objects the contexts of each worker of the
// published generation hold.
func workerObjects(memory *publishedFixture) [][]*layout.CpObject {
	gen := memory.Instance().Cp.CpConfigGen.Get()
	var held [][]*layout.CpObject
	for root := range registry.Pointees(registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)) {
		var objects []*layout.CpObject
		for object := range registry.Pointees(registry.Slice(root.Objects.Get(), root.ObjectCount)) {
			objects = append(objects, object.CpObject.Get())
		}
		held = append(held, objects)
	}
	return held
}

// publishedCounterValues returns the values of every counter the
// published generation's workers show, in the order of their storages.
func publishedCounterValues(memory *publishedFixture) [][]uint64 {
	var all [][]uint64
	for _, values := range publishedValues(memory.Instance().Cp.CpConfigGen.Get()) {
		all = append(all, slices.Clone(values))
	}
	return all
}

// freeObject frees a test object no generation holds, as a typed free
// does.
func freeObject(t testing.TB, object *layout.CpObject) {
	t.Helper()
	require.NoError(t, cpconfig.TryDestroyObject(object))
	owner := object.Entity.Agent.Get()
	cpconfig.FiniObject(object)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
	cpconfig.DestroyReleased(owner)
}

// objectTags selects the storage of the ring object of the name.
func objectTags(name string) []zone.CounterTag {
	return []zone.CounterTag{{Key: "object_name", Value: name}, {Key: "kind", Value: "object"}}
}

// linkTags selects the storages of the module links to the ring object of
// the name.
func linkTags(name string) []zone.CounterTag {
	return []zone.CounterTag{{Key: "object_name", Value: name}, {Key: "kind", Value: "module_object_link"}}
}

// registeredKinds returns, for each worker of the published generation,
// the kinds of the storages its counter storage registry holds under the
// object name.
func registeredKinds(t testing.TB, memory *publishedFixture, name string) [][]string {
	t.Helper()
	gen := memory.Instance().Cp.CpConfigGen.Get()
	roots := registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)
	require.NotEmpty(t, roots)
	all := make([][]string, len(roots))
	for worker := range roots {
		storages := roots[worker].Get().CounterStorageRegistry.Get()
		items := registry.Slice(storages.Items.Get(), storages.Count)
		for idx := range items {
			item := &items[idx]
			tags := map[string]string{}
			for _, tag := range item.Tags[:item.TagCount] {
				tags[shm.String(tag.Key[:])] = shm.String(tag.Value[:])
			}
			if tags["object_name"] == name {
				all[worker] = append(all[worker], tags["kind"])
			}
		}
	}
	return all
}

// registrySize is the entry count and capacity of a worker's counter
// storage registry.
type registrySize struct {
	Count    uint64
	Capacity uint64
}

// registrySizes returns the size of each worker's counter storage registry
// in the published generation.
func registrySizes(t testing.TB, memory *publishedFixture) []registrySize {
	t.Helper()
	gen := memory.Instance().Cp.CpConfigGen.Get()
	roots := registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)
	require.NotEmpty(t, roots)
	sizes := make([]registrySize, len(roots))
	for worker := range roots {
		storages := roots[worker].Get().CounterStorageRegistry.Get()
		sizes[worker] = registrySize{Count: storages.Count, Capacity: storages.Capacity}
	}
	return sizes
}

// publishedGroups returns every counter group the published generation
// shows.
func publishedGroups(t testing.TB, memory *publishedFixture) []zone.CounterGroup {
	t.Helper()
	pinned, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	groups, err := pinned.Counters(nil)
	require.NoError(t, err)
	return groups
}

// linkStorage returns the storage of the rich fixture's linked module's
// link to the ring object of the name, in the first worker's context.
func linkStorage(t *testing.T, memory *publishedFixture, name string) *layout.CounterStorage {
	t.Helper()
	linked := linkedModuleContext(t, memory)
	links := unsafe.Slice(linked.ObjectLinks.Get(), linked.ObjectLinkCount)
	for idx := range links {
		if shm.String(links[idx].ObjectEctx.Get().CpObject.Get().Name[:]) == name {
			return links[idx].CounterStorage.Get()
		}
	}
	require.Failf(t, "no link", "the linked module links no object %s", name)
	return nil
}

// requireNoPages asserts that a counter storage holds no value pages.
func requireNoPages(t testing.TB, storage *layout.CounterStorage, msgAndArgs ...any) {
	t.Helper()
	require.NotNil(t, storage, msgAndArgs...)
	for pool := range storage.Pools {
		require.Zero(t, storage.Pools[pool].BlockCount, msgAndArgs...)
	}
}

// objectContexts returns the context each worker of the published generation
// holds for the ring object of the name, nil where the worker holds none.
func objectContexts(t testing.TB, memory *publishedFixture, name string) []*layout.ObjectEctx {
	t.Helper()
	gen := memory.Instance().Cp.CpConfigGen.Get()
	index, ok := registry.LookupObjectIndex(&gen.ObjectRegistry, "ring", name)
	require.True(t, ok, "object %s is published", name)
	roots := registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)
	require.NotEmpty(t, roots)
	contexts := make([]*layout.ObjectEctx, len(roots))
	for worker := range roots {
		objects := registry.Slice(roots[worker].Get().Objects.Get(), roots[worker].Get().ObjectCount)
		require.Less(t, int(index), len(objects))
		contexts[worker] = objects[index].Get()
	}
	return contexts
}

// objectStorages returns the storage each worker of the published
// generation holds for the ring object of the name.
func objectStorages(t testing.TB, memory *publishedFixture, name string) []*layout.CounterStorage {
	t.Helper()
	contexts := objectContexts(t, memory, name)
	storages := make([]*layout.CounterStorage, len(contexts))
	for worker, object := range contexts {
		require.NotNil(t, object, "worker %d holds the object", worker)
		storages[worker] = object.CounterStorage.Get()
	}
	return storages
}

// Test_UpdateObjects_ReplacesObjects verifies that objects built and
// published from Go replace those of their names in the generation and in
// every worker's contexts.
//
// A replacement continues the counters of the object it replaces, in its
// own storages and in those of the module links to it; the replaced
// object is released for its free, and a module linking it links its
// replacement. The linked module links the objects throughout, as only
// a linked object has contexts.
func Test_UpdateObjects_ReplacesObjects(t *testing.T) {
	cases := []struct {
		name string
		// objects are the names of the objects the update publishes.
		objects []string
	}{
		{"fresh object", []string{"fresh"}},
		{"object replacing one that counts", []string{"state"}},
		{"object replacing one a module links", []string{"events"}},
		{"linked and fresh objects together", []string{"events", "fresh"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newRichFixture(t)
			publishObject(t, memory, "state")
			require.NoError(t, updateModules(t, memory, linkedModule(t, memory, "events", "state")))
			countAll(memory)
			replaced := map[string]*layout.CpObject{}
			var objects []*layout.CpObject
			for _, name := range tc.objects {
				replaced[name] = publishedObject(memory, name)
				objects = append(objects, newObject(t, memory, memory.owner.Agent, name, grownCounters...))
			}
			var linkHits uint64
			if replaced["events"] != nil {
				linkHits = counterTotal(t, memory, "hits", linkTags("events")...)
			}

			require.NoError(t, updateObjects(t, memory, objects...))
			require.NoError(t, updateModules(t, memory, linkedModule(t, memory, append([]string{"events", "state"}, tc.objects...)...)))

			for idx, name := range tc.objects {
				require.Same(t, objects[idx], publishedObject(memory, name))
				for _, held := range workerObjects(memory) {
					require.Contains(t, held, objects[idx], "every worker holds %q", name)
				}
				// Each of the two workers counted one hit before the update.
				hits := uint64(0)
				if replaced[name] != nil {
					hits = 2
					freeObject(t, replaced[name])
				}
				require.Equal(t, hits, counterTotal(t, memory, "hits", objectTags(name)...), "%q continues the hits", name)
			}
			linked := linkedModuleContext(t, memory)
			link := &unsafe.Slice(linked.ObjectLinks.Get(), linked.ObjectLinkCount)[0]
			require.Same(t, publishedObject(memory, "events"), link.ObjectEctx.Get().CpObject.Get())
			if replaced["events"] != nil {
				require.NotZero(t, linkHits)
				require.Equal(t, linkHits, counterTotal(t, memory, "hits", linkTags("events")...), "the module's link continues the hits")
			}
		})
	}
}

// Test_UpdateObjects_UnlinkedObjectGetsNoContext verifies that an object no
// module configuration links is published without an execution context.
//
// The slot of each worker's object table stays empty and its counters
// register no storage.
func Test_UpdateObjects_UnlinkedObjectGetsNoContext(t *testing.T) {
	memory := newRichFixture(t)
	object := publishObject(t, memory, "state")

	require.Same(t, object, publishedObject(memory, "state"), "the object is published")
	contexts := objectContexts(t, memory, "state")
	require.Len(t, contexts, 2)
	for worker, context := range contexts {
		require.Nil(t, context, "worker %d holds no context of the unlinked object", worker)
	}
	for worker, kinds := range registeredKinds(t, memory, "state") {
		require.Empty(t, kinds, "worker %d", worker)
	}
}

func Test_CreateObjectWithModule_CompetingCreators(t *testing.T) {
	memory := newRichFixture(t)
	first := newObject(t, memory, memory.owner.Agent, "state")
	second := newObject(t, memory, memory.owner.Agent, "state")
	winner := newBlackhole(t, memory, "winner")
	loser := newBlackhole(t, memory, "loser")
	for _, module := range []*layout.CpModule{winner, loser} {
		_, err := cpconfig.LinkObject(module, "ring", "state")
		require.NoError(t, err)
	}

	require.NoError(t, cpconfig.CreateObjectWithModule(memory.Instance(), first, winner, memory.deliver()))
	before := publishedModules(t, memory)
	require.ErrorIs(t, cpconfig.CreateObjectWithModule(memory.Instance(), second, loser, memory.deliver()), cpconfig.ErrObjectReplaced)
	require.Equal(t, before, publishedModules(t, memory))
	require.Same(t, first, publishedObject(memory, "state"))
	freeObject(t, second)
	require.NoError(t, updateModules(t, memory, loser))
	require.Same(t, first, publishedObject(memory, "state"))
	require.Same(t, loser, publishedModule(t, memory.Instance().Cp.CpConfigGen.Get(), "loser"))
}

// Test_UpdateModules_ObjectContextFollowsTheLink verifies that an object no
// module links gets its context with the link, and loses it without.
//
// The context holds the storages of the object's counters and of its
// links', in every worker; the object stays published without the link.
func Test_UpdateModules_ObjectContextFollowsTheLink(t *testing.T) {
	memory := newRichFixture(t)
	object := publishObject(t, memory, "state")

	require.NoError(t, updateModules(t, memory, linkedModule(t, memory, "events", "state")))

	// The fixture runs the linked module at three places, so the storage
	// of each link follows the object's own.
	require.Len(t, objectStorages(t, memory, "state"), 2)
	for worker, kinds := range registeredKinds(t, memory, "state") {
		require.Equal(t, []string{"object", "module_object_link", "module_object_link", "module_object_link"}, kinds, "worker %d", worker)
	}

	require.NoError(t, updateModules(t, memory, linkedModule(t, memory, "events")))

	require.Same(t, object, publishedObject(memory, "state"), "the unlinked object stays published")
	for worker, context := range objectContexts(t, memory, "state") {
		require.Nil(t, context, "worker %d", worker)
	}
	for worker, kinds := range registeredKinds(t, memory, "state") {
		require.Empty(t, kinds, "worker %d", worker)
	}
}

// Test_UpdateModules_UnreachedModuleLinksItsObjects verifies that a module
// no chain runs still gives the objects it links a context.
//
// A link alone counts: a delete of such an object is refused as linked.
func Test_UpdateModules_UnreachedModuleLinksItsObjects(t *testing.T) {
	memory := newRichFixture(t)
	publishObject(t, memory, "state")
	holder := newBlackhole(t, memory, "holder")
	_, err := cpconfig.LinkObject(holder, "ring", "state")
	require.NoError(t, err)

	require.NoError(t, updateModules(t, memory, holder))

	pinned, err := memory.Instance().Pin()
	require.NoError(t, err)
	positions := slices.Collect(pinned.ModulePositions("blackhole"))
	pinned.Release()
	for _, position := range positions {
		require.NotEqual(t, "holder", position.ModuleName, "no chain runs the linking module")
	}
	require.Len(t, objectStorages(t, memory, "state"), 2)
	require.ErrorIs(t, deleteObject(t, memory, "state"), cpconfig.ErrObjectLinked)
}

// Test_UpdateModules_RegistersStoragesOfCountersOnly verifies that a
// worker's counter storage registry holds an object's storage only when
// the object's own registry holds counters, and the storage of a module's
// link to it only when its link registry does.
//
// The workers hold a storage of the object without counters all the same,
// and the counters of the object with them and of its link are queried.
func Test_UpdateModules_RegistersStoragesOfCountersOnly(t *testing.T) {
	memory := newRichFixture(t)
	own := newObject(t, memory, memory.owner.Agent, "own")
	_, err := cpconfig.RegisterCounter(&own.CounterRegistry, "hits", 2)
	require.NoError(t, err)
	links := newObject(t, memory, memory.owner.Agent, "links")
	_, err = cpconfig.RegisterCounter(&links.LinkCounterRegistry, "hits", 2)
	require.NoError(t, err)
	require.NoError(t, updateObjects(t, memory, newObject(t, memory, memory.owner.Agent, "plain"), own, links))

	require.NoError(t, updateModules(t, memory, linkedModule(t, memory, "events", "plain", "own", "links")))

	for worker, kinds := range registeredKinds(t, memory, "plain") {
		require.Empty(t, kinds, "worker %d", worker)
	}
	for worker, kinds := range registeredKinds(t, memory, "own") {
		require.Equal(t, []string{"object"}, kinds, "worker %d", worker)
	}
	for worker, kinds := range registeredKinds(t, memory, "links") {
		require.NotEmpty(t, kinds, "worker %d", worker)
		require.NotContains(t, kinds, "object", "worker %d", worker)
	}
	for worker, storage := range objectStorages(t, memory, "plain") {
		require.NotNil(t, storage, "worker %d", worker)
	}
	countAll(memory)
	require.NotZero(t, counterTotal(t, memory, "hits", objectTags("events")...))
	require.NotZero(t, counterTotal(t, memory, "hits", linkTags("events")...))
}

// Test_UpdateModules_CounterlessObjectsTakeNoRegistryEntries verifies that
// publishing more objects without counters, each linked by a module, than
// any worker's counter storage registry has room left for adds no entry and
// grows no registry.
//
// The published generation shows the same counter groups.
func Test_UpdateModules_CounterlessObjectsTakeNoRegistryEntries(t *testing.T) {
	memory := newRichFixture(t)
	before := registrySizes(t, memory)
	groups := publishedGroups(t, memory)
	room := uint64(0)
	for _, size := range before {
		room = max(room, size.Capacity-size.Count)
	}
	names := []string{"events"}
	var objects []*layout.CpObject
	for idx := range room + 1 {
		name := "plain" + strconv.FormatUint(idx, 10)
		names = append(names, name)
		objects = append(objects, newObject(t, memory, memory.owner.Agent, name))
	}
	require.NoError(t, updateObjects(t, memory, objects...))

	require.NoError(t, updateModules(t, memory, linkedModule(t, memory, names...)))

	require.Equal(t, before, registrySizes(t, memory))
	require.Equal(t, groups, publishedGroups(t, memory))
}

// Test_UpdateObjects_ReplacementAddingCountersKeepsThem verifies that an
// object without counters replaced by one with them registers its storage
// and its link's, whose counts later generations keep.
func Test_UpdateObjects_ReplacementAddingCountersKeepsThem(t *testing.T) {
	memory := newRichFixture(t)
	require.NoError(t, updateObjects(t, memory, newObject(t, memory, memory.owner.Agent, "plain")))
	require.NoError(t, updateModules(t, memory, linkedModule(t, memory, "events", "plain")))

	require.NoError(t, updateObjects(t, memory, newObject(t, memory, memory.owner.Agent, "plain", "hits")))
	countAll(memory)
	hits := counterTotal(t, memory, "hits", objectTags("plain")...)
	linkHits := counterTotal(t, memory, "hits", linkTags("plain")...)
	require.NoError(t, updateModules(t, memory, linkedModule(t, memory, "events", "plain")))

	for worker, kinds := range registeredKinds(t, memory, "plain") {
		require.Contains(t, kinds, "object", "worker %d", worker)
		require.Contains(t, kinds, "module_object_link", "worker %d", worker)
	}
	require.NotZero(t, hits)
	require.NotZero(t, linkHits)
	require.Equal(t, hits, counterTotal(t, memory, "hits", objectTags("plain")...))
	require.Equal(t, linkHits, counterTotal(t, memory, "hits", linkTags("plain")...))

	require.NoError(t, updateObjects(t, memory, newObject(t, memory, memory.owner.Agent, "plain", "hits")))

	require.Equal(t, hits, counterTotal(t, memory, "hits", objectTags("plain")...))
	require.Equal(t, linkHits, counterTotal(t, memory, "hits", linkTags("plain")...))
}

// Test_UpdateObjects_ObjectWhoseCountersLeftDropsItsPages verifies that an
// object whose counters all left takes no registry entry for its storage
// or its link's, and its storage no value pages.
//
// Counters coming back start from zero and register again.
func Test_UpdateObjects_ObjectWhoseCountersLeftDropsItsPages(t *testing.T) {
	memory := newRichFixture(t)
	require.NoError(t, updateObjects(t, memory, newObject(t, memory, memory.owner.Agent, "dropped", "hits")))
	require.NoError(t, updateModules(t, memory, linkedModule(t, memory, "events", "dropped")))
	countAll(memory)
	require.NotZero(t, counterTotal(t, memory, "hits", objectTags("dropped")...))

	// A replacement carries a name it does not register for one generation.
	for range 2 {
		require.NoError(t, updateObjects(t, memory, newObject(t, memory, memory.owner.Agent, "dropped")))
	}

	require.Zero(t, publishedObject(memory, "dropped").CounterRegistry.Count)
	require.Zero(t, publishedObject(memory, "dropped").LinkCounterRegistry.Count)
	for worker, kinds := range registeredKinds(t, memory, "dropped") {
		require.Empty(t, kinds, "worker %d", worker)
	}
	for worker, storage := range objectStorages(t, memory, "dropped") {
		requireNoPages(t, storage, "worker %d", worker)
	}
	requireNoPages(t, linkStorage(t, memory, "dropped"), "the link storage")

	require.NoError(t, updateObjects(t, memory, newObject(t, memory, memory.owner.Agent, "dropped", "hits")))

	for worker, kinds := range registeredKinds(t, memory, "dropped") {
		require.Contains(t, kinds, "object", "worker %d", worker)
		require.Contains(t, kinds, "module_object_link", "worker %d", worker)
	}
	require.Zero(t, counterTotal(t, memory, "hits", objectTags("dropped")...))
	require.Zero(t, counterTotal(t, memory, "hits", linkTags("dropped")...))
}

// Test_UpdateModules_RuntimeStorageWhoseCountersLeftDropsItsPages verifies
// that a module's runtime counter storage whose counters all left holds no
// value pages.
func Test_UpdateModules_RuntimeStorageWhoseCountersLeftDropsItsPages(t *testing.T) {
	memory := newRichFixture(t)

	// A replacement carries a name it does not register for one generation.
	for range 2 {
		module := newBlackhole(t, memory, "linked")
		_, err := cpconfig.LinkObject(module, "ring", "events")
		require.NoError(t, err)
		_, _, err = cpconfig.ModuleCounterRegistry(module, "rules")
		require.NoError(t, err)
		for _, device := range []string{"port1", "virt"} {
			_, err = cpconfig.LinkDevice(module, device)
			require.NoError(t, err)
		}
		require.NoError(t, updateModules(t, memory, module))
	}

	linked := linkedModuleContext(t, memory)
	require.Equal(t, uint64(1), linked.RuntimeCounterStorageCount)
	storage := unsafe.Slice(linked.RuntimeCounterStorages.Get(), 1)[0].Get()
	require.NotNil(t, storage)
	require.Zero(t, storage.Registry.Get().Count, "the runtime counters must have left")
	requireNoPages(t, storage)
}

// Test_UpdateObjects_RepublishingObjectIsBarrier verifies that publishing
// the object the generation holds again, as the fwstate map service does
// between unlinking a map's layers and freeing them, publishes a new
// generation every worker runs.
//
// The object stays published and held by every worker, its counters and
// those of the module links to it keep their counts, and its free is still
// refused.
func Test_UpdateObjects_RepublishingObjectIsBarrier(t *testing.T) {
	memory := newRichFixture(t)
	object := publishedObject(memory, "events")
	countAll(memory)
	hits := counterTotal(t, memory, "hits", objectTags("events")...)
	linkHits := counterTotal(t, memory, "hits", linkTags("events")...)
	before := memory.Instance().Cp.CpConfigGen.Get().Gen

	require.NoError(t, updateObjects(t, memory, object))

	require.Greater(t, memory.Instance().Cp.CpConfigGen.Get().Gen, before)
	require.Same(t, object, publishedObject(memory, "events"))
	for _, held := range workerObjects(memory) {
		require.Contains(t, held, object)
	}
	require.NotZero(t, hits)
	require.Equal(t, hits, counterTotal(t, memory, "hits", objectTags("events")...))
	require.Equal(t, linkHits, counterTotal(t, memory, "hits", linkTags("events")...))
	require.ErrorIs(t, cpconfig.TryDestroyObject(object), cpconfig.ErrStillReferenced)
}

// Test_UpdateObjects_ReplacingLastObjectReclaimsSupersededAgent verifies
// that replacing the last published object of a superseded agent reclaims
// that agent in the same update.
func Test_UpdateObjects_ReplacingLastObjectReclaimsSupersededAgent(t *testing.T) {
	memory := newRichFixture(t)
	original := newObject(t, memory, attachRestarting(t, memory).Agent, "state", "hits")
	require.NoError(t, updateObjects(t, memory, original))
	successor := attachRestarting(t, memory).Agent
	require.Equal(t, 1, supersededCount(memory, "restarting"))

	require.NoError(t, updateObjects(t, memory, newObject(t, memory, successor, "state", grownCounters...)))

	require.Zero(t, supersededCount(memory, "restarting"))
}

// Test_UpdateObjects_RefusesSupersededOwner verifies that an update
// holding an object of a superseded agent is refused as a failed
// precondition, publishing nothing and taking nothing.
//
// A current agent's object ahead of it gives back the hold its agent took.
func Test_UpdateObjects_RefusesSupersededOwner(t *testing.T) {
	cases := []struct {
		name string
		// current is whether an object of a current agent comes first.
		current bool
	}{
		{"object of a superseded agent", false},
		{"current object before one of a superseded agent", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newRichFixture(t)
			current := attachRestarting(t, memory)
			supersedeOwner(t, memory)
			before := sharedState(memory)
			var objects []*layout.CpObject
			if tc.current {
				objects = append(objects, newObject(t, memory, current.Agent, "current", "hits"))
			}
			objects = append(objects, newObject(t, memory, memory.owner.Agent, "late", "hits"))

			err := updateObjects(t, memory, objects...)

			require.ErrorIs(t, err, cpconfig.ErrSupersededOwner)
			requireLeftAsFound(t, before, memory, objects...)
		})
	}
}

// Test_UpdateObjects_RefusesRepeatedObject verifies that an update naming
// an object twice, in a row or apart, is refused whole as a repeat.
func Test_UpdateObjects_RefusesRepeatedObject(t *testing.T) {
	tests := []struct {
		name  string
		order func(first, second, other *layout.CpObject) []*layout.CpObject
	}{
		{name: "named twice in a row", order: func(first, second, other *layout.CpObject) []*layout.CpObject {
			return []*layout.CpObject{first, second, other}
		}},
		{name: "named again after others", order: func(first, second, other *layout.CpObject) []*layout.CpObject {
			return []*layout.CpObject{first, other, second}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			memory := newRichFixture(t)
			before := sharedState(memory)
			first := newObject(t, memory, memory.owner.Agent, "twice")
			second := newObject(t, memory, memory.owner.Agent, "twice")
			other := newObject(t, memory, memory.owner.Agent, "other")
			objects := tt.order(first, second, other)

			err := updateObjects(t, memory, objects...)

			require.ErrorIs(t, err, cpconfig.ErrRepeated)
			requireLeftAsFound(t, before, memory, objects...)
		})
	}
}

// Test_UpdateObjects_AcceptsOneNameOfTwoTypes verifies that an update
// naming objects of two types by one name publishes both.
func Test_UpdateObjects_AcceptsOneNameOfTwoTypes(t *testing.T) {
	memory := newRichFixture(t)
	ring := newObject(t, memory, memory.owner.Agent, "shared")
	other := (*layout.CpObject)(shmalloc.ContextAlloc(&memory.owner.Agent.MemoryContext, objectSize))
	require.NotNil(t, other)
	require.NoError(t, cpconfig.InitObject(other, memory.owner, "fwstate_map_v4", "shared"))

	require.NoError(t, updateObjects(t, memory, ring, other))

	gen := memory.Instance().Cp.CpConfigGen.Get()
	published := map[string]*layout.CpObject{}
	for _, item := range registry.Items(&gen.ObjectRegistry.EntityRegistry.Registry) {
		object := (*layout.CpObject)(unsafe.Pointer(item))
		if shm.String(object.Name[:]) == "shared" {
			published[shm.String(object.Type[:])] = object
		}
	}
	require.Same(t, ring, published["ring"])
	require.Same(t, other, published["fwstate_map_v4"])
}

// Test_UpdateObjects_ExhaustedZoneFreesUpdate verifies that an object
// update the zone runs out of memory for part-way frees every block it
// took from the zone and drops every reference it took.
//
// The object replaces one a module links, so the link contexts spawn from
// its link counters. The previous generation stays published and the
// exhaustion is reported; the budgets together must run out in the copy
// and in both workers, and a worker's tree of this fixture takes more
// than the shared budgets keep.
func Test_UpdateObjects_ExhaustedZoneFreesUpdate(t *testing.T) {
	budgets := append(slices.Clone(exhaustionBudgets), struct {
		name   string
		blocks []uintptr
	}{"two 256 KB blocks", []uintptr{256 * kilobyte, 256 * kilobyte}})
	failures := map[string]bool{}
	for _, budget := range budgets {
		t.Run(budget.name, func(t *testing.T) {
			memory := newRichFixture(t)
			nativetest.LeaveOnly(t, &memory.Instance().Cp.BlockAllocator, budget.blocks...)
			before := sharedState(memory)
			object := newObject(t, memory, memory.owner.Agent, "events", grownCounters...)

			err := updateObjects(t, memory, object)

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			requireLeftAsFound(t, before, memory, object)
			failures[failurePlace(t, err)] = true
		})
	}
	require.Equal(t, map[string]bool{"copy": true, "worker 0": true, "worker 1": true}, failures)
}

// Test_UpdateObjects_CounterLinkFailureFreesCopy verifies that an object
// whose counters cannot continue the replaced object's fails at the
// registry that cannot, publishing nothing and taking nothing.
//
// A counter redeclared at another size refuses the link, and an agent
// without memory fails the registry that must carry a name. The object
// keeps what its links grew until it is freed.
func Test_UpdateObjects_CounterLinkFailureFreesCopy(t *testing.T) {
	cases := []struct {
		name string
		// build returns the object replacing "state", which counts "hits"
		// in both registries.
		build func(t *testing.T, memory *publishedFixture) *layout.CpObject
		// exhausted marks an update its agent's memory runs out for: the
		// agent keeps no free block.
		exhausted bool
		// failing is the registry whose link fails.
		failing string
	}{
		{
			name: "own counter redeclared at another size",
			build: func(t *testing.T, memory *publishedFixture) *layout.CpObject {
				object := newObject(t, memory, memory.owner.Agent, "state")
				_, err := cpconfig.RegisterCounter(&object.CounterRegistry, "hits", 4)
				require.NoError(t, err)
				return object
			},
			failing: "link counter registry",
		},
		{
			name: "link counter redeclared at another size",
			build: func(t *testing.T, memory *publishedFixture) *layout.CpObject {
				object := newObject(t, memory, memory.owner.Agent, "state")
				_, err := cpconfig.RegisterCounter(&object.CounterRegistry, "hits", 2)
				require.NoError(t, err)
				_, err = cpconfig.RegisterCounter(&object.LinkCounterRegistry, "hits", 4)
				require.NoError(t, err)
				return object
			},
			failing: "link the link counter registry",
		},
		{
			name: "agent memory exhausted carrying an own counter",
			build: func(t *testing.T, memory *publishedFixture) *layout.CpObject {
				return newObject(t, memory, memory.owner.Agent, "state")
			},
			exhausted: true,
			failing:   "link counter registry",
		},
		{
			name: "agent memory exhausted carrying a link counter",
			build: func(t *testing.T, memory *publishedFixture) *layout.CpObject {
				object := newObject(t, memory, memory.owner.Agent, "state")
				_, err := cpconfig.RegisterCounter(&object.CounterRegistry, "hits", 2)
				require.NoError(t, err)
				return object
			},
			exhausted: true,
			failing:   "link the link counter registry",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newRichFixture(t)
			publishObject(t, memory, "state")
			before := sharedState(memory)
			object := tc.build(t, memory)
			restore := func() {}
			if tc.exhausted {
				restore = nativetest.LeaveOnly(t, &memory.owner.Agent.BlockAllocator)
			}

			err := updateObjects(t, memory, object)
			restore()

			require.ErrorContains(t, err, "upsert object ring:state: "+tc.failing+": ")
			require.Equal(t, tc.exhausted, errors.Is(err, shmalloc.ErrNoMemory))
			requireLeftAsFound(t, before, memory, object)
		})
	}
}

// Test_FiniObjects_UnlinksOnlyTheirContexts verifies that finalising
// objects made before another unlinks their memory contexts from the
// agent's and leaves the others in their order.
func Test_FiniObjects_UnlinksOnlyTheirContexts(t *testing.T) {
	memory := newObjectsFixture(t, 0)
	owner := memory.owner.Agent
	before := agentChildren(owner)
	replaced := newObjects(t, memory, owner, "old", 3)
	kept := newObject(t, memory, owner, "new", "hits")

	cpconfig.FiniObjects(replaced)

	require.Equal(t, append([]*layout.MemoryContext{&kept.Entity.MemoryContext}, before...), agentChildren(owner))
}

// Test_FiniObjects_ClearsTheirAgent verifies that each object finalised
// together loses its agent, as FiniObject leaves one.
func Test_FiniObjects_ClearsTheirAgent(t *testing.T) {
	memory := newObjectsFixture(t, 0)
	replaced := newObjects(t, memory, memory.owner.Agent, "old", 3)

	cpconfig.FiniObjects(replaced)

	for idx, object := range replaced {
		require.Nil(t, object.Entity.Agent.Get(), "object %d", idx)
	}
}

// Test_FiniObjects_ReturnsEveryByte verifies that freeing the blocks of
// objects finalised together returns every byte they and their counters
// took.
func Test_FiniObjects_ReturnsEveryByte(t *testing.T) {
	memory := newObjectsFixture(t, 0)
	owner := memory.owner.Agent
	free := shmalloc.FreeSize(&owner.BlockAllocator)
	var replaced []*layout.CpObject
	for idx := range 3 {
		replaced = append(replaced, newObject(t, memory, owner, "old"+strconv.Itoa(idx), "hits"))
	}

	cpconfig.FiniObjects(replaced)
	for _, object := range replaced {
		shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
	}

	require.Equal(t, free, shmalloc.FreeSize(&owner.BlockAllocator))
}

// Benchmark_FiniObjects_Replaced measures finalising the older half of an
// agent's objects, one by one and together, per object.
//
// The older half is made first, as the objects an update replaced are made
// before their replacements. Blocks are freed outside the timing.
func Benchmark_FiniObjects_Replaced(b *testing.B) {
	modes := []struct {
		name string
		fini func(objects []*layout.CpObject)
	}{
		{name: "one by one", fini: func(objects []*layout.CpObject) {
			for _, object := range objects {
				cpconfig.FiniObject(object)
			}
		}},
		{name: "together", fini: cpconfig.FiniObjects},
	}
	for _, mode := range modes {
		for _, count := range []int{1000, 8000} {
			b.Run(fmt.Sprintf("%s/replaced=%d", mode.name, count), func(b *testing.B) {
				memory := newObjectsFixture(b, 0)
				owner := memory.owner.Agent
				rounds := 0
				for b.Loop() {
					b.StopTimer()
					replaced := newObjects(b, memory, owner, "old", count)
					kept := newObjects(b, memory, owner, "new", count)
					b.StartTimer()
					mode.fini(replaced)
					b.StopTimer()
					rounds++
					for _, object := range replaced {
						shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
					}
					for _, object := range slices.Backward(kept) {
						cpconfig.FiniObject(object)
						shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
					}
					b.StartTimer()
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(rounds*count), "ns/object")
			})
		}
	}
}

// Benchmark_UpdateObjects_Distinct measures a whole update publishing
// objects of distinct names, each replacing the objects of the last, per
// object.
//
// The objects are built, and those each update replaces freed, outside
// the timing. No module links the objects, so each takes a slot of every
// worker's object table and no counter storage: the control-plane zone
// holds two updates' objects.
func Benchmark_UpdateObjects_Distinct(b *testing.B) {
	for _, count := range []int{1000, 8000} {
		b.Run(fmt.Sprintf("objects=%d", count), func(b *testing.B) {
			b.ReportAllocs()
			memory := newFixture(b, nativetest.Config{
				ObjectTypes: []string{"ring"},
				CPMemory:    uint64(256 * datasize.MB),
			})
			owner := memory.owner.Agent
			replaced := newObjects(b, memory, owner, "service", count)
			require.NoError(b, updateObjects(b, memory, replaced...))
			rounds := 0
			for b.Loop() {
				b.StopTimer()
				objects := newObjects(b, memory, owner, "service", count)
				b.StartTimer()
				require.NoError(b, updateObjects(b, memory, objects...))
				b.StopTimer()
				rounds++
				freeReplacedObjects(b, owner, replaced)
				replaced = objects
				b.StartTimer()
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(rounds*count), "ns/object")
		})
	}
}

// Benchmark_DeleteObject_Unlinked measures deleting unlinked objects,
// per object.
//
// The objects are built and published, and those deleted freed, outside
// the timing. No module links them, so a delete takes each out of the
// published generation without building one.
func Benchmark_DeleteObject_Unlinked(b *testing.B) {
	for _, count := range []int{1000, 8000} {
		b.Run(fmt.Sprintf("objects=%d", count), func(b *testing.B) {
			b.ReportAllocs()
			memory := newFixture(b, nativetest.Config{
				ObjectTypes: []string{"ring"},
				CPMemory:    uint64(256 * datasize.MB),
			})
			owner := memory.owner.Agent
			deleted := newObjects(b, memory, owner, "service", count)
			require.NoError(b, updateObjects(b, memory, deleted...))
			rounds := 0
			for b.Loop() {
				for _, object := range deleted {
					require.NoError(b, cpconfig.DeleteObject(memory.Instance(), "ring", shm.String(object.Name[:]), memory.deliver()))
				}
				b.StopTimer()
				rounds++
				freeReplacedObjects(b, owner, deleted)
				deleted = newObjects(b, memory, owner, "service", count)
				require.NoError(b, updateObjects(b, memory, deleted...))
				b.StartTimer()
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(rounds*count), "ns/object")
		})
	}
}

// freeReplacedObjects frees objects of the agent no generation holds.
func freeReplacedObjects(t testing.TB, owner *layout.Agent, objects []*layout.CpObject) {
	t.Helper()
	for _, object := range objects {
		require.NoError(t, cpconfig.TryDestroyObject(object))
	}
	cpconfig.FiniObjects(objects)
	for _, object := range objects {
		shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
		cpconfig.DestroyReleased(owner)
	}
}

// newObjects builds count ring objects of the agent named prefix and their
// index, without counters.
func newObjects(t testing.TB, memory *publishedFixture, owner *layout.Agent, prefix string, count int) []*layout.CpObject {
	t.Helper()
	objects := make([]*layout.CpObject, count)
	for idx := range objects {
		objects[idx] = newObject(t, memory, owner, prefix+strconv.Itoa(idx))
	}
	return objects
}

// agentChildren returns the memory contexts of the agent's children in
// list order.
func agentChildren(owner *layout.Agent) []*layout.MemoryContext {
	var children []*layout.MemoryContext
	for child := owner.MemoryContext.FirstChild.Get(); child != nil; child = child.NextSibling.Get() {
		children = append(children, child)
	}
	return children
}

// linkNames returns each object the module links as "type:name", in index
// order.
func linkNames(module *layout.CpModule) []string {
	var names []string
	for _, link := range registry.Slice(module.Objects.Get(), module.ObjectCount) {
		names = append(names, shm.String(link.Type[:])+":"+shm.String(link.Name[:]))
	}
	return names
}

// Test_LinkObject_IndexesLinks verifies that a module linking objects
// appends each new object to its links and returns its index, and that
// an update publishes it with the links resolved.
//
// Linking an object a second time returns its first index.
func Test_LinkObject_IndexesLinks(t *testing.T) {
	memory := newRichFixture(t)
	publishObject(t, memory, "state")
	module := newBlackhole(t, memory, "linking")
	var indexes []uint64

	for _, name := range []string{"state", "events", "state"} {
		index, err := cpconfig.LinkObject(module, "ring", name)
		require.NoError(t, err)
		indexes = append(indexes, index)
	}
	require.NoError(t, updateModules(t, memory, module))

	require.Equal(t, []uint64{0, 1, 0}, indexes)
	require.Equal(t, []string{"ring:state", "ring:events"}, linkNames(module))
	require.Same(t, module, publishedModule(t, memory.Instance().Cp.CpConfigGen.Get(), "linking"))
}

// Test_LinkObject_AgentMemoryFailureKeepsLinks verifies that a link the
// agent has no memory for fails, leaving the module's links and the
// agent's memory as they were.
func Test_LinkObject_AgentMemoryFailureKeepsLinks(t *testing.T) {
	memory := newPublishedFixture(t)
	module, err := cpconfig.NewBlackhole(memory.owner, "linking")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, "ring", "state")
	require.NoError(t, err)
	links := module.Objects.Get()
	nativetest.LeaveOnly(t, &memory.owner.Agent.BlockAllocator)
	free := shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator)

	_, err = cpconfig.LinkObject(module, "ring", "other")

	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	require.Same(t, links, module.Objects.Get(), "the module keeps its links")
	require.Equal(t, []string{"ring:state"}, linkNames(module))
	require.Equal(t, free, shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator), "the agent's free bytes")
}

// Test_LinkObjects_IndexesLinks verifies that linking objects of a type
// together returns the first index of a name linked before or named twice,
// and appends the others in their order.
func Test_LinkObjects_IndexesLinks(t *testing.T) {
	memory := newPublishedFixture(t)
	module, err := cpconfig.NewBlackhole(memory.owner, "linking")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, "ring", "state")
	require.NoError(t, err)

	indexes, err := cpconfig.LinkObjects(module, "ring", []string{"events", "state", "extra", "events"})

	require.NoError(t, err)
	require.Equal(t, []uint64{1, 0, 2, 1}, indexes)
	require.Equal(t, []string{"ring:state", "ring:events", "ring:extra"}, linkNames(module))
}

// Test_LinkObjects_PublishedLinksReachTheirObjects verifies that a module
// with no links, given its objects together, publishes a context whose
// link at each returned index reaches the object of its name.
func Test_LinkObjects_PublishedLinksReachTheirObjects(t *testing.T) {
	memory := newRichFixture(t)
	publishObject(t, memory, "state")
	module := newBlackhole(t, memory, "linked")
	names := []string{"state", "events", "state"}

	indexes, err := cpconfig.LinkObjects(module, "ring", names)
	require.NoError(t, err)
	require.NoError(t, updateModules(t, memory, module))

	linked := linkedModuleContext(t, memory)
	links := unsafe.Slice(linked.ObjectLinks.Get(), linked.ObjectLinkCount)
	for idx, name := range names {
		object := links[indexes[idx]].ObjectEctx.Get().CpObject.Get()
		require.Equal(t, name, shm.String(object.Name[:]), "name %d", idx)
	}
}

// Test_LinkObjects_SameNameOfOtherTypeLinksAgain verifies that a name the
// module links as an object of another type is appended as one of the
// type.
func Test_LinkObjects_SameNameOfOtherTypeLinksAgain(t *testing.T) {
	memory := newPublishedFixture(t)
	module, err := cpconfig.NewBlackhole(memory.owner, "linking")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, "other", "events")
	require.NoError(t, err)

	indexes, err := cpconfig.LinkObjects(module, "ring", []string{"events"})

	require.NoError(t, err)
	require.Equal(t, []uint64{1}, indexes)
	require.Equal(t, []string{"other:events", "ring:events"}, linkNames(module))
}

// Test_LinkObjects_LongestNameLinksOnce verifies that a name as long as its
// field holds is stored whole and found again by a later batch.
func Test_LinkObjects_LongestNameLinksOnce(t *testing.T) {
	memory := newPublishedFixture(t)
	module, err := cpconfig.NewBlackhole(memory.owner, "linking")
	require.NoError(t, err)
	name := strings.Repeat("x", len(layout.CpModuleObject{}.Name)-1)
	_, err = cpconfig.LinkObjects(module, "ring", []string{name})
	require.NoError(t, err)

	indexes, err := cpconfig.LinkObjects(module, "ring", []string{name})

	require.NoError(t, err)
	require.Equal(t, []uint64{0}, indexes)
	require.Equal(t, []string{"ring:" + name}, linkNames(module))
}

// Test_LinkObjects_NothingNewKeepsLinks verifies that a batch adding no
// object returns the indexes of those it names and leaves the module's
// links and the agent's memory as they were.
func Test_LinkObjects_NothingNewKeepsLinks(t *testing.T) {
	cases := []struct {
		name    string
		names   []string
		indexes []uint64
	}{
		{name: "no names", names: nil, indexes: nil},
		{name: "names linked before", names: []string{"state", "state"}, indexes: []uint64{0, 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			module, err := cpconfig.NewBlackhole(memory.owner, "linking")
			require.NoError(t, err)
			_, err = cpconfig.LinkObject(module, "ring", "state")
			require.NoError(t, err)
			links := module.Objects.Get()
			free := shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator)

			indexes, err := cpconfig.LinkObjects(module, "ring", tc.names)

			require.NoError(t, err)
			require.Equal(t, tc.indexes, indexes)
			require.Same(t, links, module.Objects.Get(), "the module keeps its links")
			require.Equal(t, []string{"ring:state"}, linkNames(module))
			require.Equal(t, free, shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator), "the agent's free bytes")
		})
	}
}

// Test_LinkObjects_AgentMemoryFailureKeepsLinks verifies that a batch the
// agent has memory for only in part links none of it, leaving the module's
// links and the agent's memory as they were.
//
// The agent keeps one block for two links, enough to link the first new
// name alone but not the four together.
func Test_LinkObjects_AgentMemoryFailureKeepsLinks(t *testing.T) {
	memory := newPublishedFixture(t)
	module, err := cpconfig.NewBlackhole(memory.owner, "linking")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, "ring", "state")
	require.NoError(t, err)
	links := module.Objects.Get()
	nativetest.LeaveOnly(t, &memory.owner.Agent.BlockAllocator, 2*unsafe.Sizeof(layout.CpModuleObject{}))
	free := shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator)

	_, err = cpconfig.LinkObjects(module, "ring", []string{"events", "extra", "more", "last"})

	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	require.Same(t, links, module.Objects.Get(), "the module keeps its links")
	require.Equal(t, []string{"ring:state"}, linkNames(module))
	require.Equal(t, free, shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator), "the agent's free bytes")
}

// Benchmark_LinkObjects_Names measures linking objects of one type to a
// new module, one by one and together, per link.
//
// One by one compares each name with every link before it and copies the
// links to grow them by one. The module is built and freed outside the
// timing.
func Benchmark_LinkObjects_Names(b *testing.B) {
	modes := []struct {
		name string
		link func(module *layout.CpModule, names []string) error
	}{
		{name: "one by one", link: func(module *layout.CpModule, names []string) error {
			for _, name := range names {
				if _, err := cpconfig.LinkObject(module, "ring", name); err != nil {
					return err
				}
			}
			return nil
		}},
		{name: "together", link: func(module *layout.CpModule, names []string) error {
			_, err := cpconfig.LinkObjects(module, "ring", names)
			return err
		}},
	}
	for _, mode := range modes {
		for _, count := range []int{1000, 8000} {
			b.Run(fmt.Sprintf("%s/linked=%d", mode.name, count), func(b *testing.B) {
				b.ReportAllocs()
				memory := newPublishedFixture(b)
				names := make([]string, count)
				for idx := range names {
					names[idx] = "object" + strconv.Itoa(idx)
				}
				rounds := 0
				for b.Loop() {
					b.StopTimer()
					module, err := cpconfig.NewBlackhole(memory.owner, "linking")
					require.NoError(b, err)
					b.StartTimer()
					require.NoError(b, mode.link(module, names))
					b.StopTimer()
					rounds++
					require.NoError(b, cpconfig.FreeBlackhole(module))
					b.StartTimer()
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(rounds*count), "ns/link")
			})
		}
	}
}

// Test_InitObject_UnknownTypeLeavesAgentAsFound verifies that an object
// of a type the dataplane does not load is refused, linking no memory
// context to the agent's and taking none of its memory.
func Test_InitObject_UnknownTypeLeavesAgentAsFound(t *testing.T) {
	memory := newPublishedFixture(t)
	owner := memory.owner.Agent
	object := (*layout.CpObject)(shmalloc.ContextAlloc(&owner.MemoryContext, objectSize))
	require.NotNil(t, object)
	firstChild := owner.MemoryContext.FirstChild.Get()
	free := shmalloc.FreeSize(&owner.BlockAllocator)

	err := cpconfig.InitObject(object, memory.owner, "ring", "state")

	require.ErrorIs(t, err, cpconfig.ErrUnknownType)
	require.Same(t, firstChild, owner.MemoryContext.FirstChild.Get(), "the agent's memory contexts")
	require.Equal(t, free, shmalloc.FreeSize(&owner.BlockAllocator), "the agent's free bytes")
}

// Test_DeleteObject_RemovesObject verifies that deleting an unlinked
// object takes it out of the published generation as it is: its registry
// slot empties, its owner's loaded count drops and the object is
// released for its free.
func Test_DeleteObject_RemovesObject(t *testing.T) {
	memory := newRichFixture(t)
	object := publishObject(t, memory, "state")
	published := memory.Instance().Cp.CpConfigGen.Get()
	loaded := atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount)

	require.NoError(t, deleteObject(t, memory, "state"))

	require.Same(t, published, memory.Instance().Cp.CpConfigGen.Get(), "no generation is built")
	require.Nil(t, publishedObject(memory, "state"))
	require.Zero(t, atomic.LoadUint64(&object.Entity.ConfigItem.Refcnt), "the object is released for its free")
	require.Equal(t, loaded-1, atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount))
}

// Test_DeleteObject_KeepsTheRunningContexts verifies that deleting an
// unlinked object changes nothing the workers run: their contexts, and
// the counter values those hold, stay as they were.
func Test_DeleteObject_KeepsTheRunningContexts(t *testing.T) {
	memory := newRichFixture(t)
	publishObject(t, memory, "state")
	published := memory.Instance().Cp.CpConfigGen.Get()
	roots := registry.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)
	countAll(memory)
	before := publishedCounterValues(memory)

	require.NoError(t, deleteObject(t, memory, "state"))

	require.Same(t, published, memory.Instance().Cp.CpConfigGen.Get(), "no generation is built")
	require.Equal(t, roots, registry.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount), "the workers' contexts")
	require.Equal(t, before, publishedCounterValues(memory), "the counter values")
	for _, held := range workerObjects(memory) {
		require.Contains(t, held, publishedObject(memory, "events"))
	}
}

// Test_DeleteObject_ExhaustedZoneRemovesObject verifies that deleting an
// unlinked object takes nothing from the control-plane zone: with no
// free block left, the delete takes the object out of the published
// generation, where a delete that must build a generation fails.
func Test_DeleteObject_ExhaustedZoneRemovesObject(t *testing.T) {
	memory := newRichFixture(t)
	publishObject(t, memory, "state")
	publishObject(t, memory, "extra")
	instance := memory.Instance()
	published := instance.Cp.CpConfigGen.Get()
	t.Cleanup(nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator))

	// A reader's pin has the delete build a generation, which has no
	// memory for its copy.
	pinned, err := instance.Pin()
	require.NoError(t, err)
	require.ErrorIs(t, deleteObject(t, memory, "state"), shmalloc.ErrNoMemory)
	require.NotNil(t, publishedObject(memory, "state"), "a failed delete removes nothing")
	pinned.Release()

	require.NoError(t, deleteObject(t, memory, "state"))
	require.NoError(t, deleteObject(t, memory, "extra"))

	require.Same(t, published, instance.Cp.CpConfigGen.Get(), "no generation is built")
	require.Nil(t, publishedObject(memory, "state"))
	require.Nil(t, publishedObject(memory, "extra"))
}

// Test_DeleteObject_LastOfSupersededAgentReclaimsIt verifies that
// deleting the last published object of a superseded agent reclaims that
// agent in the same delete.
func Test_DeleteObject_LastOfSupersededAgentReclaimsIt(t *testing.T) {
	memory := newRichFixture(t)
	require.NoError(t, updateObjects(t, memory, newObject(t, memory, attachRestarting(t, memory).Agent, "state", "hits")))
	attachRestarting(t, memory)
	require.Equal(t, 1, supersededCount(memory, "restarting"))

	require.NoError(t, deleteObject(t, memory, "state"))

	require.Zero(t, supersededCount(memory, "restarting"))
}

// Test_DeleteObject_GenerationCheckSeesGenerationWithoutObject verifies
// that a delete asking for a generation check builds the generation the
// check reads, without the object, and installs that one.
func Test_DeleteObject_GenerationCheckSeesGenerationWithoutObject(t *testing.T) {
	memory := newRichFixture(t)
	publishObject(t, memory, "state")
	instance := memory.Instance()
	published := instance.Cp.CpConfigGen.Get()
	calls := 0
	var seen *layout.CpConfigGen
	check := cpconfig.WithGenerationCheck(func(old, built *layout.CpConfigGen) error {
		calls++
		require.Same(t, published, old, "the check sees the generation published")
		require.Nil(t, registry.LookupObject(&built.ObjectRegistry, "ring", "state"), "the generation the check reads lacks the object")
		seen = built
		return nil
	})

	require.NoError(t, cpconfig.DeleteObject(instance, "ring", "state", memory.deliver(), check))

	require.Equal(t, 1, calls, "the check runs once")
	require.Same(t, seen, instance.Cp.CpConfigGen.Get(), "the generation the check saw is the one installed")
}

// Test_DeleteObject_GenerationCheckRefusalKeepsObject verifies that a
// delete returns its check's refusal as it is and removes nothing.
func Test_DeleteObject_GenerationCheckRefusalKeepsObject(t *testing.T) {
	memory := newRichFixture(t)
	publishObject(t, memory, "state")
	before := sharedState(memory)
	refusal := errors.New("sessions still drain")
	refuse := func(*layout.CpConfigGen, *layout.CpConfigGen) error { return refusal }

	err := cpconfig.DeleteObject(memory.Instance(), "ring", "state", memory.deliver(), cpconfig.WithGenerationCheck(refuse))

	require.Same(t, refusal, err)
	requireLeftAsFound[*layout.CpObject](t, before, memory)
}

// Test_DeleteObjectIfCurrent_RemovesTheExpectedObject verifies that the
// conditional delete takes the expected object out of the published
// generation as it is, and refuses one whose name another object took.
func Test_DeleteObjectIfCurrent_RemovesTheExpectedObject(t *testing.T) {
	memory := newRichFixture(t)
	replaced := publishObject(t, memory, "state")
	require.NoError(t, updateObjects(t, memory, newObject(t, memory, memory.owner.Agent, "state", "hits")))
	current := publishedObject(memory, "state")
	published := memory.Instance().Cp.CpConfigGen.Get()

	require.ErrorIs(t, cpconfig.DeleteObjectIfCurrent(memory.Instance(), "ring", "state", replaced, memory.deliver()), cpconfig.ErrObjectReplaced)
	require.NotNil(t, publishedObject(memory, "state"), "a refused delete removes nothing")

	require.NoError(t, cpconfig.DeleteObjectIfCurrent(memory.Instance(), "ring", "state", current, memory.deliver()))
	require.Same(t, published, memory.Instance().Cp.CpConfigGen.Get(), "no generation is built")
	require.Nil(t, publishedObject(memory, "state"))
}

// Test_DeleteObject_RefusesAbsentOrLinkedObject verifies that deleting
// an object the published generation does not hold, or one a published
// module links, is refused, publishing nothing and taking nothing.
func Test_DeleteObject_RefusesAbsentOrLinkedObject(t *testing.T) {
	cases := []struct {
		name string
		// object is the name of the object the delete names.
		object string
		want   error
	}{
		{"object not published", "absent", cpconfig.ErrNotFound},
		{"object a published module links", "events", cpconfig.ErrObjectLinked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newRichFixture(t)
			before := sharedState(memory)

			err := deleteObject(t, memory, tc.object)

			require.ErrorIs(t, err, tc.want)
			requireLeftAsFound[*layout.CpObject](t, before, memory)
		})
	}
}

// Test_DeleteObjects_RemovesEveryObjectInPlace verifies that deleting
// several unlinked objects at once takes them all out of the published
// generation as it is and drops the owner's loaded count by each.
func Test_DeleteObjects_RemovesEveryObjectInPlace(t *testing.T) {
	memory := newRichFixture(t)
	publishObject(t, memory, "state")
	publishObject(t, memory, "extra")
	published := memory.Instance().Cp.CpConfigGen.Get()
	loaded := atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount)

	require.NoError(t, cpconfig.DeleteObjects(memory.Instance(), "ring", []string{"state", "extra"}, memory.deliver()))

	require.Same(t, published, memory.Instance().Cp.CpConfigGen.Get(), "no generation is built")
	require.Nil(t, publishedObject(memory, "state"))
	require.Nil(t, publishedObject(memory, "extra"))
	require.Equal(t, loaded-2, atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount))
	require.NotNil(t, publishedObject(memory, "events"), "the object a module links stays")
}

// Test_DeleteObjects_PinnedGenerationPublishesOne verifies that deleting
// unlinked objects while a reader pins the published generation
// publishes one generation, which holds none of them and whose workers
// hold none.
//
// The pinned generation stays whole for its reader, and the owner's
// loaded count drops once that reader lets it go.
func Test_DeleteObjects_PinnedGenerationPublishesOne(t *testing.T) {
	memory := newRichFixture(t)
	state := publishObject(t, memory, "state")
	extra := publishObject(t, memory, "extra")
	instance := memory.Instance()
	pinned, err := instance.Pin()
	require.NoError(t, err)
	defer pinned.Release()
	loaded := atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount)

	require.NoError(t, cpconfig.DeleteObjects(instance, "ring", []string{"state", "extra"}, memory.deliver()))

	require.Equal(t, pinned.Gen.Gen+1, instance.Cp.CpConfigGen.Get().Gen, "one generation")
	require.Nil(t, publishedObject(memory, "state"))
	require.Nil(t, publishedObject(memory, "extra"))
	for _, held := range workerObjects(memory) {
		require.NotContains(t, held, state)
		require.NotContains(t, held, extra)
		require.Contains(t, held, publishedObject(memory, "events"))
	}
	require.Same(t, state, pinned.LookupObject("ring", "state"), "the reader's generation keeps the objects")
	require.Same(t, extra, pinned.LookupObject("ring", "extra"))

	pinned.Release()
	require.Equal(t, loaded-2, atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount))
}

// Test_DeleteObject_RacingReadersKeepTheirPinnedGeneration verifies that
// deletes racing readers that pin the generation never change a pinned
// generation: a reader that finds the object under its pin finds it
// again, whichever way the delete between went.
//
// The readers idle between pins, so the deletes also reach the in-place
// path.
func Test_DeleteObject_RacingReadersKeepTheirPinnedGeneration(t *testing.T) {
	const readers, rounds = 4, 200
	memory := newRichFixture(t)
	instance := memory.Instance()
	var stop, torn atomic.Bool
	var inPlace atomic.Int64
	var group sync.WaitGroup
	for range readers {
		group.Go(func() {
			for !stop.Load() {
				pinned, err := instance.Pin()
				if err != nil {
					torn.Store(true)
					return
				}
				found := pinned.LookupObject("ring", "state")
				runtime.Gosched()
				again := pinned.LookupObject("ring", "state")
				pinned.Release()
				if found != again {
					torn.Store(true)
					return
				}
				time.Sleep(2 * time.Microsecond)
			}
		})
	}
	stopReaders := func() {
		stop.Store(true)
		group.Wait()
	}
	defer stopReaders()

	for range rounds {
		publishObject(t, memory, "state")
		before := instance.Cp.CpConfigGen.Load()
		require.NoError(t, deleteObject(t, memory, "state"))
		if instance.Cp.CpConfigGen.Load() == before {
			inPlace.Add(1)
		}
	}
	stopReaders()

	require.False(t, torn.Load(), "a reader saw its pinned generation change")
	require.Positive(t, inPlace.Load(), "no delete found the generation unpinned")
}

// Test_DeleteObjects_RefusesTheWholeDeleteForOneObject verifies that a
// delete naming one object the published generation does not hold, one a
// published module links, or one twice, deletes none of the objects,
// publishing nothing and taking nothing.
func Test_DeleteObjects_RefusesTheWholeDeleteForOneObject(t *testing.T) {
	cases := []struct {
		name string
		// objects are the names of the objects the delete names, the first
		// one published.
		objects []string
		want    error
	}{
		{"an object not published", []string{"state", "absent"}, cpconfig.ErrNotFound},
		{"an object a published module links", []string{"state", "events"}, cpconfig.ErrObjectLinked},
		{"an object named twice", []string{"state", "state"}, cpconfig.ErrRepeated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newRichFixture(t)
			publishObject(t, memory, "state")
			before := sharedState(memory)

			err := cpconfig.DeleteObjects(memory.Instance(), "ring", tc.objects, memory.deliver())

			require.ErrorIs(t, err, tc.want)
			requireLeftAsFound[*layout.CpObject](t, before, memory)
			require.NotNil(t, publishedObject(memory, "state"))
		})
	}
}

// Test_DeleteObject_FreeRepublishAndDeleteAgain verifies that an object
// deleted, freed, published again under its name and deleted again
// leaves nothing behind.
//
// Once both are freed the agent's memory and loaded count are back where
// they were, and a third delete finds no object.
func Test_DeleteObject_FreeRepublishAndDeleteAgain(t *testing.T) {
	memory := newRichFixture(t)
	owner := memory.owner.Agent
	free := shmalloc.FreeSize(&owner.BlockAllocator)
	loaded := atomic.LoadUint64(&owner.LoadedEntityCount)

	original := publishObject(t, memory, "state")
	require.NoError(t, deleteObject(t, memory, "state"))
	freeObject(t, original)
	replacement := newObject(t, memory, owner, "state", grownCounters...)
	require.NoError(t, updateObjects(t, memory, replacement))
	require.NoError(t, deleteObject(t, memory, "state"))
	freeObject(t, replacement)

	require.Equal(t, free, shmalloc.FreeSize(&owner.BlockAllocator), "the agent's free bytes")
	require.Equal(t, loaded, atomic.LoadUint64(&owner.LoadedEntityCount), "the agent's loaded count")
	require.ErrorIs(t, deleteObject(t, memory, "state"), cpconfig.ErrNotFound)
}
