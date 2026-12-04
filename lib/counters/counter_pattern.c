#include "counter_pattern.h"

#include <fnmatch.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

void
counter_pattern_set_match_all(struct counter_pattern_set *set) {
	memset(set, 0, sizeof(*set));
	set->match_all = true;
}

enum counter_pattern_result
counter_pattern_set_compile(
	struct counter_pattern_set *set,
	const char *const *patterns,
	size_t count,
	char *err,
	size_t err_len
) {
	memset(set, 0, sizeof(*set));
	if (count == 0) {
		return COUNTER_PATTERN_OK;
	}
	if (patterns == NULL) {
		snprintf(err, err_len, "patterns must not be NULL");
		return COUNTER_PATTERN_REJECTED;
	}
	set->patterns = calloc(count, sizeof(*set->patterns));
	if (set->patterns == NULL) {
		snprintf(
			err, err_len, "failed to allocate %zu patterns", count
		);
		return COUNTER_PATTERN_NOMEM;
	}
	for (size_t idx = 0; idx < count; ++idx) {
		if (patterns[idx] == NULL) {
			snprintf(
				err,
				err_len,
				"pattern %zu: must not be NULL",
				idx
			);
			counter_pattern_set_free(set);
			return COUNTER_PATTERN_REJECTED;
		}
		size_t length = strnlen(patterns[idx], COUNTER_PATTERN_MAX + 1);
		if (length > COUNTER_PATTERN_MAX) {
			snprintf(
				err,
				err_len,
				"pattern %zu: longer than %d bytes",
				idx,
				COUNTER_PATTERN_MAX
			);
			counter_pattern_set_free(set);
			return COUNTER_PATTERN_REJECTED;
		}
		memcpy(set->patterns[idx], patterns[idx], length);
	}
	set->count = count;
	return COUNTER_PATTERN_OK;
}

void
counter_pattern_set_free(struct counter_pattern_set *set) {
	free(set->patterns);
	memset(set, 0, sizeof(*set));
}

bool
counter_pattern_set_match(
	const struct counter_pattern_set *set, const char *name
) {
	if (set->match_all) {
		return true;
	}
	if (set->count == 0) {
		return false;
	}
	char bounded_name[COUNTER_NAME_LEN + 1];
	size_t length = strnlen(name, COUNTER_NAME_LEN);
	memcpy(bounded_name, name, length);
	bounded_name[length] = '\0';

	for (size_t idx = 0; idx < set->count; ++idx) {
		if (fnmatch(set->patterns[idx], bounded_name, FNM_PATHNAME) ==
		    0) {
			return true;
		}
	}
	return false;
}
