//go:build linux && (amd64 || arm64)

// Package agent attaches a control-plane agent to a dataplane instance
// without cgo, sharing one registry with the C control plane.
//
// An attach allocates as the C one does, in the same order, so the storage
// differs only by the native attachment identity; it registers the agent, superseding one of the same
// name, and frees superseded agents no configuration holds. The agent lock
// is always taken outside the allocator's, as in C. An attach checks the
// name, the instance's readiness and that the generation it pins lies in
// the instance; the rest relies on the storage reader's attach assumptions.
package agent

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/teardown"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// NameSize is the capacity of an agent name, counting its terminating
// zero (AGENT_NAME_LEN).
const NameSize = len(layout.Agent{}.Name)

const attachWait = 250 * time.Millisecond

// ErrNoMemory reports that the control-plane zone has no room left.
var ErrNoMemory = fmt.Errorf("control-plane zone: %w", shmalloc.ErrNoMemory)

// Agent is an agent this process attached.
type Agent struct {
	Instance    *zone.Instance
	Agent       *layout.Agent
	incarnation [16]byte
}

// FreeSize returns the bytes currently available in the agent's arenas.
func (m *Agent) FreeSize() uint64 {
	return uint64(shmalloc.FreeSize(&m.Agent.BlockAllocator))
}

// Attach registers an agent of that name in the instance, with arenas
// totalling the memory limit, superseding an agent of the same name.
//
// A failed attach returns what it allocated to the zone, as C does.
func Attach(instance *zone.Instance, name string, memoryLimit uint64) (*Agent, error) {
	return AttachChecked(instance, name, memoryLimit, nil)
}

// AttachChecked runs a read-only check on a borrowed pin before takeover.
// A concurrent publication invalidates the check without replacing the owner.
func AttachChecked(instance *zone.Instance, name string, memoryLimit uint64, check func(*zone.Generation) error) (*Agent, error) {
	return AttachGuarded(instance, name, memoryLimit, check, nil)
}

// AttachGuarded rechecks mutable state immediately before replacing the owner.
// The guard must not block or allocate while holding both registry locks.
func AttachGuarded(instance *zone.Instance, name string, memoryLimit uint64, check func(*zone.Generation) error, guard func() bool) (*Agent, error) {
	if guard != nil && check == nil {
		return nil, errors.New("registration guard requires a generation check")
	}
	if len(name) >= NameSize {
		return nil, fmt.Errorf("agent name is longer than %d characters", NameSize-1)
	}
	// A NUL would cut the stored name short, so the agent would take the
	// place of another agent whose name is that prefix.
	if strings.IndexByte(name, 0) >= 0 {
		return nil, fmt.Errorf("agent name %q contains a NUL byte", name)
	}
	if atomic.LoadUint64(&instance.Dp.ReadyMagic) != layout.DpConfigReadyMagic {
		return nil, fmt.Errorf("%w: instance %d", zone.ErrNotReady, instance.Index)
	}
	cp := instance.Cp
	// Refuse a stalled zone before allocating or scheduling a registry sweep.
	// A local publication may itself be testing a concurrent attachment.
	pid := int32(os.Getpid())
	deadline := time.Now().Add(attachWait)
	for {
		writer := atomic.LoadInt32(&cp.ConfigLock)
		if (writer == 0 || writer == pid) && atomic.LoadUint32(&cp.AgentLock.Locked) == 0 && atomic.LoadUint32(&cp.GenLock.Locked) == 0 {
			break
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("instance %d: control-plane locks unavailable: %w", instance.Index, syscall.EBUSY)
		}
		time.Sleep(time.Millisecond)
	}
	defer sweep(cp)

	agent := (*layout.Agent)(zeroed(&cp.MemoryContext, unsafe.Sizeof(layout.Agent{})))
	if agent == nil {
		return nil, fmt.Errorf("allocate agent: %w", ErrNoMemory)
	}
	var incarnation [16]byte
	rand.Read(incarnation[:])
	agent.Incarnation = incarnation
	shm.CopyString(agent.Name[:], name)
	agent.MemoryLimit = memoryLimit
	agent.DpConfig.Set(instance.Dp)
	agent.CpConfig.Set(cp)
	agent.Pid = pid
	shmalloc.Init(&agent.BlockAllocator)
	shmalloc.ContextInit(&agent.MemoryContext, name, &agent.BlockAllocator)

	if err := reserveArenas(cp, agent, memoryLimit); err != nil {
		teardown.FreeAgent(agent)
		return nil, err
	}

	// The pin is dropped after the agent lock, as C drops it.
	generation, err := stampAndRegister(instance, agent, check, guard)
	if generation != nil {
		generation.Release()
	}
	if err != nil {
		teardown.FreeAgent(agent)
		return nil, err
	}
	return &Agent{Instance: instance, Agent: agent, incarnation: incarnation}, nil
}

// stampAndRegister stamps the agent with the published generation and
// registers it under the agent lock, returning the generation still pinned.
//
// The caller releases the pin once the lock is dropped. The stamp is read
// under the lock of the splice, so a stalled attach cannot register an
// older stamp above a later one.
func stampAndRegister(instance *zone.Instance, agent *layout.Agent, check func(*zone.Generation) error, guard func() bool) (*zone.Generation, error) {
	var generation *zone.Generation
	var err error
	if check != nil {
		deadline := time.Now().Add(attachWait)
		for {
			generation, err = instance.TryPin()
			if err != syscall.EBUSY || !time.Now().Before(deadline) {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if err != nil {
			return nil, err
		}
		if err := check(generation); err != nil {
			return generation, err
		}
	}
	deadline := time.Now().Add(attachWait)
	for {
		pinned, err := tryRegister(instance, agent, generation, guard)
		if err != syscall.EBUSY || !time.Now().Before(deadline) {
			return pinned, err
		}
		time.Sleep(time.Millisecond)
	}
}

// Retry lock contention outside both locks, without repeating the inventory check.
func tryRegister(instance *zone.Instance, agent *layout.Agent, generation *zone.Generation, guard func() bool) (*zone.Generation, error) {
	cp := instance.Cp
	if !atomic.CompareAndSwapUint32(&cp.AgentLock.Locked, 0, 1) {
		return generation, syscall.EBUSY
	}
	defer shm.UnlockSpin(&cp.AgentLock.Locked)
	if writer := atomic.LoadInt32(&cp.ConfigLock); writer != 0 && writer != agent.Pid {
		return generation, syscall.EBUSY
	}

	if generation == nil {
		var err error
		generation, err = instance.TryPin()
		if err != nil {
			return nil, err
		}
	} else {
		if !atomic.CompareAndSwapUint32(&cp.GenLock.Locked, 0, 1) {
			return generation, syscall.EBUSY
		}
		defer shm.UnlockSpin(&cp.GenLock.Locked)
		if cp.CpConfigGen.Load() != generation.Gen {
			return generation, errors.New("published generation changed during attachment check")
		}
		if guard != nil && !guard() {
			return generation, fmt.Errorf("retained state changed during attachment: %w", syscall.EBUSY)
		}
	}
	// A ready instance always publishes a generation; without one the
	// stamp stays zero.
	if generation.Gen != nil {
		agent.Gen = generation.Gen.Gen
	}
	return generation, register(cp, agent)
}

// reserveArenas takes the memory limit from the zone, in blocks of the
// largest size, and gives them to the agent's allocator.
//
// On failure everything it took is back in the zone and the agent holds
// no arenas.
func reserveArenas(cp *layout.CpConfig, agent *layout.Agent, memoryLimit uint64) error {
	// A zero limit fails after the agent is allocated, as in C.
	if memoryLimit == 0 {
		return errors.New("agent memory limit is zero")
	}
	count := uintptr((memoryLimit-1)/shmalloc.MaxSize + 1)
	arenaSize := unsafe.Sizeof(layout.AgentArena{})
	table := zeroed(&cp.MemoryContext, arenaSize*count)
	if table == nil {
		return fmt.Errorf("allocate arena table: %w", ErrNoMemory)
	}
	arenas := unsafe.Slice((*layout.AgentArena)(table), count)

	left := memoryLimit
	for idx := range arenas {
		size := min(left, shmalloc.MaxSize)
		data := shmalloc.ContextAlloc(&cp.MemoryContext, uintptr(size))
		if data == nil {
			for reserved := range idx {
				shmalloc.ContextFree(&cp.MemoryContext, unsafe.Pointer(arenas[reserved].Data.Get()), uintptr(arenas[reserved].Size))
			}
			shmalloc.ContextFree(&cp.MemoryContext, table, arenaSize*count)
			return fmt.Errorf("allocate arena %d of %d: %w", idx+1, count, ErrNoMemory)
		}
		arenas[idx].Data.Set((*byte)(data))
		arenas[idx].Size = size
		left -= size
	}

	agent.Arenas.Set(&arenas[0])
	agent.ArenaCount = uint64(count)
	for idx := range arenas {
		shmalloc.PutArena(&agent.BlockAllocator, unsafe.Pointer(arenas[idx].Data.Get()), uintptr(arenas[idx].Size))
	}
	return nil
}

// register puts the agent into the registry, superseding the agent of its
// name or appending it; the agent lock is held.
//
// The dataplane creates the registry with its zone (attach: trust).
func register(cp *layout.CpConfig, agent *layout.Agent) error {
	old := cp.AgentRegistry.Get()
	slots := old.Agents(int(old.Count))
	name := shm.String(agent.Name[:])
	for idx := range slots {
		existing := slots[idx].Get()
		if shm.String(existing.Name[:]) == name {
			atomic.StoreUint32(&existing.Superseded, 1)
			slots[idx].Set(agent)
			agent.Prev.Set(existing)
			return nil
		}
	}

	count := len(slots)
	agent.Prev.Set(nil)
	headerSize := unsafe.Sizeof(layout.CpAgentRegistry{})
	block := shmalloc.ContextAlloc(&cp.MemoryContext, headerSize+shm.PtrSize*uintptr(count+1))
	if block == nil {
		return fmt.Errorf("allocate agent registry: %w", ErrNoMemory)
	}
	fresh := (*layout.CpAgentRegistry)(block)
	fresh.Count = uint64(count + 1)
	grown := fresh.Agents(count + 1)
	for idx := range slots {
		grown[idx].Set(slots[idx].Get())
	}
	grown[count].Set(agent)
	shmalloc.ContextFree(&cp.MemoryContext, unsafe.Pointer(old), headerSize+shm.PtrSize*uintptr(count))
	cp.AgentRegistry.Set(fresh)
	return nil
}

// sweep frees the superseded agents whose configurations no generation
// holds any more, under the agent lock.
func sweep(cp *layout.CpConfig) {
	deadline := time.Now().Add(attachWait)
	for !atomic.CompareAndSwapUint32(&cp.AgentLock.Locked, 0, 1) {
		if !time.Now().Before(deadline) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	defer shm.UnlockSpin(&cp.AgentLock.Locked)
	teardown.SweepAgentsLocked(cp)
}

// IsCurrent checks the attachment identity under the agent lock. A swept
// agent's address may already belong to another writer of the same name.
func IsCurrent(cp *layout.CpConfig, owner *Agent) bool {
	return IsCurrentEntityOwner(cp, owner.Agent) && owner.MatchesIncarnation(owner.Agent.Incarnation)
}

func (m *Agent) MatchesIncarnation(id [16]byte) bool {
	return m.incarnation != [16]byte{} && m.incarnation == id
}

// IsCurrentEntityOwner requires the agent lock and a live entity that keeps
// its owner allocated. Detached writer handles must use IsCurrent instead.
func IsCurrentEntityOwner(cp *layout.CpConfig, agent *layout.Agent) bool {
	agents := cp.AgentRegistry.Get()
	if agents == nil {
		return false
	}
	for head := range registry.Pointees(agents.Agents(int(agents.Count))) {
		if head == agent {
			return atomic.LoadUint32(&head.Superseded) == 0
		}
	}
	return false
}

// zeroed allocates a block of that many bytes from the context and
// zeroes it, or returns nil.
func zeroed(context *layout.MemoryContext, size uintptr) unsafe.Pointer {
	block := shmalloc.ContextAlloc(context, size)
	if block != nil {
		clear(unsafe.Slice((*byte)(block), size))
	}
	return block
}
