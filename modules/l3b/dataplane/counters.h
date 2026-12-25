#pragma once

#include "lib/counters/counters.h"

static inline void
l3b_single(struct counter_storage *storage, uint64_t id, uint64_t bytes) {
	if (storage == NULL || id == COUNTER_INVALID) {
		return;
	}
	uint64_t *pair = counter_get_address(id, storage);
	pair[0]++;
	pair[1] += bytes;
}
