#pragma once

#include <stddef.h>
#include <stdint.h>

#include "common/token_bucket.h"

#define PDUMP_RATE_PPS_MAX 1000000ULL

// Round packet cost upward; bounded rates lose less than 0.1% to rounding.
static inline void
pdump_rate_init(struct token_bucket *bucket, uint64_t rate_pps, uint64_t now) {
	assert(rate_pps != 0 && rate_pps <= PDUMP_RATE_PPS_MAX);
	uint64_t burst = (rate_pps + 999) / 1000;
	if (burst < 32) {
		burst = 32;
	}
	uint64_t cost = (1000000000ULL + rate_pps - 1) / rate_pps;
	token_bucket_init(bucket, cost, burst, now);
}
