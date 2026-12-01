#pragma once

#include <sched.h>

#include "l3b_guest.h"
#include "objects/l3b/api/l3b_launch_roster.h"
#include "objects/l3b/api/l3b_policy_slot.h"
#include "worker.h"

struct l3b_dp_runtime {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[64];
	struct l3b_instance_view view;
	uint64_t incarnation;
	uint64_t worker_count;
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

// Refuses a roster that cannot represent every initialized worker.
static inline bool
l3b_runtime_validate_workers(
	const struct l3b_dp_runtime *r, const struct dataplane *dp
) {
	const uint64_t count = dp->worker_count;
	const size_t index = 7;
	if (!count ||
	    count > (UINT64_MAX - sizeof(struct l3b_launch_roster_v3)) /
			    (L3B_ROSTER_ROW_BYTES + sizeof(uint64_t)) ||
	    dp->instance_count != 1 ||
	    r->profile.layout.roster.bytes !=
		    (L3B_POLICY_CONTROL_GUARDS +
		     count * L3B_POLICY_GUARDS_PER_WORKER) *
			    sizeof(struct l3b_root_guard)) {
		return false;
	}
	const uint64_t launch_states_offset =
		sizeof(struct l3b_launch_roster_v3) +
		count * L3B_ROSTER_ROW_BYTES;
	const uint64_t total_bytes =
		launch_states_offset + count * sizeof(uint64_t);
	if (r->blocks[index].bytes < total_bytes) {
		return false;
	}
	for (size_t worker_index = 0; worker_index < count; ++worker_index) {
		const struct dataplane_worker *worker =
			&dp->workers[worker_index];
		if (!worker->dp_worker ||
		    worker->instance != &dp->instances[0]) {
			return false;
		}
	}
	return true;
}

// Bind every initialized worker before starting any of them, independent of
// traffic.
static inline bool
l3b_runtime_bind(struct l3b_dp_runtime *r, struct dataplane *dp) {
	if (!l3b_runtime_validate_workers(r, dp)) {
		return false;
	}
	const uint64_t count = dp->worker_count;
	const size_t index = 7;
	const uint64_t launch_states_offset =
		sizeof(struct l3b_launch_roster_v3) +
		count * L3B_ROSTER_ROW_BYTES;
	const uint64_t total_bytes =
		launch_states_offset + count * sizeof(uint64_t);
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
	struct l3b_launch_roster_v3 *rows = (void *)l3b_instance_claim_block(
		&r->view, &r->profile, pool, &a
	);
	if (!rows) {
		goto done;
	}
	rows->dp_incarnation = r->incarnation;
	rows->expected_count = count;
	rows->format = L3B_ROSTER_FORMAT_V3;
	rows->total_bytes = total_bytes;
	rows->launch_states_offset = launch_states_offset;
	rows->launch_states_count = count;
	rows->launch_closed = 0;
	struct l3b_worker_receipts *receipts = (void *)(rows->entries + count);
	uint64_t *launch_states =
		(void *)((uint8_t *)rows + launch_states_offset);
	for (size_t i = 0; i < count; i++) {
		struct dataplane_worker *w = &dp->workers[i];
		w->l3b_worker_incarnation = first + 2 + 2 * i;
		w->l3b_journal_incarnation = first + 3 + 2 * i;
		w->l3b_drain_receipt = &receipts[i].drained;
		w->l3b_launch_state = &launch_states[i];
		w->l3b_gate = &r->view.authority->gate;
		w->l3b_epoch = epoch;
		receipts[i] = (struct l3b_worker_receipts){0};
		launch_states[i] = L3B_LAUNCH_UNATTEMPTED;
		rows->entries[i] = (struct l3b_worker_launch){
			w->l3b_worker_incarnation, w->l3b_journal_incarnation
		};
	}
	dp->l3b_launch_closed = &rows->launch_closed;
	__atomic_store_n(&rows->ready_count, count, __ATOMIC_RELEASE);
	r->worker_count = count;
	r->held = held;
	held = NULL;
	ready = true;
	LOG(INFO,
	    "l3b DP registered worker/journal roster count=%" PRIu64
	    " allocation=%" PRIu64,
	    count,
	    first);
done:
	if (held != NULL) {
		l3b_enrollment_leave(held);
	}
	return ready;
}

// Closed launch rows that never became runnable are already terminal.
static inline void
l3b_runtime_drain_unstarted(struct l3b_dp_runtime *r, struct dataplane *dp) {
	if (r->worker_count != dp->worker_count ||
	    dp->l3b_launch_closed == NULL ||
	    __atomic_load_n(dp->l3b_launch_closed, __ATOMIC_ACQUIRE) == 0) {
		return;
	}
	for (uint32_t index = 0; index < dp->worker_count; ++index) {
		struct dataplane_worker *worker = &dp->workers[index];
		if (worker->l3b_launch_state == NULL) {
			return;
		}
		uint64_t state = __atomic_load_n(
			worker->l3b_launch_state, __ATOMIC_ACQUIRE
		);
		if (state == L3B_LAUNCH_STARTED && worker->thread_started) {
			return;
		}
	}
	for (uint32_t index = 0; index < dp->worker_count; ++index) {
		struct dataplane_worker *worker = &dp->workers[index];
		uint64_t state = __atomic_load_n(
			worker->l3b_launch_state, __ATOMIC_ACQUIRE
		);
		if ((state == L3B_LAUNCH_UNATTEMPTED ||
		     state == L3B_LAUNCH_NEVER_STARTED) &&
		    worker->l3b_drain_receipt != NULL) {
			__atomic_store_n(
				worker->l3b_drain_receipt,
				worker->l3b_worker_incarnation,
				__ATOMIC_RELEASE
			);
		}
	}
}

// Keep config delivery alive while accepted peer operations finish.
//
// Admission is closed and workers have joined. A peer may still publish a
// generation that needs to be assigned before the peer can release its slot.
static inline void
l3b_runtime_wait_peer_drain(struct l3b_dp_runtime *runtime) {
	for (size_t index = 0; index < runtime->view.slot_count; ++index) {
		const struct l3b_enrollment_slot *slot =
			&runtime->view.slots[index];
		if (slot == runtime->held) {
			continue;
		}
		while (__atomic_load_n(&slot->held_epoch, __ATOMIC_SEQ_CST) !=
		       0) {
			sched_yield();
		}
	}
}

static inline void
l3b_runtime_leave(struct l3b_dp_runtime *runtime) {
	if (runtime->held == NULL) {
		return;
	}
	l3b_enrollment_leave(runtime->held);
	runtime->held = NULL;
}

static inline bool
l3b_runtime_prepare_policy_slot(
	struct l3b_dp_runtime *runtime,
	uint64_t worker_index,
	const char *name,
	struct l3b_policy_read_slot *slot
) {
	memset(slot, 0, sizeof(*slot));
	if (runtime == NULL || runtime->view.layout == NULL ||
	    worker_index >= runtime->worker_count || name == NULL ||
	    strnlen(name, L3B_NAME_MAX + 1) > L3B_NAME_MAX) {
		return false;
	}
	struct l3b_pool_view pool = l3b_instance_profile_attach_pool(
		runtime->view.layout, &runtime->profile, runtime->blocks
	);
	if (pool.blocks == NULL) {
		return false;
	}
	uint64_t guard_index = L3B_POLICY_CONTROL_GUARDS +
			       worker_index * L3B_POLICY_GUARDS_PER_WORKER;
	struct l3b_root_guard *guards = l3b_layout_resolve(
		runtime->view.layout,
		L3B_LAYOUT_ROSTER,
		runtime->profile.layout.roster.offset +
			guard_index * sizeof(*guards),
		L3B_POLICY_GUARDS_PER_WORKER * sizeof(*guards),
		_Alignof(struct l3b_root_guard)
	);
	if (guards == NULL) {
		return false;
	}
	for (size_t index = 0; index < L3B_POLICY_GUARDS_PER_WORKER; ++index) {
		if (__atomic_load_n(
			    &guards[index].location, __ATOMIC_SEQ_CST
		    )) {
			return false;
		}
	}
	struct l3b_roster_ref roster;
	if (!l3b_read_launch_roster(
		    &runtime->view, &runtime->profile, runtime->blocks, &roster
	    ) ||
	    worker_index >= roster.count) {
		return false;
	}
	struct l3b_catalogue_read root = l3b_catalogue_acquire_once(
		pool, &runtime->view.authority->catalogue, guards
	);
	if (root.result != L3B_ROOT_ACQUIRED) {
		return false;
	}
	struct l3b_allocation_ref vs = {0};
	const struct l3b_pool_block *root_block =
		l3b_pool_find_block(pool, root.ref.location);
	bool complete = root_block != NULL;
	if (complete) {
		for (size_t row = 0; row < root.catalogue->count; ++row) {
			const struct l3b_catalogue_entry *entry =
				l3b_catalogue_entry_at(root.catalogue, row);
			if (entry == NULL) {
				complete = false;
				break;
			}
			if (entry->kind != L3B_CATALOGUE_VIRTUAL_SERVICE) {
				continue;
			}
			const struct l3b_pool_block *handle_block =
				l3b_pool_find_block(
					pool, entry->handle.location
				);
			if (handle_block == NULL) {
				complete = false;
				break;
			}
			const struct l3b_handle *handle =
				l3b_catalogue_acquire_handle(
					pool,
					guards,
					root.ref,
					root_block - pool.blocks,
					row,
					guards + 1,
					handle_block - pool.blocks
				);
			if (handle == NULL) {
				complete = false;
				break;
			}
			bool matches = strcmp(handle->name.bytes, name) == 0;
			l3b_root_guard_release(guards + 1);
			if (matches) {
				vs = entry->handle;
				break;
			}
		}
	}
	l3b_root_guard_release(guards);
	if (!complete) {
		return false;
	}
	if (vs.location == 0 || vs.identity == 0) {
		slot->state = L3B_POLICY_SLOT_ABSENT;
		return true;
	}
	slot->pool = pool;
	slot->vs = vs;
	slot->worker = roster.identity + 2 + 2 * worker_index;
	slot->adoption_receipt = l3b_adoption_receipt(
		&runtime->view,
		&runtime->profile,
		runtime->blocks,
		vs,
		slot->worker
	);
	if (slot->adoption_receipt == NULL) {
		memset(slot, 0, sizeof(*slot));
		return false;
	}
	for (size_t index = 0; index < L3B_POLICY_GUARDS_PER_WORKER; ++index) {
		slot->guards[index] = guards + index;
	}
	slot->state = L3B_POLICY_SLOT_BOUND;
	return true;
}
