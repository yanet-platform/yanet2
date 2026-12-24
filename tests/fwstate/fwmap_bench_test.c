#include "fwmap_fixture.h"
#include "test_utils.h"
#include <assert.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define NUM_REPETITIONS 10
#define L3_CACHE_SIZE (32ULL * 1024 * 1024) // 32MB typical L3 cache

volatile uint64_t now = 0; // For testing purposes it's fine.
const uint64_t ttl = 50000;

void
benchmark_performance(void) {
	printf("\nPerformance benchmark:\n");
	const uint16_t worker_idx = 0;

	// Allow one overflow bucket per two roots at full capacity.
	enum { index_size = L3_CACHE_SIZE / sizeof(int32_t) / 2 };
	static struct {
		fwmap_bucket_t
			buckets[index_size / FWMAP_BUCKET_ENTRIES +
				index_size / 8];
		int32_t keys[index_size];
		int32_t values[index_size];
	} arrays;
	union fwmap_test_header header = {0};
	fwmap_t *map = &header.layer;
	*map = fwmap_test_defaults;
	map->index_size = index_size;
	map->extra_size = index_size / 8;
	map->key_size = sizeof(arrays.keys[0]);
	map->value_size = sizeof(arrays.values[0]);
	fwmap_test_bind(map, arrays.buckets, arrays.keys, arrays.values);
	memset(&arrays, 0, sizeof(arrays));

	// Benchmark insertions.
	double start = get_time();
	for (int32_t j = 0; j < NUM_REPETITIONS; j++) {
		for (int32_t i = 0; i < index_size; i++) {
			int32_t key = i;
			int32_t value = i;
			int64_t ret = fwmap_put(
				map, worker_idx, now, ttl, &key, &value, NULL
			);
			if (ret < 0) {
				printf("L%d: failed to insert key %d on "
				       "repetition %d\n",
				       __LINE__,
				       i,
				       j + 1);
				assert(false);
				exit(1);
			}
		}
	}
	double end = get_time();
	size_t total_elements = map->counters[0].total_elements;
	assert(total_elements == (size_t)index_size);
	double insert_time = (end - start) / (double)NUM_REPETITIONS;
	double insert_throughput = index_size / insert_time;
	printf("  Inserted %s items in %.3f seconds %s(%s ops/sec)%s\n",
	       numfmt(index_size),
	       insert_time,
	       C_CYAN,
	       numfmt((size_t)insert_throughput),
	       C_RESET);

	// Benchmark lookups.
	start = get_time();
	volatile uint64_t checksum = 0; // Prevent compiler optimization.
	for (int32_t j = 0; j < NUM_REPETITIONS; j++) {
		for (int32_t i = 0; i < index_size; i++) {
			int32_t key = i;
			int32_t *value;
			int64_t get_ok = fwmap_get(
				map, now, &key, (void **)&value, NULL
			);
			if (get_ok < 0) {
				printf("failed to get key: %d at L%d",
				       key,
				       __LINE__);
				assert(false);
				exit(1);
			}
			if (j == 0) {

				checksum +=
					*value; // Force compiler to actually
						// use the read value.
			}
		}
	}
	end = get_time();
	// Use checksum to prevent dead code elimination.
	if (checksum == 0) {
		printf("Unexpected checksum\n");
		assert(false);
		exit(1);
	}
	double lookup_time = ((double)(end - start)) / (double)NUM_REPETITIONS;
	double lookup_throughput = index_size / lookup_time;
	printf("  Looked up %s items in %.3f seconds %s(%s ops/sec)%s\n",
	       numfmt(index_size),
	       lookup_time,
	       C_CYAN,
	       numfmt((size_t)lookup_throughput),
	       C_RESET);

	// Print statistics.
	fwmap_stats_t stats = fwmap_get_stats(map);
	printf("  Final statistics:\n");
	printf("    Total elements: %s\n", numfmt(stats.total_elements));
	printf("    Index size: %u\n", stats.index_size);
	printf("    Max chain length: %u\n", stats.max_chain_length);
	printf("    Memory used: %zu KiB\n", stats.memory_used / 1024);
}

int
main() {
	printf("%s%s=== FWMap Single Threaded Benchmark ===%s\n\n",
	       C_BOLD,
	       C_WHITE,
	       C_RESET);

	printf("%s%s=== Single-threaded Tests ===%s\n", C_BOLD, C_BLUE, C_RESET
	);
	benchmark_performance();

	printf("\n%s%s=== All tests PASSED ===%s\n", C_BOLD, C_GREEN, C_RESET);
	return 0;
}
