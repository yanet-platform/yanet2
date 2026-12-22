#pragma once

#include <assert.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "memory_address.h"
#include "memory_block.h"
#include "strutils.h"

// Title capacity of a context, counting the terminating zero.
#define MEMORY_CONTEXT_NAME_SIZE 64

struct shm_vmap_list;

struct memory_context {
	struct block_allocator *block_allocator;
	size_t balloc_count;
	size_t bfree_count;
	size_t balloc_size;
	size_t bfree_size;

	char name[MEMORY_CONTEXT_NAME_SIZE];

	// Tree links for per-subsystem memory diagnostics.
	//
	// All three are shared-memory offset pointers. Use ADDR_OF and
	// SET_OFFSET_OF to dereference or assign them.
	//
	// A NULL parent marks a root context, e.g. an agent, the dataplane
	// bootstrap context, or the cp_config bootstrap context.
	struct memory_context *parent;
	struct memory_context *first_child;
	struct memory_context *next_sibling;

	// Slice list of the configuration item the context belongs to.
	//
	// A shared-memory offset pointer, set by the item's init and inherited
	// by every child. NULL in a context of no item.
	struct shm_vmap_list *vmaps;
};

static inline int
memory_context_init(
	struct memory_context *context,
	const char *name,
	struct block_allocator *block_allocator
) {
	context->balloc_count = 0;
	context->bfree_count = 0;
	context->balloc_size = 0;
	context->bfree_size = 0;

	SET_OFFSET_OF(&context->block_allocator, block_allocator);
	(void)strtcpy(context->name, name, sizeof(context->name));

	// A root context has no parent and no children yet, and belongs to no
	// configuration item.
	SET_OFFSET_OF(&context->parent, NULL);
	SET_OFFSET_OF(&context->first_child, NULL);
	SET_OFFSET_OF(&context->next_sibling, NULL);
	SET_OFFSET_OF(&context->vmaps, NULL);

	return 0;
}

static inline int
memory_context_init_from(
	struct memory_context *context,
	struct memory_context *parent,
	const char *name
) {
	context->balloc_count = 0;
	context->bfree_count = 0;
	context->balloc_size = 0;
	context->bfree_size = 0;

	// No NULL guard here, unlike fini: by contract parent is always a live,
	// already-initialised context, so its block_allocator is never NULL. A
	// zeroed (finalised) parent has no valid allocator for us to inherit,
	// and no caller constructs a child from a finalised parent.
	struct block_allocator *allocator = ADDR_OF(&parent->block_allocator);
	SET_OFFSET_OF(&context->block_allocator, allocator);
	(void)strtcpy(context->name, name, sizeof(context->name));

	// Remember which context contains us, needed to unlink on teardown.
	SET_OFFSET_OF(&context->parent, parent);
	SET_OFFSET_OF(&context->first_child, NULL);
	EQUATE_OFFSET(&context->vmaps, &parent->vmaps);

	// Parent and child share the same block_allocator by construction, so
	// its spinlock also guards this splice against concurrent siblings.
	spinlock_lock(&allocator->lock);

	// Insert at the head of the parent's child list. Capture the current
	// head into next_sibling before overwriting first_child so the ordering
	// is correct.
	EQUATE_OFFSET(&context->next_sibling, &parent->first_child);
	SET_OFFSET_OF(&parent->first_child, context);

	spinlock_unlock(&allocator->lock);

	return 0;
}

// Reset a memory_context to the zero-init state.
//
// Unlinks the context from its parent's child list, then detaches any
// remaining children so finalising a parent before its children can never
// leave a child pointing at freed memory. Idempotent and order-independent.
static inline void
memory_context_fini(struct memory_context *self) {
	// A zeroed offset reads back as NULL through ADDR_OF. A context that
	// was already fini'd has no tree links left to touch. Return before
	// taking a lock on a garbage allocator.
	struct block_allocator *allocator = ADDR_OF(&self->block_allocator);
	if (allocator == NULL) {
		return;
	}

	// Parent and child share the same block_allocator by construction, so
	// its spinlock also guards the unlink and child-detach below against
	// concurrent siblings.
	spinlock_lock(&allocator->lock);

	struct memory_context *parent = ADDR_OF(&self->parent);
	if (parent != NULL) {
		// Walk the sibling chain and bridge over ourselves.
		struct memory_context **cursor = &parent->first_child;
		for (;;) {
			struct memory_context *child = ADDR_OF(cursor);
			if (child == NULL) {
				break;
			}
			if (child == self) {
				EQUATE_OFFSET(cursor, &self->next_sibling);
				break;
			}
			cursor = &child->next_sibling;
		}
	}

	// Detach any remaining children so their parent link never dangles
	// after our own storage is reused.
	struct memory_context *child = ADDR_OF(&self->first_child);
	while (child != NULL) {
		struct memory_context *next = ADDR_OF(&child->next_sibling);
		SET_OFFSET_OF(&child->parent, NULL);
		SET_OFFSET_OF(&child->next_sibling, NULL);
		child = next;
	}

	spinlock_unlock(&allocator->lock);

	memset(self, 0, sizeof(*self));
}

// Finalise every context in the array, as memory_context_fini does for
// each, in time linear in the contexts and their parents' children.
//
// The contexts must share one allocator. A context already finalised, or
// named twice, is left as it is, and a parent may be finalised with its
// child in either order.
static inline void
memory_context_fini_many(struct memory_context *const *contexts, size_t count) {
	struct block_allocator *allocator = NULL;
	for (size_t idx = 0; idx < count; ++idx) {
		struct block_allocator *own =
			ADDR_OF(&contexts[idx]->block_allocator);
		assert(own == NULL || allocator == NULL || own == allocator);
		if (allocator == NULL) {
			allocator = own;
		}
	}
	if (allocator == NULL) {
		return;
	}

	spinlock_lock(&allocator->lock);

	// A cleared allocator marks a context for the sweep: no linked child
	// lacks one. The sweep stops once every marked context that was
	// linked is unlinked.
	size_t linked = 0;
	for (size_t idx = 0; idx < count; ++idx) {
		struct memory_context *context = contexts[idx];
		if (ADDR_OF(&context->block_allocator) == NULL) {
			continue;
		}
		if (ADDR_OF(&context->parent) != NULL) {
			++linked;
		}
		SET_OFFSET_OF(&context->block_allocator, NULL);
	}

	// Each parent is swept once: a child the sweep unlinks loses its
	// parent, so a later context under the same parent skips it.
	for (size_t idx = 0; idx < count && linked > 0; ++idx) {
		struct memory_context *parent = ADDR_OF(&contexts[idx]->parent);
		if (parent == NULL) {
			continue;
		}
		struct memory_context **cursor = &parent->first_child;
		while (linked > 0) {
			struct memory_context *child = ADDR_OF(cursor);
			if (child == NULL) {
				break;
			}
			if (ADDR_OF(&child->block_allocator) == NULL) {
				EQUATE_OFFSET(cursor, &child->next_sibling);
				SET_OFFSET_OF(&child->parent, NULL);
				--linked;
			} else {
				cursor = &child->next_sibling;
			}
		}
	}

	// Detach the children left, so their parent link never dangles.
	for (size_t idx = 0; idx < count; ++idx) {
		struct memory_context *child =
			ADDR_OF(&contexts[idx]->first_child);
		while (child != NULL) {
			struct memory_context *next =
				ADDR_OF(&child->next_sibling);
			SET_OFFSET_OF(&child->parent, NULL);
			SET_OFFSET_OF(&child->next_sibling, NULL);
			child = next;
		}
	}

	spinlock_unlock(&allocator->lock);

	for (size_t idx = 0; idx < count; ++idx) {
		memset(contexts[idx], 0, sizeof(*contexts[idx]));
	}
}

static inline void *
memory_balloc(struct memory_context *context, size_t size) {
	void *result = block_allocator_balloc(
		ADDR_OF(&context->block_allocator), size
	);
	if (result == NULL) {
		return NULL;
	}
	// A single memory_context (e.g. an agent's own context) can now be
	// ballocked from by several controlplane threads at once.
	__atomic_fetch_add(&context->balloc_count, 1, __ATOMIC_RELAXED);
	__atomic_fetch_add(&context->balloc_size, size, __ATOMIC_RELAXED);
	return result;
}

static inline void
memory_bfree(struct memory_context *context, void *block, size_t size) {
	if (block == NULL || !size) {
		return;
	}
// Verified reproducing: gcc (Ubuntu 13.3.0-6ubuntu2~24.04) 13.3.0, release
// build flags (-O2 -g -Wall -Wextra -Werror -march=haswell -fPIC), e.g.
// the former C ACL builder inlining memory_bfree into its configuration
// free. context is derived from a relative offset
// pointer (ADDR_OF) at every caller. GCC compiles the theoretical,
// architecturally-unreachable branch where the stored offset is exactly 0
// (ADDR_OF's own NULL case), folds it into a literal near-null address,
// and then misreports the atomic RMW below as an overflowing write to a
// size-0 object at that address. Clang does not know -Wstringop-overflow,
// so the pragma is gcc-only.
#if defined(__GNUC__) && !defined(__clang__)
#pragma GCC diagnostic push
#pragma GCC diagnostic ignored "-Wstringop-overflow"
#endif
	__atomic_fetch_add(&context->bfree_count, 1, __ATOMIC_RELAXED);
	__atomic_fetch_add(&context->bfree_size, size, __ATOMIC_RELAXED);
#if defined(__GNUC__) && !defined(__clang__)
#pragma GCC diagnostic pop
#endif
	return block_allocator_bfree(
		ADDR_OF(&context->block_allocator), block, size
	);
}

static inline void *
memory_brealloc(
	struct memory_context *context,
	void *data,
	size_t old_size,
	size_t new_size
) {
	if (!new_size && !old_size) {
		return NULL;
	}

	if (!new_size) {
		memory_bfree(context, data, old_size);
		return NULL;
	}

	void *new_data = memory_balloc(context, new_size);
	if (new_data == NULL) {
		return NULL;
	}
	if (old_size < new_size) {
		if (old_size) {
			memcpy(new_data, data, old_size);
		}
	} else {
		memcpy(new_data, data, new_size);
	}

	if (old_size) {
		memory_bfree(context, data, old_size);
	}
	return new_data;
}
