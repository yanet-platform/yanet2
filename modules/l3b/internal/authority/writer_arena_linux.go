package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <stdlib.h>
#include "objects/l3b/api/l3b_writer.h"

static struct l3b_role_arena *go_role_arena(void *storage) {
	return storage;
}
*/
import "C"

import (
	"crypto/rand"
	"errors"
	"unsafe"
)

// ErrWriterArena reports a refused writer-arena operation.
var ErrWriterArena = errors.New("l3b writer arena: refused")

// ErrPermitUnavailable reports an unprovable authoritative issuance.
var ErrPermitUnavailable = errors.New("l3b writer arena: permit unavailable")

// ErrPermitCapacity reports that every provisioned permit slot is live.
var ErrPermitCapacity = errors.New("l3b writer arena: permit registry full")

// WriterArena is one block-12 role arena owned by the writer.
//
// It is the storage side only: the claim, the epoch and the profile are checked
// by the caller that resolved the block. Every method mirrors one C primitive so
// the invariants are visible in Go and testable without a mapped instance.
type WriterArena struct {
	storage unsafe.Pointer
	bytes   uint64
	owned   bool
}

// NewWriterArena allocates a zeroed arena of the requested size.
func NewWriterArena(bytes uint64) (*WriterArena, error) {
	if bytes < uint64(C.sizeof_struct_l3b_role_arena) {
		return nil, ErrWriterArena
	}
	storage := C.calloc(1, C.size_t(bytes))
	if storage == nil {
		return nil, ErrWriterArena
	}

	return &WriterArena{storage: storage, bytes: bytes, owned: true}, nil
}

// AttachWriterArena binds an already mapped region to the writer primitives.
func AttachWriterArena(storage unsafe.Pointer, bytes uint64) (*WriterArena, error) {
	if storage == nil || bytes < uint64(C.sizeof_struct_l3b_role_arena) {
		return nil, ErrWriterArena
	}

	return &WriterArena{storage: storage, bytes: bytes}, nil
}

// Close releases an arena this package allocated.
//
// An attached arena belongs to the mapping owner and is left untouched.
func (m *WriterArena) Close() {
	if m == nil || !m.owned || m.storage == nil {
		return
	}
	C.free(m.storage)
	m.storage = nil
	m.owned = false
}

// Bytes returns the arena size.
func (m *WriterArena) Bytes() uint64 {
	return m.bytes
}

// writerArenaBytes returns the exact block-12 size for the given capacities.
func writerArenaBytes(permitCapacity, mutationSlots uint64) (uint64, error) {
	bytes := uint64(C.l3b_writer_arena_bytes(
		C.uint64_t(permitCapacity),
		C.uint64_t(mutationSlots),
	))
	if bytes == 0 {
		return 0, ErrWriterArena
	}

	return bytes, nil
}

func (m *WriterArena) arena() *C.struct_l3b_role_arena {
	return C.go_role_arena(m.storage)
}

// Init initializes the role arena from the identity its claim allocated.
func (m *WriterArena) Init(identity uint64, role uint32, format uint64) error {
	claim := C.struct_l3b_pool_claim{
		allocation: C.struct_l3b_allocation_ref{
			location: C.uint64_t(1),
			identity: C.uint64_t(identity),
		},
	}
	if !C.l3b_role_arena_init(
		m.arena(),
		&claim,
		C.uint32_t(role),
		C.uint64_t(format),
		C.uint64_t(m.bytes),
	) {
		return ErrWriterArena
	}

	return nil
}

// Append reserves one aligned record and returns its offset.
func (m *WriterArena) Append(recordBytes uint64) (uint64, error) {
	offset := uint64(C.l3b_role_arena_append(m.arena(), C.uint64_t(recordBytes)))
	if offset == 0 {
		return 0, ErrWriterArena
	}

	return offset, nil
}

// AppendOffset returns the current append cursor.
func (m *WriterArena) AppendOffset() uint64 {
	return uint64(m.arena().append_offset)
}

// Retire advances the retirement frontier to end.
func (m *WriterArena) Retire(offset uint64) error {
	if !C.l3b_role_arena_retire(m.arena(), C.uint64_t(offset)) {
		return ErrWriterArena
	}

	return nil
}

// WriterDomainInit provisions block 12 for one epoch.
func (m *WriterArena) WriterDomainInit(
	epoch, ownerIncarnation, permitCapacity, mutationSlots uint64,
) error {
	if !C.l3b_writer_domain_init(
		m.arena(),
		C.uint64_t(epoch),
		C.uint64_t(ownerIncarnation),
		C.uint64_t(permitCapacity),
		C.uint64_t(mutationSlots),
	) {
		return ErrWriterArena
	}

	return nil
}

// Domain exposes the resolved writer domain, or nil when it does not match.
func (m *WriterArena) domain() *C.struct_l3b_writer_domain_v1 {
	return C.l3b_writer_domain(m.arena())
}

// PermitCapacity reports the provisioned registry capacity.
func (m *WriterArena) PermitCapacity() uint64 {
	domain := m.domain()
	if domain == nil {
		return 0
	}

	return uint64(domain.permit_capacity)
}

// MutationSlots reports the provisioned journal capacity.
func (m *WriterArena) MutationSlots() uint64 {
	domain := m.domain()
	if domain == nil {
		return 0
	}

	return uint64(domain.mutation_slots)
}

// PermitCheck is the authority-side classification of a permit request.
type PermitCheck int

const (
	PermitAccepted        PermitCheck = 0
	PermitInvalidArgument PermitCheck = 1
	PermitAborted         PermitCheck = 2
	PermitUnavailable     PermitCheck = 3
)

// PermitLifetimeMS is the exact grant lifetime and the valid_for_ms value.
const PermitLifetimeMS = uint32(C.L3B_PERMIT_VALID_FOR_MS)

// permitName encodes an F01 name into the canonical 80-byte form.
func permitName(name string) (C.struct_l3b_accepted_name, bool) {
	var out C.struct_l3b_accepted_name
	if len(name) == 0 || len(name) > len(out.bytes) {
		return out, false
	}
	out.length = C.uint8_t(len(name))
	for index, char := range []byte(name) {
		out.bytes[index] = C.uint8_t(char)
	}

	return out, true
}

// PermitIssue issues one grant on the authoritative clock with Go CSPRNG bytes.
func (m *WriterArena) PermitIssue(
	epoch, instance, owner, kind uint64,
	name string,
	absenceStart, absenceEnd uint64,
) ([]byte, error) {
	domain := m.domain()
	native, valid := permitName(name)
	if domain == nil || !valid {
		return nil, ErrWriterArena
	}
	var now C.uint64_t
	if !C.l3b_writer_monotonic_ms(&now) {
		return nil, ErrPermitUnavailable
	}
	entropy := make([]byte, C.L3B_PERMIT_ENTROPY_BYTES)
	if _, err := rand.Read(entropy); err != nil {
		return nil, ErrPermitUnavailable
	}
	token := make([]byte, C.L3B_PERMIT_TOKEN_BYTES)
	result := C.l3b_permit_issue_at(
		m.arena(),
		domain,
		C.uint64_t(epoch),
		C.uint64_t(instance),
		C.uint64_t(owner),
		C.uint64_t(kind),
		&native,
		C.uint64_t(absenceStart),
		C.uint64_t(absenceEnd),
		now,
		(*C.uint8_t)(unsafe.Pointer(&entropy[0])),
		(*C.uint8_t)(unsafe.Pointer(&token[0])),
	)
	switch result {
	case C.L3B_PERMIT_ISSUED:
		return token, nil
	case C.L3B_PERMIT_ISSUE_FULL:
		return nil, ErrPermitCapacity
	case C.L3B_PERMIT_ISSUE_UNAVAILABLE:
		return nil, ErrPermitUnavailable
	default:
		return nil, ErrWriterArena
	}
}

// PermitIssueAt issues one grant at an explicit time with explicit entropy.
func (m *WriterArena) PermitIssueAt(
	epoch, instance, owner, kind uint64,
	name string,
	absenceStart, absenceEnd, now uint64,
	entropy []byte,
) ([]byte, bool) {
	domain := m.domain()
	native, valid := permitName(name)
	if domain == nil || !valid || len(entropy) != C.L3B_PERMIT_ENTROPY_BYTES {
		return nil, false
	}
	token := make([]byte, C.L3B_PERMIT_TOKEN_BYTES)
	result := C.l3b_permit_issue_at(
		m.arena(),
		domain,
		C.uint64_t(epoch),
		C.uint64_t(instance),
		C.uint64_t(owner),
		C.uint64_t(kind),
		&native,
		C.uint64_t(absenceStart),
		C.uint64_t(absenceEnd),
		C.uint64_t(now),
		(*C.uint8_t)(unsafe.Pointer(&entropy[0])),
		(*C.uint8_t)(unsafe.Pointer(&token[0])),
	)
	if result != C.L3B_PERMIT_ISSUED {
		return nil, false
	}

	return token, true
}

// PermitCheckRequest classifies a permit request without consuming it.
func (m *WriterArena) PermitCheckRequest(
	request []byte,
	kind uint64,
	name string,
	instance, epoch, absenceStart, absenceEnd, now uint64,
) PermitCheck {
	domain := m.domain()
	native, valid := permitName(name)
	if domain == nil || !valid {
		return PermitAborted
	}
	var pointer *C.uint8_t
	if len(request) > 0 {
		pointer = (*C.uint8_t)(unsafe.Pointer(&request[0]))
	}

	return PermitCheck(C.l3b_permit_check(
		m.arena(),
		domain,
		pointer,
		C.size_t(len(request)),
		C.uint64_t(kind),
		&native,
		C.uint64_t(instance),
		C.uint64_t(epoch),
		C.uint64_t(absenceStart),
		C.uint64_t(absenceEnd),
		C.uint64_t(now),
	))
}

// PermitConsume consumes one permit and fences every preceding interval.
func (m *WriterArena) PermitConsume(
	request []byte,
	kind uint64,
	name string,
	instance, epoch, absenceStart, absenceEnd, now uint64,
) bool {
	domain := m.domain()
	native, valid := permitName(name)
	if domain == nil || !valid || len(request) == 0 {
		return false
	}

	return bool(C.l3b_permit_consume(
		m.arena(),
		domain,
		(*C.uint8_t)(unsafe.Pointer(&request[0])),
		C.size_t(len(request)),
		C.uint64_t(kind),
		&native,
		C.uint64_t(instance),
		C.uint64_t(epoch),
		C.uint64_t(absenceStart),
		C.uint64_t(absenceEnd),
		C.uint64_t(now),
	))
}

// PermitIssued reports how many grants were issued in this epoch.
func (m *WriterArena) PermitIssued() uint64 {
	domain := m.domain()
	if domain == nil {
		return 0
	}
	registry := C.l3b_permit_registry(m.arena(), domain)
	if registry == nil {
		return 0
	}

	return uint64(registry.issued)
}

// PermitInvalidateOwner invalidates every live grant of an owner.
func (m *WriterArena) PermitInvalidateOwner(owner uint64) uint64 {
	domain := m.domain()
	if domain == nil {
		return 0
	}

	return uint64(C.l3b_permit_invalidate_owner(
		m.arena(), domain, C.uint64_t(owner),
	))
}
