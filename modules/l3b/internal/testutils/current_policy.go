package testutils

/*
#cgo CFLAGS: -I../../../../
#include "modules/l3b/internal/authority/policy_reader.h"

struct current_policy_fixture {
	struct l3b_layout_header layout;
	struct l3b_root catalogue;
	struct l3b_pool_block blocks[11];
	struct l3b_pool_claim claims[11];
	struct l3b_root_guard guards[11];
	uint64_t payload[11][64];
};

// One catalogue, two handles, a held VS descriptor, and two Service/policy pairs.
static int current_policy_check(unsigned fault) {
	struct current_policy_fixture f = {0};
	const uint64_t roster = offsetof(struct current_policy_fixture, guards);
	const uint64_t pools = offsetof(struct current_policy_fixture, payload);
	const struct l3b_layout_spec spec = {
		.instance = 1, .digest = {1},
		.authority = {sizeof(f.layout), roster - sizeof(f.layout)},
		.roster = {roster, sizeof(f.guards)},
		.pools = {pools, sizeof(f.payload)},
	};
	struct l3b_layout_header *layout = l3b_layout_begin(&f, sizeof(f), &spec);
	if (!layout) return 1;
	struct l3b_layout_extent geometry[11];
	struct l3b_allocation_ref refs[11];
	const uint64_t claims = offsetof(struct current_policy_fixture, claims);
	for (size_t i = 0; i < 11; ++i) {
		geometry[i] = (struct l3b_layout_extent){pools + i*sizeof(f.payload[0]), sizeof(f.payload[0])};
		f.blocks[i].storage = geometry[i];
		refs[i] = (struct l3b_allocation_ref){geometry[i].offset, 100+i};
		f.claims[i] = (struct l3b_pool_claim){refs[i], 1, 10+i};
	}
	if (!l3b_layout_publish_ready(layout)) return 2;
	const struct l3b_pool_view pool = l3b_pool_attach(layout,
		offsetof(struct current_policy_fixture, blocks), geometry, 11,
		(struct l3b_layout_extent){claims, sizeof(f.claims)});
	if (!pool.blocks) return 3;
	for (size_t i = 0; i < 11; ++i) {
		if (!l3b_pool_claim_block(pool, i, claims+i*sizeof(f.claims[0]), refs[i])) return 4;
	}
	struct l3b_catalogue *catalogue = (void*)f.payload[0];
	catalogue->descriptor.operation = 10;
	catalogue->tag = L3B_CATALOGUE_TAG; catalogue->count = 2;
	catalogue->entries[0] = (struct l3b_catalogue_entry){refs[1], 1, L3B_CATALOGUE_SERVICE, 0};
	catalogue->entries[1] = (struct l3b_catalogue_entry){refs[2], 0, L3B_CATALOGUE_VIRTUAL_SERVICE, 0};
	struct l3b_handle *service = (void*)f.payload[1], *vs = (void*)f.payload[2];
	service->tag = vs->tag = L3B_HANDLE_TAG;
	service->kind = L3B_CATALOGUE_SERVICE; vs->kind = L3B_CATALOGUE_VIRTUAL_SERVICE;
	vs->parent = refs[1];
	struct prepared_vs_descriptor *vsd = (void*)f.payload[3];
	vsd->base.header.operation = 13; vsd->base.handle = refs[2];
	vsd->base.kind = vs->kind; vsd->base.tag = L3B_HANDLE_DESCRIPTOR_TAG;
	vsd->candidate_token = refs[3].identity; vsd->policy = refs[5];
	vsd->counters = refs[9];
	for (size_t i = 4; i <= 6; i += 2) {
		struct prepared_service_descriptor *sd = (void*)f.payload[i];
		sd->base.header.operation = 10+i; sd->base.handle = refs[1];
		sd->base.kind = service->kind; sd->base.tag = L3B_HANDLE_DESCRIPTOR_TAG;
		struct policy_record *policy = (void*)f.payload[i+1];
		const uint8_t empty[] = {0,1,'s',0,1,'k',0,1,'r',1,0};
		policy->tag = 0x50544c31; policy->bytes = sizeof(empty);
		memcpy(policy->data, empty, sizeof(empty));
		if (!compile_empty_policy(policy, geometry[i+1].bytes, refs[i+1], &sd->program)) return 5;
	}
	if (!l3b_root_publish(&service->descriptor, 0, refs[4].location) ||
	    !l3b_root_publish(&vs->descriptor, 0, refs[3].location) ||
	    !l3b_root_publish(&f.catalogue, 0, refs[0].location)) return 6;
	struct l3b_catalogue_read root = l3b_catalogue_acquire_once(pool, &f.catalogue, f.guards+1);
	if (root.result != L3B_ROOT_ACQUIRED || !l3b_catalogue_acquire_handle(
	    pool, f.guards+1, root.ref, 0, 1, f.guards, 2)) return 7;
	l3b_root_guard_release(f.guards+1);
	struct l3b_root_guard *guards[] = {
		f.guards+1, f.guards+2, f.guards+3, f.guards+4, f.guards+5};
	struct prepared_service_descriptor *current = (void*)f.payload[4];
	if (fault == 1) guards[3] = guards[2];
	if (fault == 2) guards[1] = f.guards;
	if (fault == 3) f.guards[4].location = refs[7].location;
	if (fault == 4) current->program.binding.identity++;
	if (fault == 5) current->program.counter_words_per_worker++;
	if (fault == 6) {
		current->program = (struct empty_policy_program){0};
		vsd->policy = (struct l3b_allocation_ref){0};
	}
	if (fault == 7) current->program.binding = (struct l3b_allocation_ref){0};
	if (fault == 8) f.blocks[4].storage.bytes = sizeof(struct l3b_handle_descriptor);
	if (fault == 9) vs->parent.identity++;
	struct current_policy_fixture before = f;
	struct l3b_current_policy_read read = l3b_current_policy_acquire(pool, f.guards, refs[2], guards);
	if (fault && fault != 6) {
		if (read.policy.state != L3B_POLICY_UNKNOWN || read.policy.record || read.policy.pin ||
		    read.vs_descriptor_pin || read.service_pin || read.service_descriptor_pin ||
		    memcmp(&before, &f, sizeof(f))) return 9;
		return 0;
	}
	if (read.vs_descriptor_pin != guards[0] || read.service_pin != guards[1] ||
	    read.service_descriptor_pin != guards[2] || read.vs != vsd ||
	    f.guards[1].location != refs[3].location || f.guards[2].location != refs[1].location ||
	    f.guards[3].location != refs[4].location) return 10;
	if (fault == 6) {
		if (read.policy.state != L3B_POLICY_ABSENT || read.policy.record || read.policy.pin) return 11;
	} else {
		if (read.policy.state != L3B_POLICY_PRESENT || read.policy.record != (void*)f.payload[5] ||
		    read.policy.pin != guards[3] || f.guards[4].location != refs[5].location) return 12;
		struct prepared_vs_descriptor *next_vsd = (void*)f.payload[8];
		*next_vsd = *vsd;
		next_vsd->base.header.allocation.identity = refs[8].identity;
		next_vsd->base.header.operation = 18;
		next_vsd->candidate_token = refs[8].identity;
		next_vsd->policy = refs[7];
		if (!l3b_root_publish(&service->descriptor, refs[4].location, refs[6].location) ||
		    !l3b_root_publish(&vs->descriptor, refs[3].location, refs[8].location)) return 13;
		next_vsd->counters = refs[10];
		struct l3b_root_guard *next_guards[] = {
			f.guards+6, f.guards+7, f.guards+8, f.guards+9, f.guards+10};
		struct l3b_current_policy_read next = l3b_current_policy_acquire(pool, f.guards, refs[2], next_guards);
		if (next.policy.state != L3B_POLICY_PRESENT || next.policy.record != (void*)f.payload[7]) return 14;
		if (read.policy.record != (void*)f.payload[5]) return 20;
		if (f.guards[1].location != refs[3].location) return 21;
		if (vsd->policy.identity != refs[5].identity) return 22;
		before = f;
		if (l3b_pool_release_retired(pool, 4, claims+4*sizeof(f.claims[0]), refs[4]) ||
		    memcmp(&before, &f, sizeof(f))) {
			return 18;
		}
		if (read.program.binding.location != refs[5].location ||
		    read.program.binding.identity != refs[5].identity ||
		    next.program.binding.location != refs[7].location ||
		    next.program.binding.identity != refs[7].identity ||
		    memcmp(&read.program, &current->program, sizeof(read.program))) {
			return 19;
		}
		if (l3b_pool_release_retired(pool, 5, claims+5*sizeof(f.claims[0]), refs[5]) ||
		    memcmp(&before, &f, sizeof(f))) return 15;
		l3b_current_policy_release(&next);
		if (f.guards[6].location || f.guards[7].location || f.guards[8].location ||
		    f.guards[9].location || f.guards[10].location) return 16;
	}
	l3b_current_policy_release(&read);
	if (read.policy.state != L3B_POLICY_UNKNOWN || read.policy.record || read.policy.pin ||
	    read.vs_descriptor_pin || read.service_pin || read.service_descriptor_pin ||
	    f.guards[1].location || f.guards[2].location || f.guards[3].location ||
	    f.guards[4].location || f.guards[5].location ||
	    f.guards[0].location != refs[2].location) return 17;
	l3b_root_guard_release(f.guards);
	return 0;
}
*/
import "C"

// CurrentPolicyFailure returns the failed checkpoint for a retained-reader case.
func CurrentPolicyFailure(fault uint32) int {
	return int(C.current_policy_check(C.uint(fault)))
}
