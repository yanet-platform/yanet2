#pragma once

#include "l3b_pool.h"

struct l3b_root_intent {
	struct l3b_allocation_ref predecessor;
	struct l3b_allocation_ref candidate;
	uint64_t operation;
};

struct l3b_descriptor_header {
	struct l3b_allocation_header allocation;
	struct l3b_allocation_ref predecessor;
	uint64_t operation;
};

enum l3b_intent_result {
	L3B_INTENT_UNAVAILABLE,
	L3B_INTENT_NOT_ACCEPTED,
	L3B_INTENT_ACCEPTED,
};

_Static_assert(sizeof(struct l3b_root_intent) == 40, "l3b intent size");
_Static_assert(
	sizeof(struct l3b_descriptor_header) == 32, "l3b descriptor head size"
);
_Static_assert(
	offsetof(struct l3b_descriptor_header, allocation) == 0,
	"l3b descriptor identity offset"
);

static inline bool
l3b_intent_claim_matches(
	struct l3b_pool_view pool,
	size_t index,
	struct l3b_allocation_ref allocation,
	uint64_t operation
) {
	const struct l3b_pool_block *block = &pool.blocks[index];
	uint64_t token = __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST);
	const struct l3b_pool_claim *record =
		l3b_pool_claim_record(pool, token);
	return record != NULL && record->participant != 0 &&
	       record->operation != 0 &&
	       record->allocation.location == allocation.location &&
	       record->allocation.identity == allocation.identity &&
	       (operation == 0 || record->operation == operation);
}

struct l3b_descriptor_read {
	enum l3b_root_acquire_result result;
	const struct l3b_pool_block *block;
	const struct l3b_descriptor_header *header;
	struct l3b_allocation_ref ref;
};

/* Pin the published descriptor before deriving its identity from its claim.
 *
 * The enrolled reader owns the guard and protects the source of the root.
 * On success it retains the guard through its last access to the descriptor.
 */
static inline struct l3b_descriptor_read
l3b_descriptor_acquire_once(
	struct l3b_pool_view pool,
	const struct l3b_root *root,
	struct l3b_root_guard *guard
) {
	if (pool.blocks == NULL || root == NULL ||
	    !l3b_layout_has_guard(pool.layout, guard)) {
		return (struct l3b_descriptor_read){
			.result = L3B_ROOT_UNAVAILABLE
		};
	}
	const enum l3b_root_acquire_result result =
		l3b_root_acquire_once(root, guard);
	if (result != L3B_ROOT_ACQUIRED) {
		return (struct l3b_descriptor_read){.result = result};
	}
	const uint64_t location =
		__atomic_load_n(&guard->location, __ATOMIC_SEQ_CST);
	const struct l3b_pool_block *block =
		l3b_pool_find_block(pool, location);
	if (block != NULL) {
		const uint64_t token =
			__atomic_load_n(&block->claim, __ATOMIC_SEQ_CST);
		const struct l3b_pool_claim *claim =
			l3b_pool_claim_record(pool, token);
		if (claim != NULL && claim->allocation.location == location &&
		    claim->participant != 0 && claim->operation != 0) {
			const struct l3b_descriptor_header *header =
				l3b_allocation_resolve_guarded(
					pool.layout,
					guard,
					claim->allocation,
					block->storage,
					sizeof(*header),
					_Alignof(struct l3b_descriptor_header)
				);
			if (header != NULL &&
			    header->operation == claim->operation) {
				return (struct l3b_descriptor_read){
					L3B_ROOT_ACQUIRED,
					block,
					header,
					claim->allocation
				};
			}
		}
	}
	l3b_root_guard_release(guard);
	return (struct l3b_descriptor_read){.result = L3B_ROOT_UNAVAILABLE};
}

/* Switch a sealed intent only from its exact protected predecessor.
 *
 * The caller holds the final section, has rechecked domain admission and
 * dependency rights, and retains the READY intent and the candidate claim.
 * Success proves the root switch, not settlement or permission to reclaim.
 */
static inline bool
l3b_root_intent_try_publish(
	struct l3b_pool_view pool,
	struct l3b_root *root,
	struct l3b_root_guard *guard,
	const struct l3b_root_intent *intent,
	uint64_t participant,
	uint64_t token
) {
	if (intent == NULL || participant == 0 || intent->operation == 0 ||
	    intent->candidate.identity == intent->predecessor.identity ||
	    intent->candidate.location == intent->predecessor.location) {
		return false;
	}
	const struct l3b_pool_block *block =
		l3b_pool_find_block(pool, intent->candidate.location);
	if (block == NULL || token == 0 ||
	    block->storage.bytes < sizeof(struct l3b_descriptor_header) ||
	    __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST) != token) {
		return false;
	}
	const struct l3b_pool_claim *claim = l3b_pool_claim_record(pool, token);
	if (claim == NULL || claim->participant != participant ||
	    claim->operation != intent->operation) {
		return false;
	}
	const struct l3b_descriptor_header *candidate = (const void *)
		l3b_pool_claim_payload(pool, block, token, intent->candidate);
	if (candidate == NULL ||
	    candidate->allocation.identity != intent->candidate.identity ||
	    candidate->operation != intent->operation ||
	    candidate->predecessor.location != intent->predecessor.location ||
	    candidate->predecessor.identity != intent->predecessor.identity) {
		return false;
	}
	const struct l3b_descriptor_read current =
		l3b_descriptor_acquire_once(pool, root, guard);
	if (current.result != L3B_ROOT_ACQUIRED) {
		return false;
	}
	const bool accepted =
		current.ref.location == intent->predecessor.location &&
		current.ref.identity == intent->predecessor.identity &&
		l3b_root_publish(
			root, current.ref.location, intent->candidate.location
		);
	l3b_root_guard_release(guard);
	return accepted;
}

/*
 * Classify a sealed READY intent without mutating the root or its blocks.
 *
 * The recovery owner has fenced the former participant and its helpers,
 * prevents further changes to this root, and retains the intent and relevant
 * claims. The guard covers the current descriptor until classification ends.
 * No result from this function alone authorizes retirement or reopening.
 */
static inline enum l3b_intent_result
l3b_root_intent_classify(
	struct l3b_pool_view pool,
	const struct l3b_root *root,
	struct l3b_root_guard *guard,
	const struct l3b_root_intent *intent,
	size_t predecessor_block,
	size_t candidate_block
) {
	if (root == NULL || guard == NULL || intent == NULL ||
	    intent->operation == 0 || intent->predecessor.location == 0 ||
	    intent->predecessor.identity == 0 ||
	    intent->candidate.location == 0 ||
	    intent->candidate.identity == 0 ||
	    intent->predecessor.location == intent->candidate.location ||
	    intent->predecessor.identity == intent->candidate.identity ||
	    pool.blocks == NULL || predecessor_block >= pool.count ||
	    candidate_block >= pool.count ||
	    pool.blocks[predecessor_block].storage.offset !=
		    intent->predecessor.location ||
	    pool.blocks[candidate_block].storage.offset !=
		    intent->candidate.location ||
	    l3b_root_acquire_once(root, guard) != L3B_ROOT_ACQUIRED) {
		return L3B_INTENT_UNAVAILABLE;
	}

	uint64_t location = __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST);
	enum l3b_intent_result result = L3B_INTENT_UNAVAILABLE;
	if (!l3b_intent_claim_matches(
		    pool, predecessor_block, intent->predecessor, 0
	    ) ||
	    !l3b_intent_claim_matches(
		    pool, candidate_block, intent->candidate, intent->operation
	    )) {
		l3b_root_guard_release(guard);
		return result;
	}
	if (location == intent->predecessor.location) {
		const struct l3b_allocation_header *predecessor =
			l3b_allocation_resolve_guarded(
				pool.layout,
				guard,
				intent->predecessor,
				pool.blocks[predecessor_block].storage,
				sizeof(*predecessor),
				_Alignof(struct l3b_allocation_header)
			);
		if (predecessor != NULL) {
			result = L3B_INTENT_NOT_ACCEPTED;
		}
	} else if (location == intent->candidate.location) {
		const struct l3b_descriptor_header *candidate =
			l3b_allocation_resolve_guarded(
				pool.layout,
				guard,
				intent->candidate,
				pool.blocks[candidate_block].storage,
				sizeof(*candidate),
				_Alignof(struct l3b_descriptor_header)
			);
		if (candidate != NULL &&
		    candidate->operation == intent->operation &&
		    candidate->predecessor.location ==
			    intent->predecessor.location &&
		    candidate->predecessor.identity ==
			    intent->predecessor.identity) {
			result = L3B_INTENT_ACCEPTED;
		}
	}
	l3b_root_guard_release(guard);
	return result;
}
