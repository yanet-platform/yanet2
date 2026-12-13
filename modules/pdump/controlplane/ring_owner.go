package pdump

import (
	ring "github.com/yanet-platform/yanet2/objects/ring/controlplane"
)

// RingHandle identifies one ring from its create to its delete.
type RingHandle = ring.Handle

// RingLease is what the pdump service needs from a ring a configuration is
// about to link.
//
// It must be enough to check the ring meets the pdump minimum capacity and
// to let the ring go again. A production lease pins a ring hosted in this
// agent; a test fakes one directly, with no dataplane ring object
// underneath.
type RingLease interface {
	// Release removes this lease's block on the ring's delete.
	//
	// It is safe to call more than once.
	Release()
	// Capacity returns the size of each worker's data area in bytes.
	Capacity() uint32
}

// RingOwner is where the pdump service looks up and pins its rings.
//
// Production resolves rings in the ring service hosted in this agent. A
// test may fake it with in-memory rings.
type RingOwner interface {
	// LookupHandle returns the handle registered under a name.
	LookupHandle(name string) (RingHandle, bool)
	// Acquire blocks the delete of the named ring and returns a lease.
	//
	// It succeeds only if the name still maps to the given handle.
	Acquire(name string, handle RingHandle) (RingLease, error)
	// ReclaimDeferred frees the deleted rings whose generations have
	// drained, returning their memory to the agent.
	ReclaimDeferred()
}

// ringOwner resolves rings in the ring service this agent hosts.
type ringOwner struct {
	service *ring.RingService
}

// newRingOwner wraps the ring service this agent hosts.
func newRingOwner(service *ring.RingService) RingOwner {
	return &ringOwner{service: service}
}

func (m *ringOwner) LookupHandle(name string) (RingHandle, bool) {
	return m.service.LookupHandle(name)
}

func (m *ringOwner) Acquire(name string, handle RingHandle) (RingLease, error) {
	lease, err := m.service.Acquire(name, handle)
	if err != nil {
		return nil, err
	}
	return &ringLease{lease: lease}, nil
}

func (m *ringOwner) ReclaimDeferred() {
	m.service.ReclaimDeferred()
}

// ringLease reaches a pinned ring through its dataplane object.
type ringLease struct {
	lease *ring.Lease
}

func (m *ringLease) Release() {
	m.lease.Release()
}

func (m *ringLease) Capacity() uint32 {
	return m.lease.Object().Capacity()
}
