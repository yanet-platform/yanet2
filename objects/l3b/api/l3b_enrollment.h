#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#define L3B_GATE_CLOSED_BIT (UINT64_C(1) << 63)
#define L3B_PARTICIPANT_INCARNATION_ENV "YANET_L3B_PARTICIPANT_INCARNATION"

struct l3b_domain_gate {
	uint64_t state;
};

// Each slot belongs to one roster participant until proven non-resumable.
struct l3b_enrollment_slot {
	uint64_t held_epoch;
	uint64_t incarnation;
};

_Static_assert(
	__atomic_always_lock_free(sizeof(uint64_t), 0),
	"l3b enrollment requires lock-free 64-bit atomics"
);
_Static_assert(sizeof(struct l3b_domain_gate) == 8, "l3b gate size");
_Static_assert(_Alignof(struct l3b_domain_gate) >= 8, "l3b gate alignment");
_Static_assert(sizeof(struct l3b_enrollment_slot) == 16, "l3b slot size");
_Static_assert(
	offsetof(struct l3b_enrollment_slot, incarnation) == 8,
	"l3b incarnation offset"
);
_Static_assert(_Alignof(struct l3b_enrollment_slot) >= 8, "l3b slot alignment");

static inline uint64_t
l3b_gate_open_epoch(const struct l3b_domain_gate *gate) {
	uint64_t state = __atomic_load_n(&gate->state, __ATOMIC_SEQ_CST);
	return (state & L3B_GATE_CLOSED_BIT) == 0 ? state : 0;
}

// The owner clears its slot only after all effects and helpers are finished.
static inline void
l3b_enrollment_leave(struct l3b_enrollment_slot *slot) {
	__atomic_store_n(&slot->held_epoch, 0, __ATOMIC_SEQ_CST);
}

/*
 * A participant may perform effects only after publishing and rechecking.
 *
 * The caller owns the roster slot and just observed the open epoch. With SC
 * ordering, an entrant missed by a scan after closure cannot pass the check
 * against that epoch. An already held slot is not overwritten.
 */
static inline bool
l3b_enrollment_try_enter(
	const struct l3b_domain_gate *gate,
	struct l3b_enrollment_slot *slot,
	uint64_t epoch
) {
	uint64_t vacant = 0;
	if (epoch == 0 || (epoch & L3B_GATE_CLOSED_BIT) != 0 ||
	    !__atomic_compare_exchange_n(
		    &slot->held_epoch,
		    &vacant,
		    epoch,
		    false,
		    __ATOMIC_SEQ_CST,
		    __ATOMIC_SEQ_CST
	    )) {
		return false;
	}
	if (l3b_gate_open_epoch(gate) != epoch) {
		l3b_enrollment_leave(slot);
		return false;
	}
	return true;
}

static inline bool
l3b_gate_close(struct l3b_domain_gate *gate, uint64_t epoch) {
	uint64_t closed = epoch | L3B_GATE_CLOSED_BIT;
	return epoch != 0 && (epoch & L3B_GATE_CLOSED_BIT) == 0 &&
	       __atomic_compare_exchange_n(
		       &gate->state,
		       &epoch,
		       closed,
		       false,
		       __ATOMIC_SEQ_CST,
		       __ATOMIC_SEQ_CST
	       );
}

/*
 * The exact-epoch closure carrier.
 *
 * Admission is closed for this epoch once the state word holds it with the
 * closed bit. A participant may still hold its enrolment at that moment - that
 * is the normal state after a crash - so this answers only whether closure
 * happened, not whether the roster has drained.
 */
static inline bool
l3b_gate_closed(const struct l3b_domain_gate *gate, uint64_t epoch) {
	return gate != NULL && epoch != 0 &&
	       (epoch & L3B_GATE_CLOSED_BIT) == 0 &&
	       __atomic_load_n(&gate->state, __ATOMIC_SEQ_CST) ==
		       (epoch | L3B_GATE_CLOSED_BIT);
}

/*
 * Check that no admitted effects remain after closing the exact epoch.
 *
 * The caller holds the domain's closure right and supplies its complete,
 * fixed roster. This does not authorize slot reuse or recovery takeover.
 */
static inline bool
l3b_gate_drained(
	const struct l3b_domain_gate *gate,
	uint64_t epoch,
	const struct l3b_enrollment_slot *slots,
	size_t slot_count
) {
	if (slot_count == 0 || epoch == 0 ||
	    (epoch & L3B_GATE_CLOSED_BIT) != 0 ||
	    __atomic_load_n(&gate->state, __ATOMIC_SEQ_CST) !=
		    (epoch | L3B_GATE_CLOSED_BIT)) {
		return false;
	}
	for (size_t i = 0; i < slot_count; ++i) {
		if (__atomic_load_n(&slots[i].held_epoch, __ATOMIC_SEQ_CST) !=
		    0) {
			return false;
		}
	}
	return true;
}
