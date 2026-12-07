#pragma once

#include <stdbool.h>
#include <stdint.h>

#include "l3b_accepted_snapshot.h"
#include "l3b_guest_profile.h"
#include "l3b_instance.h"
#include "l3b_pool.h"

/* The dataplane-owned launch roster in block 7.
 *
 * Design 3.2 keeps the existing claim of a block at its base offset for this
 * roster, so the block is taken with l3b_instance_claim_block by the dataplane
 * slot and no new role is introduced. That claim writes the allocation identity
 * into the first eight bytes of the block, so the header keeps that prefix
 * intact: magic and everything after it follow the allocation header.
 *
 * Design 4.1 v3 then gives one 24-byte row per worker - the worker, the journal
 * it drains and whether it drained - followed by a separate 8-byte per-worker
 * vector that carries the launch state. The rows are written only by the
 * workers themselves, and a row never goes back from drained to started.
 *
 * Reserve: 48 + workers * (24 + 8) bytes.
 */

#define L3B_PUBLISHER_V2_READY_BLOCK 7u
#define L3B_PUBLISHER_V2_SNAPSHOT_BLOCK_A 0u
#define L3B_PUBLISHER_V2_SNAPSHOT_BLOCK_B 13u

/* The composition one accepted-snapshot block reserves.
 *
 * The block has to hold the arena header, the snapshot header and the bounded
 * rows: a snapshot is one record, and both blocks are provisioned with the same
 * bound so either can carry the current composition. */
#define L3B_PUBLISHER_V2_SNAPSHOT_ROWS 256u
#define L3B_PUBLISHER_V2_SNAPSHOT_BYTES                                        \
	(sizeof(struct l3b_role_arena) +                                       \
	 sizeof(struct l3b_accepted_snapshot_v1) +                             \
	 (uint64_t)L3B_PUBLISHER_V2_SNAPSHOT_ROWS *                            \
		 sizeof(struct l3b_accepted_snapshot_row))

#define L3B_PUBLISHER_V2_ROSTER_MAGIC UINT64_C(0x5032525337000001)
/* The roster record format this file describes. */
#define L3B_PUBLISHER_V2_ROSTER_FORMAT UINT32_C(5)

/* The launch state a worker records in its vector cell. */
#define L3B_PUBLISHER_V2_WORKER_STARTED UINT64_C(1)
#define L3B_PUBLISHER_V2_WORKER_DRAINED UINT64_C(2)

struct l3b_publisher_v2_roster_header {
	struct l3b_allocation_header allocation;
	uint64_t magic;
	uint64_t epoch;
	uint64_t incarnation;
	uint32_t workers;
	uint32_t format;
	/* The size this record declares, so a reader checks the composition
	 * against the block that actually holds it. */
	uint64_t bytes;
};

struct l3b_publisher_v2_roster_row {
	uint64_t worker;
	uint64_t journal;
	uint64_t drained;
};

struct l3b_publisher_v2_roster {
	struct l3b_publisher_v2_roster_header header;
	struct l3b_publisher_v2_roster_row rows[];
};

_Static_assert(
	sizeof(struct l3b_publisher_v2_roster_header) == 48,
	"publisher v2 roster header size"
);
_Static_assert(
	sizeof(struct l3b_publisher_v2_roster_row) == 24,
	"publisher v2 roster row size"
);

/* The guard extent of a v2 launch, Design 3.1: a fixed control area plus one
 * per-worker area. The launch names the composition, so the extent is checked
 * exactly instead of only being nonzero. */
#define L3B_PUBLISHER_V2_CONTROL_GUARDS 4u
#define L3B_PUBLISHER_V2_GUARDS_PER_WORKER 6u

static inline uint32_t
l3b_publisher_v2_guards(uint32_t workers) {
	return L3B_PUBLISHER_V2_CONTROL_GUARDS +
	       L3B_PUBLISHER_V2_GUARDS_PER_WORKER * workers;
}

/* Bytes the roster needs for the given composition. */
static inline uint64_t
l3b_publisher_v2_roster_bytes(uint32_t workers) {
	return sizeof(struct l3b_publisher_v2_roster_header) +
	       (uint64_t)workers * (sizeof(struct l3b_publisher_v2_roster_row) +
				    sizeof(uint64_t));
}

/* The 8-byte launch-state vector that follows the rows. */
static inline uint64_t *
l3b_publisher_v2_roster_vector(
	struct l3b_publisher_v2_roster *roster,
	uint32_t workers,
	uint32_t worker
) {
	if (roster == NULL || worker >= workers) {
		return NULL;
	}

	return (uint64_t *)(roster->rows + workers) + worker;
}

static inline const uint64_t *
l3b_publisher_v2_roster_vector_read(
	const struct l3b_publisher_v2_roster *roster,
	uint32_t workers,
	uint32_t worker
) {
	if (roster == NULL || worker >= workers) {
		return NULL;
	}

	return (const uint64_t *)(roster->rows + workers) + worker;
}

/*
 * Claim the roster block for this launch and publish its composition.
 *
 * The block is taken by the dataplane's own enrollment slot through the
 * existing claim path, so the allocation identity is written into the first
 * eight bytes of the roster and is never overwritten here. The composition is
 * checked against the protected extent and the mapping before anything is
 * written; a block that is already claimed, a foreign epoch or another
 * participant is refused.
 */
static inline struct l3b_publisher_v2_roster *
l3b_publisher_v2_roster_claim(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation,
	uint32_t workers
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || epoch == 0 || incarnation == 0 || workers == 0 ||
	    slot >= view->slot_count || slot != L3B_GUEST_DATAPLANE_SLOT ||
	    __atomic_load_n(&view->slots[slot].incarnation, __ATOMIC_SEQ_CST) !=
		    incarnation ||
	    __atomic_load_n(&view->slots[slot].held_epoch, __ATOMIC_SEQ_CST) !=
		    epoch ||
	    l3b_gate_open_epoch(&view->authority->gate) != epoch ||
	    !l3b_instance_profile_has_pool(profile) ||
	    profile->blocks <= L3B_PUBLISHER_V2_READY_BLOCK) {
		return NULL;
	}
	const uint64_t needed = l3b_publisher_v2_roster_bytes(workers);
	const struct l3b_layout_extent extent =
		blocks[L3B_PUBLISHER_V2_READY_BLOCK];
	if (extent.bytes < needed || extent.offset > profile->mapping_bytes ||
	    needed > profile->mapping_bytes - extent.offset) {
		return NULL;
	}
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.count != profile->blocks) {
		return NULL;
	}
	const uint64_t locator = l3b_instance_claim_location(
		profile, slot, L3B_PUBLISHER_V2_READY_BLOCK
	);
	struct l3b_pool_claim *claim =
		(void *)l3b_pool_claim_record(pool, locator);
	if (locator == 0 || claim == NULL || claim->allocation.location != 0 ||
	    claim->allocation.identity != 0 || claim->participant != 0 ||
	    claim->operation != 0) {
		return NULL;
	}
	const uint64_t identity = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 2
	);
	if (identity == 0) {
		return NULL;
	}
	const struct l3b_instance_claim_attempt attempt = {
		.slot = slot,
		.cell = L3B_PUBLISHER_V2_READY_BLOCK,
		.block = L3B_PUBLISHER_V2_READY_BLOCK,
		.epoch = epoch,
		.incarnation = incarnation,
		.operation = identity + 1,
		.allocation = {extent.offset, identity},
	};
	*claim = (struct l3b_pool_claim
	){attempt.allocation, incarnation, attempt.operation};
	struct l3b_allocation_header *payload =
		l3b_instance_claim_block(view, profile, pool, &attempt);
	if (payload == NULL || payload->identity != identity) {
		return NULL;
	}
	struct l3b_publisher_v2_roster *roster =
		(void *)((char *)view->layout + extent.offset);
	/* The allocation prefix is the claim's own word, so only the fields
	 * after it are written here. Every other field is published before the
	 * magic, so a reader never sees the magic over a half-written header.
	 */
	__atomic_store_n(&roster->header.epoch, epoch, __ATOMIC_SEQ_CST);
	__atomic_store_n(
		&roster->header.incarnation, incarnation, __ATOMIC_SEQ_CST
	);
	__atomic_store_n(&roster->header.workers, workers, __ATOMIC_SEQ_CST);
	__atomic_store_n(
		&roster->header.format,
		L3B_PUBLISHER_V2_ROSTER_FORMAT,
		__ATOMIC_SEQ_CST
	);
	__atomic_store_n(&roster->header.bytes, needed, __ATOMIC_SEQ_CST);
	__atomic_store_n(
		&roster->header.magic,
		L3B_PUBLISHER_V2_ROSTER_MAGIC,
		__ATOMIC_RELEASE
	);

	return roster;
}

/* Record that one worker entered its loop. Written by that worker. */
static inline void
l3b_publisher_v2_roster_started(
	struct l3b_publisher_v2_roster *roster,
	uint32_t workers,
	uint32_t worker,
	uint64_t journal
) {
	if (roster == NULL || worker >= workers) {
		return;
	}
	struct l3b_publisher_v2_roster_row *row = &roster->rows[worker];
	__atomic_store_n(&row->journal, journal, __ATOMIC_RELAXED);
	__atomic_store_n(&row->worker, worker + 1, __ATOMIC_RELEASE);
	uint64_t *cell =
		l3b_publisher_v2_roster_vector(roster, workers, worker);
	if (cell != NULL) {
		__atomic_store_n(
			cell, L3B_PUBLISHER_V2_WORKER_STARTED, __ATOMIC_RELEASE
		);
	}
}

/* Record that one worker left its loop. Written by that worker, after the loop
 * is over and after every hold it had is released. The drained word is the
 * worker's own id, so a drained row names who drained it. */
static inline void
l3b_publisher_v2_roster_drained_mark(
	struct l3b_publisher_v2_roster *roster,
	uint32_t workers,
	uint32_t worker
) {
	if (roster == NULL || worker >= workers) {
		return;
	}
	__atomic_store_n(
		&roster->rows[worker].drained,
		(uint64_t)worker + 1,
		__ATOMIC_RELEASE
	);
	uint64_t *cell =
		l3b_publisher_v2_roster_vector(roster, workers, worker);
	if (cell != NULL) {
		__atomic_store_n(
			cell, L3B_PUBLISHER_V2_WORKER_DRAINED, __ATOMIC_RELEASE
		);
	}
}

/*
 * Whether this roster block is the permanent claim of the dataplane slot.
 *
 * The claim cell and the block's own claim token are read, so a reader proves
 * the block belongs to this launch instead of trusting the header alone.
 */
static inline bool
l3b_publisher_v2_roster_bound(
	const struct l3b_publisher_v2_roster *roster,
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation
) {
	if (roster == NULL || view == NULL || view->layout == NULL ||
	    profile == NULL || blocks == NULL || epoch == 0 ||
	    incarnation == 0 ||
	    profile->blocks <= L3B_PUBLISHER_V2_READY_BLOCK ||
	    !l3b_instance_profile_has_pool(profile)) {
		return false;
	}
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.count != profile->blocks) {
		return false;
	}
	const uint64_t locator = l3b_instance_claim_location(
		profile, L3B_GUEST_DATAPLANE_SLOT, L3B_PUBLISHER_V2_READY_BLOCK
	);
	const struct l3b_pool_claim *claim =
		(void *)l3b_pool_claim_record(pool, locator);
	if (locator == 0 || claim == NULL ||
	    claim->allocation.location !=
		    blocks[L3B_PUBLISHER_V2_READY_BLOCK].offset ||
	    claim->allocation.identity == 0 ||
	    claim->participant != incarnation ||
	    __atomic_load_n(
		    &pool.blocks[L3B_PUBLISHER_V2_READY_BLOCK].claim,
		    __ATOMIC_SEQ_CST
	    ) != locator) {
		return false;
	}

	return __atomic_load_n(
		       &roster->header.allocation.identity, __ATOMIC_SEQ_CST
	       ) == claim->allocation.identity;
}

/* Whether the header names this exact launch and the composition fits. */
static inline bool
l3b_publisher_v2_roster_names(
	const struct l3b_publisher_v2_roster *roster,
	uint64_t extent,
	uint64_t epoch,
	uint64_t incarnation,
	uint32_t *workers
) {
	if (roster == NULL || epoch == 0 || incarnation == 0 ||
	    __atomic_load_n(&roster->header.magic, __ATOMIC_ACQUIRE) !=
		    L3B_PUBLISHER_V2_ROSTER_MAGIC ||
	    __atomic_load_n(&roster->header.format, __ATOMIC_SEQ_CST) !=
		    L3B_PUBLISHER_V2_ROSTER_FORMAT ||
	    __atomic_load_n(&roster->header.epoch, __ATOMIC_SEQ_CST) != epoch ||
	    __atomic_load_n(&roster->header.incarnation, __ATOMIC_SEQ_CST) !=
		    incarnation) {
		return false;
	}
	const uint32_t declared =
		__atomic_load_n(&roster->header.workers, __ATOMIC_SEQ_CST);
	if (declared == 0 || extent < l3b_publisher_v2_roster_bytes(declared)) {
		return false;
	}
	// The record declares the size of the composition it names, and the
	// block has to hold exactly that.
	if (__atomic_load_n(&roster->header.bytes, __ATOMIC_SEQ_CST) !=
	    l3b_publisher_v2_roster_bytes(declared)) {
		return false;
	}
	if (workers != NULL) {
		*workers = declared;
	}

	return true;
}

/* Report whether every composed worker entered its loop and none drained. */
static inline bool
l3b_publisher_v2_roster_running(
	const struct l3b_publisher_v2_roster *roster,
	uint64_t extent,
	uint64_t epoch,
	uint64_t incarnation
) {
	uint32_t workers = 0;
	if (!l3b_publisher_v2_roster_names(
		    roster, extent, epoch, incarnation, &workers
	    )) {
		return false;
	}
	for (uint32_t worker = 0; worker < workers; ++worker) {
		const struct l3b_publisher_v2_roster_row *row =
			&roster->rows[worker];
		// A row is proved by the worker that wrote it, not by the
		// journal field, which the launch mapping owns.
		if (__atomic_load_n(&row->worker, __ATOMIC_SEQ_CST) !=
			    worker + 1 ||
		    __atomic_load_n(&row->drained, __ATOMIC_SEQ_CST) != 0) {
			return false;
		}
		const uint64_t *cell = l3b_publisher_v2_roster_vector_read(
			roster, workers, worker
		);
		if (cell == NULL || __atomic_load_n(cell, __ATOMIC_SEQ_CST) !=
					    L3B_PUBLISHER_V2_WORKER_STARTED) {
			return false;
		}
	}

	return true;
}

/* Report whether every composed worker recorded its own drain. */
static inline bool
l3b_publisher_v2_roster_drained(
	const struct l3b_publisher_v2_roster *roster,
	uint64_t extent,
	uint64_t epoch,
	uint64_t incarnation
) {
	uint32_t workers = 0;
	if (!l3b_publisher_v2_roster_names(
		    roster, extent, epoch, incarnation, &workers
	    )) {
		return false;
	}
	for (uint32_t worker = 0; worker < workers; ++worker) {
		const struct l3b_publisher_v2_roster_row *row =
			&roster->rows[worker];
		if (__atomic_load_n(&row->worker, __ATOMIC_SEQ_CST) !=
			    worker + 1 ||
		    __atomic_load_n(&row->drained, __ATOMIC_SEQ_CST) !=
			    worker + 1) {
			return false;
		}
		const uint64_t *cell = l3b_publisher_v2_roster_vector_read(
			roster, workers, worker
		);
		if (cell == NULL || __atomic_load_n(cell, __ATOMIC_SEQ_CST) !=
					    L3B_PUBLISHER_V2_WORKER_DRAINED) {
			return false;
		}
	}

	return true;
}
