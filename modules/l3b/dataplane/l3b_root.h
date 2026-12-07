#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

/*
 * Locations identify aligned offsets in a fixed shared extent; zero is empty.
 *
 * The root and guard words participate in one sequentially consistent order.
 * Guard slots are exclusively assigned to an enrolled participant. Their
 * owner clears them after use; abnormal reclamation needs non-resumption.
 */
struct l3b_root {
	uint64_t location;
};

struct l3b_root_guard {
	uint64_t location;
};

_Static_assert(
	__atomic_always_lock_free(sizeof(uint64_t), 0),
	"l3b roots and guards require lock-free 64-bit atomics"
);
_Static_assert(_Alignof(struct l3b_root) >= 8, "l3b root alignment");
_Static_assert(_Alignof(struct l3b_root_guard) >= 8, "l3b guard alignment");

enum l3b_root_acquire_result {
	L3B_ROOT_EMPTY,
	L3B_ROOT_ACQUIRED,
	L3B_ROOT_RETRY,
	L3B_ROOT_GUARD_BUSY,
	L3B_ROOT_UNAVAILABLE,
};

/*
 * Protect the current location before dereferencing it.
 *
 * The caller already holds a structural right to the root itself. A
 * collision consumes one bounded acquisition attempt, never a false hit.
 */
static inline enum l3b_root_acquire_result
l3b_root_acquire_once(
	const struct l3b_root *root, struct l3b_root_guard *guard
) {
	if (__atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) != 0) {
		return L3B_ROOT_GUARD_BUSY;
	}
	uint64_t location = __atomic_load_n(&root->location, __ATOMIC_SEQ_CST);
	if (location == 0) {
		return L3B_ROOT_EMPTY;
	}
	__atomic_store_n(&guard->location, location, __ATOMIC_SEQ_CST);
	if (__atomic_load_n(&root->location, __ATOMIC_SEQ_CST) != location) {
		__atomic_store_n(&guard->location, 0, __ATOMIC_SEQ_CST);
		return L3B_ROOT_RETRY;
	}
	return L3B_ROOT_ACQUIRED;
}

static inline void
l3b_root_guard_release(struct l3b_root_guard *guard) {
	__atomic_store_n(&guard->location, 0, __ATOMIC_SEQ_CST);
}

/*
 * Check a detached location against the complete guard roster.
 *
 * The caller has ended all structural/dependency rights and detached every
 * way to acquire this allocation before scanning. A clear scan is not itself
 * permission to free a block or evidence of participant non-resumption.
 */
static inline bool
l3b_root_guards_clear(
	const struct l3b_root_guard *guards, size_t count, uint64_t location
) {
	if (guards == NULL || count == 0 || location == 0) {
		return false;
	}
	for (size_t idx = 0; idx < count; ++idx) {
		if (__atomic_load_n(&guards[idx].location, __ATOMIC_SEQ_CST) ==
		    location) {
			return false;
		}
	}
	return true;
}

/*
 * Switch from a protected predecessor to a sealed candidate.
 *
 * The owner validates allocation identity and holds its final section through
 * the switch. Retirement waits for a complete guard scan and all structural
 * rights, not for this function alone.
 */
static inline bool
l3b_root_publish(
	struct l3b_root *root, uint64_t predecessor, uint64_t candidate
) {
	if (candidate == 0 || candidate == predecessor) {
		return false;
	}
	return __atomic_compare_exchange_n(
		&root->location,
		&predecessor,
		candidate,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}
