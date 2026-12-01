package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <stdlib.h>
#include "objects/l3b/api/l3b_journal.h"
*/
import "C"

import "unsafe"

// AllocationRef names one exact record by its guarded location and identity.
type AllocationRef struct {
	Location uint64
	Identity uint64
}

// JournalRequest is one operation reservation, with every reference the
// journal must record before the candidate manifest can be sealed.
type JournalRequest struct {
	Operation   uint64
	Publisher   uint64
	Cohort      uint64
	RequestKind uint64
	Target      uint64
	Predecessor AllocationRef
	Candidate   AllocationRef
	Reserved    []AllocationRef
	Dependency  []AllocationRef
}

// cRefs copies a reference slice into C memory for the duration of one call.
// The request struct itself points at it, so it cannot live in Go memory.
func cRefs(refs []AllocationRef) (*C.struct_l3b_allocation_ref, func(), bool) {
	release := func() {}
	if len(refs) == 0 {
		return nil, release, true
	}
	storage := C.calloc(1, C.size_t(len(refs))*C.size_t(C.sizeof_struct_l3b_allocation_ref))
	if storage == nil {
		return nil, release, false
	}
	native := unsafe.Slice((*C.struct_l3b_allocation_ref)(storage), len(refs))
	for index, ref := range refs {
		native[index] = C.struct_l3b_allocation_ref{
			location: C.uint64_t(ref.Location),
			identity: C.uint64_t(ref.Identity),
		}
	}

	return &native[0], func() { C.free(storage) }, true
}

// JournalAppend reserves the next mutation slot for one operation.
func (m *WriterArena) JournalAppend(request JournalRequest) (uint64, error) {
	domain := m.domain()
	if domain == nil {
		return 0, ErrWriterArena
	}
	reserved, releaseReserved, ok := cRefs(request.Reserved)
	if !ok {
		return 0, ErrWriterArena
	}
	defer releaseReserved()
	dependency, releaseDependency, ok := cRefs(request.Dependency)
	if !ok {
		return 0, ErrWriterArena
	}
	defer releaseDependency()
	native := C.struct_l3b_mutation_request{
		operation:    C.uint64_t(request.Operation),
		publisher:    C.uint64_t(request.Publisher),
		cohort:       C.uint64_t(request.Cohort),
		request_kind: C.uint64_t(request.RequestKind),
		target:       C.uint64_t(request.Target),
		predecessor: C.struct_l3b_allocation_ref{
			location: C.uint64_t(request.Predecessor.Location),
			identity: C.uint64_t(request.Predecessor.Identity),
		},
		candidate: C.struct_l3b_allocation_ref{
			location: C.uint64_t(request.Candidate.Location),
			identity: C.uint64_t(request.Candidate.Identity),
		},
		reserved:         reserved,
		reserved_count:   C.uint64_t(len(request.Reserved)),
		dependency:       dependency,
		dependency_count: C.uint64_t(len(request.Dependency)),
	}
	slot := C.l3b_journal_append(m.arena(), domain, &native)
	if slot == nil {
		return 0, ErrWriterArena
	}
	base := uintptr(m.storage) + uintptr(domain.mutation_offset)
	index := (uintptr(unsafe.Pointer(slot)) - base) /
		uintptr(C.L3B_MUTATION_SLOT_BYTES)

	return uint64(index), nil
}

// MutationSlot resolves one journal slot by index.
func (m *WriterArena) MutationSlot(index uint64) (*Mutation, error) {
	domain := m.domain()
	if domain == nil {
		return nil, ErrWriterArena
	}
	slot := C.l3b_journal_slot(m.arena(), domain, C.uint64_t(index))
	if slot == nil {
		return nil, ErrWriterArena
	}

	return &Mutation{arena: m, slot: slot}, nil
}

// Mutation is one journal record.
type Mutation struct {
	arena *WriterArena
	slot  *C.struct_l3b_mutation_v1
}

// Operation returns the operation this record belongs to.
func (m *Mutation) Operation() uint64 {
	return uint64(m.slot.record.operation)
}

// State returns the current phase.
func (m *Mutation) State() uint64 {
	return uint64(C.l3b_mutation_state(m.slot))
}

// MutationSnapshot is one consistent read of the recorded fields.
type MutationSnapshot struct {
	Sequence           uint64
	Publisher          uint64
	Cohort             uint64
	RequestKind        uint64
	Target             uint64
	Predecessor        AllocationRef
	Candidate          AllocationRef
	AcceptedResult     AllocationRef
	AcceptedResultKind uint64
	D1Receipt          AllocationRef
	CPDropReceipt      AllocationRef
	Reserved           []AllocationRef
	Dependency         []AllocationRef
}

func allocationRef(ref C.struct_l3b_allocation_ref) AllocationRef {
	return AllocationRef{Location: uint64(ref.location), Identity: uint64(ref.identity)}
}

func allocationRefs(
	first *C.struct_l3b_allocation_ref, count uint64,
) []AllocationRef {
	out := make([]AllocationRef, count)
	for index, native := range unsafe.Slice(first, int(count)) {
		out[index] = allocationRef(native)
	}

	return out
}

// Snapshot returns every recorded field of this operation.
func (m *Mutation) Snapshot() MutationSnapshot {
	return MutationSnapshot{
		Sequence:           uint64(m.slot.sequence),
		Publisher:          uint64(m.slot.publisher),
		Cohort:             uint64(m.slot.cohort),
		RequestKind:        uint64(m.slot.request_kind),
		Target:             uint64(m.slot.target),
		Predecessor:        allocationRef(m.slot.predecessor),
		Candidate:          allocationRef(m.slot.candidate),
		AcceptedResult:     allocationRef(m.slot.accepted_result),
		AcceptedResultKind: uint64(m.slot.accepted_result_kind),
		D1Receipt:          allocationRef(m.slot.d1_receipt),
		CPDropReceipt:      allocationRef(m.slot.cp_drop_receipt),
		Reserved:           allocationRefs(&m.slot.reserved[0], uint64(m.slot.reserved_count)),
		Dependency:         allocationRefs(&m.slot.dependency[0], uint64(m.slot.dependency_count)),
	}
}

// Seal records the SEALED phase after the candidate manifest is sealed.
func (m *Mutation) Seal() bool {
	return bool(C.l3b_mutation_seal(m.slot))
}

// AdoptD1 records the exact D1 adoption receipt.
func (m *Mutation) AdoptD1(receipt AllocationRef) bool {
	return bool(C.l3b_mutation_adopt_d1(m.slot, C.struct_l3b_allocation_ref{
		location: C.uint64_t(receipt.Location),
		identity: C.uint64_t(receipt.Identity),
	}))
}

// Accept moves the accepted root from predecessor to candidate.
func (m *Mutation) Accept() bool {
	domain := m.arena.domain()
	if domain == nil {
		return false
	}

	return bool(C.l3b_mutation_accept(m.slot, domain))
}

// RecordCPDrop records the exact operation's CP drop.
func (m *Mutation) RecordCPDrop(operation uint64, receipt AllocationRef) bool {
	return bool(C.l3b_mutation_record_cp_drop(
		m.slot,
		C.uint64_t(operation),
		C.struct_l3b_allocation_ref{
			location: C.uint64_t(receipt.Location),
			identity: C.uint64_t(receipt.Identity),
		},
	))
}

// Abandon settles a never-published operation after proving the accepted root
// is still the recorded predecessor.
func (m *Mutation) Abandon() bool {
	domain := m.arena.domain()
	if domain == nil {
		return false
	}

	return bool(C.l3b_mutation_abandon(m.slot, domain))
}

// AcceptedRoot returns the writer domain's accepted-root mirror.
func (m *WriterArena) AcceptedRoot() (AllocationRef, error) {
	domain := m.domain()
	if domain == nil {
		return AllocationRef{}, ErrWriterArena
	}

	return allocationRef(domain.accepted_root), nil
}

// SetAcceptedRoot records the accepted root at epoch start.
func (m *WriterArena) SetAcceptedRoot(ref AllocationRef) error {
	domain := m.domain()
	if domain == nil {
		return ErrWriterArena
	}
	domain.accepted_root = C.struct_l3b_allocation_ref{
		location: C.uint64_t(ref.Location),
		identity: C.uint64_t(ref.Identity),
	}

	return nil
}
