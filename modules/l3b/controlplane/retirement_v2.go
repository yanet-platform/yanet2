package l3b

import (
	"context"
	"os"
	"sync/atomic"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Reclamation can start without a generation change between validation and takeover.
func (m *ModulePublisher) retirementSettled() bool {
	for _, view := range m.views {
		table := view.record.VirtualService.SessionTable.Get()
		if table == nil || !objectshm.Settled(table) {
			return false
		}
	}
	return true
}

// ReclaimSessions detaches expired backs in a single worker round. Pins on
// earlier generations postpone the actual free until a later pass.
func (m *ModulePublisher) ReclaimSessions(ctx context.Context) error {
	if !m.mu.TryAcquire(1) {
		return status.Error(codes.Unavailable, "module publisher busy")
	}
	defer m.mu.Release(1)
	generation, err := m.pin(true)
	if err != nil {
		return err
	}
	defer m.finishWrite(generation)
	// An adoption stamp may predate a recovered head in the same generation.
	config := m.owner.Instance.Dp
	workers := unsafe.Slice(config.Workers.Get(), config.WorkerCount)
	ready := true
	for idx := range workers {
		switch atomic.LoadUint32(&workers[idx].Get().GrowthFence) {
		case 0:
		case growthRequested:
			ready = false
		case growthArming:
			// Startup settled any mismatched head. A second interruption
			// may have left only part of the roster with a request.
			control := m.owner.Instance.Cp
			shm.LockSpin(&control.AgentLock.Locked)
			defer shm.UnlockSpin(&control.AgentLock.Locked)
			shm.LockSpin(&control.GenLock.Locked)
			defer shm.UnlockSpin(&control.GenLock.Locked)
			if !agent.IsCurrent(control, m.owner.Agent) || control.CpConfigGen.Load() != generation.Gen {
				return status.Error(codes.Unavailable, "session growth lost authority")
			}
			for idx := range workers {
				atomic.CompareAndSwapUint32(&workers[idx].Get().GrowthFence, growthArming, growthRequested)
			}
			return nil
		default:
			return status.Error(codes.Unavailable, "invalid worker growth fence")
		}
	}
	now, err := objectshm.MonotonicMillis()
	if err != nil {
		return publicationError(err)
	}
	var expired []*layout.L3bSessionTableObject
	for _, entry := range generation.Objects() {
		if entry.Type != objectshm.SessionTableObjectType {
			continue
		}
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
		if table == nil || table.Table.Head.Load() == nil || !objectshm.Settled(table) {
			return status.Error(codes.Unavailable, "missing session layer")
		}
		if table.Table.Stale.Load() != nil {
			m.releaseDetached(generation, table)
			continue
		}
		// Only sample the watermark after all former front writers have drained.
		if !ready {
			continue
		}
		back := table.Table.Head.Load().Next.Load()
		if back == nil {
			continue
		}
		if back.WorkerCount == 0 || uint64(back.WorkerCount) != m.owner.Instance.Dp.WorkerCount || back.Next.Load() != nil {
			return status.Error(codes.Unavailable, "inconsistent draining layer")
		}
		if statemap.MaxDeadline(back) <= now {
			expired = append(expired, table)
		}
	}
	if len(expired) == 0 {
		return nil
	}
	options := append(m.publicationOptions(ctx, generation, nil), cpconfig.WithInstall(func() {
		for _, table := range expired {
			atomic.StoreUint32(&table.Retirement, objectshm.LayerUnlinking)
			front := table.Table.Head.Load()
			table.Table.Stale.Store(front.Next.Load())
			front.Next.Store(nil)
		}
	}), cpconfig.WithPublished(func() {
		for _, table := range expired {
			atomic.StoreUint32(&table.Retirement, objectshm.LayerDetached)
		}
	}))
	if err := cpconfig.UpdateObjects(m.owner.Instance, nil, options...); err != nil {
		return publicationError(err)
	}
	return nil
}

func (m *ModulePublisher) releaseDetached(generation *zone.Generation, table *layout.L3bSessionTableObject) {
	control := m.owner.Instance.Cp
	lock := shm.LockPid(&control.ConfigLock, int32(os.Getpid()))
	defer lock.Unlock()
	shm.LockSpin(&control.AgentLock.Locked)
	current := agent.IsCurrent(control, m.owner.Agent) && control.CpConfigGen.Load() == generation.Gen
	// Each live generation holds one registry reference. The only remaining
	// generation was installed after detachment, so none of its pins saw back.
	stale := table.Table.Stale.Load()
	if !current || stale == nil || table.Table.Head.Load().Next.Load() != nil || atomic.LoadUint64(&table.CpObject.Entity.ConfigItem.Refcnt) != 1 {
		shm.UnlockSpin(&control.AgentLock.Locked)
		return
	}
	// Claim the allocation once, before a successor can attach. ConfigLock
	// prevents another growth from committing before FreeLayer completes.
	atomic.StoreUint32(&table.Retirement, objectshm.LayerFreeing)
	shm.UnlockSpin(&control.AgentLock.Locked)
	statemap.FreeLayer(&table.CpObject.Entity.MemoryContext, stale)
	table.Table.Stale.Store(nil)
	atomic.StoreUint32(&table.Retirement, objectshm.LayerLive)
}
