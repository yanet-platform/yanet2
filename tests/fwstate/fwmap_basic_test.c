/*
 * FWMap Basic Functionality Tests
 *
 * Tests core operations of the TTL-based hash map implementation including
 * insertion, retrieval, updates, and collision handling under various
 * conditions.
 */

#include "fwmap_fixture.h"
#include "test_utils.h"

#include <assert.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define DEFAULT_TTL 50000
#define WORKER_ID 0

/* Global time counter for TTL expiration testing */
volatile uint64_t now = 0;

// The largest collision scenario uses 1024 slots and 1024 overflow buckets.
static union fwmap_test_header header;
static fwmap_bucket_t buckets[1024 / FWMAP_BUCKET_ENTRIES + 1024];
static int32_t keys[1024], values[1024];

static fwmap_t *
reset_int_map(uint32_t slots, uint32_t overflow) {
	assert(slots <= sizeof(keys) / sizeof(keys[0]));
	assert(overflow <= 1024);
	memset(&header, 0, sizeof(header));
	memset(buckets, 0, sizeof(buckets));
	memset(keys, 0, sizeof(keys));
	memset(values, 0, sizeof(values));
	fwmap_t *map = &header.layer;
	*map = fwmap_test_defaults;
	map->index_size = slots;
	map->extra_size = overflow;
	map->key_size = sizeof(keys[0]);
	map->value_size = sizeof(values[0]);
	fwmap_test_bind(map, buckets, keys, values);
	return map;
}

/*
 * An update replaces a value without growing the map.
 */
static void
test_lifecycle(void) {
	printf("\n--- Lifecycle Test ---\n");
	fwmap_t *map = reset_int_map(128, 8);
	map->hash_seed = 0x12345678;
	assert(fwmap_empty(map));
	assert(fwmap_size(map) == 0);

	/* Insert first entry */
	int32_t k1 = 777, v1 = 100;
	int64_t ret =
		fwmap_put(map, WORKER_ID, now, DEFAULT_TTL, &k1, &v1, NULL);
	assert(ret >= 0);
	assert(fwmap_size(map) == 1);
	assert(!fwmap_empty(map));

	/* Retrieve and verify */
	int32_t *retrieved = NULL;
	ret = fwmap_get(map, now, &k1, (void **)&retrieved, NULL);
	assert(ret >= 0);
	assert(*retrieved == 100);

	/* Update existing entry */
	int32_t v2 = 200;
	ret = fwmap_put(map, WORKER_ID, now, DEFAULT_TTL, &k1, &v2, NULL);
	assert(ret >= 0);
	assert(fwmap_size(map) == 1); /* Size remains 1 on update */

	ret = fwmap_get(map, now, &k1, (void **)&retrieved, NULL);
	assert(ret >= 0);
	assert(*retrieved == 200);

	printf("  Lifecycle test passed\n");
}

/*
 * Test bulk operations with sequential keys.
 * Verifies map can handle moderate load and maintains consistency.
 */
static void
test_bulk_operations(void) {
	printf("\n--- Bulk Operations Test ---\n");
	fwmap_t *map = reset_int_map(256, 16);

	/* Insert 100 sequential entries */
	const size_t num_entries = 100;
	for (size_t i = 0; i < num_entries; i++) {
		int32_t key = i;
		int32_t value = i * 10;
		int64_t ret = fwmap_put(
			map, WORKER_ID, now, DEFAULT_TTL, &key, &value, NULL
		);
		assert(ret >= 0);
	}

	assert(fwmap_size(map) == num_entries);

	/* Verify all entries are retrievable with correct values */
	for (size_t i = 0; i < num_entries; i++) {
		int32_t key = i;
		int32_t *value = NULL;
		int64_t ret = fwmap_get(map, now, &key, (void **)&value, NULL);
		assert(ret >= 0);
		assert(*value == (int32_t)(i * 10));
	}

	/* Update subset of entries */
	for (size_t i = 0; i < num_entries; i += 10) {
		int32_t key = i;
		int32_t new_value = i * 100;
		int64_t ret = fwmap_put(
			map, WORKER_ID, now, DEFAULT_TTL, &key, &new_value, NULL
		);
		assert(ret >= 0);
	}

	/* Verify updates took effect */
	for (size_t i = 0; i < num_entries; i++) {
		int32_t key = i;
		int32_t *value = NULL;
		int64_t ret = fwmap_get(map, now, &key, (void **)&value, NULL);
		assert(ret >= 0);

		int32_t expected = (i % 10 == 0) ? i * 100 : i * 10;
		assert(*value == expected);
	}

	printf("  Bulk operations test passed\n");
}

/*
 * Custom hash function that forces all keys to collide.
 * Used to stress-test collision handling and chaining logic.
 */
static uint64_t
collision_hash(const void *key, size_t key_size, uint32_t seed) {
	(void)key;
	(void)key_size;
	(void)seed;
	return 0x12345678ULL;
}

/*
 * Test collision handling by forcing all entries into same bucket chain.
 * Verifies that chaining works correctly and all entries remain accessible.
 */
static void
test_collision_chains(void) {
	printf("\n--- Collision Handling Test ---\n");
	fwmap_t *map = reset_int_map(1024, 1024);
	/* Temporarily replace hash function to force collisions */
	void *original_hash = fwmap_func_registry[FWMAP_HASH_FNV1A];
	fwmap_func_registry[FWMAP_HASH_FNV1A] = (void *)collision_hash;

	/* Insert many entries that will all collide */
	const size_t collision_count = 1000;
	for (size_t i = 0; i < collision_count; i++) {
		int32_t key = i;
		int32_t value = i * 2;
		int64_t ret = fwmap_put(
			map, WORKER_ID, now, DEFAULT_TTL, &key, &value, NULL
		);
		assert(ret >= 0);
	}

	assert(fwmap_size(map) == collision_count);

	/* Verify all colliding entries are still retrievable */
	for (size_t i = 0; i < collision_count; i++) {
		int32_t key = i;
		int32_t *value = NULL;
		int64_t ret = fwmap_get(map, now, &key, (void **)&value, NULL);
		assert(ret >= 0);
		assert(*value == (int32_t)(i * 2));
	}

	/* Check chain statistics */
	size_t max_chain = fwmap_max_chain_length(map);
	printf("    Max chain length: %zu entries\n", max_chain);
	assert(max_chain > 0); /* Must have chaining due to forced collisions */

	fwmap_stats_t stats = fwmap_get_stats(map);
	printf("    Memory usage: %zu bytes\n", stats.memory_used);

	/* Restore original hash function */
	fwmap_func_registry[FWMAP_HASH_FNV1A] = original_hash;

	printf("  Collision handling test passed\n");
}

/*
 * Test TTL expiration behavior.
 * Verifies that expired entries are not returned by get operations.
 */
static void
test_ttl_expiration(void) {
	printf("\n--- TTL Expiration Test ---\n");
	fwmap_t *map = reset_int_map(128, 8);

	/* Insert entry with short TTL */
	int32_t key = 42;
	int32_t value = 999;
	uint64_t short_ttl = 100;
	int64_t ret =
		fwmap_put(map, WORKER_ID, now, short_ttl, &key, &value, NULL);
	assert(ret >= 0);

	/* Entry should be retrievable before expiration */
	int32_t *retrieved = NULL;
	ret = fwmap_get(map, now, &key, (void **)&retrieved, NULL);
	assert(ret >= 0);
	assert(*retrieved == 999);

	/* Advance time past TTL */
	now += short_ttl + 1;

	/* Entry should no longer be retrievable */
	ret = fwmap_get(map, now, &key, (void **)&retrieved, NULL);
	assert(ret < 0); /* Must fail to find expired entry */

	printf("  TTL expiration test passed\n");
}

/*
 * Test direct entry access for zero-copy operations.
 */
static void
test_entry_access(void) {
	printf("\n--- Entry Access Test ---\n");
	fwmap_t *map = reset_int_map(128, 8);

	/* Get entry for new key - should allocate slot */
	int32_t key = 42;
	fwmap_entry_t entry =
		fwmap_entry(map, WORKER_ID, now, DEFAULT_TTL, &key, NULL);
	assert(entry.key != NULL);
	assert(entry.value != NULL);
	assert(entry.empty); /* Entry is newly allocated */

	/* Write directly to entry */
	*(int32_t *)entry.key = key;
	*(int32_t *)entry.value = 1000;

	/* Verify via get */
	int32_t *retrieved = NULL;
	int64_t ret = fwmap_get(map, now, &key, (void **)&retrieved, NULL);
	assert(ret >= 0);
	assert(*retrieved == 1000);

	/* Get entry for existing key - should return same slot */
	entry = fwmap_entry(map, WORKER_ID, now, DEFAULT_TTL, &key, NULL);
	assert(!entry.empty); /* Entry already exists */
	assert(*(int32_t *)entry.value == 1000);

	/* Update in place */
	*(int32_t *)entry.value = 2000;

	ret = fwmap_get(map, now, &key, (void **)&retrieved, NULL);
	assert(ret >= 0);
	assert(*retrieved == 2000);

	printf("  Entry access test passed\n");
}

// Exercise reads and updates with large key and value arrays.
static void
test_capacity_limits(void) {
	printf("\n--- Capacity Limits Test ---\n");
	enum { slots = 65536, extra = 4096 };
	static fwmap_bucket_t
		large_buckets[slots / FWMAP_BUCKET_ENTRIES + extra];
	typedef uint64_t large_key[256];
	typedef uint64_t large_value[512];
	static large_key large_keys[slots];
	static large_value large_values[slots];
	union fwmap_test_header large_header = {0};
	fwmap_t *map = &large_header.layer;
	*map = fwmap_test_defaults;
	map->index_size = slots;
	map->extra_size = extra;
	map->key_size = sizeof(large_keys[0]);
	map->value_size = sizeof(large_values[0]);
	fwmap_test_bind(map, large_buckets, large_keys, large_values);
	map->hash_seed = 0x42;

	const size_t capacity = map->index_size;
	printf("    Keys: %zu bytes, values: %zu bytes\n",
	       capacity * map->key_size,
	       capacity * map->value_size);

	large_key key_buf;
	large_value val_buf;

	/* Fill to 90% capacity */
	const size_t target = (capacity * 9 + 9) / 10;
	size_t inserted = 0;
	size_t failed = 0;
	size_t last_key = 0;

	for (size_t i = 0; i < capacity && inserted < target; i++) {
		memset(key_buf, 0, map->key_size);
		memset(val_buf, 0, map->value_size);
		key_buf[0] = i;
		val_buf[0] = i * 7;

		int64_t ret = fwmap_put(
			map, WORKER_ID, now, DEFAULT_TTL, key_buf, val_buf, NULL
		);
		if (ret >= 0) {
			last_key = i;
			inserted++;
		} else {
			failed++;
		}
	}

	size_t fill_pct = (inserted * 100) / capacity;
	printf("    Filled: %zu/%zu entries (%zu%%, %zu failed)\n",
	       inserted,
	       capacity,
	       fill_pct,
	       failed);
	assert(fill_pct >= 85); /* Must achieve at least 85% fill rate */

	/* Verify sample entries across the key range. */
	size_t verified = 0;
	for (size_t i = 0; i < inserted; i += 2000) {
		memset(key_buf, 0, map->key_size);
		key_buf[0] = i;

		void *value = NULL;
		int64_t ret = fwmap_get(map, now, key_buf, &value, NULL);
		if (ret >= 0) {
			assert(*(uint64_t *)value == i * 7);
			verified++;
		}
	}
	printf("    Verified %zu sample entries\n", verified);

	/* Test update at high capacity */
	memset(key_buf, 0, map->key_size);
	memset(val_buf, 0, map->value_size);
	key_buf[0] = last_key;
	val_buf[0] = 999999;

	int64_t ret = fwmap_put(
		map, WORKER_ID, now, DEFAULT_TTL, key_buf, val_buf, NULL
	);
	assert(ret >= 0);

	void *updated = NULL;
	ret = fwmap_get(map, now, key_buf, &updated, NULL);
	assert(ret >= 0);
	assert(*(uint64_t *)updated == 999999);

	fwmap_stats_t stats = fwmap_get_stats(map);
	assert(stats.total_elements == inserted);
	printf("    Stats: %lu entries, %u max chain, %zu bytes\n",
	       stats.total_elements,
	       stats.max_chain_length,
	       stats.memory_used);

	printf("  Capacity limits test passed\n");
}

static void
test_overwrite(void) {
	printf("\n--- Overwrite Test ---\n");
	fwmap_t *map = reset_int_map(32, 2);
	map->hash_seed = 0x12345678;
	assert(fwmap_empty(map));
	assert(fwmap_size(map) == 0);

	for (int32_t k = 0; k < 4096; ++k) {
		int64_t ret = fwmap_put(map, WORKER_ID, k, 3, &k, &k, NULL);
		assert(ret >= 0);
	}

	for (int32_t k = 4094; k < 4096; ++k) {
		int32_t *retrieved = NULL;
		int64_t ret =
			fwmap_get(map, now, &k, (void **)&retrieved, NULL);
		assert(ret >= 0);
		assert(*retrieved == k);
	}

	printf("  Rewrite test passed\n");
}

int
main(void) {
	printf("%s%s=== FWMap Basic Tests ===%s\n\n", C_BOLD, C_WHITE, C_RESET);

	printf("%s%sRunning test suite...%s\n", C_BOLD, C_BLUE, C_RESET);

	test_overwrite();
	test_lifecycle();
	test_bulk_operations();
	test_collision_chains();
	test_ttl_expiration();
	test_entry_access();
	test_capacity_limits();

	printf("\n%s%s=== All tests passed ===%s\n", C_BOLD, C_GREEN, C_RESET);
	return EXIT_SUCCESS;
}
