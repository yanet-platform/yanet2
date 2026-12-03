#pragma once

#include <sched.h>

#include "l3b_guest.h"
#include "lib/dataplane/config/zone.h"
#include "worker.h"

struct l3b_dp_runtime {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[64];
	struct l3b_instance_view view;
	uint64_t incarnation;
	struct l3b_enrollment_slot *held;
};

static inline bool
l3b_runtime_attach(struct l3b_dp_runtime *r, char *expected) {
	uint64_t fields[67];
	size_t n = 0;
	char *part;
	while ((part = strsep(&expected, ",")) != NULL) {
		if (n == 67 || !(fields[n++] = l3b_guest_parse_id(part))) {
			return false;
		}
	}
	if (n < 11 || getenv(L3B_GUEST_INSTANCE_ENV)) {
		return false;
	}
	uint64_t bytes = 0;
	for (size_t i = 3; i < n; ++i) {
		if (fields[i] < 8 || fields[i] % 8 ||
		    fields[i] > INT64_MAX - bytes) {
			return false;
		}
		bytes += fields[i];
	}
	const uint8_t digest[] = L3B_DATAPLANE_LAYOUT_DIGEST;
	if (!l3b_instance_profile_make(
		    &r->profile,
		    fields[0],
		    digest,
		    (struct l3b_instance_capacity){
			    2, fields[1], n - 3, bytes, fields[2]
		    }
	    )) {
		return false;
	}
	uint64_t offset = r->profile.layout.pools.offset;
	for (size_t i = 3; i < n; ++i) {
		r->blocks[i - 3] =
			(struct l3b_layout_extent){offset, fields[i]};
		offset += fields[i];
	}
	r->incarnation =
		l3b_guest_parse_id(getenv(L3B_PARTICIPANT_INCARNATION_ENV));
	int fd = l3b_receive_backing(3);
	if (fd < 0) {
		return false;
	}
	r->view = l3b_instance_attach_profiled(fd, &r->profile, r->blocks);
	close(fd);
	struct l3b_enrollment_slot *held =
		l3b_instance_enter(&r->view, 1, 1, r->incarnation);
	if (!held) {
		return false;
	}
	l3b_enrollment_leave(held);
	LOG(INFO,
	    "l3b DP attached instance=%" PRIu64 " slot=1 incarnation=%" PRIu64,
	    fields[0],
	    r->incarnation);
	return true;
}

#include "objects/l3b/api/l3b_launch_roster.h"

// Bind every initialized worker before starting any of them, independent of
// traffic.
static inline bool
l3b_runtime_bind(struct l3b_dp_runtime *r, struct dataplane *dp) {
	const uint64_t count = dp->worker_count;
	const size_t index = 7;
	if (!count || dp->instance_count != 1 ||
	    r->blocks[index].bytes < sizeof(struct l3b_launch_roster) +
					     count * L3B_ROSTER_ROW_BYTES) {
		return false;
	}
	for (size_t i = 0; i < count; ++i) {
		struct dataplane_worker *worker = &dp->workers[i];
		if (!worker->dp_worker || worker->dp_worker->idx != i ||
		    worker->instance != &dp->instances[0]) {
			return false;
		}
	}
	struct l3b_enrollment_slot *held =
		l3b_instance_enter(&r->view, 1, 1, r->incarnation);
	if (!held) {
		return false;
	}
	const uint64_t epoch =
		__atomic_load_n(&held->held_epoch, __ATOMIC_SEQ_CST);
	bool ready = false;
	struct l3b_pool_view pool = l3b_instance_profile_attach_pool(
		r->view.layout, &r->profile, r->blocks
	);
	uint64_t token = l3b_instance_claim_location(&r->profile, 1, 0);
	struct l3b_pool_claim *claim =
		(void *)l3b_pool_claim_record(pool, token);
	if (!claim || claim->participant || claim->operation ||
	    claim->allocation.location || claim->allocation.identity ||
	    __atomic_load_n(&pool.blocks[index].claim, __ATOMIC_SEQ_CST)) {
		goto done;
	}
	uint64_t first = l3b_allocation_reserve_ids(
		&r->view.authority->identity_high_water, 2 + 2 * count
	);
	if (!first) {
		goto done;
	}
	struct l3b_instance_claim_attempt a = {
		.slot = 1,
		.block = index,
		.epoch = 1,
		.incarnation = r->incarnation,
		.operation = first + 1,
		.allocation = {r->blocks[index].offset, first}
	};
	*claim = (struct l3b_pool_claim){
		a.allocation, r->incarnation, a.operation
	};
	struct l3b_launch_roster *rows = (void *)l3b_instance_claim_block(
		&r->view, &r->profile, pool, &a
	);
	if (!rows) {
		goto done;
	}
	rows->dp_incarnation = r->incarnation;
	rows->expected_count = count;
	rows->format = L3B_ROSTER_FORMAT;
	for (size_t i = 0; i < count; i++) {
		struct dataplane_worker *w = &dp->workers[i];
		w->l3b_worker_incarnation = first + 2 + 2 * i;
		w->l3b_journal_incarnation = first + 3 + 2 * i;
		w->l3b_gate = &r->view.authority->gate;
		w->l3b_epoch = epoch;
		rows->entries[i] = (struct l3b_worker_launch){
			w->l3b_worker_incarnation, w->l3b_journal_incarnation
		};
	}
	__atomic_store_n(&rows->ready_count, count, __ATOMIC_RELEASE);
	r->held = held;
	held = NULL;
	ready = true;
	LOG(INFO,
	    "l3b DP registered worker/journal roster count=%" PRIu64
	    " allocation=%" PRIu64,
	    count,
	    first);
done:
	if (held) {
		l3b_enrollment_leave(held);
	}
	return ready;
}

// Wait for accepted peer operations before stopping config delivery.
//
// Closed admission refuses new enrollment, but a peer already inside an
// operation may still publish one final generation. Workers have already
// quiesced and acknowledge later assignments terminally; keeping assigners
// alive until every foreign slot drains lets that operation finish.
static inline void
l3b_runtime_wait_peer_drain(struct l3b_dp_runtime *r) {
	for (;;) {
		bool drained = true;
		for (size_t i = 0; i < r->view.slot_count; ++i) {
			struct l3b_enrollment_slot *slot = &r->view.slots[i];
			if (slot != r->held &&
			    __atomic_load_n(
				    &slot->held_epoch, __ATOMIC_SEQ_CST
			    ) != 0) {
				drained = false;
				break;
			}
		}
		if (drained) {
			return;
		}
		sched_yield();
	}
}

static inline void
l3b_runtime_leave(struct l3b_dp_runtime *r) {
	if (r->held == NULL) {
		return;
	}
	l3b_enrollment_leave(r->held);
	r->held = NULL;
}
