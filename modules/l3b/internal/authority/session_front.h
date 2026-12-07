#pragma once

#include "modules/l3b/dataplane/l3b_flow_key.h"
#include "modules/l3b/dataplane/l3b_instance_profile.h"
#include "modules/l3b/dataplane/l3b_launch_roster.h"

// Private record storage, not the worker index, journal or session chain root.
struct l3b_front_record {
	struct l3b_flow_key key;
	uint8_t real_addr[16], real_family, real_port_present, real_port_be[2];
	uint64_t real_incarnation, deadline, version, physical_owner;
};
struct l3b_front_storage {
	struct l3b_allocation_header allocation;
	struct l3b_allocation_ref vs;
	struct l3b_roster_ref roster;
	uint32_t slots, ceiling;
	struct l3b_front_record records[];
};

// Private preparation only. Worker rights and stripe cells have the same
// capacity, but stripe selection must not use the owning worker's index.
struct l3b_private_stripe {
	struct l3b_worker_launch admitted;
	uint64_t owner_journal, phase, serial;
	struct l3b_flow_key key;
	struct l3b_allocation_ref old_front, new_front, back;
	uint64_t old_slot, new_slot, back_slot, prior_suppression;
	uint64_t sealed_version, sealed_journal, sealed_serial;
};
_Static_assert(
	sizeof(struct l3b_private_stripe) == 184, "private stripe format"
);

static bool
front_storage(
	const struct l3b_instance_view *v,
	const struct l3b_instance_profile *p,
	const struct l3b_layout_extent *blocks,
	struct l3b_pool_view pool,
	struct l3b_instance_claim_attempt a,
	struct l3b_allocation_ref vs,
	uint32_t slots,
	uint32_t ceiling,
	bool verify,
	struct l3b_allocation_ref *ref,
	size_t index
) {
	struct l3b_roster_ref roster = {0};
	if (p->participants != 1 &&
	    !l3b_read_launch_roster(v, p, blocks, &roster)) {
		return false;
	}
	if (p->blocks <= index || p->claims_per_participant <= index ||
	    slots < 16 || slots > ceiling || ceiling > (1u << 30) ||
	    (slots & (slots - 1)) || (ceiling & (ceiling - 1))) {
		return false;
	}
	struct l3b_pool_block *block = &pool.blocks[index];
	if (block->storage.bytes < sizeof(struct l3b_front_storage) ||
	    slots > (block->storage.bytes - sizeof(struct l3b_front_storage)) /
			    sizeof(struct l3b_front_record)) {
		return false;
	}
	const size_t tail = sizeof(struct l3b_front_storage) +
			    (size_t)slots * sizeof(struct l3b_front_record);
	if (roster.count >
	    (block->storage.bytes - tail) / sizeof(struct l3b_private_stripe)) {
		return false;
	}
	uint64_t token = l3b_instance_claim_location(p, a.slot, index);
	struct l3b_pool_claim *claim =
		(void *)l3b_pool_claim_record(pool, token);
	if (!claim) {
		return false;
	}
	uint64_t current = __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST);
	if (verify) {
		if (current != token || claim->operation != a.operation ||
		    claim->participant != a.incarnation) {
			return false;
		}
		const struct l3b_front_storage *front = (void *)
			l3b_pool_claim_payload(pool, block, token, *ref);
		if (!front || front->roster.identity != roster.identity ||
		    front->roster.incarnation != roster.incarnation ||
		    front->roster.count != roster.count ||
		    front->allocation.identity != ref->identity ||
		    front->vs.identity != vs.identity ||
		    front->vs.location != vs.location ||
		    front->slots != slots || front->ceiling != ceiling) {
			return false;
		}
		const struct l3b_private_stripe *journal =
			(const void *)((const uint8_t *)front + tail);
		for (size_t i = 0; i < roster.count; i++) {
			if (journal[i].admitted.worker !=
				    roster.identity + 2 + 2 * i ||
			    journal[i].admitted.journal !=
				    roster.identity + 3 + 2 * i ||
			    __atomic_load_n(
				    &journal[i].owner_journal, __ATOMIC_ACQUIRE
			    ) ||
			    __atomic_load_n(
				    &journal[i].phase, __ATOMIC_ACQUIRE
			    ) ||
			    __atomic_load_n(
				    &journal[i].serial, __ATOMIC_ACQUIRE
			    )) {
				return false;
			}
		}
		return true;
	}
	if (current || claim->participant || claim->operation ||
	    claim->allocation.identity || claim->allocation.location) {
		return false;
	}
	uint64_t id = l3b_allocation_reserve_ids(
		&v->authority->identity_high_water, 1
	);
	if (!id) {
		return false;
	}
	a.block = a.cell = index;
	a.allocation = (struct l3b_allocation_ref){block->storage.offset, id};
	*claim = (struct l3b_pool_claim
	){a.allocation, a.incarnation, a.operation};
	struct l3b_front_storage *front =
		(void *)l3b_instance_claim_block(v, p, pool, &a);
	if (!front) {
		return false;
	}
	front->vs = vs;
	front->slots = slots;
	front->ceiling = ceiling;
	front->roster = roster;
	struct l3b_private_stripe *journal = (void *)((uint8_t *)front + tail);
	for (size_t i = 0; i < roster.count; i++) {
		journal[i].admitted = (struct l3b_worker_launch
		){roster.identity + 2 + 2 * i, roster.identity + 3 + 2 * i};
	}
	// Fresh, never-recycled backing is zero-filled. Do not touch every
	// empty record.
	*ref = a.allocation;
	return true;
}
