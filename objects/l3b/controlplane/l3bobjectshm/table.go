//go:build linux && (amd64 || arm64)

package l3bobjectshm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
)

// ErrInvalidTable marks a session table configuration the builder refuses.
var ErrInvalidTable = errors.New("invalid l3b session table")

// SessionTableObject owns a table independently of the services using it.
type SessionTableObject struct{ object *layout.L3bSessionTableObject }

// NewSessionTable builds one layer; zero sizes select the service defaults.
func NewSessionTable(owner *agent.Agent, name string, workers uint16, index, extra uint32) (_ *SessionTableObject, err error) {
	if err := cpconfig.CheckObjectNames(SessionTableObjectType, name); err != nil {
		return nil, err
	}
	if index == 0 {
		index = uint32(layout.L3sIndexSize)
	}
	if extra == 0 {
		extra = uint32(layout.L3sExtraBuckets)
	}
	config := statemap.Config{
		KeySize:              uint16(unsafe.Sizeof(layout.L3sKey{})),
		ValueSize:            uint16(unsafe.Sizeof(layout.L3sValue{})),
		WorkerCount:          workers,
		IndexSize:            index,
		ExtraBucketCount:     extra,
		HashFunction:         layout.FwmapHashFnv1a,
		RandFunction:         layout.FwmapRandSecure,
		PromoteValueFunction: layout.FwmapPromoteValueKeepOld,
	}
	if err := statemap.CheckConfig(config); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidTable, err)
	}
	object := (*layout.L3bSessionTableObject)(shmalloc.ContextAlloc(&owner.Agent.MemoryContext, unsafe.Sizeof(layout.L3bSessionTableObject{})))
	if object == nil {
		return nil, shmalloc.ErrNoMemory
	}
	*object = layout.L3bSessionTableObject{}
	if err := cpconfig.InitObject(&object.CpObject, owner, SessionTableObjectType, name); err != nil {
		shmalloc.ContextFree(&owner.Agent.MemoryContext, unsafe.Pointer(object), unsafe.Sizeof(*object))
		return nil, err
	}
	defer func() {
		if err != nil {
			destroyTable(object)
		}
	}()
	if err := statemap.InsertLayer(&object.Table, &object.CpObject.Entity.MemoryContext, config); err != nil {
		return nil, err
	}
	return &SessionTableObject{object: object}, nil
}

// View returns the live table allocation, or nil after release.
func (m *SessionTableObject) View() *layout.L3bSessionTableObject { return m.object }

// Object returns the header published with its services, or nil after release.
func (m *SessionTableObject) Object() *layout.CpObject {
	if m.object == nil {
		return nil
	}
	return &m.object.CpObject
}

// Free releases a table only after every published generation drops it.
func (m *SessionTableObject) Free() error {
	if m.object == nil {
		return nil
	}
	if err := cpconfig.TryDestroyObject(m.Object()); err != nil {
		return err
	}
	owner := m.object.CpObject.Entity.Agent.Get()
	destroyTable(m.object)
	cpconfig.DestroyReleased(owner)
	m.object = nil
	return nil
}

func destroyTable(object *layout.L3bSessionTableObject) {
	context := &object.CpObject.Entity.MemoryContext
	statemap.FreeStale(&object.Table, context)
	for layer := object.Table.Head.Get(); layer != nil; {
		next := layer.Next.Get()
		statemap.FreeLayer(context, layer)
		layer = next
	}
	owner := object.CpObject.Entity.Agent.Get()
	cpconfig.FiniObject(&object.CpObject)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), unsafe.Sizeof(*object))
}
