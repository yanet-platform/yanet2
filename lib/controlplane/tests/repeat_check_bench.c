// Measures finding a repeat among the objects of an update, by sorting
// them and comparing neighbours and by comparing each with every one
// before it, per object checked.
//
// The pairwise check is the one the sort replaced, kept as a baseline. At
// two sizes, the time per object grows with the count for the pairwise
// check and barely grows for the sort.

#include "lib/controlplane/config/defines.h"
#include "lib/logging/log.h"

#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#define BENCH_ROUNDS 5

// One object identity, its fields as an update holds them.
struct identity {
	char type[CP_OBJECT_TYPE_LEN];
	char name[CP_OBJECT_NAME_LEN];
};

static uint64_t
now_ns(void) {
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return (uint64_t)ts.tv_sec * 1000000000ULL + (uint64_t)ts.tv_nsec;
}

// Return 1 if an identity repeats, comparing each with every one before it.
static int
repeats_pairwise(
	struct identity **ids, struct identity **sorted, size_t count
) {
	(void)sorted;
	for (size_t idx = 0; idx < count; ++idx) {
		for (size_t prev = 0; prev < idx; ++prev) {
			if (!strncmp(
				    ids[idx]->type,
				    ids[prev]->type,
				    CP_OBJECT_TYPE_LEN
			    ) &&
			    !strncmp(
				    ids[idx]->name,
				    ids[prev]->name,
				    CP_OBJECT_NAME_LEN
			    )) {
				return 1;
			}
		}
	}
	return 0;
}

static int
identity_compare(const void *left, const void *right) {
	const struct identity *a = *(const struct identity *const *)left;
	const struct identity *b = *(const struct identity *const *)right;
	int cmp = strncmp(a->type, b->type, CP_OBJECT_TYPE_LEN);
	return cmp != 0 ? cmp : strncmp(a->name, b->name, CP_OBJECT_NAME_LEN);
}

// Return 1 if an identity repeats, sorting a copy of the identities and
// comparing neighbours.
static int
repeats_sorted(struct identity **ids, struct identity **sorted, size_t count) {
	memcpy(sorted, ids, sizeof(*sorted) * count);
	qsort(sorted, count, sizeof(*sorted), identity_compare);
	for (size_t idx = 1; idx < count; ++idx) {
		if (!identity_compare(&sorted[idx - 1], &sorted[idx])) {
			return 1;
		}
	}
	return 0;
}

// One check the benchmark times.
struct bench_check {
	const char *name;
	int (*fn)(struct identity **, struct identity **, size_t);
};

// Print the best round of a check in ns an object, or return -1 when it
// reports a repeat among distinct identities.
static int
run_check(
	const struct bench_check *check,
	struct identity **ids,
	struct identity **sorted,
	size_t count
) {
	uint64_t best = UINT64_MAX;
	for (int round = 0; round < BENCH_ROUNDS; ++round) {
		uint64_t start = now_ns();
		int repeated = check->fn(ids, sorted, count);
		uint64_t elapsed = now_ns() - start;
		if (repeated) {
			LOG(ERROR,
			    "%s found a repeat among distinct objects",
			    check->name);
			return -1;
		}
		if (elapsed < best) {
			best = elapsed;
		}
	}
	printf("%-9s objects=%-5zu %10.1f ns/object\n",
	       check->name,
	       count,
	       (double)best / (double)count);
	return 0;
}

int
main(void) {
	const struct bench_check checks[] = {
		{"pairwise", repeats_pairwise},
		{"sorted", repeats_sorted},
	};
	const size_t counts[] = {1024, 8000};
	for (size_t idx = 0; idx < sizeof(counts) / sizeof(counts[0]); ++idx) {
		size_t count = counts[idx];
		struct identity *storage = calloc(count, sizeof(*storage));
		struct identity **ids = calloc(count, sizeof(*ids));
		struct identity **sorted = calloc(count, sizeof(*sorted));
		if (storage == NULL || ids == NULL || sorted == NULL) {
			LOG(ERROR, "allocating the identities failed");
			free(storage);
			free(ids);
			free(sorted);
			return 1;
		}
		for (size_t id = 0; id < count; ++id) {
			snprintf(
				storage[id].type,
				sizeof(storage[id].type),
				"ring"
			);
			snprintf(
				storage[id].name,
				sizeof(storage[id].name),
				"service-%zu",
				id
			);
			ids[id] = &storage[id];
		}
		int failed = 0;
		for (size_t check = 0;
		     check < sizeof(checks) / sizeof(checks[0]) && !failed;
		     ++check) {
			failed = run_check(&checks[check], ids, sorted, count);
		}
		free(storage);
		free(ids);
		free(sorted);
		if (failed) {
			return 1;
		}
	}
	return 0;
}
