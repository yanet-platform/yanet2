package l3b

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
	"time"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// GrowSessions attempts one doubling per eligible service. External callers
// control the pass deadline; successive calls rotate the first service.
func (m *ModulePublisher) GrowSessions(ctx context.Context) error {
	return m.growSessions(ctx, 0)
}

func (m *ModulePublisher) growSessions(ctx context.Context, budget time.Duration) error {
	requests, observationErr := m.sessionGrowthRequests(ctx, budget)
	var firstErr error
	started := time.Now()
	for idx, request := range requests {
		if ctx.Err() != nil || (idx > 0 && budget > 0 && time.Since(started) >= budget) {
			break
		}
		_, err := m.resizeSessions(ctx, request, virtualUpdate{Automatic: true})
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("grow %q to %d slots: %w", request.Name, pb.Value(request.NewSlots), err)
		}
	}
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	return errors.Join(observationErr, firstErr)
}

func (m *ModulePublisher) sessionGrowthRequests(ctx context.Context, budget time.Duration) ([]*pb.ResizeVirtualServiceSessionsRequestT, error) {
	if m.owner == nil {
		return nil, status.Error(codes.Unavailable, "module publisher unavailable")
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.release()
	wait, cancel := context.WithTimeout(ctx, m.policy.AdmissionWait)
	defer cancel()
	generation, err := m.pinMaintenance(wait, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(wait)
	var requests []*pb.ResizeVirtualServiceSessionsRequestT
	var firstErr error
	members := m.inventoryIndex(pb.KindVirtualService, nil).Members
	start := sort.Search(len(members), func(i int) bool { return members[i].Ref.Name > m.growthAfter })
	started := time.Now()
	for idx := range members {
		if idx > 0 && budget > 0 && time.Since(started) >= budget {
			break
		}
		member := members[(start+idx)%len(members)]
		// Resume after the first candidate, or the last inspected name if
		// none qualified. A slow publication must not monopolize every pass.
		if len(requests) == 0 {
			m.growthAfter = member.Ref.Name
		}
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		if member.Retiring {
			continue
		}
		name := member.Ref.Name
		view, record, err := m.virtualView(generation, name)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("observe %q: %w", name, err)
			}
			continue
		}
		slots, _ := view.Geometry()
		if !objectshm.CanDoubleSessionTable(slots, view.Ceiling, view.Scheduler() == pb.SchedulerWlc) {
			continue
		}
		table := record.VirtualService.SessionTable.Get()
		front := table.Table.Head.Load()
		if !objectshm.Settled(table) || table.Table.Stale.Load() != nil {
			continue
		}
		if !validSessionLayers(table, front, m.owner.Instance.Dp.WorkerCount, slots) {
			if firstErr == nil {
				firstErr = status.Errorf(codes.Unavailable, "invalid session layers for %q (%d slots)", name, slots)
			}
			continue
		}
		if front.Next.Load() != nil {
			continue
		}
		// Expired allocations still count. Failed reservations can briefly
		// advance the cursor past the end of the layer.
		occupied := atomic.LoadUint32(&front.KeyCursor)
		if occupied > slots || occupied < slots-slots/4 {
			continue
		}
		requests = append(requests, &pb.ResizeVirtualServiceSessionsRequestT{
			Name: name, ExpectedToken: m.version(record.Incarnation[:], record.MutationToken[:]).Token,
			NewSlots: new(slots * 2),
		})
	}
	return requests, firstErr
}

// ReclaimSessions detaches expired backs in a single worker round. Pins on
// earlier generations postpone the actual free until a later pass.
func (m *ModulePublisher) ReclaimSessions(ctx context.Context) error {
	generation, err := m.beginMaintenance(ctx)
	if err != nil {
		return err
	}
	defer m.release()
	defer m.finishMaintenance(ctx, generation)
	now, err := objectshm.WorkerMillis(m.owner.Instance)
	if err != nil {
		return publicationError(err)
	}
	var expired []*layout.L3bSessionTableObject
	var tableErr error
	for _, entry := range generation.Objects() {
		if entry.Type != objectshm.SessionTableObjectType {
			continue
		}
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
		if table == nil || table.Table.Head.Load() == nil || !objectshm.Settled(table) {
			tableErr = status.Errorf(codes.Unavailable, "missing or unsettled session layer for %q", entry.Name)
			continue
		}
		if table.Table.Stale.Load() != nil {
			if err := m.releaseDetached(ctx, generation, table); err != nil {
				// Every detached table needs the same two locks.
				return publicationError(err)
			}
			continue
		}
		back := table.Table.Head.Load().Next.Load()
		if back == nil {
			continue
		}
		if back.WorkerCount == 0 || uint64(back.WorkerCount) != m.owner.Instance.Dp.WorkerCount || back.Next.Load() != nil {
			tableErr = status.Errorf(codes.Unavailable, "inconsistent draining layer for %q", entry.Name)
			continue
		}
		if statemap.MaxDeadline(back) <= now {
			expired = append(expired, table)
		}
	}
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	if len(expired) == 0 {
		return tableErr
	}
	options := append(m.publicationOptions(ctx, generation, nil),
		cpconfig.WithLockTimeout(m.policy.AdmissionWait),
		m.reserveOwner(status.Error(codes.Unavailable, "cannot confirm retirement owner")),
	)
	options = append(options, cpconfig.WithInstall(func() {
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
	return tableErr
}

func (m *ModulePublisher) releaseDetached(ctx context.Context, generation *zone.Generation, table *layout.L3bSessionTableObject) error {
	ctx, cancel := context.WithTimeout(ctx, m.policy.AdmissionWait)
	defer cancel()
	control := m.owner.Instance.Cp
	lock := m.owner.Instance.LockConfig(ctx)
	if lock == nil {
		return ctx.Err()
	}
	defer lock.Unlock()
	if !m.owner.Instance.LockContext(ctx, &control.AgentLock.Locked) {
		return ctx.Err()
	}
	current := agent.IsCurrent(control, m.owner.Agent) && control.CpConfigGen.Load() == generation.Gen
	// Each live generation holds one registry reference. The only remaining
	// generation was installed after detachment, so none of its pins saw back.
	stale := table.Table.Stale.Load()
	if !current {
		shm.UnlockSpin(&control.AgentLock.Locked)
		return zone.ErrNotReady
	}
	if stale == nil || table.Table.Head.Load().Next.Load() != nil || atomic.LoadUint64(&table.CpObject.Entity.ConfigItem.Refcnt) != 1 {
		shm.UnlockSpin(&control.AgentLock.Locked)
		return nil
	}
	// Claim the allocation once, before a successor can attach. ConfigLock
	// prevents another growth from committing before FreeLayer completes.
	atomic.StoreUint32(&table.Retirement, objectshm.LayerFreeing)
	shm.UnlockSpin(&control.AgentLock.Locked)
	statemap.FreeLayer(&table.CpObject.Entity.MemoryContext, stale)
	table.Table.Stale.Store(nil)
	atomic.StoreUint32(&table.Retirement, objectshm.LayerLive)
	return nil
}
