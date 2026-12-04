#pragma once

// Allocation-failure injection for classifier compilation.
//
// Force-inclusion parses the real allocator before replacing its call sites.
// Counters advance only while armed, leaving fixture setup unaffected.
#include "common/memory.h"

// Armed by the driver around one compile call at a time, so a fixture's
// own setup allocations are never subject to injection.
extern int filter_test_oom_armed;

// A negative failure index counts allocations without injecting failures.
extern long filter_test_oom_fail_at;
extern long filter_test_oom_calls;

static inline void *
filter_test_balloc(struct memory_context *context, size_t size) {
	if (!filter_test_oom_armed) {
		return (memory_balloc)(context, size);
	}

	if (filter_test_oom_calls++ == filter_test_oom_fail_at) {
		return NULL;
	}

	return (memory_balloc)(context, size);
}

#define memory_balloc(context, size) filter_test_balloc((context), (size))

// The pre-parsed resize allocator bypasses the allocation hook, so growing
// reallocations need their own injection point.
static inline void *
filter_test_brealloc(
	struct memory_context *context,
	void *data,
	size_t old_size,
	size_t new_size
) {
	// Free-only calls never allocate or consume an injection point.
	if (new_size != 0 && filter_test_oom_armed &&
	    filter_test_oom_calls++ == filter_test_oom_fail_at) {
		return NULL;
	}

	return (memory_brealloc)(context, data, old_size, new_size);
}

#define memory_brealloc(context, data, old_size, new_size)                     \
	filter_test_brealloc((context), (data), (old_size), (new_size))
