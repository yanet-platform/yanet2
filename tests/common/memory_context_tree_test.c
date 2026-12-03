#include "common/memory.h"
#include "common/memory_block.h"
#include "common/registry.h"
#include "common/test_assert.h"
#include "common/value.h"
#include "lib/logging/log.h"

#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#define BIG_ALIGN (1u << 21)
#define RAW_ALLOC_SZ ((size_t)(1u << 22))

// Count the number of children reachable from ctx via first_child/next_sibling.
static size_t
helper_count_children(struct memory_context *ctx) {
	size_t count = 0;
	struct memory_context *child = ADDR_OF(&ctx->first_child);
	while (child != NULL) {
		++count;
		child = ADDR_OF(&child->next_sibling);
	}
	return count;
}

// Return 1 if needle appears in parent's child list, 0 otherwise.
static int
helper_child_is_linked(
	struct memory_context *parent, struct memory_context *needle
) {
	struct memory_context *child = ADDR_OF(&parent->first_child);
	while (child != NULL) {
		if (child == needle) {
			return 1;
		}
		child = ADDR_OF(&child->next_sibling);
	}
	return 0;
}

// Verifies that a freshly initialised root context has no parent and no
// children.
static int
test_root_links_null(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);

	struct memory_context root;
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "init failed"
	);

	TEST_ASSERT(ADDR_OF(&root.parent) == NULL, "root parent must be NULL");
	TEST_ASSERT(
		ADDR_OF(&root.first_child) == NULL,
		"root first_child must be NULL"
	);
	TEST_ASSERT(
		ADDR_OF(&root.next_sibling) == NULL,
		"root next_sibling must be NULL"
	);

	memory_context_fini(&root);
	return 0;
}

// Verifies that children link in LIFO order, the last inserted child being the
// head.
static int
test_head_insertion_order(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);

	struct memory_context root, a, b, c;
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&a, &root, "a") == 0, "a init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&b, &root, "b") == 0, "b init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&c, &root, "c") == 0, "c init failed"
	);

	// Inserted a, b, c => head is c (LIFO order).
	TEST_ASSERT(
		ADDR_OF(&root.first_child) == &c,
		"first_child must be &c after inserting a, b, c"
	);
	TEST_ASSERT(
		ADDR_OF(&c.next_sibling) == &b, "c.next_sibling must be &b"
	);
	TEST_ASSERT(
		ADDR_OF(&b.next_sibling) == &a, "b.next_sibling must be &a"
	);
	TEST_ASSERT(
		ADDR_OF(&a.next_sibling) == NULL, "a.next_sibling must be NULL"
	);
	TEST_ASSERT(helper_count_children(&root) == 3, "child count must be 3");

	memory_context_fini(&a);
	memory_context_fini(&b);
	memory_context_fini(&c);
	memory_context_fini(&root);
	return 0;
}

// Verifies that init_from builds correct parent and first_child links at every
// depth.
static int
test_nested_depth(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);

	struct memory_context agent, cp_module, filter, lpm, big_array;
	TEST_ASSERT(
		memory_context_init(&agent, "agent", &ba) == 0,
		"agent init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&cp_module, &agent, "cp_module") == 0,
		"cp_module init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&filter, &cp_module, "filter") == 0,
		"filter init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&lpm, &filter, "lpm") == 0,
		"lpm init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&big_array, &lpm, "big_array") == 0,
		"big_array init failed"
	);

	TEST_ASSERT(
		ADDR_OF(&cp_module.parent) == &agent,
		"cp_module.parent must be &agent"
	);
	TEST_ASSERT(
		ADDR_OF(&filter.parent) == &cp_module,
		"filter.parent must be &cp_module"
	);
	TEST_ASSERT(
		ADDR_OF(&lpm.parent) == &filter, "lpm.parent must be &filter"
	);
	TEST_ASSERT(
		ADDR_OF(&big_array.parent) == &lpm,
		"big_array.parent must be &lpm"
	);

	TEST_ASSERT(
		ADDR_OF(&agent.first_child) == &cp_module,
		"agent.first_child must be &cp_module"
	);
	TEST_ASSERT(
		ADDR_OF(&cp_module.first_child) == &filter,
		"cp_module.first_child must be &filter"
	);
	TEST_ASSERT(
		ADDR_OF(&filter.first_child) == &lpm,
		"filter.first_child must be &lpm"
	);
	TEST_ASSERT(
		ADDR_OF(&lpm.first_child) == &big_array,
		"lpm.first_child must be &big_array"
	);

	memory_context_fini(&big_array);
	memory_context_fini(&lpm);
	memory_context_fini(&filter);
	memory_context_fini(&cp_module);
	memory_context_fini(&agent);
	return 0;
}

// Verifies that finalising a middle sibling unlinks only it and keeps the rest
// of the chain intact.
static int
test_fini_middle_sibling(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);

	// Insert a, b, c => list becomes c -> b -> a.
	struct memory_context root, a, b, c;
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&a, &root, "a") == 0, "a init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&b, &root, "b") == 0, "b init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&c, &root, "c") == 0, "c init failed"
	);

	// Remove b from the middle.
	memory_context_fini(&b);

	// b must not be reachable from root.
	TEST_ASSERT(
		!helper_child_is_linked(&root, &b),
		"b must not be in child list"
	);

	// a and c must still be reachable.
	TEST_ASSERT(
		helper_child_is_linked(&root, &a),
		"a must still be in child list"
	);
	TEST_ASSERT(
		helper_child_is_linked(&root, &c),
		"c must still be in child list"
	);

	// Exactly 2 children remain.
	TEST_ASSERT(
		helper_count_children(&root) == 2,
		"child count must be 2 after removing b"
	);

	// Chain integrity: c is still head, c.next_sibling == a, a.next_sibling
	// == NULL.
	TEST_ASSERT(
		ADDR_OF(&root.first_child) == &c,
		"first_child must be &c after fini(&b)"
	);
	TEST_ASSERT(
		ADDR_OF(&c.next_sibling) == &a,
		"c.next_sibling must be &a after fini(&b)"
	);
	TEST_ASSERT(
		ADDR_OF(&a.next_sibling) == NULL,
		"a.next_sibling must be NULL after fini(&b)"
	);

	// After memset, b's parent link is zero, so ADDR_OF returns NULL.
	TEST_ASSERT(
		ADDR_OF(&b.parent) == NULL,
		"b.parent must be NULL after fini (struct is zeroed)"
	);

	memory_context_fini(&a);
	memory_context_fini(&c);
	memory_context_fini(&root);
	return 0;
}

// Verifies that calling fini twice on the same context is safe and leaves the
// parent childless.
static int
test_fini_idempotent(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);

	struct memory_context root, child;
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&child, &root, "child") == 0,
		"child init failed"
	);

	memory_context_fini(&child);
	// Second call on an already-zeroed struct must be a no-op.
	memory_context_fini(&child);

	TEST_ASSERT(
		ADDR_OF(&root.first_child) == NULL,
		"root must have no children after double fini"
	);

	memory_context_fini(&root);
	return 0;
}

// Verifies that finalising a root context with no parent is a harmless no-op.
static int
test_fini_root_noop(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);

	struct memory_context root;
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);

	// Fini on a root context (NULL parent) must not crash.
	memory_context_fini(&root);

	// The struct is zeroed; the NULL offsets decode back to NULL.
	TEST_ASSERT(
		ADDR_OF(&root.parent) == NULL,
		"root.parent must be NULL post-fini"
	);
	TEST_ASSERT(
		ADDR_OF(&root.first_child) == NULL,
		"root.first_child must be NULL post-fini"
	);
	return 0;
}

// Verifies that finalising a parent before its child detaches the child so the
// child's later fini is safe.
static int
test_fini_parent_before_child(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);

	// root -> parent -> child (three-level chain).
	struct memory_context root, parent, child;
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&parent, &root, "parent") == 0,
		"parent init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(&child, &parent, "child") == 0,
		"child init failed"
	);

	// Finalise parent first (out-of-order teardown).
	memory_context_fini(&parent);

	// Child must be detached: its parent link must be NULL.
	TEST_ASSERT(
		ADDR_OF(&child.parent) == NULL,
		"child.parent must be NULL after parent fini"
	);

	// Child must also have its next_sibling cleared by the detach.
	TEST_ASSERT(
		ADDR_OF(&child.next_sibling) == NULL,
		"child.next_sibling must be NULL after parent fini"
	);

	// Root must have no children: parent was unlinked from root's child
	// list.
	TEST_ASSERT(
		helper_count_children(&root) == 0,
		"root must have 0 children after parent fini"
	);
	TEST_ASSERT(
		!helper_child_is_linked(&root, &parent),
		"parent must not be in root child list after fini"
	);

	// Subsequent fini on the now-detached child must be a harmless no-op.
	memory_context_fini(&child);

	// Root's child list must remain empty and intact.
	TEST_ASSERT(
		helper_count_children(&root) == 0,
		"root must still have 0 children after child fini"
	);

	memory_context_fini(&root);
	return 0;
}

// Verifies that repeated init_from and fini on one parent always returns to an
// empty child list.
static int
test_stress_init_fini_cycle(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);

	struct memory_context root;
	TEST_ASSERT(
		memory_context_init(&root, "stress-root", &ba) == 0,
		"root init failed"
	);

	for (int iter = 0; iter < 100; ++iter) {
		struct memory_context child;
		TEST_ASSERT(
			memory_context_init_from(&child, &root, "child") == 0,
			"child init failed at iter %d",
			iter
		);
		TEST_ASSERT(
			helper_count_children(&root) == 1,
			"child count must be 1 after init at iter %d",
			iter
		);

		memory_context_fini(&child);
		TEST_ASSERT(
			helper_count_children(&root) == 0,
			"child count must be 0 after fini at iter %d",
			iter
		);
	}

	memory_context_fini(&root);
	return 0;
}

// Verifies that a value_table gets its own named child node under its parent
// and that the node, and every byte it used, is gone once the table is
// freed.
static int
test_value_table_child_context(void) {
	uint8_t *arena = malloc(RAW_ALLOC_SZ);
	TEST_ASSERT(arena != NULL, "failed to allocate arena");

	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	block_allocator_put_arena(&ba, arena, RAW_ALLOC_SZ);

	struct memory_context root;
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);

	size_t balloc_before = root.balloc_size;
	size_t bfree_before = root.bfree_size;

	struct value_table table;
	TEST_ASSERT(
		value_table_init(&table, &root, "vt", 4, 4) == 0,
		"value_table_init failed"
	);

	TEST_ASSERT(
		helper_count_children(&root) == 1,
		"root must have exactly 1 child after value_table_init"
	);
	struct memory_context *child = ADDR_OF(&root.first_child);
	TEST_ASSERT(strcmp(child->name, "vt") == 0, "child must be named 'vt'");

	value_table_free(&table);

	TEST_ASSERT(
		helper_count_children(&root) == 0,
		"root must have 0 children after value_table_free"
	);
	TEST_ASSERT(
		root.balloc_size - root.bfree_size ==
			balloc_before - bfree_before,
		"root's live byte count must return to its pre-init value"
	);

	memory_context_fini(&root);
	free(arena);
	return 0;
}

// Verifies that a value_registry gets its own named child node (shared with
// its embedded collector, not a separate node) and that the node is fully
// released by value_registry_fini.
static int
test_value_registry_child_context(void) {
	uint8_t *arena = malloc(RAW_ALLOC_SZ);
	TEST_ASSERT(arena != NULL, "failed to allocate arena");

	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	block_allocator_put_arena(&ba, arena, RAW_ALLOC_SZ);

	struct memory_context root;
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);

	size_t balloc_before = root.balloc_size;
	size_t bfree_before = root.bfree_size;

	struct value_registry registry;
	TEST_ASSERT(
		value_registry_init(&registry, &root, "vr") == 0,
		"value_registry_init failed"
	);

	TEST_ASSERT(
		helper_count_children(&root) == 1,
		"root must have exactly 1 child after value_registry_init"
	);
	struct memory_context *child = ADDR_OF(&root.first_child);
	TEST_ASSERT(strcmp(child->name, "vr") == 0, "child must be named 'vr'");

	// Populate the registry so the collector and the ranges array both
	// allocate through the shared child context.
	for (uint32_t range_idx = 0; range_idx < 4; ++range_idx) {
		TEST_ASSERT(
			value_registry_start(&registry) == 0,
			"value_registry_start failed"
		);
		TEST_ASSERT(
			value_registry_collect(&registry, range_idx) == 0,
			"value_registry_collect failed"
		);
	}
	TEST_ASSERT(
		helper_count_children(&root) == 1,
		"populating the registry must not add a second child"
	);

	value_registry_fini(&registry);

	TEST_ASSERT(
		helper_count_children(&root) == 0,
		"root must have 0 children after value_registry_fini"
	);
	TEST_ASSERT(
		root.balloc_size - root.bfree_size ==
			balloc_before - bfree_before,
		"root's live byte count must return to its pre-init value"
	);

	memory_context_fini(&root);
	free(arena);
	return 0;
}

// Make count children under root in index order, so the last made comes
// first in the root's list.
static int
helper_make_children(
	struct memory_context *root,
	struct memory_context *children,
	size_t count
) {
	for (size_t idx = 0; idx < count; ++idx) {
		if (memory_context_init_from(&children[idx], root, "child")) {
			return -1;
		}
	}
	return 0;
}

// Return 1 if every byte of the context is zero, 0 otherwise.
static int
helper_is_zeroed(const struct memory_context *context) {
	const unsigned char *bytes = (const unsigned char *)context;
	for (size_t idx = 0; idx < sizeof(*context); ++idx) {
		if (bytes[idx] != 0) {
			return 0;
		}
	}
	return 1;
}

// Return 1 if the children of parent are exactly the count expected, in
// their order, 0 otherwise.
static int
helper_children_are(
	struct memory_context *parent,
	struct memory_context *const *expected,
	size_t count
) {
	struct memory_context *child = ADDR_OF(&parent->first_child);
	for (size_t idx = 0; idx < count; ++idx) {
		if (child != expected[idx]) {
			return 0;
		}
		child = ADDR_OF(&child->next_sibling);
	}
	return child == NULL;
}

// Verifies that finalising the first, the last and middle children of a
// root leaves the root's other children linked to it in their order.
static int
test_fini_many_keeps_other_children_in_order(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	struct memory_context root, children[6];
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		helper_make_children(&root, children, 6) == 0,
		"children init failed"
	);

	struct memory_context *const finalised[] = {
		&children[5], &children[0], &children[3], &children[2]
	};
	memory_context_fini_many(finalised, 4);

	struct memory_context *const kept[] = {&children[4], &children[1]};
	TEST_ASSERT(
		helper_children_are(&root, kept, 2),
		"children 4 and 1 must stay in order"
	);
	for (size_t idx = 0; idx < 2; ++idx) {
		TEST_ASSERT(
			ADDR_OF(&kept[idx]->parent) == &root &&
				ADDR_OF(&kept[idx]->block_allocator) == &ba,
			"kept child %zu must keep its parent and allocator",
			idx
		);
	}

	memory_context_fini(&root);
	return 0;
}

// Verifies that every context finalised together is left zeroed, as
// memory_context_fini leaves one.
static int
test_fini_many_zeroes_finalised(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	struct memory_context root, children[6];
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		helper_make_children(&root, children, 6) == 0,
		"children init failed"
	);

	struct memory_context *const finalised[] = {
		&children[5], &children[0], &children[3], &children[2]
	};
	memory_context_fini_many(finalised, 4);

	for (size_t idx = 0; idx < 4; ++idx) {
		TEST_ASSERT(
			helper_is_zeroed(finalised[idx]),
			"finalised context %zu must be zeroed",
			idx
		);
	}

	memory_context_fini(&root);
	return 0;
}

// Verifies that finalising a child of a kept nested parent beside a child
// of the root leaves the nested parent's other children in their order.
static int
test_fini_many_keeps_nested_parents_children_in_order(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	struct memory_context root, children[3], grandchildren[3];
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		helper_make_children(&root, children, 3) == 0,
		"children init failed"
	);
	TEST_ASSERT(
		helper_make_children(&children[2], grandchildren, 3) == 0,
		"grandchildren init failed"
	);

	struct memory_context *const finalised[] = {
		&grandchildren[1], &children[0]
	};
	memory_context_fini_many(finalised, 2);

	struct memory_context *const nested[] = {
		&grandchildren[2], &grandchildren[0]
	};
	TEST_ASSERT(
		helper_children_are(&children[2], nested, 2),
		"grandchildren 2 and 0 must stay in order"
	);
	struct memory_context *const kept[] = {&children[2], &children[1]};
	TEST_ASSERT(
		helper_children_are(&root, kept, 2),
		"children 2 and 1 must stay in order"
	);

	memory_context_fini(&root);
	return 0;
}

// Verifies that the children of a finalised context are left without a
// parent or a sibling, and can be finalised after it, while those of a
// context kept stay linked.
static int
test_fini_many_detaches_their_children(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	struct memory_context root, children[2], grandchildren[3];
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		helper_make_children(&root, children, 2) == 0,
		"children init failed"
	);
	TEST_ASSERT(
		helper_make_children(&children[0], grandchildren, 2) == 0,
		"grandchildren init failed"
	);
	TEST_ASSERT(
		memory_context_init_from(
			&grandchildren[2], &children[1], "kept"
		) == 0,
		"kept grandchild init failed"
	);

	struct memory_context *const finalised[] = {&children[0]};
	memory_context_fini_many(finalised, 1);

	for (size_t idx = 0; idx < 2; ++idx) {
		TEST_ASSERT(
			ADDR_OF(&grandchildren[idx].parent) == NULL &&
				ADDR_OF(&grandchildren[idx].next_sibling) ==
					NULL,
			"grandchild %zu must lose its parent and sibling",
			idx
		);
		memory_context_fini(&grandchildren[idx]);
		TEST_ASSERT(
			helper_is_zeroed(&grandchildren[idx]),
			"grandchild %zu must be finalisable",
			idx
		);
	}
	TEST_ASSERT(
		helper_child_is_linked(&children[1], &grandchildren[2]),
		"the kept context's child must stay linked"
	);

	memory_context_fini(&root);
	return 0;
}

// Verifies that finalising a parent and one of its children together, in
// either order, beside a child of another parent, unlinks and zeroes all
// three and detaches the parent's other children.
static int
test_fini_many_parents_with_their_children(int child_first) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	struct memory_context root, children[3], grandchildren[3];
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		helper_make_children(&root, children, 3) == 0,
		"children init failed"
	);
	TEST_ASSERT(
		helper_make_children(&children[1], grandchildren, 3) == 0,
		"grandchildren init failed"
	);

	struct memory_context *finalised[3] = {
		&grandchildren[1], &children[1], &children[0]
	};
	if (!child_first) {
		finalised[0] = &children[1];
		finalised[1] = &grandchildren[1];
	}
	memory_context_fini_many(finalised, 3);

	struct memory_context *const kept[] = {&children[2]};
	TEST_ASSERT(
		helper_children_are(&root, kept, 1),
		"child 2 must be the root's only child"
	);
	TEST_ASSERT(
		ADDR_OF(&grandchildren[0].parent) == NULL &&
			ADDR_OF(&grandchildren[2].parent) == NULL,
		"the finalised parent's other children must lose their parent"
	);
	for (size_t idx = 0; idx < 3; ++idx) {
		TEST_ASSERT(
			helper_is_zeroed(finalised[idx]),
			"finalised context %zu must be zeroed",
			idx
		);
	}

	memory_context_fini(&root);
	return 0;
}

// Verifies that a root finalised with one of its children is zeroed with
// it, and its other children are detached.
static int
test_fini_many_finalises_root(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	struct memory_context root, children[3];
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		helper_make_children(&root, children, 3) == 0,
		"children init failed"
	);

	struct memory_context *const finalised[] = {&root, &children[1]};
	memory_context_fini_many(finalised, 2);

	TEST_ASSERT(
		helper_is_zeroed(&root) && helper_is_zeroed(&children[1]),
		"the root and child 1 must be zeroed"
	);
	TEST_ASSERT(
		ADDR_OF(&children[0].parent) == NULL &&
			ADDR_OF(&children[2].parent) == NULL,
		"children 0 and 2 must lose their parent"
	);
	return 0;
}

// Verifies that finalising no contexts leaves the tree as it is.
static int
test_fini_many_ignores_empty_batch(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	struct memory_context root, children[3];
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		helper_make_children(&root, children, 3) == 0,
		"children init failed"
	);

	memory_context_fini_many(NULL, 0);

	struct memory_context *const kept[] = {
		&children[2], &children[1], &children[0]
	};
	TEST_ASSERT(
		helper_children_are(&root, kept, 3),
		"the root must keep its children in order"
	);

	memory_context_fini(&root);
	return 0;
}

// Verifies that a context finalised before is left as it is, and the tree
// with it.
static int
test_fini_many_ignores_finalised_context(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	struct memory_context root, children[3];
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		helper_make_children(&root, children, 3) == 0,
		"children init failed"
	);
	memory_context_fini(&children[0]);

	struct memory_context *const finalised[] = {&children[0]};
	memory_context_fini_many(finalised, 1);

	TEST_ASSERT(helper_is_zeroed(&children[0]), "child 0 must stay zeroed");
	struct memory_context *const kept[] = {&children[2], &children[1]};
	TEST_ASSERT(
		helper_children_are(&root, kept, 2),
		"children 2 and 1 must stay in order"
	);

	memory_context_fini(&root);
	return 0;
}

// Verifies that a context named twice, beside one finalised before, is
// unlinked and zeroed once.
static int
test_fini_many_finalises_repeated_context_once(void) {
	struct block_allocator ba;
	TEST_ASSERT(
		block_allocator_init(&ba) == 0, "block_allocator_init failed"
	);
	struct memory_context root, children[3];
	TEST_ASSERT(
		memory_context_init(&root, "root", &ba) == 0, "root init failed"
	);
	TEST_ASSERT(
		helper_make_children(&root, children, 3) == 0,
		"children init failed"
	);
	memory_context_fini(&children[0]);

	struct memory_context *const finalised[] = {
		&children[0], &children[1], &children[1]
	};
	memory_context_fini_many(finalised, 3);

	struct memory_context *const kept[] = {&children[2]};
	TEST_ASSERT(
		helper_children_are(&root, kept, 1),
		"child 2 must be the root's only child"
	);
	TEST_ASSERT(helper_is_zeroed(&children[1]), "child 1 must be zeroed");

	memory_context_fini(&root);
	return 0;
}

int
main(void) {
	log_enable_name("info");

	if (test_root_links_null() != 0) {
		LOG(ERROR, "test_root_links_null failed");
		return -1;
	}
	if (test_head_insertion_order() != 0) {
		LOG(ERROR, "test_head_insertion_order failed");
		return -1;
	}
	if (test_nested_depth() != 0) {
		LOG(ERROR, "test_nested_depth failed");
		return -1;
	}
	if (test_fini_middle_sibling() != 0) {
		LOG(ERROR, "test_fini_middle_sibling failed");
		return -1;
	}
	if (test_fini_idempotent() != 0) {
		LOG(ERROR, "test_fini_idempotent failed");
		return -1;
	}
	if (test_fini_root_noop() != 0) {
		LOG(ERROR, "test_fini_root_noop failed");
		return -1;
	}
	if (test_fini_parent_before_child() != 0) {
		LOG(ERROR, "test_fini_parent_before_child failed");
		return -1;
	}
	if (test_stress_init_fini_cycle() != 0) {
		LOG(ERROR, "test_stress_init_fini_cycle failed");
		return -1;
	}
	if (test_fini_many_keeps_other_children_in_order() != 0) {
		LOG(ERROR,
		    "test_fini_many_keeps_other_children_in_order() failed");
		return -1;
	}
	if (test_fini_many_zeroes_finalised() != 0) {
		LOG(ERROR, "test_fini_many_zeroes_finalised() failed");
		return -1;
	}
	if (test_fini_many_keeps_nested_parents_children_in_order() != 0) {
		LOG(ERROR,
		    "test_fini_many_keeps_nested_parents_children_in_order() "
		    "failed");
		return -1;
	}
	if (test_fini_many_detaches_their_children() != 0) {
		LOG(ERROR, "test_fini_many_detaches_their_children() failed");
		return -1;
	}
	if (test_fini_many_parents_with_their_children(1) != 0) {
		LOG(ERROR,
		    "test_fini_many_parents_with_their_children(1) failed");
		return -1;
	}
	if (test_fini_many_parents_with_their_children(0) != 0) {
		LOG(ERROR,
		    "test_fini_many_parents_with_their_children(0) failed");
		return -1;
	}
	if (test_fini_many_finalises_root() != 0) {
		LOG(ERROR, "test_fini_many_finalises_root() failed");
		return -1;
	}
	if (test_fini_many_ignores_empty_batch() != 0) {
		LOG(ERROR, "test_fini_many_ignores_empty_batch() failed");
		return -1;
	}
	if (test_fini_many_ignores_finalised_context() != 0) {
		LOG(ERROR, "test_fini_many_ignores_finalised_context() failed");
		return -1;
	}
	if (test_fini_many_finalises_repeated_context_once() != 0) {
		LOG(ERROR,
		    "test_fini_many_finalises_repeated_context_once() failed");
		return -1;
	}
	if (test_value_table_child_context() != 0) {
		LOG(ERROR, "test_value_table_child_context failed");
		return -1;
	}
	if (test_value_registry_child_context() != 0) {
		LOG(ERROR, "test_value_registry_child_context failed");
		return -1;
	}

	LOG(INFO, "memory_context_tree tests: OK");
	return 0;
}
