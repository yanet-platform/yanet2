#pragma once

#include "l3b_enrollment.h"
#include "l3b_instance.h"
#include "l3b_intent.h"
#include "l3b_name.h"

#define L3B_CATALOGUE_TAG UINT32_C(0x4c334243)
#define L3B_CATALOGUE_SERVICE 1u
#define L3B_CATALOGUE_VIRTUAL_SERVICE 2u
#define L3B_CATALOGUE_MODULE_CONFIG 3u
#define L3B_HANDLE_TAG UINT32_C(0x4c334248)
#define L3B_HANDLE_DESCRIPTOR_TAG UINT32_C(0x4c334244)

/* The allocation identity is also the incarnation of this stable handle. */
struct l3b_handle {
	struct l3b_allocation_header allocation;
	struct l3b_allocation_ref parent;
	struct l3b_root descriptor;
	struct l3b_domain_gate gate;
	struct l3b_name name;
	uint32_t tag;
	uint32_t kind;
};

_Static_assert(
	offsetof(struct l3b_handle, allocation) == 0,
	"l3b handle identity prefix"
);
_Static_assert(sizeof(struct l3b_handle) == 304, "l3b handle header size");

struct l3b_catalogue_entry {
	struct l3b_allocation_ref handle;
	uint64_t member_revision;
	uint32_t kind;
	uint32_t reserved;
};

struct l3b_catalogue {
	struct l3b_descriptor_header descriptor;
	uint32_t tag;
	uint32_t count;
	struct l3b_catalogue_entry entries[];
};

_Static_assert(
	sizeof(struct l3b_catalogue_entry) == 32, "l3b catalogue entry size"
);
_Static_assert(
	offsetof(struct l3b_catalogue, descriptor) == 0,
	"l3b catalogue descriptor prefix"
);
_Static_assert(
	offsetof(struct l3b_catalogue, entries) == 40,
	"l3b catalogue entry offset"
);

/* A guarded root never exposes rows beyond its checked allocation block. */
static inline const struct l3b_catalogue *
l3b_catalogue_resolve_guarded(
	const struct l3b_layout_header *layout,
	const struct l3b_root_guard *guard,
	struct l3b_allocation_ref ref,
	struct l3b_layout_extent block
) {
	const struct l3b_catalogue *catalogue = l3b_allocation_resolve_guarded(
		layout,
		guard,
		ref,
		block,
		sizeof(*catalogue),
		_Alignof(struct l3b_catalogue)
	);
	if (catalogue == NULL || catalogue->tag != L3B_CATALOGUE_TAG ||
	    catalogue->count > (block.bytes - sizeof(*catalogue)) /
				       sizeof(struct l3b_catalogue_entry)) {
		return NULL;
	}
	return catalogue;
}

struct l3b_catalogue_read {
	enum l3b_root_acquire_result result;
	const struct l3b_catalogue *catalogue;
	struct l3b_allocation_ref ref;
};

/* A catalogue reader retains its guard until it finishes using the rows. */
static inline struct l3b_catalogue_read
l3b_catalogue_acquire_once(
	struct l3b_pool_view pool,
	const struct l3b_root *root,
	struct l3b_root_guard *guard
) {
	const struct l3b_descriptor_read read =
		l3b_descriptor_acquire_once(pool, root, guard);
	if (read.result != L3B_ROOT_ACQUIRED) {
		return (struct l3b_catalogue_read){.result = read.result};
	}
	const struct l3b_catalogue *catalogue = l3b_catalogue_resolve_guarded(
		pool.layout, guard, read.ref, read.block->storage
	);
	if (catalogue != NULL) {
		return (struct l3b_catalogue_read
		){L3B_ROOT_ACQUIRED, catalogue, read.ref};
	}
	l3b_root_guard_release(guard);
	return (struct l3b_catalogue_read){.result = L3B_ROOT_UNAVAILABLE};
}

struct l3b_handle_descriptor {
	struct l3b_descriptor_header header;
	struct l3b_allocation_ref handle;
	uint32_t kind;
	uint32_t tag;
};

_Static_assert(
	offsetof(struct l3b_handle_descriptor, header) == 0,
	"l3b handle descriptor prefix"
);
_Static_assert(
	sizeof(struct l3b_handle_descriptor) == 56, "l3b handle descriptor size"
);

/* A replaceable descriptor belongs to the exact guarded handle and kind. */
static inline struct l3b_descriptor_read
l3b_handle_acquire_descriptor(
	struct l3b_pool_view pool,
	const struct l3b_root_guard *handle_guard,
	struct l3b_allocation_ref ref,
	struct l3b_root_guard *descriptor_guard
) {
	const struct l3b_pool_block *block =
		l3b_pool_find_block(pool, ref.location);
	const struct l3b_handle *handle =
		block == NULL ? NULL
			      : l3b_allocation_resolve_guarded(
					pool.layout,
					handle_guard,
					ref,
					block->storage,
					sizeof(*handle),
					_Alignof(struct l3b_handle)
				);
	if (handle == NULL || handle->tag != L3B_HANDLE_TAG ||
	    (handle->kind != L3B_CATALOGUE_SERVICE &&
	     handle->kind != L3B_CATALOGUE_VIRTUAL_SERVICE)) {
		return (struct l3b_descriptor_read
		){.result = L3B_ROOT_UNAVAILABLE};
	}
	const struct l3b_descriptor_read read = l3b_descriptor_acquire_once(
		pool, &handle->descriptor, descriptor_guard
	);
	if (read.result != L3B_ROOT_ACQUIRED) {
		return read;
	}
	if (read.block->storage.bytes >= sizeof(struct l3b_handle_descriptor)) {
		const struct l3b_handle_descriptor *descriptor =
			(const void *)read.header;
		if (descriptor->kind == handle->kind &&
		    descriptor->tag == L3B_HANDLE_DESCRIPTOR_TAG &&
		    descriptor->handle.location == ref.location &&
		    descriptor->handle.identity == ref.identity) {
			return read;
		}
	}
	l3b_root_guard_release(descriptor_guard);
	return (struct l3b_descriptor_read){.result = L3B_ROOT_UNAVAILABLE};
}

/* A catalogue row supplies a structural reference, not a handle pointer. */
static inline const struct l3b_catalogue_entry *
l3b_catalogue_entry_at(const struct l3b_catalogue *catalogue, size_t index) {
	if (catalogue == NULL || index >= catalogue->count) {
		return NULL;
	}
	const struct l3b_catalogue_entry *entry = &catalogue->entries[index];
	if (entry->handle.location == 0 || entry->handle.identity == 0 ||
	    entry->reserved != 0) {
		return NULL;
	}
	if (entry->kind == L3B_CATALOGUE_SERVICE) {
		return entry->member_revision != 0 ? entry : NULL;
	}
	return entry->kind == L3B_CATALOGUE_VIRTUAL_SERVICE &&
			       entry->member_revision == 0
		       ? entry
		       : NULL;
}

/* Acquire a handle without a new root lookup while its structural right holds.
 *
 * The caller owns the destination guard and keeps the source right through
 * acquisition. That right pins both the typed allocation and its claim cell.
 */
static inline const struct l3b_handle *
l3b_handle_acquire_referenced(
	struct l3b_pool_view pool,
	struct l3b_root_guard *guard,
	size_t index,
	struct l3b_allocation_ref ref,
	uint32_t kind
) {
	if (pool.blocks == NULL || index >= pool.count || ref.location == 0 ||
	    ref.identity == 0 ||
	    pool.blocks[index].storage.offset != ref.location ||
	    !l3b_layout_has_guard(pool.layout, guard) ||
	    __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) != 0) {
		return NULL;
	}
	__atomic_store_n(&guard->location, ref.location, __ATOMIC_SEQ_CST);
	const struct l3b_handle *handle = l3b_allocation_resolve_guarded(
		pool.layout,
		guard,
		ref,
		pool.blocks[index].storage,
		sizeof(*handle),
		_Alignof(struct l3b_handle)
	);
	if (handle != NULL && handle->tag == L3B_HANDLE_TAG &&
	    handle->kind == kind &&
	    l3b_intent_claim_matches(pool, index, ref, 0)) {
		const bool no_parent = handle->parent.location == 0 &&
				       handle->parent.identity == 0;
		const bool has_parent = handle->parent.location != 0 &&
					handle->parent.identity != 0 &&
					handle->parent.location != ref.location;
		if ((kind == L3B_CATALOGUE_SERVICE && no_parent) ||
		    (kind == L3B_CATALOGUE_VIRTUAL_SERVICE && has_parent)) {
			return handle;
		}
	}
	l3b_root_guard_release(guard);
	return NULL;
}

/* Keep the catalogue guard held until the handle's own guard is installed. */
static inline const struct l3b_handle *
l3b_catalogue_acquire_handle(
	struct l3b_pool_view pool,
	const struct l3b_root_guard *catalogue_guard,
	struct l3b_allocation_ref catalogue,
	size_t catalogue_block,
	size_t row,
	struct l3b_root_guard *handle_guard,
	size_t handle_block
) {
	if (pool.blocks == NULL || catalogue_block >= pool.count) {
		return NULL;
	}
	const struct l3b_catalogue_entry *entry = l3b_catalogue_entry_at(
		l3b_catalogue_resolve_guarded(
			pool.layout,
			catalogue_guard,
			catalogue,
			pool.blocks[catalogue_block].storage
		),
		row
	);
	return entry != NULL ? l3b_handle_acquire_referenced(
				       pool,
				       handle_guard,
				       handle_block,
				       entry->handle,
				       entry->kind
			       )
			     : NULL;
}

/* Keep the virtual service guarded through its immutable parent reference. */
static inline const struct l3b_handle *
l3b_handle_acquire_parent(
	struct l3b_pool_view pool,
	const struct l3b_root_guard *child_guard,
	struct l3b_allocation_ref child_ref,
	size_t child_block,
	struct l3b_root_guard *parent_guard,
	size_t parent_block
) {
	if (pool.blocks == NULL || child_block >= pool.count) {
		return NULL;
	}
	const struct l3b_handle *child = l3b_allocation_resolve_guarded(
		pool.layout,
		child_guard,
		child_ref,
		pool.blocks[child_block].storage,
		sizeof(*child),
		_Alignof(struct l3b_handle)
	);
	if (child == NULL || child->tag != L3B_HANDLE_TAG ||
	    child->kind != L3B_CATALOGUE_VIRTUAL_SERVICE) {
		return NULL;
	}
	return l3b_handle_acquire_referenced(
		pool,
		parent_guard,
		parent_block,
		child->parent,
		L3B_CATALOGUE_SERVICE
	);
}

struct l3b_catalogue_first_pair {
	size_t slot;
	uint64_t epoch;
	uint64_t owner;
	struct l3b_root_intent intent;
	uint64_t catalogue_token;
	struct l3b_allocation_ref service;
	uint64_t member_revision;
	struct l3b_allocation_ref vs;
};

/* Verify the initial descriptor while the caller pins its dependencies. */
static inline bool
l3b_catalogue_prepared_handle_complete(
	struct l3b_pool_view pool,
	struct l3b_root_guard *handle_guard,
	struct l3b_root_guard *descriptor_guard,
	struct l3b_allocation_ref ref,
	struct l3b_allocation_ref parent,
	uint32_t kind,
	uint64_t owner,
	uint64_t operation,
	struct l3b_allocation_ref *descriptor_ref
) {
	const struct l3b_pool_block *block =
		l3b_pool_find_block(pool, ref.location);
	if (block == NULL) {
		return false;
	}
	const struct l3b_handle *handle = l3b_handle_acquire_referenced(
		pool, handle_guard, (size_t)(block - pool.blocks), ref, kind
	);
	if (handle == NULL) {
		return false;
	}
	const struct l3b_pool_claim *claim = l3b_pool_claim_record(
		pool, __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST)
	);
	bool complete = false;
	if (claim != NULL && claim->participant == owner &&
	    claim->operation == operation &&
	    handle->parent.location == parent.location &&
	    handle->parent.identity == parent.identity) {
		const struct l3b_descriptor_read descriptor =
			l3b_handle_acquire_descriptor(
				pool, handle_guard, ref, descriptor_guard
			);
		if (descriptor.result == L3B_ROOT_ACQUIRED) {
			const struct l3b_pool_claim *descriptor_claim =
				l3b_pool_claim_record(
					pool,
					__atomic_load_n(
						&descriptor.block->claim,
						__ATOMIC_SEQ_CST
					)
				);
			complete =
				descriptor_claim != NULL &&
				descriptor_claim->participant == owner &&
				descriptor.header->operation == operation &&
				descriptor.header->predecessor.location == 0 &&
				descriptor.header->predecessor.identity == 0;
			if (complete && descriptor_ref != NULL) {
				*descriptor_ref = descriptor.ref;
			}
			l3b_root_guard_release(descriptor_guard);
		}
	}
	l3b_root_guard_release(handle_guard);
	return complete;
}

static inline bool
l3b_catalogue_initial_pair_matches(
	struct l3b_pool_view pool,
	struct l3b_root_guard *const guards[static 2],
	struct l3b_allocation_ref service,
	struct l3b_allocation_ref vs,
	uint64_t owner,
	uint64_t operation,
	struct l3b_allocation_ref *descriptors
) {
	return l3b_catalogue_prepared_handle_complete(
		       pool,
		       guards[0],
		       guards[1],
		       service,
		       (struct l3b_allocation_ref){0},
		       L3B_CATALOGUE_SERVICE,
		       owner,
		       operation,
		       descriptors
	       ) &&
	       l3b_catalogue_prepared_handle_complete(
		       pool,
		       guards[0],
		       guards[1],
		       vs,
		       service,
		       L3B_CATALOGUE_VIRTUAL_SERVICE,
		       owner,
		       operation,
		       descriptors == NULL ? NULL : descriptors + 1
	       );
}

/* Stage one prepared Service and its VS from a protected empty catalogue.
 *
 * The sole preparing caller retains all claims and reserves other
 * dependencies before entry. With publish set, success is the acceptance
 * CAS; with publish clear the pair is only staged and publication remains
 * a later step. Neither settlement nor release happens here.
 */
static inline bool
l3b_catalogue_stage_first_pair(
	const struct l3b_instance_view *view,
	struct l3b_pool_view pool,
	const struct l3b_catalogue_first_pair *write,
	struct l3b_root_guard *const guards[static 4],
	bool publish
) {
	if (view == NULL || write == NULL || pool.layout != view->layout ||
	    write->member_revision == 0 ||
	    write->intent.candidate.location ==
		    write->intent.predecessor.location ||
	    write->intent.candidate.identity ==
		    write->intent.predecessor.identity ||
	    write->intent.operation == 0 ||
	    !l3b_catalogue_mutation_enrolled(
		    view, write->slot, write->epoch, write->owner
	    )) {
		return false;
	}
	struct l3b_instance_authority *authority = view->authority;
	struct l3b_catalogue_mutation *mutation = &authority->mutation;
	if (__atomic_load_n(&mutation->owner, __ATOMIC_SEQ_CST) !=
		    write->owner ||
	    __atomic_load_n(&mutation->intent.operation, __ATOMIC_SEQ_CST) !=
		    write->intent.operation ||
	    mutation->epoch != write->epoch ||
	    __atomic_load_n(&mutation->phase, __ATOMIC_SEQ_CST) !=
		    L3B_CATALOGUE_PREPARING) {
		return false;
	}
	const struct l3b_allocation_ref candidate = write->intent.candidate;
	const struct l3b_pool_block *block =
		l3b_pool_find_block(pool, candidate.location);
	if (block == NULL ||
	    block->storage.bytes < sizeof(struct l3b_catalogue
				   ) + 2 * sizeof(struct l3b_catalogue_entry) ||
	    write->catalogue_token == 0 ||
	    __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST) !=
		    write->catalogue_token) {
		return false;
	}
	const struct l3b_pool_claim *claim =
		l3b_pool_claim_record(pool, write->catalogue_token);
	if (claim == NULL || claim->participant != write->owner ||
	    claim->operation != write->intent.operation) {
		return false;
	}
	struct l3b_catalogue *catalogue = (void *)l3b_pool_claim_payload(
		pool, block, write->catalogue_token, candidate
	);
	if (catalogue == NULL ||
	    catalogue->descriptor.allocation.identity != candidate.identity) {
		return false;
	}
	const struct l3b_catalogue_read predecessor =
		l3b_catalogue_acquire_once(
			pool, &authority->catalogue, guards[0]
		);
	if (predecessor.result != L3B_ROOT_ACQUIRED) {
		return false;
	}
	bool accepted = false;
	if (predecessor.catalogue->count != 0 ||
	    predecessor.ref.location != write->intent.predecessor.location ||
	    predecessor.ref.identity != write->intent.predecessor.identity) {
		goto release_predecessor;
	}
	if (!l3b_catalogue_initial_pair_matches(
		    pool,
		    guards + 1,
		    write->service,
		    write->vs,
		    write->owner,
		    write->intent.operation,
		    NULL
	    )) {
		goto release_predecessor;
	}
	catalogue->descriptor.predecessor = predecessor.ref;
	catalogue->descriptor.operation = write->intent.operation;
	catalogue->tag = L3B_CATALOGUE_TAG;
	catalogue->count = 2;
	catalogue->entries[0] = (struct l3b_catalogue_entry){
		.handle = write->service,
		.member_revision = write->member_revision,
		.kind = L3B_CATALOGUE_SERVICE,
	};
	catalogue->entries[1] = (struct l3b_catalogue_entry){
		.handle = write->vs,
		.kind = L3B_CATALOGUE_VIRTUAL_SERVICE,
	};
	accepted = l3b_catalogue_mutation_seal(
			   view,
			   write->slot,
			   write->epoch,
			   write->owner,
			   &write->intent
		   ) &&
		   __atomic_load_n(&mutation->phase, __ATOMIC_SEQ_CST) ==
			   L3B_CATALOGUE_READY &&
		   l3b_catalogue_mutation_enrolled(
			   view, write->slot, write->epoch, write->owner
		   ) &&
		   (!publish || l3b_root_intent_try_publish(
					pool,
					&authority->catalogue,
					guards[3],
					&mutation->intent,
					write->owner,
					write->catalogue_token
				));
release_predecessor:
	l3b_root_guard_release(guards[0]);
	return accepted;
}

static inline bool
l3b_catalogue_publish_first_pair(
	const struct l3b_instance_view *view,
	struct l3b_pool_view pool,
	const struct l3b_catalogue_first_pair *write,
	struct l3b_root_guard *const guards[static 4]
) {
	return l3b_catalogue_stage_first_pair(view, pool, write, guards, true);
}

static inline bool
l3b_catalogue_is_drained(
	const struct l3b_instance_view *view,
	uint64_t epoch,
	struct l3b_pool_view pool,
	struct l3b_root_guard *guard
) {
	return view != NULL && view->layout != NULL &&
	       pool.layout == view->layout &&
	       l3b_layout_has_guard(view->layout, guard) &&
	       __atomic_load_n(&view->layout->phase, __ATOMIC_SEQ_CST) ==
		       L3B_LAYOUT_CLOSED &&
	       l3b_gate_drained(
		       &view->authority->gate,
		       epoch,
		       view->slots,
		       view->slot_count
	       );
}

/* Classify without releasing either claim or allowing a new mutation.
 *
 * The same instance owner serializes this read with close and reopen.
 */
static inline enum l3b_intent_result
l3b_catalogue_classify_closed(
	const struct l3b_instance_view *view,
	uint64_t epoch,
	struct l3b_pool_view pool,
	struct l3b_root_guard *guard
) {
	if (!l3b_catalogue_is_drained(view, epoch, pool, guard)) {
		return L3B_INTENT_UNAVAILABLE;
	}
	const struct l3b_catalogue_mutation *mutation =
		&view->authority->mutation;
	if (__atomic_load_n(&mutation->phase, __ATOMIC_SEQ_CST) !=
		    L3B_CATALOGUE_READY ||
	    mutation->epoch != epoch) {
		return L3B_INTENT_UNAVAILABLE;
	}
	const uint64_t owner =
		__atomic_load_n(&mutation->owner, __ATOMIC_SEQ_CST);
	const struct l3b_root_intent *intent = &mutation->intent;
	const struct l3b_pool_block *predecessor =
		l3b_pool_find_block(pool, intent->predecessor.location);
	const struct l3b_pool_block *candidate =
		l3b_pool_find_block(pool, intent->candidate.location);
	if (predecessor == NULL || candidate == NULL || owner == 0) {
		return L3B_INTENT_UNAVAILABLE;
	}
	size_t matches = 0;
	for (size_t i = 0; i < view->slot_count; ++i) {
		matches += __atomic_load_n(
				   &view->slots[i].incarnation, __ATOMIC_SEQ_CST
			   ) == owner;
	}
	if (matches != 1) {
		return L3B_INTENT_UNAVAILABLE;
	}
	const struct l3b_pool_claim *claim = l3b_pool_claim_record(
		pool, __atomic_load_n(&candidate->claim, __ATOMIC_SEQ_CST)
	);
	if (claim == NULL || claim->participant != owner) {
		return L3B_INTENT_UNAVAILABLE;
	}
	const enum l3b_intent_result result = l3b_root_intent_classify(
		pool,
		&view->authority->catalogue,
		guard,
		intent,
		(size_t)(predecessor - pool.blocks),
		(size_t)(candidate - pool.blocks)
	);
	if (result == L3B_INTENT_UNAVAILABLE) {
		return result;
	}
	const struct l3b_catalogue_read read = l3b_catalogue_acquire_once(
		pool, &view->authority->catalogue, guard
	);
	if (read.result != L3B_ROOT_ACQUIRED) {
		return L3B_INTENT_UNAVAILABLE;
	}
	l3b_root_guard_release(guard);
	return result;
}

static inline struct l3b_layout_extent
l3b_catalogue_owner_cells(
	const struct l3b_instance_view *view,
	struct l3b_pool_view pool,
	uint64_t owner
) {
	const struct l3b_layout_extent none = {0};
	if (owner == 0 || view->slot_count == 0) {
		return none;
	}
	size_t owner_slot = view->slot_count;
	for (size_t i = 0; i < view->slot_count; ++i) {
		if (__atomic_load_n(
			    &view->slots[i].incarnation, __ATOMIC_SEQ_CST
		    ) == owner) {
			if (owner_slot != view->slot_count) {
				return none;
			}
			owner_slot = i;
		}
	}
	const uint64_t bytes = pool.claim_cells.bytes / view->slot_count;
	if (owner_slot == view->slot_count || bytes == 0 ||
	    pool.claim_cells.bytes % view->slot_count != 0 ||
	    bytes % sizeof(struct l3b_pool_claim) != 0) {
		return none;
	}
	return (struct l3b_layout_extent
	){pool.claim_cells.offset + owner_slot * bytes, bytes};
}

/* Unexplained reservations cannot settle as part of the initial pair. */
static inline bool
l3b_catalogue_first_pair_claims_match(
	struct l3b_pool_view pool,
	struct l3b_layout_extent owner_cells,
	uint64_t owner,
	uint64_t operation,
	const struct l3b_allocation_ref refs[static 5],
	const struct l3b_allocation_ref *dependencies,
	size_t dependency_count
) {
	if (owner_cells.bytes == 0 || dependency_count > 16) {
		return false;
	}
	unsigned seen = 0;
	for (size_t i = 0; i < pool.count; ++i) {
		const struct l3b_pool_block *block = &pool.blocks[i];
		const uint64_t token =
			__atomic_load_n(&block->claim, __ATOMIC_SEQ_CST);
		if (token == 0) {
			continue;
		}
		const struct l3b_pool_claim *claim =
			l3b_pool_claim_record(pool, token);
		if (claim == NULL || claim->participant == 0 ||
		    claim->operation == 0 ||
		    claim->allocation.location != block->storage.offset ||
		    claim->allocation.identity == 0) {
			return false;
		}
		if (claim->operation != operation) {
			continue;
		}
		if (claim->participant != owner || token < owner_cells.offset ||
		    token - owner_cells.offset >= owner_cells.bytes) {
			return false;
		}
		size_t j = 0;
		for (; j < 5; ++j) {
			if (refs[j].location == claim->allocation.location &&
			    refs[j].identity == claim->allocation.identity) {
				break;
			}
		}
		if (j == 5) {
			if (!dependencies) {
				return false;
			}
			for (; j < 5 + dependency_count; ++j) {
				if (dependencies[j - 5].location ==
					    claim->allocation.location &&
				    dependencies[j - 5].identity ==
					    claim->allocation.identity) {
					break;
				}
			}
			if (j == 5 + dependency_count) {
				return false;
			}
		}
		seen |= 1u << j;
	}
	return seen == ((1u << (5 + dependency_count)) - 1);
}

static inline bool
l3b_catalogue_pair_descriptors_match(
	struct l3b_pool_view pool,
	struct l3b_root_guard *const guards[static 2],
	const struct l3b_allocation_ref handles[static 2],
	const struct l3b_allocation_ref descriptors[static 2],
	uint64_t owner,
	uint64_t operation
) {
	for (size_t index = 0; index < 2; ++index) {
		const struct l3b_handle *handle = l3b_handle_acquire_referenced(
			pool,
			guards[0],
			index + 2,
			handles[index],
			index ? L3B_CATALOGUE_VIRTUAL_SERVICE
			      : L3B_CATALOGUE_SERVICE
		);
		if (handle == NULL) {
			return false;
		}
		const struct l3b_descriptor_read descriptor =
			l3b_handle_acquire_descriptor(
				pool, guards[0], handles[index], guards[1]
			);
		bool complete = descriptor.result == L3B_ROOT_ACQUIRED &&
				!memcmp(&descriptor.ref,
					descriptors + index,
					sizeof(descriptor.ref)) &&
				descriptor.header->operation == operation;
		if (descriptor.result == L3B_ROOT_ACQUIRED) {
			const struct l3b_pool_claim *claim =
				l3b_pool_claim_record(
					pool,
					__atomic_load_n(
						&descriptor.block->claim,
						__ATOMIC_SEQ_CST
					)
				);
			complete = complete && claim != NULL &&
				   claim->participant == owner &&
				   claim->operation == operation;
			l3b_root_guard_release(guards[1]);
		}
		l3b_root_guard_release(guards[0]);
		if (!complete) {
			return false;
		}
	}
	return true;
}

/* Retire the initial empty catalogue without reopening admission.
 *
 * The same instance owner serializes settlement and holds closure. Every
 * structural and dependency right to the old block must have ended, apart
 * from the settlement record itself. The recorded claim cell remains pinned
 * through retirement, including a retry after the release CAS. Recheck the
 * accepted pair's initial descriptors before recording terminal retirement.
 */
static inline bool
l3b_catalogue_retire_empty_dependencies_closed(
	const struct l3b_instance_view *view,
	uint64_t epoch,
	struct l3b_pool_view pool,
	struct l3b_root_guard *const guards[static 3],
	const struct l3b_allocation_ref *dependencies,
	size_t dependency_count,
	const struct l3b_allocation_ref *expected_descriptors
) {
	struct l3b_root_guard *guard = guards[0];
	if (!l3b_catalogue_is_drained(view, epoch, pool, guard)) {
		return false;
	}
	struct l3b_catalogue_mutation *mutation = &view->authority->mutation;
	const uint64_t phase =
		__atomic_load_n(&mutation->phase, __ATOMIC_SEQ_CST);
	if ((phase != L3B_CATALOGUE_READY && phase != L3B_CATALOGUE_RETIRING &&
	     phase != L3B_CATALOGUE_RETIRED) ||
	    mutation->epoch != epoch) {
		return false;
	}
	const struct l3b_root_intent *intent = &mutation->intent;
	const struct l3b_pool_block *block =
		l3b_pool_find_block(pool, intent->predecessor.location);
	if (block == NULL ||
	    block->storage.bytes < sizeof(struct l3b_catalogue)) {
		return false;
	}
	const uint64_t live_token =
		__atomic_load_n(&block->claim, __ATOMIC_SEQ_CST);
	const uint64_t token = phase == L3B_CATALOGUE_READY
				       ? live_token
				       : mutation->retired_token;
	if (token == 0 || (live_token != 0 && live_token != token)) {
		return false;
	}
	if (phase == L3B_CATALOGUE_READY &&
	    l3b_catalogue_classify_closed(view, epoch, pool, guard) !=
		    L3B_INTENT_ACCEPTED) {
		return false;
	}
	const struct l3b_pool_claim *claim = l3b_pool_claim_record(pool, token);
	const struct l3b_catalogue *old = (const void *)l3b_pool_claim_payload(
		pool, block, token, intent->predecessor
	);
	if (claim == NULL || old == NULL ||
	    old->descriptor.allocation.identity !=
		    intent->predecessor.identity ||
	    old->descriptor.operation != claim->operation ||
	    old->tag != L3B_CATALOGUE_TAG || old->count != 0 ||
	    old->descriptor.predecessor.location != 0 ||
	    old->descriptor.predecessor.identity != 0) {
		return false;
	}
	const struct l3b_catalogue_read current = l3b_catalogue_acquire_once(
		pool, &view->authority->catalogue, guard
	);
	if (current.result != L3B_ROOT_ACQUIRED) {
		return false;
	}
	const uint64_t owner =
		__atomic_load_n(&mutation->owner, __ATOMIC_SEQ_CST);
	const struct l3b_pool_block *candidate =
		l3b_pool_find_block(pool, current.ref.location);
	const struct l3b_pool_claim *candidate_claim =
		candidate == NULL
			? NULL
			: l3b_pool_claim_record(
				  pool,
				  __atomic_load_n(
					  &candidate->claim, __ATOMIC_SEQ_CST
				  )
			  );
	const bool accepted =
		current.ref.location != intent->predecessor.location &&
		current.ref.location == intent->candidate.location &&
		current.ref.identity == intent->candidate.identity &&
		owner != 0 && candidate_claim != NULL &&
		candidate_claim->participant == owner &&
		current.catalogue->descriptor.predecessor.location ==
			intent->predecessor.location &&
		current.catalogue->descriptor.predecessor.identity ==
			intent->predecessor.identity &&
		current.catalogue->descriptor.operation == intent->operation;
	const struct l3b_catalogue_entry *service =
		l3b_catalogue_entry_at(current.catalogue, 0);
	const struct l3b_catalogue_entry *vs =
		l3b_catalogue_entry_at(current.catalogue, 1);
	struct l3b_allocation_ref descriptors[2] = {0};
	if (expected_descriptors != NULL) {
		memcpy(descriptors, expected_descriptors, sizeof(descriptors));
	}
	const bool complete =
		accepted && current.catalogue->count == 2 && service != NULL &&
		service->kind == L3B_CATALOGUE_SERVICE && vs != NULL &&
		vs->kind == L3B_CATALOGUE_VIRTUAL_SERVICE &&
		(expected_descriptors != NULL
			 ? l3b_catalogue_pair_descriptors_match(
				   pool,
				   guards + 1,
				   (struct l3b_allocation_ref[]
				   ){service->handle, vs->handle},
				   expected_descriptors,
				   owner,
				   intent->operation
			   )
			 : l3b_catalogue_initial_pair_matches(
				   pool,
				   guards + 1,
				   service->handle,
				   vs->handle,
				   owner,
				   intent->operation,
				   descriptors
			   )) &&
		l3b_catalogue_first_pair_claims_match(
			pool,
			l3b_catalogue_owner_cells(view, pool, owner),
			owner,
			intent->operation,
			(struct l3b_allocation_ref[]){current.ref,
						      service->handle,
						      vs->handle,
						      descriptors[0],
						      descriptors[1]},
			dependencies,
			dependency_count
		);
	l3b_root_guard_release(guard);
	if (!complete || (phase == L3B_CATALOGUE_RETIRED && live_token != 0)) {
		return false;
	}
	if (phase == L3B_CATALOGUE_READY) {
		mutation->retired_token = token;
		__atomic_store_n(
			&mutation->phase,
			L3B_CATALOGUE_RETIRING,
			__ATOMIC_SEQ_CST
		);
	}
	if (live_token != 0 && !l3b_pool_release_retired(
				       pool,
				       (size_t)(block - pool.blocks),
				       token,
				       intent->predecessor
			       )) {
		return false;
	}
	__atomic_store_n(
		&mutation->phase, L3B_CATALOGUE_RETIRED, __ATOMIC_SEQ_CST
	);
	return true;
}

static inline bool
l3b_catalogue_retire_empty_closed(
	const struct l3b_instance_view *v,
	uint64_t epoch,
	struct l3b_pool_view pool,
	struct l3b_root_guard *const guards[static 3]
) {
	return l3b_catalogue_retire_empty_dependencies_closed(
		v, epoch, pool, guards, NULL, 0, NULL
	);
}

/* Discard reservations of an unaccepted first publication.
 *
 * The same owner holds closure and serializes settlement in the whole
 * checked pool. All temporary claims carry the preparation's exclusive ID.
 * The preparing participant and helpers cannot resume preparation. No
 * external routes or rights to reservations may survive. The caller keeps
 * claim cells immutable and prevents reuse through completion.
 */
static inline bool
l3b_catalogue_abort_first_pair_closed(
	const struct l3b_instance_view *view,
	uint64_t epoch,
	struct l3b_pool_view pool,
	struct l3b_root_guard *guard
) {
	if (!l3b_catalogue_is_drained(view, epoch, pool, guard) ||
	    pool.blocks == NULL || pool.count == 0) {
		return false;
	}
	struct l3b_catalogue_mutation *mutation = &view->authority->mutation;
	const uint64_t phase =
		__atomic_load_n(&mutation->phase, __ATOMIC_SEQ_CST);
	const bool settled = phase == L3B_CATALOGUE_ABORTED ||
			     phase == L3B_CATALOGUE_ABORTED_UNSEALED;
	const bool unsealed = phase == L3B_CATALOGUE_PREPARING ||
			      phase == L3B_CATALOGUE_SEALING ||
			      phase == L3B_CATALOGUE_ABORTED_UNSEALED;
	if ((!unsealed && phase != L3B_CATALOGUE_READY &&
	     phase != L3B_CATALOGUE_ABORTING && !settled) ||
	    mutation->epoch != epoch || mutation->retired_token != 0) {
		return false;
	}
	if (phase == L3B_CATALOGUE_READY &&
	    l3b_catalogue_classify_closed(view, epoch, pool, guard) !=
		    L3B_INTENT_NOT_ACCEPTED) {
		return false;
	}
	const struct l3b_root_intent *intent = &mutation->intent;
	const uint64_t operation =
		__atomic_load_n(&intent->operation, __ATOMIC_SEQ_CST);
	const uint64_t owner =
		__atomic_load_n(&mutation->owner, __ATOMIC_SEQ_CST);
	// Before sealing completes, neither intent reference is authoritative.
	const struct l3b_pool_block *candidate =
		unsealed
			? NULL
			: l3b_pool_find_block(pool, intent->candidate.location);
	if (owner == 0 || operation == 0) {
		return false;
	}
	if (!unsealed &&
	    (candidate == NULL || intent->candidate.identity == 0 ||
	     intent->predecessor.location == intent->candidate.location ||
	     intent->predecessor.identity == intent->candidate.identity)) {
		return false;
	}
	const struct l3b_layout_extent owner_cells =
		l3b_catalogue_owner_cells(view, pool, owner);
	if (owner_cells.bytes == 0) {
		return false;
	}
	const struct l3b_catalogue_read current = l3b_catalogue_acquire_once(
		pool, &view->authority->catalogue, guard
	);
	if (current.result != L3B_ROOT_ACQUIRED) {
		return false;
	}
	const bool unchanged =
		(unsealed ||
		 (current.ref.location == intent->predecessor.location &&
		  current.ref.identity == intent->predecessor.identity)) &&
		current.catalogue->count == 0 &&
		current.catalogue->descriptor.predecessor.location == 0 &&
		current.catalogue->descriptor.predecessor.identity == 0 &&
		current.catalogue->descriptor.operation != operation;
	l3b_root_guard_release(guard);
	if (!unchanged) {
		return false;
	}
	size_t guard_count = 0;
	const struct l3b_root_guard *roster =
		l3b_layout_guards(pool.layout, &guard_count);
	// Prove the whole reservation set before releasing any of its blocks.
	for (size_t pass = 0; pass < 2; ++pass) {
		for (size_t i = 0; i < pool.count; ++i) {
			const struct l3b_pool_block *block = &pool.blocks[i];
			const uint64_t token = __atomic_load_n(
				&block->claim, __ATOMIC_SEQ_CST
			);
			if (token == 0) {
				continue;
			}
			const struct l3b_pool_claim *claim =
				l3b_pool_claim_record(pool, token);
			if (claim == NULL || claim->participant == 0 ||
			    claim->operation == 0 ||
			    claim->allocation.location !=
				    block->storage.offset ||
			    claim->allocation.identity == 0) {
				return false;
			}
			if (block == candidate &&
			    (claim->operation != operation ||
			     claim->allocation.identity !=
				     intent->candidate.identity)) {
				return false;
			}
			if (claim->operation != operation) {
				continue;
			}
			if (settled ||
			    block->storage.offset == current.ref.location ||
			    claim->participant != owner ||
			    token < owner_cells.offset ||
			    token - owner_cells.offset >= owner_cells.bytes) {
				return false;
			}
			const struct l3b_allocation_header *payload =
				l3b_pool_claim_payload(
					pool, block, token, claim->allocation
				);
			if (payload == NULL ||
			    (!unsealed &&
			     payload->identity != claim->allocation.identity)) {
				return false;
			}
			const bool clear =
				pass == 0 ? l3b_root_guards_clear(
						    roster,
						    guard_count,
						    claim->allocation.location
					    )
					  : l3b_pool_release_detached(
						    pool,
						    i,
						    token,
						    claim->allocation,
						    !unsealed
					    );
			if (!clear) {
				return false;
			}
		}
		if (settled) {
			return true;
		}
		if (pass == 0 && phase == L3B_CATALOGUE_READY) {
			__atomic_store_n(
				&mutation->phase,
				L3B_CATALOGUE_ABORTING,
				__ATOMIC_SEQ_CST
			);
		}
	}
	__atomic_store_n(
		&mutation->phase,
		unsealed ? L3B_CATALOGUE_ABORTED_UNSEALED
			 : L3B_CATALOGUE_ABORTED,
		__ATOMIC_SEQ_CST
	);
	return true;
}

/* Settle only the first-pair operation, without reopening admission.
 *
 * The owner serializes settlement in the checked pool and proves that no
 * writer/helper or detached structural right survives. The root locator only
 * selects a branch; the selected primitive validates the exact intent.
 */
static inline enum l3b_intent_result
l3b_catalogue_settle_first_pair_closed(
	const struct l3b_instance_view *view,
	uint64_t epoch,
	struct l3b_pool_view pool,
	struct l3b_root_guard *const guards[static 3]
) {
	if (!l3b_catalogue_is_drained(view, epoch, pool, guards[0])) {
		return L3B_INTENT_UNAVAILABLE;
	}
	const struct l3b_catalogue_mutation *mutation =
		&view->authority->mutation;
	const uint64_t phase =
		__atomic_load_n(&mutation->phase, __ATOMIC_SEQ_CST);
	bool retire;
	switch (phase) {
	case L3B_CATALOGUE_READY: {
		const uint64_t predecessor =
			mutation->intent.predecessor.location;
		const uint64_t candidate = mutation->intent.candidate.location;
		const uint64_t location = __atomic_load_n(
			&view->authority->catalogue.location, __ATOMIC_SEQ_CST
		);
		if (location == 0 || candidate == predecessor ||
		    (location != candidate && location != predecessor)) {
			return L3B_INTENT_UNAVAILABLE;
		}
		retire = location == candidate;
		break;
	}
	case L3B_CATALOGUE_RETIRING:
	case L3B_CATALOGUE_RETIRED:
		retire = true;
		break;
	case L3B_CATALOGUE_PREPARING:
	case L3B_CATALOGUE_SEALING:
	case L3B_CATALOGUE_ABORTING:
	case L3B_CATALOGUE_ABORTED:
	case L3B_CATALOGUE_ABORTED_UNSEALED:
		retire = false;
		break;
	default:
		return L3B_INTENT_UNAVAILABLE;
	}
	if (retire) {
		return l3b_catalogue_retire_empty_closed(
			       view, epoch, pool, guards
		       )
			       ? L3B_INTENT_ACCEPTED
			       : L3B_INTENT_UNAVAILABLE;
	}
	return l3b_catalogue_abort_first_pair_closed(
		       view, epoch, pool, guards[0]
	       )
		       ? L3B_INTENT_NOT_ACCEPTED
		       : L3B_INTENT_UNAVAILABLE;
}
