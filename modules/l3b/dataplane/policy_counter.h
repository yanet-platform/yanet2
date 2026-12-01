#pragma once

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "lib/counters/counters.h"

/*
 * Borrow one worker's counter row from the guarded VS descriptor.
 *
 * Word zero counts lookups without a target. The rest of the row holds
 * packet and byte pairs. The row is valid only while the descriptor is held.
 */
struct l3b_counter_view {
	uint64_t *values;
	uint64_t value_count;
	uint64_t generation;
};

struct l3b_policy_tag {
	char value[COUNTER_NAME_LEN];
};

/*
 * Bind an authored rule tag to a counter in one VS descriptor generation.
 *
 * The tag identifies the counter. The current layout indexes bindings by
 * rule position and requires the local ID to equal that position; it does
 * not yet support an independent local ID.
 */
struct l3b_counter_binding {
	char tag[COUNTER_NAME_LEN];
	uint64_t counter_id;
	uint64_t generation;
	uint64_t offset;
	uint64_t size;
};

/*
 * Resolve a COUNT only within the matched rule's guarded worker row.
 *
 * The binding and policy must agree on the nonempty authored tag. A stale
 * generation or a slot outside the row is refused rather than counted.
 */
static inline uint64_t *
l3b_policy_counter_slot(
	const struct l3b_counter_view *view,
	const struct l3b_counter_binding *bindings,
	uint64_t binding_count,
	uint64_t rule_index,
	const struct l3b_policy_tag *policy_tags,
	uint64_t policy_tag_count
) {
	if (view == NULL || view->values == NULL || bindings == NULL ||
	    policy_tags == NULL) {
		return NULL;
	}

	if (rule_index >= binding_count || rule_index >= policy_tag_count) {
		// The publication does not name this rule.
		return NULL;
	}

	const struct l3b_counter_binding *binding = bindings + rule_index;
	if (binding->tag[0] == '\0') {
		// The rule has no counter binding: the count resolves
		// nothing and the caller refuses.
		return NULL;
	}

	if (binding->counter_id != rule_index || binding->size < 2 ||
	    binding->offset > view->value_count ||
	    binding->size > view->value_count - binding->offset) {
		return NULL;
	}

	// The authored tag must fit with its terminator and match exactly.
	size_t tag_len = strnlen(binding->tag, COUNTER_NAME_LEN);
	if (tag_len == 0 || tag_len >= COUNTER_NAME_LEN) {
		return NULL;
	}
	if (strncmp(policy_tags[rule_index].value, binding->tag, tag_len + 1) !=
	    0) {
		return NULL;
	}

	if (binding->generation != view->generation) {
		// The view and the publication belong to different
		// generations: the row may already serve another counter.
		return NULL;
	}

	return view->values + binding->offset;
}
