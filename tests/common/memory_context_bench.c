// Measures finalising the older half of a root's children, one by one and
// all together, per context finalised.
//
// The older half is made first, as the objects an update replaced are made
// before their replacements, so each one-by-one unlink walks past every
// newer child. At two sizes, the time per context grows with the count one
// by one and stays flat together.

#include "common/memory.h"
#include "common/memory_block.h"
#include "lib/logging/log.h"

#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <time.h>

#define BENCH_ROUNDS 5

static uint64_t
now_ns(void) {
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return (uint64_t)ts.tv_sec * 1000000000ULL + (uint64_t)ts.tv_nsec;
}

// Time finalising the older half of 2 * count children made under a fresh
// root, together or one by one, into elapsed, or return -1 when setup fails.
static int
bench_round(size_t count, bool together, uint64_t *elapsed) {
	struct block_allocator ba;
	if (block_allocator_init(&ba) != 0) {
		return -1;
	}
	struct memory_context root;
	struct memory_context *children = calloc(2 * count, sizeof(*children));
	struct memory_context **replaced = calloc(count, sizeof(*replaced));
	if (children == NULL || replaced == NULL ||
	    memory_context_init(&root, "root", &ba) != 0) {
		free(children);
		free(replaced);
		return -1;
	}
	for (size_t idx = 0; idx < 2 * count; ++idx) {
		if (memory_context_init_from(&children[idx], &root, "child")) {
			free(children);
			free(replaced);
			return -1;
		}
	}
	for (size_t idx = 0; idx < count; ++idx) {
		replaced[idx] = &children[idx];
	}

	uint64_t start = now_ns();
	if (together) {
		memory_context_fini_many(replaced, count);
	} else {
		for (size_t idx = 0; idx < count; ++idx) {
			memory_context_fini(replaced[idx]);
		}
	}
	*elapsed = now_ns() - start;

	for (size_t idx = count; idx < 2 * count; ++idx) {
		memory_context_fini(&children[idx]);
	}
	memory_context_fini(&root);
	free(children);
	free(replaced);
	return 0;
}

int
main(void) {
	const size_t counts[] = {1000, 8000};
	for (int mode = 0; mode < 2; ++mode) {
		bool together = mode == 1;
		for (size_t idx = 0; idx < sizeof(counts) / sizeof(*counts);
		     ++idx) {
			uint64_t best = UINT64_MAX;
			for (int round = 0; round < BENCH_ROUNDS; ++round) {
				uint64_t elapsed;
				if (bench_round(
					    counts[idx], together, &elapsed
				    )) {
					LOG(ERROR, "bench round failed");
					return 1;
				}
				if (elapsed < best) {
					best = elapsed;
				}
			}
			printf("%-10s replaced=%-5zu %10.1f ns/context\n",
			       together ? "together" : "one-by-one",
			       counts[idx],
			       (double)best / (double)counts[idx]);
		}
	}
	return 0;
}
