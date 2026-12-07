package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_catalogue.h"
#include "modules/l3b/dataplane/l3b_instance_profile.h"

static enum l3b_root_acquire_result read_catalogue_header(
	const struct l3b_instance_view *view, const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks, uint32_t slot, uint64_t epoch, uint64_t incarnation,
	struct l3b_allocation_ref *ref, uint32_t *count, bool *closed,struct l3b_root_guard **retained) {
	// Runtime reader guard i belongs exclusively to enrolled participant i.
	if (slot >= profile->layout.roster.bytes / sizeof(struct l3b_root_guard))
		return L3B_ROOT_UNAVAILABLE;
	struct l3b_enrollment_slot *held = l3b_instance_enter(view, slot, epoch, incarnation);
	if (held == NULL) {
		*closed = epoch != 0 && (epoch & L3B_GATE_CLOSED_BIT) == 0 &&
		    __atomic_load_n(&view->authority->gate.state, __ATOMIC_SEQ_CST) == (epoch | L3B_GATE_CLOSED_BIT);
		return L3B_ROOT_UNAVAILABLE;
	}
	struct l3b_root_guard *guard = l3b_layout_resolve(view->layout, L3B_LAYOUT_ROSTER,
		profile->layout.roster.offset + slot * sizeof(*guard), sizeof(*guard), _Alignof(struct l3b_root_guard));
	struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	struct l3b_catalogue_read read = l3b_catalogue_acquire_once(pool, &view->authority->catalogue, guard);
	if (read.result == L3B_ROOT_ACQUIRED) {
		*ref = read.ref;
		*count = read.catalogue->count;
		if(retained){*retained=guard;return read.result;}
		l3b_root_guard_release(guard);
	}
	l3b_enrollment_leave(held);
	return read.result;
}
*/
import "C"

import (
	"errors"
	"runtime"
	"unsafe"
)

var ErrCatalogueUnpublished = errors.New("l3b catalogue root is unpublished")
var ErrCatalogueClosed = errors.New("guarded l3b catalogue read refused: epoch closed")

// CatalogueHeader copies only root metadata. Its ref is local to this attachment;
// it grants no right to dereference the allocation after returning.
type CatalogueHeader struct {
	attachment         *instanceParticipantState
	Location, Identity uint64
	Count              uint32
}

// ReadCatalogue checks the current protected root, optionally against a previous
// observation. The shared participant lock also excludes Leave and Close on aliases.
func (m *InstanceParticipant) ReadCatalogue(slot uint32, epoch, incarnation uint64, expected *CatalogueHeader) (CatalogueHeader, error) {
	return m.withCatalogue(slot, epoch, incarnation, expected, nil)
}
func (m *InstanceParticipant) withCatalogue(slot uint32, epoch, incarnation uint64, expected *CatalogueHeader, whileHeld func()) (CatalogueHeader, error) {
	s := m.state
	if s == nil {
		return CatalogueHeader{}, errors.New("missing l3b participant")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.view.layout == nil || s.slot != nil {
		return CatalogueHeader{}, errors.New("l3b participant unavailable")
	}
	if expected != nil && (expected.attachment != s || expected.Location == 0 || expected.Identity == 0) {
		return CatalogueHeader{}, errors.New("invalid l3b catalogue reference")
	}
	var pins runtime.Pinner
	pins.Pin(&s.view)
	pins.Pin(&s.profile.native)
	pins.Pin(&s.profile.blocks[0])
	defer pins.Unpin()
	var ref C.struct_l3b_allocation_ref
	var count C.uint32_t
	var closed C.bool
	var guard *C.struct_l3b_root_guard
	var retain **C.struct_l3b_root_guard
	if whileHeld != nil {
		retain = &guard
	}
	switch C.read_catalogue_header(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint32_t(slot), C.uint64_t(epoch), C.uint64_t(incarnation), &ref, &count, &closed, retain) {
	case C.L3B_ROOT_EMPTY:
		return CatalogueHeader{}, ErrCatalogueUnpublished
	case C.L3B_ROOT_ACQUIRED:
		if guard != nil {
			defer C.l3b_enrollment_leave(&unsafe.Slice(s.view.slots, int(s.view.slot_count))[slot])
			defer C.l3b_root_guard_release(guard)
		}
		header := CatalogueHeader{s, uint64(ref.location), uint64(ref.identity), uint32(count)}
		if expected != nil && (header.Location != expected.Location || header.Identity != expected.Identity) {
			return CatalogueHeader{}, errors.New("stale l3b catalogue reference")
		}
		if whileHeld != nil {
			whileHeld()
		}
		return header, nil
	default:
		if closed {
			return CatalogueHeader{}, ErrCatalogueClosed
		}
		return CatalogueHeader{}, errors.New("guarded l3b catalogue read refused")
	}
}
