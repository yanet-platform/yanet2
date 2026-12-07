#pragma once

#include <stdbool.h>
#include <stddef.h>

#include "lib/counters/counters.h"

// The longest pattern accepted, rejected rather than truncated above it.
#define COUNTER_PATTERN_MAX 512

// One request's name filter, empty selecting nothing and match_all everything.
struct counter_pattern_set {
	char (*patterns)[COUNTER_PATTERN_MAX + 1];
	size_t count;
	bool match_all;
};

// Why a set failed to compile, the client's mistake apart from this side's.
enum counter_pattern_result {
	COUNTER_PATTERN_OK,
	COUNTER_PATTERN_REJECTED,
	COUNTER_PATTERN_NOMEM,
};

// Copy a request's fnmatch patterns, leaving nothing allocated on failure.
//
// NULL or overlong patterns are rejected; libc handles malformed globs.
enum counter_pattern_result
counter_pattern_set_compile(
	struct counter_pattern_set *set,
	const char *const *patterns,
	size_t count,
	char *err,
	size_t err_len
);

// Build a set that selects every name, allocating nothing.
void
counter_pattern_set_match_all(struct counter_pattern_set *set);

// Release a compiled set. Safe on a zeroed set.
void
counter_pattern_set_free(struct counter_pattern_set *set);

// Match with fnmatch and FNM_PATHNAME in the calling thread's locale.
//
// Names are read only within the fixed-size counter-name field.
bool
counter_pattern_set_match(
	const struct counter_pattern_set *set, const char *name
);
