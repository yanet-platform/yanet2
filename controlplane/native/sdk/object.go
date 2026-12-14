//go:build linux && (amd64 || arm64)

package sdk

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

type objectLayout[R any] interface {
	*R
	ObjectKey() Registration[R]
}

type objectRoot[R, B any] interface {
	objectLayout[R]
	allocation[R, B]
	ObjectHeader() *layout.CpObject
}

// LookupObject borrows a published object until the caller releases the
// generation. An absent or invalid name returns nil.
//
// The root must match the complete allocation with its header at offset
// zero. The pin grants neither release rights nor access to worker-private
// data. Reading live state still requires its synchronization protocol.
func LookupObject[R any, P objectLayout[R]](generation *zone.Generation, name string) *R {
	if cpconfig.CheckObjectName(name) != nil {
		return nil
	}
	var binding P
	header := generation.LookupObject(string(binding.ObjectKey()), name)
	return (*R)(unsafe.Pointer(header))
}

// Object owns one native object independently of the modules linking it.
// Publication does not transfer ownership.
//
// Do not copy the handle or access it concurrently. Keep the agent and its
// mapping valid until Free succeeds and invalidates both loans. The handle
// does not pin the agent against another attachment under the same name.
type Object[R, B any, P objectRoot[R, B]] struct {
	handle[R, B, P]
}

// BuildObject follows BuildModule's construction and rollback contract.
//
// After a successful build, only the object's synchronized state may
// change, never its storage or links.
func BuildObject[R, B any, P objectRoot[R, B]](owner *agent.Agent, name string, fill func(P) error) (*Object[R, B, P], error) {
	if err := cpconfig.CheckObjectName(name); err != nil {
		return nil, err
	}
	m := new(Object[R, B, P])
	var binding P
	if err := m.build(owner, name, fill, binding.ObjectKey(), P.ObjectHeader, cpconfig.InitObject, cpconfig.FiniObject); err != nil {
		return nil, err
	}
	return m, nil
}

// Header borrows the object header for publication, or returns nil after Free.
func (m *Object[R, B, P]) Header() *layout.CpObject {
	if m.root == nil {
		return nil
	}
	return m.root.ObjectHeader()
}

// Free retires the object once no generation holds it. A refusal leaves
// the handle intact for retry. Repeated calls after success do nothing.
func (m *Object[R, B, P]) Free() error {
	return m.retire(m.Header(), claimObject, cpconfig.FiniObject)
}

func claimObject(header *layout.CpObject) (*layout.Agent, error) {
	if err := cpconfig.TryDestroyObject(header); err != nil {
		return nil, err
	}
	return header.Entity.Agent.Get(), nil
}
