#pragma once

#include <stdbool.h>
#include <stdint.h>
#include <time.h>

static inline bool
l3b_now_ms(uint64_t *milliseconds) {
	struct timespec now;
	if (clock_gettime(CLOCK_BOOTTIME, &now) != 0 || now.tv_sec < 0 ||
	    (uint64_t)now.tv_sec > (UINT64_MAX - 999) / 1000) {
		return false;
	}
	*milliseconds = (uint64_t)now.tv_sec * 1000 + now.tv_nsec / 1000000;
	return true;
}
