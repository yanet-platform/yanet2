// Regression tests for the fwtable layer chain: head-miss lock discipline,
// the expired-entry shadow, reclamation, and the layer an insert reports.
//
// A lookup that misses the head layer and probes deeper layers must
// release the head bucket's read lock before the deeper probes store
// their own lock through the same out-parameter. Without that release
// the head lock leaks, and the same thread's later fwtable_insert on
// the same key write-locks that bucket and spins forever on its own
// read lock — the exact sequence a post-rotation sync packet drives.

#include "lib/statemap/fwtable.h"
#include "test_utils.h"
#include <assert.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define ARENA_SIZE_MB 16
#define ARENA_SIZE (1 << 20) * ARENA_SIZE_MB

static uint64_t now_time = 1000000;

static fwmap_config_t
table_test_config(void) {
	return (fwmap_config_t){
		.key_size = sizeof(int),
		.value_size = sizeof(int),
		.hash_seed = 0xdeadbeef,
		.worker_count = 1,
		.index_size = 128,
		.extra_bucket_count = 16,
	};
}

// Insert a key, then rotate a fresh layer on top, then run the
// suppression-path sequence on the stale key: lookup (head miss, deeper
// hit), unlock the returned lock, insert the same key again. The insert
// targets the head bucket the lookup probed first, so a leaked head
// read lock deadlocks the single-threaded test run.
static void
test_lookup_head_miss_then_insert(void *arena) {
	fprintf(stderr, "Testing lookup head-miss lock release...\n");

	struct memory_context *ctx =
		init_context_from_arena(arena, ARENA_SIZE, "fwtable_locks");

	fwmap_config_t config = table_test_config();

	fwtable_t table = {0};
	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);

	int key = 42, value = 4242;
	assert(fwtable_insert(&table, 0, now_time, 60, &key, &value, NULL) >= 0
	);

	// Rotation: a fresh head layer, the entry now lives one layer down.
	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);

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
	int new_value = 9;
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
	int missing = 77;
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
	int fresh = 7;
	insert_lock = NULL;
	insert_ret = fwtable_insert(
		&table, 0, now_time, 60, &missing, &fresh, &insert_lock
	);
	assert(insert_ret >= 0);
	if (insert_lock) {
		rwlock_write_unlock(insert_lock);
	}

	// Teardown: free both layers.
	fwmap_t *layer = ADDR_OF(&table.head);
	while (layer != NULL) {
		fwmap_t *next = (fwmap_t *)ADDR_OF(&layer->next);
		fwmap_free(layer, ctx);
		layer = next;
	}

	verify_memory_leaks(ctx, "fwtable_locks");
	fprintf(stderr, "OK\n");
}

// A chain that has never rotated offers nothing to reclaim, and neither
// does one whose oldest layer is still live. Only once that layer has
// drained, or once a previous round parked something, does the
// predicate report work — the caller pays generation barriers on its
// word, so a false positive costs a wasted round and a false negative
// strands a layer.
static void
test_reclaimable_predicate(void *arena) {
	fprintf(stderr, "Testing reclaimable predicate...\n");

	struct memory_context *ctx =
		init_context_from_arena(arena, ARENA_SIZE, "fwtable_reclaim");

	fwmap_config_t config = table_test_config();
	fwtable_t table = {0};

	assert(!fwtable_has_reclaimable(&table, now_time));

	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);
	assert(!fwtable_has_reclaimable(&table, now_time));
	assert(fwtable_stale_count(&table) == 0);

	// Rotation leaves the first layer behind the head carrying no
	// entries, so its deadline is already behind us.
	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);
	assert(fwtable_has_reclaimable(&table, now_time));

	assert(fwtable_unlink_stale_cp(&table, now_time) == 0);
	assert(fwtable_stale_count(&table) == 1);
	assert(fwtable_has_reclaimable(&table, now_time));

	fwtable_free_stale(&table, ctx);
	assert(fwtable_stale_count(&table) == 0);
	assert(!fwtable_has_reclaimable(&table, now_time));

	fprintf(stderr, "OK\n");
}

// A tail layer that still holds a live entry is not reclaimable.
//
// Rotation alone does not release the layer behind the head: it keeps
// answering lookups until every deadline in it has passed, so the
// predicate has to weigh the entries and not just the shape of the chain.
static void
test_reclaimable_predicate_live_tail(void *arena) {
	fprintf(stderr, "Testing reclaimable predicate with a live tail...\n");

	struct memory_context *ctx =
		init_context_from_arena(arena, ARENA_SIZE, "fwtable_live_tail");

	fwmap_config_t config = table_test_config();
	fwtable_t table = {0};

	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);

	int key = 7, value = 77;
	assert(fwtable_insert(&table, 0, now_time, 60, &key, &value, NULL) >= 0
	);

	// Rotation moves the live entry one layer down, where reclamation
	// looks for drained layers.
	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);

	assert(!fwtable_has_reclaimable(&table, now_time));
	assert(!fwtable_has_reclaimable(&table, now_time + 59));

	// The decision and the predicate must agree: neither releases a
	// layer whose last entry outlives the time asked about.
	assert(fwtable_unlink_stale_cp(&table, now_time + 59) == 0);
	assert(fwtable_stale_count(&table) == 0);

	assert(fwtable_has_reclaimable(&table, now_time + 60));
	assert(fwtable_unlink_stale_cp(&table, now_time + 60) == 0);
	assert(fwtable_stale_count(&table) == 1);

	fwtable_free_stale(&table, ctx);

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
test_expired_active_entry_shadows_stale_copy(void *arena) {
	fprintf(stderr,
		"Testing an expired active entry shadows its stale copy...\n");

	struct memory_context *ctx =
		init_context_from_arena(arena, ARENA_SIZE, "fwtable_shadow");

	fwmap_config_t config = table_test_config();
	config.promote_value_fn_id = FWMAP_PROMOTE_VALUE_KEEP_OLD;

	fwtable_t table = {0};
	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);

	int key = 42, value = 4242;
	assert(fwtable_insert(&table, 0, now_time, 1000, &key, &value, NULL) >=
	       0);

	// Rotation: the entry lives one layer down with its long deadline.
	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);

	// The active layer takes the key with a shorter lifetime, the way a
	// closing connection's shrinks.
	int refreshed = 7;
	assert(fwtable_insert(
		       &table, 0, now_time, 60, &key, &refreshed, NULL
	       ) >= 0);

	fwmap_t *head = ADDR_OF(&table.head);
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
	assert(*(int *)found == 4242);

	// One layer alone reads the expired key as absent, and tells it
	// apart from a key the layer does not hold.
	assert(fwmap_find_value_and_deadline(
		       head, now_time + 60, &key, &found, NULL, NULL
	       ) == FWMAP_KEY_EXPIRED);
	assert(fwmap_get_value_and_deadline(
		       head, now_time + 60, &key, &found, NULL, NULL
	       ) == -1);
	int missing = 77;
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
	int fresh = 9;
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
	assert(*(int *)found == 9);

	fwmap_t *layer = head;
	while (layer != NULL) {
		fwmap_t *next = (fwmap_t *)ADDR_OF(&layer->next);
		fwmap_free(layer, ctx);
		layer = next;
	}

	verify_memory_leaks(ctx, "fwtable_shadow");
	fprintf(stderr, "OK\n");
}

// Takes and at once releases the write lock of the key's bucket in
// every layer below the active one.
//
// A read lock a search left on one of them makes the take spin, and
// the test time out.
static void
assert_stale_buckets_writable(fwtable_t *table, const void *key) {
	fwmap_t *head = ADDR_OF(&table->head);
	fwmap_t *layer = (fwmap_t *)ATOMIC_ADDR_OF(&head->next);
	while (layer != NULL) {
		fwmap_t *next = (fwmap_t *)ATOMIC_ADDR_OF(&layer->next);
		rwlock_t *lock = NULL;
		fwmap_entry_discover(layer, now_time + 61, key, &lock);
		rwlock_write_unlock(lock);
		layer = next;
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
check_expired_stale_entry_shadows(
	void *arena, unsigned above, const char *name
) {
	struct memory_context *ctx =
		init_context_from_arena(arena, ARENA_SIZE, name);

	fwmap_config_t config = table_test_config();
	config.promote_value_fn_id = FWMAP_PROMOTE_VALUE_KEEP_OLD;

	fwtable_t table = {0};
	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);

	int key = 7, value = 77;
	assert(fwtable_insert(&table, 0, now_time, 1000, &key, &value, NULL) >=
	       0);

	assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);
	int refreshed = 7;
	assert(fwtable_insert(
		       &table, 0, now_time, 60, &key, &refreshed, NULL
	       ) >= 0);

	// Every further rotation leaves the key one layer deeper, under
	// layers that hold no entry for it.
	for (unsigned i = 0; i < above; i++) {
		assert(fwtable_insert_layer_cp(&table, &config, ctx) == 0);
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
	assert(*(int *)found == 77);

	lock = NULL;
	assert(fwtable_lookup(
		       &table, now_time + 61, &key, &found, &lock, &from_stale
	       ) < 0);
	assert(lock == NULL);
	assert_stale_buckets_writable(&table, &key);

	// The active slot is fresh here, and still takes nothing from the
	// older copy.
	int fresh = 9;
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
	assert(*(int *)found == 9);

	fwmap_t *layer = ADDR_OF(&table.head);
	while (layer != NULL) {
		fwmap_t *next = (fwmap_t *)ADDR_OF(&layer->next);
		fwmap_free(layer, ctx);
		layer = next;
	}

	verify_memory_leaks(ctx, name);
}

// An entry that expired in a stale layer hides the copies older still.
//
// A search probes the active layer, the first stale one and the deeper
// ones in turn, and ends at the first that holds the key. The expired
// entry is met by the second probe when the active layer alone is over
// it, and by the walk over the deeper ones when a second layer is: past
// its deadline neither answers a lookup, and an insert promotes nothing.
static void
test_expired_stale_entry_shadows_older_copies(void *arena) {
	fprintf(stderr,
		"Testing an expired stale entry shadows older copies...\n");

	check_expired_stale_entry_shadows(arena, 1, "fwtable_shadow2");
	check_expired_stale_entry_shadows(arena, 2, "fwtable_shadow3");

	fprintf(stderr, "OK\n");
}

// The table, config and context the rotating hash callback of the
// insert-reporting test publishes a layer onto and its owed rotations.
static fwtable_t *rotating_table = NULL;
static fwmap_config_t rotating_config;
static struct memory_context *rotating_context = NULL;
static int rotations_due = 0;
static fwmap_hash_fn_t saved_hash = NULL;

// The default hash, then a rotation of the table under test when one
// is owed.
//
// A layer is published as the head while the insert runs: the insert
// has chosen the layer it writes to and has yet to find an entry
// there. Any read of the head past this point names a layer nothing
// was written to. One rotation is owed per insert, and an insert that
// looks behind the head hashes a second time.
static uint64_t
rotating_hash(const void *key, size_t key_size, uint32_t seed) {
	uint64_t hash = saved_hash(key, key_size, seed);
	if (rotations_due == 0) {
		return hash;
	}
	rotations_due -= 1;
	assert(fwtable_insert_layer_cp(
		       rotating_table, &rotating_config, rotating_context
	       ) == 0);
	return hash;
}

// Frees the layers of the live chain, and leaves the ones parked as
// stale to the caller.
static void
free_layers(fwtable_t *table, struct memory_context *ctx) {
	fwmap_t *layer = ADDR_OF(&table->head);
	while (layer != NULL) {
		fwmap_t *next = (fwmap_t *)ADDR_OF(&layer->next);
		fwmap_free(layer, ctx);
		layer = next;
	}
}

// Verifies that an insert reports the layer it wrote to, where its entry
// is read back from, and no layer when it fails.
//
// A caller that reads its entry back from the head it loads itself
// misses it once a layer is published as the head while the insert ran:
// the head is then the new layer, which holds nothing of this insert.
static void
test_insert_reports_the_layer_it_wrote_to(void *arena) {
	fprintf(stderr, "Testing insert reporting its layer...\n");

	struct memory_context *ctx = init_context_from_arena(
		arena, ARENA_SIZE, "fwtable_insert_head"
	);

	fwtable_t table = {0};
	// Every layer keeps the old value on promotion, so the entry the
	// second insert leaves tells which exit it took.
	rotating_config = table_test_config();
	rotating_config.promote_value_fn_id = FWMAP_PROMOTE_VALUE_KEEP_OLD;
	saved_hash = (fwmap_hash_fn_t)fwmap_func_registry[FWMAP_HASH_FNV1A];
	fwmap_func_registry[FWMAP_HASH_FNV1A] = (void *)rotating_hash;
	rotating_table = &table;
	rotating_context = ctx;
	assert(fwtable_insert_layer_cp(&table, &rotating_config, ctx) == 0);
	fwmap_t *written_to = ADDR_OF(&table.head);

	int key = 5, value = 55;
	fwmap_t *head = NULL;
	rwlock_t *lock = NULL;
	rotations_due = 1;
	int64_t idx = fwtable_insert_in_head(
		&table, 0, now_time, 60, &key, &value, &lock, &head
	);
	assert(idx >= 0);
	assert(lock != NULL);
	rwlock_write_unlock(lock);

	// The rotation landed inside the insert: the head moved on.
	assert(ADDR_OF(&table.head) != written_to);
	// The reported layer is the one the entry was written to.
	assert(head == written_to);
	assert(((int *)fwmap_get_value(head, (uint32_t)idx))[0] == 55);

	// A key that lives behind the head takes the other exit of an
	// insert: a fresh entry in the head, then an early return.
	//
	// That exit reports the layer it wrote to as well, with the head
	// moved on meanwhile; and the entry holds the old value promoted
	// into it, not the new one.
	fwmap_t *top = ADDR_OF(&table.head);
	head = NULL;
	lock = NULL;
	int next_value = 56;
	rotations_due = 1;
	int64_t promoted = fwtable_insert_in_head(
		&table, 0, now_time, 60, &key, &next_value, &lock, &head
	);
	assert(promoted >= 0);
	assert(ADDR_OF(&table.head) != top);
	assert(head == top);
	rwlock_write_unlock(lock);
	assert(((int *)fwmap_get_value(top, (uint32_t)promoted))[0] == 55);

	// A key the head already holds is updated in place, and that
	// insert reports its layer with the head moved on meanwhile.
	fwtable_t held = {0};
	assert(fwtable_insert_layer_cp(&held, &rotating_config, ctx) == 0);
	fwmap_t *held_layer = ADDR_OF(&held.head);
	assert(fwtable_insert(&held, 0, now_time, 60, &key, &value, NULL) >= 0);
	rotating_table = &held;
	head = NULL;
	lock = NULL;
	rotations_due = 1;
	int64_t updated = fwtable_insert_in_head(
		&held, 0, now_time, 60, &key, &next_value, &lock, &head
	);
	assert(updated >= 0);
	assert(ADDR_OF(&held.head) != held_layer);
	assert(head == held_layer);
	rwlock_write_unlock(lock);
	assert(((int *)fwmap_get_value(held_layer, (uint32_t)updated))[0] ==
	       next_value);

	fwmap_func_registry[FWMAP_HASH_FNV1A] = (void *)saved_hash;
	rotating_table = NULL;
	rotating_context = NULL;

	// An insert into a table with no head reports no layer.
	fwtable_t empty = {0};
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
	fwmap_config_t config = table_test_config();
	fwtable_t full = {0};
	assert(fwtable_insert_layer_cp(&full, &config, ctx) == 0);
	int inserted = 0;
	for (; inserted <= (int)config.index_size; ++inserted) {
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
		assert(head == ADDR_OF(&full.head));
		rwlock_write_unlock(lock);
	}
	assert(inserted <= (int)config.index_size);
	assert(head == NULL);
	// The bucket lock is the caller's to release: it is still held.
	assert(atomic_load(&lock->cnt) == YANET_RWLOCK_WRITE);
	rwlock_write_unlock(lock);

	free_layers(&full, ctx);
	free_layers(&held, ctx);
	free_layers(&table, ctx);

	verify_memory_leaks(ctx, "fwtable_insert_head");
	fprintf(stderr, "OK\n");
}

int
main(void) {
	printf("%s%s=== FWTable Lock Tests ===%s\n\n", C_BOLD, C_WHITE, C_RESET
	);

	void *arena = allocate_locked_memory(ARENA_SIZE);
	if (!arena) {
		fprintf(stderr,
			"Failed to allocate %dMB test arena\n",
			ARENA_SIZE_MB);
		return EXIT_FAILURE;
	}

	test_lookup_head_miss_then_insert(arena);
	test_reclaimable_predicate(arena);
	test_reclaimable_predicate_live_tail(arena);
	test_expired_active_entry_shadows_stale_copy(arena);
	test_expired_stale_entry_shadows_older_copies(arena);
	test_insert_reports_the_layer_it_wrote_to(arena);

	free_arena(arena, ARENA_SIZE);

	printf("\n%s%s=== All tests passed ===%s\n", C_BOLD, C_GREEN, C_RESET);
	return EXIT_SUCCESS;
}
