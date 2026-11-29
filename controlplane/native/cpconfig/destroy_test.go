//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"os"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/teardown"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	// objectSize is the size of a test object: its header and a raw body.
	objectSize = unsafe.Sizeof(layout.CpObject{}) + 64
	// bodySize is the size of the block a test object holds in its own
	// memory.
	bodySize = 512
	// restartingMemory is the memory limit of every attach of the agent
	// "restarting", small enough for the zone to hold several of them in
	// sanitizer builds.
	restartingMemory = 2 * datasize.MB
)

// attachRestarting attaches the agent "restarting", superseding any
// earlier one, as a restarted process does, and returns it.
func attachRestarting(t *testing.T, memory *publishedFixture) *agent.Agent {
	t.Helper()
	attached, err := agent.Attach(memory.Instance(), "restarting", uint64(restartingMemory))
	require.NoError(t, err)
	return attached
}

// supersededCount returns how many earlier agents of that name still hold
// memory.
func supersededCount(memory *publishedFixture, name string) int {
	for _, entry := range memory.Instance().Agents() {
		if entry.Name == name {
			return entry.Superseded
		}
	}
	return 0
}

// Test_TryDestroy_RefusesHeldConfiguration verifies that the free of a
// configuration the published generation holds is refused as still
// referenced, leaving its references and its agent as found.
func Test_TryDestroy_RefusesHeldConfiguration(t *testing.T) {
	cases := []struct {
		name string
		// held publishes a configuration and returns its entity and its
		// destroy gate.
		held func(t *testing.T, memory *publishedFixture) (*layout.CpEntity, func() error)
	}{
		{
			name: "published module",
			held: func(t *testing.T, memory *publishedFixture) (*layout.CpEntity, func() error) {
				module := publishedModule(t, memory.Instance().Cp.CpConfigGen.Get(), "a")
				return &module.Entity, func() error { return cpconfig.TryDestroyModule(module) }
			},
		},
		{
			name: "published object",
			held: func(t *testing.T, memory *publishedFixture) (*layout.CpEntity, func() error) {
				object := newObject(t, memory, memory.owner.Agent, "events", "hits")
				require.NoError(t, updateObjects(t, memory, object))
				return &object.Entity, func() error { return cpconfig.TryDestroyObject(object) }
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newObjectsFixture(t, 0)
			owner := memory.owner.Agent
			entity, tryDestroy := tc.held(t, memory)
			references := atomic.LoadUint64(&entity.ConfigItem.Refcnt)
			loaded := atomic.LoadUint64(&owner.LoadedEntityCount)
			free := shmalloc.FreeSize(&owner.BlockAllocator)

			err := tryDestroy()

			require.ErrorIs(t, err, cpconfig.ErrStillReferenced)
			require.Equal(t, references, atomic.LoadUint64(&entity.ConfigItem.Refcnt), "the configuration's references")
			require.Equal(t, loaded, atomic.LoadUint64(&owner.LoadedEntityCount), "the agent's loaded count")
			require.Equal(t, free, shmalloc.FreeSize(&owner.BlockAllocator), "the agent's free bytes")
		})
	}
}

// Test_TryDestroyObject_TypedFreeGivesAgentBack verifies that an object's
// typed free composed from Go returns every byte its build took from its
// agent.
//
// The free passes the destroy gate, frees the body, finalises the header,
// which unlinks its memory context from the agent's, returns the block
// and then the hold on the agent. An attach superseding the agent during
// the free leaves the agent to the free, whose release reclaims it.
func Test_TryDestroyObject_TypedFreeGivesAgentBack(t *testing.T) {
	cases := []struct {
		name string
		// supersede is whether a restart supersedes the agent mid-free.
		supersede bool
	}{
		{"object of a current agent", false},
		{"last object of an agent superseded during the free", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newObjectsFixture(t, 0)
			owner := attachRestarting(t, memory).Agent
			free := shmalloc.FreeSize(&owner.BlockAllocator)
			children := owner.MemoryContext.FirstChild.Get()
			object := newObject(t, memory, owner, "state", "hits")
			context := &object.Entity.MemoryContext
			body := shmalloc.ContextAlloc(context, bodySize)
			require.NotNil(t, body)

			require.NoError(t, cpconfig.TryDestroyObject(object))
			if tc.supersede {
				attachRestarting(t, memory)
			}
			shmalloc.ContextFree(context, body, bodySize)
			cpconfig.FiniObject(object)
			require.Same(t, children, owner.MemoryContext.FirstChild.Get(), "the agent's memory contexts")
			shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
			require.Equal(t, free, shmalloc.FreeSize(&owner.BlockAllocator), "the agent's free bytes")
			cpconfig.DestroyReleased(owner)

			require.Zero(t, supersededCount(memory, "restarting"))
		})
	}
}

// Test_TryDestroyObject_ReleaseThenFree verifies that an object only a
// pinned retired generation holds is refused until the pin is released,
// and then freed.
//
// An attach superseding the object's agent during the free leaves the
// agent to the free, whose release reclaims it.
func Test_TryDestroyObject_ReleaseThenFree(t *testing.T) {
	memory := newObjectsFixture(t, 0)
	instance := memory.Instance()
	object := newObject(t, memory, attachRestarting(t, memory).Agent, "state", "hits")
	require.NoError(t, updateObjects(t, memory, object))
	pinned, err := instance.Pin()
	require.NoError(t, err)
	require.NoError(t, updateObjects(t, memory, newObject(t, memory, memory.owner.Agent, "state", "hits")))
	require.ErrorIs(t, cpconfig.TryDestroyObject(object), cpconfig.ErrStillReferenced)
	owner := object.Entity.Agent.Get()

	pinned.Release()
	require.NoError(t, cpconfig.TryDestroyObject(object))
	attachRestarting(t, memory)
	cpconfig.FiniObject(object)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
	cpconfig.DestroyReleased(owner)

	require.Zero(t, supersededCount(memory, "restarting"))
}

// strandRestarting leaves the agent "restarting" superseded and
// unreferenced but not reclaimed, and returns its device and its
// successor.
//
// The agent's device is published, a reader pins that generation, and
// the successor's device replaces it. The pin's release then runs as C
// releases a pin under the configuration lock, on the publication path:
// it frees the generation and leaves the sweep to the lock's holder,
// which runs none here.
func strandRestarting(t *testing.T, memory *publishedFixture) (*layout.CpDevice, *agent.Agent) {
	t.Helper()
	instance := memory.Instance()
	stranded := newPlainDevice(t, attachRestarting(t, memory), "virt", 1)
	require.NoError(t, updateDevices(t, memory, stranded))
	pinned, err := instance.Pin()
	require.NoError(t, err)
	successor := attachRestarting(t, memory)
	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, successor, "virt", 1)))

	gen := pinned.Gen
	pinned.Gen = nil
	lock := shm.LockPid(&instance.Cp.ConfigLock, int32(os.Getpid()))
	require.Zero(t, atomic.AddUint64(&gen.Refcnt, ^uint64(0)), "the reader held the last reference")
	teardown.FreeGeneration(instance.Cp, gen)
	lock.Unlock()
	require.Equal(t, 1, supersededCount(memory, "restarting"), "the release left the agent stranded")
	return stranded, successor
}

// Test_FreePlainDevice_ReclaimsStrandedAgentOfItsDevice verifies that the
// free of a stranded agent's own device reclaims the agent once it
// returns its hold, the destroy gate's sweep having kept the agent on the
// strength of that hold.
//
// A later attach then keeps the successor, whose device is published.
func Test_FreePlainDevice_ReclaimsStrandedAgentOfItsDevice(t *testing.T) {
	memory := newPublishedFixture(t)
	stranded, _ := strandRestarting(t, memory)

	require.NoError(t, cpconfig.FreePlainDevice(stranded))

	require.Zero(t, supersededCount(memory, "restarting"), "the free reclaims the stranded agent")
	attachRestarting(t, memory)
	require.Equal(t, 1, supersededCount(memory, "restarting"), "the attach keeps the referenced successor")
}

// Test_FreePlainDevice_GateSweepsStrandedAgent verifies that the destroy
// gate sweeps under its locks: the free of a never-published device of
// the successor reclaims the stranded agent, with no update, attach or
// listing in between.
//
// The successor's own count stays above zero, so the hold's return makes
// no sweep of its own.
func Test_FreePlainDevice_GateSweepsStrandedAgent(t *testing.T) {
	memory := newPublishedFixture(t)
	_, successor := strandRestarting(t, memory)
	device := newPlainDevice(t, successor, "gate", 1)

	require.NoError(t, cpconfig.FreePlainDevice(device))

	require.Zero(t, supersededCount(memory, "restarting"), "the gate reclaims the stranded agent")
}
