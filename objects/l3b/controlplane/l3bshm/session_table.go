//go:build linux && (amd64 || arm64)

// Package l3bshm builds L3B session tables and virtual services in shared
// memory without cgo, and lists the sessions of a service.
package l3bshm

import (
	"context"
	"fmt"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

const objectType = "l3b_session_table"

const (
	LayerLive uint32 = iota
	LayerUnlinking
	LayerDetached
	LayerFreeing
)

// Only a committed generation can prove that its readers never saw the old chain.
func Settled(table *layout.L3bSessionTableObject) bool {
	switch atomic.LoadUint32(&table.Retirement) {
	case LayerLive:
		return table.Table.Stale.Load() == nil
	case LayerDetached:
		front := table.Table.Head.Load()
		stale := table.Table.Stale.Load()
		return front != nil && stale != nil && stale != front && front.Next.Load() == nil
	default:
		return false
	}
}

// SessionTable owns its legacy table allocation through publication.
//
// The caller keeps its owner and backing alive, does not copy the handle, and
// serializes use, publication and destruction. Readers stop before teardown.
type SessionTable struct {
	instance *zone.Instance
	object   *layout.L3bSessionTableObject
}

// CanDoubleSessionTable checks whether a normalized front can double
// within the ceiling, overflow chunk and WLC sample key array limits.
func CanDoubleSessionTable(slots, ceiling uint32, wlc bool) bool {
	return slots <= ceiling/2 && slots*2/16 <= statemap.MaxExtraBucketCount &&
		(!wlc || 3*uint64(slots) <= maxSampleKeys)
}

// NewSessionTable builds a table whose zero sizes select the C defaults.
//
// Names and geometry are checked before allocation. A failed build releases
// every allocation without acquiring or releasing a destruction hold.
func NewSessionTable(owner *agent.Agent, name string, workerCount uint16, indexSize, extraBucketCount uint32) (*SessionTable, error) {
	if err := cpconfig.CheckObjectNames(objectType, name); err != nil {
		return nil, err
	}
	if indexSize == 0 {
		indexSize = uint32(layout.L3sIndexSize)
	}
	if extraBucketCount == 0 {
		extraBucketCount = uint32(layout.L3sExtraBuckets)
	}
	config := statemap.Config{
		KeySize:              uint16(unsafe.Sizeof(layout.L3sKey{})),
		ValueSize:            uint16(unsafe.Sizeof(layout.L3sValue{})),
		WorkerCount:          workerCount,
		IndexSize:            indexSize,
		ExtraBucketCount:     extraBucketCount,
		HashFunction:         layout.FwmapHashFnv1a,
		KeyEqualFunction:     layout.FwmapKeyEqualDefault,
		RandFunction:         layout.FwmapRandSecure,
		CopyKeyFunction:      layout.FwmapCopyKeyDefault,
		UpdateValueFunction:  layout.FwmapUpdateValueDefault,
		PromoteValueFunction: layout.FwmapPromoteValueKeepOld,
	}
	if err := statemap.CheckConfig(config); err != nil {
		return nil, fmt.Errorf("session table %q: %w", name, err)
	}
	context := &owner.Agent.MemoryContext
	size := unsafe.Sizeof(layout.L3bSessionTableObject{})
	object := (*layout.L3bSessionTableObject)(shmalloc.ContextAlloc(context, size))
	if object == nil {
		return nil, fmt.Errorf("allocate session table %q: %w", name, shmalloc.ErrNoMemory)
	}
	*object = layout.L3bSessionTableObject{}
	if err := cpconfig.InitObject(&object.CpObject, owner, objectType, name); err != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(object), size)
		return nil, err
	}
	memory := &object.CpObject.Entity.MemoryContext
	cursors, ok := shmalloc.AllocArray[uint64](memory, uint64(workerCount))
	if !ok || len(cursors) == 0 {
		cpconfig.FiniObject(&object.CpObject)
		shmalloc.ContextFree(context, unsafe.Pointer(object), size)
		return nil, fmt.Errorf("allocate worker cursors for %q: %w", name, shmalloc.ErrNoMemory)
	}
	clear(cursors)
	object.WorkerCursors.Set(&cursors[0])
	object.WorkerCount = workerCount
	if err := statemap.InsertLayer(&object.Table, memory, config); err != nil {
		shmalloc.FreeArray(memory, cursors)
		cpconfig.FiniObject(&object.CpObject)
		shmalloc.ContextFree(context, unsafe.Pointer(object), size)
		return nil, fmt.Errorf("session table %q: first layer: %w", name, err)
	}
	return &SessionTable{instance: owner.Instance, object: object}, nil
}

// Object exposes the table for publication without acquiring an owner hold.
func (m *SessionTable) Object() *layout.CpObject {
	if m.object == nil {
		return nil
	}
	return &m.object.CpObject
}

// Free refuses a referenced table without clearing its handle.
//
// Successful destruction releases both layer chains and its owner hold exactly
// once. A cleared handle needs no further destruction.
func (m *SessionTable) Free() error {
	return m.FreeContext(context.Background())
}

// FreeContext keeps the handle for retry if the caller stops waiting.
func (m *SessionTable) FreeContext(ctx context.Context) error {
	if m.object == nil {
		return nil
	}
	if err := cpconfig.TryDestroyEntityContext(ctx, m.instance, &m.object.CpObject.Entity); err != nil {
		return err
	}
	owner := m.object.CpObject.Entity.Agent.Get()
	defer cpconfig.DestroyReleasedContext(ctx, m.instance, owner)
	return m.destroy()
}

func (m *SessionTable) destroy() error {
	owner := m.object.CpObject.Entity.Agent.Get()
	if phase := atomic.LoadUint32(&m.object.Retirement); phase != LayerLive && !Settled(m.object) {
		return fmt.Errorf("session layer retirement interrupted")
	}
	if stale := m.object.Table.Stale.Get(); stale != nil {
		for layer := m.object.Table.Head.Get(); layer != nil; layer = layer.Next.Get() {
			if layer == stale {
				return fmt.Errorf("overlapping session layers")
			}
		}
	}
	context := &m.object.CpObject.Entity.MemoryContext
	shmalloc.FreeArray(context, unsafe.Slice(m.object.WorkerCursors.Get(), m.object.WorkerCount))
	statemap.FreeStale(&m.object.Table, context)
	for layer := m.object.Table.Head.Get(); layer != nil; {
		next := layer.Next.Get()
		statemap.FreeLayer(context, layer)
		layer = next
	}
	cpconfig.FiniObject(&m.object.CpObject)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(m.object), unsafe.Sizeof(*m.object))

	m.object = nil
	return nil
}
