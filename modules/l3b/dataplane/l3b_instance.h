#pragma once

#include "l3b_allocation.h"
#include "l3b_backing.h"
#include "l3b_enrollment.h"
#include "l3b_intent.h"

enum l3b_catalogue_mutation_phase {
	L3B_CATALOGUE_PREPARING,
	L3B_CATALOGUE_SEALING,
	L3B_CATALOGUE_READY,
	L3B_CATALOGUE_RETIRING,
	L3B_CATALOGUE_RETIRED,
	L3B_CATALOGUE_ABORTING,
	L3B_CATALOGUE_ABORTED,
	L3B_CATALOGUE_ABORTED_UNSEALED,
};

struct l3b_catalogue_mutation {
	uint64_t owner;
	uint64_t epoch;
	struct l3b_root_intent intent;
	uint64_t phase;
	uint64_t retired_token;
};

struct l3b_instance_authority {
	struct l3b_domain_gate gate;
	uint64_t slot_count;
	struct l3b_root catalogue;
	uint64_t identity_high_water;
	struct l3b_catalogue_mutation mutation;
};

struct l3b_instance_view {
	const struct l3b_layout_header *layout;
	struct l3b_instance_authority *authority;
	struct l3b_enrollment_slot *slots;
	size_t slot_count;
};

struct l3b_instance_owner {
	int fd;
	struct l3b_instance_view view;
};

_Static_assert(
	sizeof(struct l3b_instance_authority) == 104,
	"l3b instance authority size"
);
_Static_assert(
	sizeof(struct l3b_catalogue_mutation) == 72,
	"l3b catalogue mutation size"
);
_Static_assert(
	offsetof(struct l3b_instance_authority, catalogue) == 16,
	"l3b catalogue root offset"
);
_Static_assert(
	offsetof(struct l3b_instance_authority, identity_high_water) == 24,
	"l3b identity high-water offset"
);

/*
 * Resolve the fixed instance authority and its complete enrollment roster.
 *
 * The enrollee array follows the fixed catalogue and identity anchors.
 * Guard slots are in a separate extent and are scanned for retirement.
 */
static inline struct l3b_instance_view
l3b_instance_view(const struct l3b_layout_header *layout, size_t slot_count) {
	const size_t prefix = sizeof(struct l3b_instance_authority);
	if (layout == NULL || slot_count == 0 ||
	    layout->authority.bytes < prefix ||
	    slot_count > (layout->authority.bytes - prefix) /
				 sizeof(struct l3b_enrollment_slot)) {
		return (struct l3b_instance_view){0};
	}
	struct l3b_instance_authority *authority = l3b_layout_resolve(
		layout,
		L3B_LAYOUT_AUTHORITY,
		layout->authority.offset,
		sizeof(*authority),
		_Alignof(struct l3b_instance_authority)
	);
	struct l3b_enrollment_slot *slots = l3b_layout_resolve(
		layout,
		L3B_LAYOUT_AUTHORITY,
		layout->authority.offset + prefix,
		slot_count * sizeof(*slots),
		_Alignof(struct l3b_enrollment_slot)
	);
	if (authority == NULL || slots == NULL) {
		return (struct l3b_instance_view){0};
	}
	return (struct l3b_instance_view){layout, authority, slots, slot_count};
}

/*
 * Retain the sealed FD and its exclusive management mapping in the owner.
 *
 * The supervisor supplies the profile, instance and build digest independently
 * to each participant. Initialize all fixed anchors before publishing READY.
 * Owner operations are serialized; a participant cannot recover ownership
 * from the FD alone.
 */
static inline struct l3b_instance_owner
l3b_instance_create(
	size_t bytes,
	const struct l3b_layout_spec *expected,
	size_t slot_count,
	bool (*initialize)(const struct l3b_instance_view *, void *),
	void *context
) {
	struct l3b_instance_owner invalid = {.fd = -1};
	if (initialize == NULL) {
		return invalid;
	}
	int fd = l3b_backing_create(bytes);
	if (fd < 0) {
		return invalid;
	}
	void *base = l3b_backing_map(fd, bytes);
	if (base == MAP_FAILED) {
		close(fd);
		return invalid;
	}
	struct l3b_layout_header *layout =
		l3b_layout_begin(base, bytes, expected);
	struct l3b_instance_view view = l3b_instance_view(layout, slot_count);
	if (view.layout != NULL && initialize(&view, context)) {
		view.authority->gate.state = 1;
		view.authority->slot_count = slot_count;
		if (l3b_layout_publish_ready(layout)) {
			return (struct l3b_instance_owner){fd, view};
		}
	}
	munmap(base, bytes);
	close(fd);
	return invalid;
}

/* Opening a checked mapping is not enrollment in an epoch. */
static inline struct l3b_instance_view
l3b_instance_open_view(
	const struct l3b_layout_header *layout, size_t slot_count
) {
	struct l3b_instance_view view = l3b_instance_view(layout, slot_count);
	if (view.layout == NULL || view.authority->slot_count != slot_count ||
	    l3b_gate_open_epoch(&view.authority->gate) == 0) {
		return (struct l3b_instance_view){0};
	}
	return view;
}

static inline struct l3b_instance_view
l3b_instance_attach(
	int fd,
	size_t bytes,
	const struct l3b_layout_spec *expected,
	size_t slot_count
) {
	const struct l3b_layout_header *layout =
		l3b_backing_attach(fd, bytes, expected);
	struct l3b_instance_view view =
		l3b_instance_open_view(layout, slot_count);
	if (layout != NULL && view.layout == NULL) {
		munmap((void *)layout, bytes);
	}
	return view;
}

/*
 * Burn a launch identity before handing off a fresh slot.
 *
 * The owner serializes launches and close. A failed launch does not free
 * the assignment; this bootstrap path does not replace participants.
 */
static inline uint64_t
l3b_instance_assign_once(struct l3b_instance_owner *owner, size_t slot) {
	struct l3b_instance_view *view = &owner->view;
	if (view->layout == NULL || slot >= view->slot_count ||
	    l3b_gate_open_epoch(&view->authority->gate) == 0) {
		return 0;
	}
	struct l3b_enrollment_slot *assignment = &view->slots[slot];
	if (__atomic_load_n(&assignment->incarnation, __ATOMIC_SEQ_CST) != 0 ||
	    __atomic_load_n(&assignment->held_epoch, __ATOMIC_SEQ_CST) != 0) {
		return 0;
	}
	const uint64_t incarnation = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 1
	);
	if (incarnation != 0) {
		__atomic_store_n(
			&assignment->incarnation, incarnation, __ATOMIC_SEQ_CST
		);
	}
	return incarnation;
}

/*
 * Enter only the launch's pre-associated slot at the exact epoch.
 *
 * A participant must retain its slot until all effects and helpers finish.
 * This function does not assign slots or transfer their ownership.
 */
static inline struct l3b_enrollment_slot *
l3b_instance_enter(
	const struct l3b_instance_view *view,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation
) {
	if (view->layout == NULL || slot >= view->slot_count || epoch == 0 ||
	    incarnation == 0 ||
	    __atomic_load_n(&view->slots[slot].incarnation, __ATOMIC_SEQ_CST) !=
		    incarnation ||
	    l3b_gate_open_epoch(&view->authority->gate) != epoch ||
	    !l3b_enrollment_try_enter(
		    &view->authority->gate, &view->slots[slot], epoch
	    )) {
		return NULL;
	}
	// Do not accept READY observed before enrollment in a later epoch.
	if (__atomic_load_n(&view->layout->phase, __ATOMIC_SEQ_CST) !=
	    L3B_LAYOUT_READY) {
		l3b_enrollment_leave(&view->slots[slot]);
		return NULL;
	}
	return &view->slots[slot];
}

static inline bool
l3b_catalogue_mutation_enrolled(
	const struct l3b_instance_view *view,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation
) {
	return view != NULL && view->layout != NULL &&
	       slot < view->slot_count && epoch != 0 && incarnation != 0 &&
	       __atomic_load_n(
		       &view->slots[slot].incarnation, __ATOMIC_SEQ_CST
	       ) == incarnation &&
	       __atomic_load_n(
		       &view->slots[slot].held_epoch, __ATOMIC_SEQ_CST
	       ) == epoch &&
	       l3b_gate_open_epoch(&view->authority->gate) == epoch;
}

/* Reserve before writing shared preparation; retain the slot on any failure. */
static inline uint64_t
l3b_catalogue_mutation_begin(
	const struct l3b_instance_view *view,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation
) {
	if (!l3b_catalogue_mutation_enrolled(view, slot, epoch, incarnation)) {
		return 0;
	}
	struct l3b_catalogue_mutation *mutation = &view->authority->mutation;
	uint64_t idle = 0;
	if (!__atomic_compare_exchange_n(
		    &mutation->owner,
		    &idle,
		    incarnation,
		    false,
		    __ATOMIC_SEQ_CST,
		    __ATOMIC_SEQ_CST
	    )) {
		return 0;
	}
	const uint64_t operation = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 1
	);
	if (operation == 0) {
		__atomic_store_n(&mutation->owner, 0, __ATOMIC_SEQ_CST);
		return 0;
	}
	mutation->epoch = epoch;
	__atomic_store_n(
		&mutation->intent.operation, operation, __ATOMIC_SEQ_CST
	);
	return operation;
}

/* Only the preparing owner may seal its reserved intent. No slot reuse here. */
static inline bool
l3b_catalogue_mutation_seal(
	const struct l3b_instance_view *view,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation,
	const struct l3b_root_intent *intent
) {
	if (intent == NULL || intent->operation == 0 ||
	    intent->predecessor.location == 0 ||
	    intent->predecessor.identity == 0 ||
	    intent->candidate.location == 0 ||
	    intent->candidate.identity == 0 ||
	    intent->predecessor.location == intent->candidate.location ||
	    intent->predecessor.identity == intent->candidate.identity ||
	    !l3b_catalogue_mutation_enrolled(view, slot, epoch, incarnation)) {
		return false;
	}
	struct l3b_catalogue_mutation *mutation = &view->authority->mutation;
	if (__atomic_load_n(&mutation->owner, __ATOMIC_SEQ_CST) !=
		    incarnation ||
	    __atomic_load_n(&mutation->intent.operation, __ATOMIC_SEQ_CST) !=
		    intent->operation ||
	    mutation->epoch != epoch) {
		return false;
	}
	uint64_t preparing = L3B_CATALOGUE_PREPARING;
	if (!__atomic_compare_exchange_n(
		    &mutation->phase,
		    &preparing,
		    L3B_CATALOGUE_SEALING,
		    false,
		    __ATOMIC_SEQ_CST,
		    __ATOMIC_SEQ_CST
	    )) {
		return false;
	}
	mutation->intent.predecessor = intent->predecessor;
	mutation->intent.candidate = intent->candidate;
	__atomic_store_n(
		&mutation->phase, L3B_CATALOGUE_READY, __ATOMIC_SEQ_CST
	);
	return true;
}

/*
 * Close admission before scanning the full roster at the exact epoch.
 *
 * A false result leaves a closed gate if any enrolled participant still
 * holds it. The owner can check again but must not clear another's slot.
 */
static inline bool
l3b_instance_finish_close(struct l3b_instance_owner *owner, uint64_t epoch) {
	struct l3b_instance_view *view = &owner->view;
	if (view->layout == NULL) {
		return false;
	}
	l3b_gate_close(&view->authority->gate, epoch);
	if (!l3b_gate_drained(
		    &view->authority->gate, epoch, view->slots, view->slot_count
	    )) {
		return false;
	}
	struct l3b_layout_header *layout = (void *)view->layout;
	__atomic_store_n(&layout->phase, L3B_LAYOUT_CLOSED, __ATOMIC_SEQ_CST);
	return true;
}

/* Clear dead enrollment without authorizing guard cleanup or reuse.
 *
 * The same owner holds closure, has proved non-resumption of the whole
 * launch roster and supplies the corresponding immutable assignments.
 */
static inline bool
l3b_instance_finish_fenced_close(
	struct l3b_instance_owner *owner,
	uint64_t epoch,
	const uint64_t *incarnations,
	size_t count
) {
	struct l3b_instance_view *view = &owner->view;
	if (view->layout == NULL || incarnations == NULL || count == 0 ||
	    count != view->slot_count || epoch == 0 ||
	    (epoch & L3B_GATE_CLOSED_BIT) != 0 ||
	    __atomic_load_n(&view->authority->gate.state, __ATOMIC_SEQ_CST) !=
		    (epoch | L3B_GATE_CLOSED_BIT)) {
		return false;
	}
	for (size_t index = 0; index < count; ++index) {
		const struct l3b_enrollment_slot *slot = &view->slots[index];
		const uint64_t held =
			__atomic_load_n(&slot->held_epoch, __ATOMIC_SEQ_CST);
		if (incarnations[index] == 0 ||
		    __atomic_load_n(&slot->incarnation, __ATOMIC_SEQ_CST) !=
			    incarnations[index] ||
		    (held != 0 && held != epoch)) {
			return false;
		}
	}
	for (size_t index = 0; index < count; ++index) {
		uint64_t expected = epoch;
		if (!__atomic_compare_exchange_n(
			    &view->slots[index].held_epoch,
			    &expected,
			    0,
			    false,
			    __ATOMIC_SEQ_CST,
			    __ATOMIC_SEQ_CST
		    ) &&
		    expected != 0) {
			return false;
		}
	}
	return l3b_instance_finish_close(owner, epoch);
}

/*
 * Settle the exact closed epoch before publishing the next open epoch.
 *
 * The same owner serializes this operation with close and preserves slot
 * assignments. Settlement cannot change admission or reenter owner operations.
 * An unproved outcome leaves admission closed, but does not undo settlement
 * writes. A retry must reconcile any partial progress. This is not takeover.
 */
static inline bool
l3b_instance_settle_and_reopen(
	struct l3b_instance_owner *owner,
	uint64_t epoch,
	bool (*settle)(const struct l3b_instance_view *, uint64_t, void *),
	void *context
) {
	struct l3b_instance_view *view = &owner->view;
	if (settle == NULL || view->layout == NULL ||
	    epoch >= L3B_GATE_CLOSED_BIT - 1 ||
	    __atomic_load_n(&view->layout->phase, __ATOMIC_SEQ_CST) !=
		    L3B_LAYOUT_CLOSED ||
	    !l3b_gate_drained(
		    &view->authority->gate, epoch, view->slots, view->slot_count
	    ) ||
	    !settle(view, epoch, context)) {
		return false;
	}
	struct l3b_layout_header *layout = (void *)view->layout;
	struct l3b_catalogue_mutation *mutation = &view->authority->mutation;
	const uint64_t phase =
		__atomic_load_n(&mutation->phase, __ATOMIC_SEQ_CST);
	if (phase == L3B_CATALOGUE_ABORTED_UNSEALED &&
	    mutation->epoch == epoch) {
		// The unsealed operation left no published pair. Keep its IDs
		// burned and free the mutation slot for the next epoch.
		mutation->intent = (struct l3b_root_intent){0};
		mutation->epoch = 0;
		__atomic_store_n(
			&mutation->phase,
			L3B_CATALOGUE_PREPARING,
			__ATOMIC_SEQ_CST
		);
		__atomic_store_n(&mutation->owner, 0, __ATOMIC_SEQ_CST);
	}
	// Publish READY before opening the gate, which admits attachments and
	// entrants.
	__atomic_store_n(&layout->phase, L3B_LAYOUT_READY, __ATOMIC_SEQ_CST);
	__atomic_store_n(
		&view->authority->gate.state, epoch + 1, __ATOMIC_SEQ_CST
	);
	return true;
}
