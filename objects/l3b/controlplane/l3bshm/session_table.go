//go:build linux && (amd64 || arm64)

// Package l3bshm builds L3B session tables and virtual services in shared
// memory without cgo, and lists the sessions of a service.
package l3bshm

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
)

const objectType = "l3b_session_table"

// SessionTable owns its layer and the mappings borrowed by session readers.
//
// The caller keeps its owner and backing alive, does not copy the handle, and
// serializes use, publication and destruction. Readers stop before teardown.
type SessionTable struct {
	object *layout.L3bSessionTableObject
	views  statemap.Views
}

// NewSessionTable builds a table whose zero sizes select the L3B defaults.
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
	config.PageSize = object.CpObject.Entity.Vmaps.PageSize
	if err := statemap.InsertLayer(&object.Table, &object.CpObject.Entity.MemoryContext, config); err != nil {
		cpconfig.FiniObject(&object.CpObject)
		shmalloc.ContextFree(context, unsafe.Pointer(object), size)
		return nil, fmt.Errorf("session table %q: first layer: %w", name, err)
	}
	return &SessionTable{object: object}, nil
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
	if m.object == nil {
		return nil
	}
	if err := cpconfig.TryDestroyObject(&m.object.CpObject); err != nil {
		return err
	}
	owner := m.object.CpObject.Entity.Agent.Get()
	context := &m.object.CpObject.Entity.MemoryContext
	m.views.Release(m.object.Table.Stale.Get())
	m.views.Release(m.object.Table.Head.Get())
	statemap.FreeStale(&m.object.Table, context)
	for layer := m.object.Table.Head.Get(); layer != nil; {
		next := layer.Next.Get()
		statemap.FreeLayer(context, layer)
		layer = next
	}
	cpconfig.FiniObject(&m.object.CpObject)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(m.object), unsafe.Sizeof(*m.object))
	cpconfig.DestroyReleased(owner)
	m.object = nil
	return nil
}
