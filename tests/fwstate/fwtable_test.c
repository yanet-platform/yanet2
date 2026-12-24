// Worker probes must release every missed bucket, stop at expired copies
// and promote into the layer selected under the root write lock.

#include "fwmap_fixture.h"
#include "lib/statemap/fwtable.h"
#include "test_utils.h"

#include <assert.h>
#include <stdio.h>
#include <string.h>

static const uint64_t now_time = 1000000;
static uint64_t generation;
enum { map_slots = 128, map_extra = 16 };
static struct {
	fwmap_bucket_t buckets[map_slots / FWMAP_BUCKET_ENTRIES + map_extra];
	int32_t keys[map_slots];
	int32_t values[map_slots];
} arrays[4];
static union fwmap_test_header headers[4];
static fwmap_t *layers[] = {
	&headers[0].layer,
	&headers[1].layer,
	&headers[2].layer,
	&headers[3].layer,
	NULL,
};

// Each scenario borrows a suffix of four fixed, initially empty layers.
static void
reset_layers(void) {
	generation = 0;
	memset(arrays, 0, sizeof(arrays));
	memset(headers, 0, sizeof(headers));
	for (size_t idx = 0; idx < 4; ++idx) {
		*layers[idx] = fwmap_test_defaults;
		layers[idx]->index_size = map_slots;
		layers[idx]->extra_size = map_extra;
		layers[idx]->key_size = sizeof(arrays[idx].keys[0]);
		layers[idx]->value_size = sizeof(arrays[idx].values[0]);
		fwmap_test_bind(
			layers[idx],
			arrays[idx].buckets,
			arrays[idx].keys,
			arrays[idx].values
		);
		layers[idx]->promote_value_fn_id = FWMAP_PROMOTE_VALUE_KEEP_OLD;
	}
}

// Insert a key, then rotate a fresh layer on top, then run the
// suppression-path sequence on the stale key: lookup (head miss, deeper
// hit), unlock the returned lock, insert the same key again. The insert
// targets the head bucket the lookup probed first, so a leaked head
// read lock deadlocks the single-threaded test run.
static void
test_lookup_head_miss_then_insert(void) {
	fprintf(stderr, "Testing lookup head-miss lock release...\n");

	reset_layers();
	fwtable_view_t table = {
		.layers = layers + 3, .generation = &generation
	};

	int32_t key = 42, value = 4242;
	assert(fwtable_insert(&table, 0, now_time, 60, &key, &value, NULL) >= 0
	);

	// Rotation: a fresh head layer, the entry now lives one layer down.
	--table.layers;

	void *found = NULL;
	rwlock_t *lock = NULL;
	uint64_t deadline = 0;
	bool from_stale = false;
	int64_t ret = fwtable_lookup_with_deadline(
		&table, now_time, &key, &found, &lock, &deadline, &from_stale
	);
	assert(ret >= 0);
	assert(from_stale);
	if (lock) {
		rwlock_read_unlock(lock);
	}

	// The same key re-inserted, the way the sync suppression path does:
	// a non-NULL lock out-parameter makes the insert write-lock the head
	// bucket — the very bucket the lookup's first probe read-locked.
	// Completing (not hanging) proves that lock was released.
	int32_t new_value = 9;
	rwlock_t *insert_lock = NULL;
	int64_t insert_ret = fwtable_insert(
		&table, 0, now_time, 60, &key, &new_value, &insert_lock
	);
	assert(insert_ret >= 0);
	if (insert_lock) {
		rwlock_write_unlock(insert_lock);
	}

	// A full miss must release every probed lock the same way: insert
	// a key hashing into an arbitrary bucket right after a miss.
	int32_t missing = 77;
	lock = NULL;
	found = NULL;
	ret = fwtable_lookup_with_deadline(
		&table,
		now_time,
		&missing,
		&found,
		&lock,
		&deadline,
		&from_stale
	);
	assert(ret < 0);
	if (lock) {
		rwlock_read_unlock(lock);
	}
	int32_t fresh = 7;
	insert_lock = NULL;
	insert_ret = fwtable_insert(
		&table, 0, now_time, 60, &missing, &fresh, &insert_lock
	);
	assert(insert_ret >= 0);
	if (insert_lock) {
		rwlock_write_unlock(insert_lock);
	}

	fprintf(stderr, "OK\n");
}

// An entry that expired in the active layer hides the copy a stale layer
// holds of the same key.
//
// A lifetime can shrink in the active layer alone: the copy behind it
// keeps the deadline it was frozen with. Past the shorter deadline a
// lookup misses, where it used to find the copy, and an insert on the
// expired slot starts a fresh entry instead of promoting the copy. The
// table is told to keep the stale value on a promotion, so a promoted
// slot shows it.
static void
test_expired_active_entry_shadows_stale_copy(void) {
	fprintf(stderr,
		"Testing an expired active entry shadows its stale copy...\n");

	reset_layers();
	fwtable_view_t table = {
		.layers = layers + 3, .generation = &generation
	};

	int32_t key = 42, value = 4242;
	assert(fwtable_insert(&table, 0, now_time, 1000, &key, &value, NULL) >=
	       0);

	// Rotation: the entry lives one layer down with its long deadline.
	--table.layers;

	// The active layer takes the key with a shorter lifetime, the way a
	// closing connection's shrinks.
	int32_t refreshed = 7;
	assert(fwtable_insert(
		       &table, 0, now_time, 60, &key, &refreshed, NULL
	       ) >= 0);

	fwmap_t *head = table.layers[0];
	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	assert(fwtable_lookup(
		       &table, now_time, &key, &found, &lock, &from_stale
	       ) >= 0);
	if (lock) {
		rwlock_read_unlock(lock);
	}
	assert(!from_stale);
	assert(*(int32_t *)found == 4242);

	// One layer alone reads the expired key as absent, and tells it
	// apart from a key the layer does not hold.
	assert(fwmap_find_value_and_deadline(
		       head, now_time + 60, &key, &found, NULL, NULL
	       ) == FWMAP_KEY_EXPIRED);
	assert(fwmap_get_value_and_deadline(
		       head, now_time + 60, &key, &found, NULL, NULL
	       ) == -1);
	int32_t missing = 77;
	assert(fwmap_find_value_and_deadline(
		       head, now_time + 60, &missing, &found, NULL, NULL
	       ) == -1);

	// Past the shorter lifetime the table misses, though the copy
	// behind it has most of its long lifetime left.
	//
	// A miss hands back no lock, so the insert on the same bucket can
	// take its write lock.
	lock = NULL;
	assert(fwtable_lookup(
		       &table, now_time + 61, &key, &found, &lock, &from_stale
	       ) < 0);
	assert(lock == NULL);
	int32_t fresh = 9;
	rwlock_t *insert_lock = NULL;
	assert(fwtable_insert(
		       &table, 0, now_time + 61, 60, &key, &fresh, &insert_lock
	       ) >= 0);
	if (insert_lock) {
		rwlock_write_unlock(insert_lock);
	}

	// The slot holds the value of that insert alone: the copy behind it
	// was not promoted into it.
	assert(fwtable_lookup(
		       &table, now_time + 61, &key, &found, &lock, &from_stale
	       ) >= 0);
	if (lock) {
		rwlock_read_unlock(lock);
	}
	assert(!from_stale);
	assert(*(int32_t *)found == 9);

	fprintf(stderr, "OK\n");
}

// Takes and at once releases the write lock of the key's bucket in
// every layer below the active one.
//
// A read lock a search left on one of them makes the take spin, and
// the test time out.
static void
assert_stale_buckets_writable(const fwtable_view_t *table, const void *key) {
	for (size_t idx = 1; table->layers[idx] != NULL; ++idx) {
		rwlock_t *lock = NULL;
		fwmap_entry_discover(
			table->layers[idx], now_time + 61, key, &lock
		);
		rwlock_write_unlock(lock);
	}
}

// Checks the shadow of an expired entry of a stale layer with the given
// number of layers over it that hold no entry for the key.
//
// The key keeps a long lifetime in one stale layer and takes a short one
// in the layer above it. Past the short deadline a lookup must miss, an
// insert on the key must promote nothing, and both must leave no lock
// held in the layers they probed.
static void
check_expired_stale_entry_shadows(uint32_t above) {
	reset_layers();
	fwtable_view_t table = {
		.layers = layers + 3, .generation = &generation
	};

	int32_t key = 7, value = 77;
	assert(fwtable_insert(&table, 0, now_time, 1000, &key, &value, NULL) >=
	       0);

	--table.layers;
	int32_t refreshed = 7;
	assert(fwtable_insert(
		       &table, 0, now_time, 60, &key, &refreshed, NULL
	       ) >= 0);

	// Every further rotation leaves the key one layer deeper, under
	// layers that hold no entry for it.
	for (uint32_t i = 0; i < above; i++) {
		--table.layers;
	}

	// Before the short deadline the stale entry still answers.
	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	assert(fwtable_lookup(
		       &table, now_time, &key, &found, &lock, &from_stale
	       ) >= 0);
	if (lock) {
		rwlock_read_unlock(lock);
	}
	assert(from_stale);
	assert(*(int32_t *)found == 77);

	lock = NULL;
	assert(fwtable_lookup(
		       &table, now_time + 61, &key, &found, &lock, &from_stale
	       ) < 0);
	assert(lock == NULL);
	assert_stale_buckets_writable(&table, &key);

	// The active slot is fresh here, and still takes nothing from the
	// older copy.
	int32_t fresh = 9;
	assert(fwtable_insert(
		       &table, 0, now_time + 61, 60, &key, &fresh, NULL
	       ) >= 0);
	assert_stale_buckets_writable(&table, &key);
	assert(fwtable_lookup(
		       &table, now_time + 61, &key, &found, &lock, &from_stale
	       ) >= 0);
	if (lock) {
		rwlock_read_unlock(lock);
	}
	assert(!from_stale);
	assert(*(int32_t *)found == 9);
}

// An entry that expired in a stale layer hides the copies older still.
//
// A search probes the active layer, the first stale one and the deeper
// ones in turn, and ends at the first that holds the key. The expired
// entry is met by the second probe when the active layer alone is over
// it, and by the walk over the deeper ones when a second layer is: past
// its deadline neither answers a lookup, and an insert promotes nothing.
static void
test_expired_stale_entry_shadows_older_copies(void) {
	fprintf(stderr,
		"Testing an expired stale entry shadows older copies...\n");

	check_expired_stale_entry_shadows(1);
	check_expired_stale_entry_shadows(2);

	fprintf(stderr, "OK\n");
}

// Simulate activation after a writer chose a layer but before it locked.
static uint64_t
rotating_hash(const void *key, size_t key_size, uint32_t seed) {
	__atomic_store_n(&generation, 1, __ATOMIC_RELEASE);
	return fwmap_hash_fnv1a(key, key_size, seed);
}

// Simulate activation while the writer already owns its bucket.
static void
rotating_copy(void *dst, const void *src, size_t size) {
	__atomic_store_n(&generation, 1, __ATOMIC_RELEASE);
	memcpy(dst, src, size);
}

// Verifies that a rotation before locking retries in the new head,
// while a rotation under the lock still reports the layer written.
static void
test_insert_reports_the_layer_it_wrote_to(void) {
	reset_layers();
	fwtable_view_t table = {
		.layers = layers + 2,
		.generation = &generation,
		.activate_at = 1,
	};
	int32_t key = 5, value = 55;
	fwmap_t *head = NULL;
	rwlock_t *lock = NULL;

	void *saved_copy = fwmap_func_registry[FWMAP_COPY_KEY_DEFAULT];
	fwmap_func_registry[FWMAP_COPY_KEY_DEFAULT] = (void *)rotating_copy;
	int64_t idx = fwtable_insert_in_head(
		&table, 0, now_time, 60, &key, &value, &lock, &head
	);
	fwmap_func_registry[FWMAP_COPY_KEY_DEFAULT] = saved_copy;
	assert(idx >= 0);
	assert(head == layers[3]);
	assert(fwtable_layers(&table)[0] == layers[2]);
	assert(*(int32_t *)fwmap_get_value(head, (uint32_t)idx) == value);
	rwlock_write_unlock(lock);

	// Both generations used the same head until the activation. The
	// promotion must see the previous writer's value.
	int32_t next_value = 56;
	idx = fwtable_insert_in_head(
		&table, 0, now_time, 60, &key, &next_value, &lock, &head
	);
	assert(idx >= 0);
	assert(head == layers[2]);
	assert(*(int32_t *)fwmap_get_value(head, (uint32_t)idx) == value);
	rwlock_write_unlock(lock);
	idx = fwtable_insert_in_head(
		&table, 0, now_time, 60, &key, &next_value, &lock, &head
	);
	assert(idx >= 0);
	assert(head == layers[2]);
	assert(*(int32_t *)fwmap_get_value(head, (uint32_t)idx) == next_value);
	rwlock_write_unlock(lock);

	reset_layers();
	void *saved_hash = fwmap_func_registry[FWMAP_HASH_FNV1A];
	fwmap_func_registry[FWMAP_HASH_FNV1A] = (void *)rotating_hash;
	idx = fwtable_insert_in_head(
		&table, 0, now_time, 60, &key, &value, &lock, &head
	);
	fwmap_func_registry[FWMAP_HASH_FNV1A] = saved_hash;
	assert(idx >= 0);
	assert(head == layers[2]);
	assert(fwmap_empty(layers[3]));
	rwlock_write_unlock(lock);
	assert_stale_buckets_writable(&table, &key);

	// An insert into a table with no head reports no layer.
	fwtable_view_t empty = {
		.layers = layers + 4, .generation = &generation
	};
	head = (fwmap_t *)1;
	lock = NULL;
	assert(fwtable_insert_in_head(
		       &empty, 0, now_time, 60, &key, &value, &lock, &head
	       ) < 0);
	assert(head == NULL);

	// A head layer with no room left fails the same way, with the bucket
	// lock still held by the caller.
	//
	// Every insert before that one reports the layer it filled.
	fwtable_view_t full = {.layers = layers + 3, .generation = &generation};
	uint32_t inserted = 0;
	for (; inserted <= layers[3]->index_size; ++inserted) {
		head = (fwmap_t *)1;
		lock = NULL;
		if (fwtable_insert_in_head(
			    &full,
			    0,
			    now_time,
			    60,
			    &inserted,
			    &value,
			    &lock,
			    &head
		    ) < 0) {
			break;
		}
		assert(head == layers[3]);
		rwlock_write_unlock(lock);
	}
	assert(inserted <= layers[3]->index_size);
	assert(head == NULL);
	// The bucket lock is the caller's to release: it is still held.
	assert(atomic_load(&lock->cnt) == YANET_RWLOCK_WRITE);
	rwlock_write_unlock(lock);

	fprintf(stderr, "OK\n");
}

int
main(void) {
	printf("%s%s=== FWTable Lock Tests ===%s\n\n", C_BOLD, C_WHITE, C_RESET
	);

	test_lookup_head_miss_then_insert();
	test_expired_active_entry_shadows_stale_copy();
	test_expired_stale_entry_shadows_older_copies();
	test_insert_reports_the_layer_it_wrote_to();

	printf("\n%s%s=== All tests passed ===%s\n", C_BOLD, C_GREEN, C_RESET);
	return EXIT_SUCCESS;
}
