#pragma once
#include "l3b_instance_profile.h"

struct l3b_launch_roster {
	struct l3b_allocation_header allocation;
	uint64_t dp_incarnation, ready_count, expected_count, format;
	struct l3b_worker_launch {
		uint64_t worker, journal;
	} entries[];
};

struct l3b_worker_receipts {
	uint64_t drained;
};

#define L3B_ROSTER_FORMAT_V3 UINT64_C(0x524f535445520003)

enum l3b_launch_state {
	L3B_LAUNCH_UNATTEMPTED = 0,
	L3B_LAUNCH_STARTING = 1,
	L3B_LAUNCH_NEVER_STARTED = 2,
	L3B_LAUNCH_STARTED = 3,
};

struct l3b_launch_roster_v3 {
	struct l3b_allocation_header allocation;
	uint64_t dp_incarnation, ready_count, expected_count, format;
	uint64_t total_bytes, launch_states_offset, launch_states_count;
	uint64_t launch_closed;
	struct l3b_worker_launch entries[];
};

_Static_assert(
	offsetof(struct l3b_launch_roster_v3, allocation) ==
		offsetof(struct l3b_launch_roster, allocation),
	"v3 allocation prefix must match v2"
);
_Static_assert(
	offsetof(struct l3b_launch_roster_v3, dp_incarnation) ==
		offsetof(struct l3b_launch_roster, dp_incarnation),
	"v3 incarnation prefix must match v2"
);
_Static_assert(
	offsetof(struct l3b_launch_roster_v3, ready_count) ==
		offsetof(struct l3b_launch_roster, ready_count),
	"v3 ready prefix must match v2"
);
_Static_assert(
	offsetof(struct l3b_launch_roster_v3, expected_count) ==
		offsetof(struct l3b_launch_roster, expected_count),
	"v3 expected prefix must match v2"
);
_Static_assert(
	offsetof(struct l3b_launch_roster_v3, format) ==
		offsetof(struct l3b_launch_roster, format),
	"v3 format prefix must match v2"
);
_Static_assert(
	offsetof(struct l3b_launch_roster_v3, total_bytes) ==
		sizeof(struct l3b_launch_roster),
	"v3 extension must follow the v2 prefix"
);
_Static_assert(
	offsetof(struct l3b_launch_roster_v3, launch_states_offset) ==
			offsetof(struct l3b_launch_roster_v3, total_bytes) +
				sizeof(uint64_t) &&
		offsetof(struct l3b_launch_roster_v3, launch_states_count) ==
			offsetof(
				struct l3b_launch_roster_v3,
				launch_states_offset
			) + sizeof(uint64_t) &&
		offsetof(struct l3b_launch_roster_v3, launch_closed) ==
			offsetof(
				struct l3b_launch_roster_v3, launch_states_count
			) + sizeof(uint64_t),
	"v3 extension fields must be contiguous"
);
_Static_assert(
	offsetof(struct l3b_launch_roster_v3, entries) ==
			offsetof(struct l3b_launch_roster_v3, launch_closed) +
				sizeof(uint64_t) &&
		sizeof(struct l3b_launch_roster_v3) ==
			offsetof(struct l3b_launch_roster_v3, entries),
	"v3 rows must immediately follow the fixed header"
);

// Discard-only layout: slot 1 exclusively installs block 7 with its own cell 0;
// slot 0 owns blocks 0..6 and never retires the DP allocation. The sealed ID
// range encodes every row in order, so the first ID and count pin exact pairs.
struct l3b_roster_ref {
	uint64_t identity, incarnation, count;
};

struct l3b_launch_roster_v3_view {
	const struct l3b_launch_roster_v3 *roster;
	const struct l3b_worker_receipts *receipts;
	const uint64_t *launch_states;
	struct l3b_roster_ref ref;
};

#define L3B_ADOPTION_FORMAT UINT64_C(0x41444f5054000001)
struct l3b_adoption_extent {
	struct l3b_allocation_header allocation;
	uint64_t format;
	struct l3b_roster_ref roster;
	struct l3b_allocation_ref vs;
	uint64_t receipts[];
};

// Immutable launch pairs are followed by exact terminal drain receipts.
#define L3B_ROSTER_FORMAT UINT64_C(0x524f535445520002)
#define L3B_ROSTER_ROW_BYTES                                                   \
	(sizeof(struct l3b_worker_launch) + sizeof(struct l3b_worker_receipts))

static inline bool
l3b_read_launch_roster_v3(
	const struct l3b_instance_view *v,
	const struct l3b_instance_profile *p,
	const struct l3b_layout_extent *blocks,
	struct l3b_launch_roster_v3_view *out
) {
	if (!v || !p || !blocks || !out) {
		return false;
	}
	if (p->participants != 2 || v->slot_count != 2 || p->blocks < 8 ||
	    blocks[7].bytes < sizeof(struct l3b_launch_roster_v3)) {
		return false;
	}
	struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(v->layout, p, blocks);
	uint64_t token = l3b_instance_claim_location(p, 1, 0);
	if (!pool.blocks || !token ||
	    __atomic_load_n(&pool.blocks[7].claim, __ATOMIC_ACQUIRE) != token) {
		return false;
	}
	const struct l3b_launch_roster_v3 *r = l3b_layout_resolve(
		v->layout,
		L3B_LAYOUT_POOLS,
		blocks[7].offset,
		blocks[7].bytes,
		_Alignof(struct l3b_launch_roster_v3)
	);
	if (!r) {
		return false;
	}
	uint64_t n = __atomic_load_n(&r->ready_count, __ATOMIC_ACQUIRE);
	uint64_t launch_closed =
		__atomic_load_n(&r->launch_closed, __ATOMIC_ACQUIRE);
	if (!n || r->format != L3B_ROSTER_FORMAT_V3 || n != r->expected_count ||
	    r->launch_states_count != n || launch_closed > 1 ||
	    n > (UINT64_MAX - sizeof(*r)) / L3B_ROSTER_ROW_BYTES) {
		return false;
	}
	uint64_t vector_offset = sizeof(*r) + n * L3B_ROSTER_ROW_BYTES;
	if (r->launch_states_offset != vector_offset ||
	    vector_offset % _Alignof(uint64_t) != 0 ||
	    n > (UINT64_MAX - vector_offset) / sizeof(uint64_t) ||
	    r->total_bytes != vector_offset + n * sizeof(uint64_t) ||
	    r->total_bytes > blocks[7].bytes) {
		return false;
	}
	const struct l3b_pool_claim *c = l3b_pool_claim_record(pool, token);
	uint64_t id = r->allocation.identity,
		 dp = __atomic_load_n(
			 &v->slots[1].incarnation, __ATOMIC_SEQ_CST
		 );
	if (!c || !dp || r->dp_incarnation != dp || c->participant != dp ||
	    !id || id > UINT64_MAX - 1 - 2 * n ||
	    c->allocation.location != blocks[7].offset ||
	    c->allocation.identity != id || c->operation != id + 1) {
		return false;
	}
	const struct l3b_worker_receipts *receipts =
		(const void *)(r->entries + n);
	const uint64_t *launch_states =
		(const void *)((const uint8_t *)r + vector_offset);
	for (uint64_t i = 0; i < n; i++) {
		uint64_t state =
			__atomic_load_n(launch_states + i, __ATOMIC_ACQUIRE);
		if (r->entries[i].worker != id + 2 + 2 * i ||
		    r->entries[i].journal != id + 3 + 2 * i ||
		    state > L3B_LAUNCH_STARTED) {
			return false;
		}
	}
	*out = (struct l3b_launch_roster_v3_view){
		.roster = r,
		.receipts = receipts,
		.launch_states = launch_states,
		.ref = {id, dp, n},
	};
	return true;
}

static inline uint64_t
l3b_launch_roster_v3_state(
	const struct l3b_launch_roster_v3_view *view, uint64_t index
) {
	if (index >= view->ref.count) {
		return UINT64_MAX;
	}
	uint64_t state =
		__atomic_load_n(view->launch_states + index, __ATOMIC_ACQUIRE);
	return state <= L3B_LAUNCH_STARTED ? state : UINT64_MAX;
}

static inline bool
l3b_launch_roster_v3_closed(const struct l3b_launch_roster_v3_view *view) {
	return __atomic_load_n(
		       &view->roster->launch_closed, __ATOMIC_ACQUIRE
	       ) != 0;
}

static inline struct l3b_worker_receipts *
l3b_launch_roster_receipts(struct l3b_launch_roster *roster, uint64_t count) {
	return (void *)(roster->entries + count);
}

static inline const struct l3b_worker_receipts *
l3b_launch_roster_receipts_const(
	const struct l3b_launch_roster *roster, uint64_t count
) {
	return (const void *)(roster->entries + count);
}

static inline bool
l3b_read_launch_roster_v2(
	const struct l3b_instance_view *v,
	const struct l3b_instance_profile *p,
	const struct l3b_layout_extent *blocks,
	struct l3b_roster_ref *out
) {
	if (p->participants != 2 || v->slot_count != 2 || p->blocks < 8 ||
	    blocks[7].bytes < sizeof(struct l3b_launch_roster)) {
		return false;
	}
	struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(v->layout, p, blocks);
	uint64_t token = l3b_instance_claim_location(p, 1, 0);
	if (!pool.blocks || !token ||
	    __atomic_load_n(&pool.blocks[7].claim, __ATOMIC_ACQUIRE) != token) {
		return false;
	}
	const struct l3b_launch_roster *r = l3b_layout_resolve(
		v->layout,
		L3B_LAYOUT_POOLS,
		blocks[7].offset,
		blocks[7].bytes,
		_Alignof(struct l3b_launch_roster)
	);
	if (!r) {
		return false;
	}
	uint64_t n = __atomic_load_n(&r->ready_count, __ATOMIC_ACQUIRE);
	if (!n || r->format != L3B_ROSTER_FORMAT || n != r->expected_count ||
	    n > (blocks[7].bytes - sizeof(*r)) / L3B_ROSTER_ROW_BYTES) {
		return false;
	}
	const struct l3b_pool_claim *c = l3b_pool_claim_record(pool, token);
	uint64_t id = r->allocation.identity,
		 dp = __atomic_load_n(
			 &v->slots[1].incarnation, __ATOMIC_SEQ_CST
		 );
	if (!c || !dp || r->dp_incarnation != dp || c->participant != dp ||
	    !id || id > UINT64_MAX - 1 - 2 * n ||
	    c->allocation.location != blocks[7].offset ||
	    c->allocation.identity != id || c->operation != id + 1) {
		return false;
	}
	for (uint64_t i = 0; i < n; i++) {
		if (r->entries[i].worker != id + 2 + 2 * i ||
		    r->entries[i].journal != id + 3 + 2 * i) {
			return false;
		}
	}
	*out = (struct l3b_roster_ref){id, dp, n};
	return true;
}

static inline bool
l3b_read_launch_roster(
	const struct l3b_instance_view *v,
	const struct l3b_instance_profile *p,
	const struct l3b_layout_extent *blocks,
	struct l3b_roster_ref *out
) {
	if (!v || !p || !blocks || !out) {
		return false;
	}
	if (p->blocks >= 8 &&
	    blocks[7].bytes >= sizeof(struct l3b_launch_roster)) {
		const struct l3b_launch_roster *roster = l3b_layout_resolve(
			v->layout,
			L3B_LAYOUT_POOLS,
			blocks[7].offset,
			blocks[7].bytes,
			_Alignof(struct l3b_launch_roster)
		);
		if (roster && roster->format == L3B_ROSTER_FORMAT_V3) {
			struct l3b_launch_roster_v3_view v3;
			if (!l3b_read_launch_roster_v3(v, p, blocks, &v3)) {
				return false;
			}
			*out = v3.ref;
			return true;
		}
	}
	return l3b_read_launch_roster_v2(v, p, blocks, out);
}

static inline bool
l3b_launch_roster_drained(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks
) {
	if (!view || !profile || !blocks) {
		return false;
	}
	struct l3b_launch_roster_v3_view v3;
	if (l3b_read_launch_roster_v3(view, profile, blocks, &v3)) {
		for (uint64_t index = 0; index < v3.ref.count; ++index) {
			if (__atomic_load_n(
				    &v3.receipts[index].drained,
				    __ATOMIC_ACQUIRE
			    ) != v3.roster->entries[index].worker) {
				return false;
			}
		}
		return true;
	}
	struct l3b_roster_ref ref;
	if (!l3b_read_launch_roster_v2(view, profile, blocks, &ref)) {
		return false;
	}
	const struct l3b_launch_roster *roster = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		blocks[7].offset,
		blocks[7].bytes,
		_Alignof(struct l3b_launch_roster)
	);
	if (roster == NULL) {
		return false;
	}
	const struct l3b_worker_receipts *receipts =
		l3b_launch_roster_receipts_const(roster, ref.count);
	for (uint64_t index = 0; index < ref.count; ++index) {
		if (__atomic_load_n(
			    &receipts[index].drained, __ATOMIC_ACQUIRE
		    ) != roster->entries[index].worker) {
			return false;
		}
	}
	return true;
}

static inline uint64_t *
l3b_adoption_receipt(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref vs,
	uint64_t worker
) {
	struct l3b_roster_ref roster;
	if (profile->blocks != 14 ||
	    !l3b_read_launch_roster(view, profile, blocks, &roster)) {
		return NULL;
	}
	struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	const uint64_t token = l3b_instance_claim_location(profile, 0, 8);
	const struct l3b_pool_claim *claim = l3b_pool_claim_record(pool, token);
	struct l3b_adoption_extent *adoption =
		claim == NULL || pool.blocks == NULL
			? NULL
			: (void *)l3b_pool_claim_payload(
				  pool,
				  pool.blocks + 8,
				  token,
				  claim->allocation
			  );
	if (adoption == NULL ||
	    __atomic_load_n(&pool.blocks[8].claim, __ATOMIC_ACQUIRE) != token ||
	    blocks[8].bytes < sizeof(*adoption) ||
	    claim->participant != view->slots[0].incarnation ||
	    claim->operation == 0 ||
	    adoption->allocation.identity != claim->allocation.identity ||
	    adoption->format != L3B_ADOPTION_FORMAT ||
	    memcmp(&adoption->roster, &roster, sizeof(roster)) ||
	    memcmp(&adoption->vs, &vs, sizeof(vs)) ||
	    roster.count >
		    (blocks[8].bytes - sizeof(*adoption)) / sizeof(uint64_t)) {
		return NULL;
	}
	const uint64_t first = roster.identity + 2;
	if (worker < first || (worker - first) % 2 != 0) {
		return NULL;
	}
	const uint64_t index = (worker - first) / 2;
	return index < roster.count ? adoption->receipts + index : NULL;
}
