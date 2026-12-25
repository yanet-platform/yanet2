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
	"context"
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
	Instance *zone.Instance
	Agent    *layout.Agent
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
	return AttachContext(context.Background(), instance, name, memoryLimit)
}

// AttachContext checks cancellation under the agent lock before replacing the owner.
func AttachContext(ctx context.Context, instance *zone.Instance, name string, memoryLimit uint64) (*Agent, error) {
	return attachContext(ctx, instance, name, memoryLimit, false)
}

// AttachHeldContext shares a named arena between concurrent creators.
// The caller releases its hold after publication or rollback.
func AttachHeldContext(ctx context.Context, instance *zone.Instance, name string, memoryLimit uint64) (*Agent, error) {
	return attachContext(ctx, instance, name, memoryLimit, true)
}

func holdExisting(cp *layout.CpConfig, name string) *layout.Agent {
	agents := cp.AgentRegistry.Get()
	for head := range registry.Pointees(agents.Agents(int(agents.Count))) {
		if head != nil && shm.Equal(head.Name[:], name) {
			atomic.AddUint64(&head.LoadedEntityCount, 1)
			return head
		}
	}
	return nil
}

func attachContext(ctx context.Context, instance *zone.Instance, name string, memoryLimit uint64, held bool) (*Agent, error) {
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
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		writer := atomic.LoadInt32(&cp.ConfigLock)
		if (writer == 0 || writer == pid) && atomic.LoadUint32(&cp.AgentLock.Locked) == 0 && atomic.LoadUint32(&cp.GenLock.Locked) == 0 {
			break
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("instance %d: control-plane locks unavailable: %w", instance.Index, syscall.EBUSY)
		}
		time.Sleep(time.Millisecond)
	}
	if held {
		wait, cancel := context.WithTimeout(ctx, attachWait)
		defer cancel()
		if !instance.LockContext(wait, &cp.AgentLock.Locked) {
			return nil, wait.Err()
		}
		head := holdExisting(cp, name)
		shm.UnlockSpin(&cp.AgentLock.Locked)
		if head != nil {
			return &Agent{Instance: instance, Agent: head}, nil
		}
	}
	defer sweep(ctx, cp)

	agent := (*layout.Agent)(zeroed(&cp.MemoryContext, unsafe.Sizeof(layout.Agent{})))
	if agent == nil {
		return nil, fmt.Errorf("allocate agent: %w", ErrNoMemory)
	}
	shm.CopyString(agent.Name[:], name)
	if held {
		agent.LoadedEntityCount = 1
	}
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
	owner := &Agent{Instance: instance, Agent: agent}
	generation, err := retryBusy(func() (*zone.Generation, error) { return tryRegister(ctx, owner, held) })
	if generation != nil {
		release, cancel := context.WithTimeout(ctx, attachWait)
		generation.ReleaseContext(release)
		cancel()
	}
	if err != nil {
		teardown.FreeAgent(agent)
		return nil, err
	}
	if owner.Agent != agent {
		teardown.FreeAgent(agent)
	}
	return owner, nil
}

func retryBusy(attempt func() (*zone.Generation, error)) (*zone.Generation, error) {
	deadline := time.Now().Add(attachWait)
	for {
		pinned, err := attempt()
		if err != syscall.EBUSY || !time.Now().Before(deadline) {
			return pinned, err
		}
		time.Sleep(time.Millisecond)
	}
}

func tryRegister(ctx context.Context, m *Agent, held bool) (*zone.Generation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	instance, agent := m.Instance, m.Agent
	cp := instance.Cp
	if !atomic.CompareAndSwapUint32(&cp.AgentLock.Locked, 0, 1) {
		return nil, syscall.EBUSY
	}
	defer shm.UnlockSpin(&cp.AgentLock.Locked)
	if writer := atomic.LoadInt32(&cp.ConfigLock); writer != 0 && writer != agent.Pid {
		return nil, syscall.EBUSY
	}

	generation, err := instance.TryPin()
	if err != nil {
		return nil, err
	}
	// A ready instance always publishes a generation; without one the
	// stamp stays zero.
	if generation.Gen != nil {
		agent.Gen = generation.Gen.Gen
	}
	if err := ctx.Err(); err != nil {
		return generation, err
	}
	// Another creator can register while we reserve the arena.
	if held {
		if head := holdExisting(cp, shm.String(agent.Name[:])); head != nil {
			m.Agent = head
			return generation, nil
		}
	}
	if err := register(cp, agent); err != nil {
		return generation, err
	}
	return generation, nil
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
func sweep(ctx context.Context, cp *layout.CpConfig) {
	deadline := time.Now().Add(attachWait)
	for !atomic.CompareAndSwapUint32(&cp.AgentLock.Locked, 0, 1) {
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	defer shm.UnlockSpin(&cp.AgentLock.Locked)
	teardown.SweepAgentsLocked(cp)
}

// IsCurrent reports whether the agent heads the registry slot of its
// name, as agent_is_current does.
//
// One a later attach of the same name superseded is not current. The
// caller holds the agent lock.
func IsCurrent(cp *layout.CpConfig, agent *layout.Agent) bool {
	agents := cp.AgentRegistry.Get()
	if agents == nil {
		return false
	}
	for head := range registry.Pointees(agents.Agents(int(agents.Count))) {
		if shm.Equal(head.Name[:], shm.String(agent.Name[:])) {
			return head == agent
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
