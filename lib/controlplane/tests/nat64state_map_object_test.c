/*
 * Tests for the nat64state map objects: the lan and wan tables of a map
 * link per worker like the v4/v6 families.
 *
 * Their sessions keep their identity across refreshes through the
 * nat64state value ops, keep their creation time across a refresh made on
 * finding no entry, and latch their establishment across a refresh that
 * omits it. The map is a stand-in laid out by hand, as the fuzzers lay out
 * theirs: real tables in the agent's memory and one worker's stash. The
 * test links the fwstate callback registry itself.
 */

#include "api/agent.h"

#include "common/memory.h"
#include "common/memory_block.h"
#include "common/test_assert.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_object.h"
#include "lib/controlplane/config/zone.h"

#include "objects/fwstate/api/fwstate_map_nat64_object.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"

#include "lib/logging/log.h"

#include <errno.h>
#include <stdio.h>
#include <string.h>

#define NAT64STATE_TEST_MEMORY_LIMIT (2u * 1024u * 1024u)

// Records the stand-in map's one worker stashes.
#define NAT64STATE_TEST_STASH_RECORDS 4

// The stand-in map, its one worker's stash slot and that worker's records.
static struct fwstate_map_nat64_object test_map;
static struct fwstate_stash_slot test_slot;
static struct fwstate_sync_record test_records[NAT64STATE_TEST_STASH_RECORDS]
	__attribute__((__aligned__(64)));

// Frees every layer of a table to the memory context it was grown from.
static void
free_table(fwtable_t *table, struct memory_context *ctx) {
	fwtable_free_stale(table, ctx);

	fwmap_t *layer = ADDR_OF(&table->head);
	while (layer != NULL) {
		fwmap_t *next = (fwmap_t *)ADDR_OF(&layer->next);
		fwmap_free(layer, ctx);
		layer = next;
	}
	table->head = NULL;
}

// Frees both tables of the stand-in map to the agent's memory.
static void
test_map_free(struct agent *agent) {
	free_table(&test_map.lan, &agent->memory_context);
	free_table(&test_map.wan, &agent->memory_context);
}

// Builds the stand-in map: the first layer of each table in the agent's
// memory, keyed by the lan and the wan key, and a stash of one worker.
//
// Returns 0, or -1 with both tables freed.
static int
test_map_build(struct agent *agent) {
	memset(&test_map, 0, sizeof(test_map));

	fwmap_config_t lan_config = {
		.key_size = sizeof(struct nat64state_lan_key),
		.value_size = sizeof(struct nat64state_value),
		.hash_seed = 0,
		.worker_count = 1,
		.hash_fn_id = FWMAP_HASH_NAT64STATE_LAN,
		.key_equal_fn_id = FWMAP_KEY_EQUAL_NAT64STATE_LAN,
		.rand_fn_id = FWMAP_RAND_LCG,
		.copy_key_fn_id = FWMAP_COPY_KEY_DEFAULT,
		.update_value_fn_id = FWMAP_UPDATE_VALUE_NAT64STATE,
		.promote_value_fn_id = FWMAP_PROMOTE_VALUE_NAT64STATE,
		.index_size = 1024,
		.extra_bucket_count = 64,
	};
	fwmap_config_t wan_config = lan_config;
	wan_config.key_size = sizeof(struct nat64state_wan_key);
	wan_config.hash_fn_id = FWMAP_HASH_NAT64STATE_WAN;
	wan_config.key_equal_fn_id = FWMAP_KEY_EQUAL_NAT64STATE_WAN;

	if (fwtable_insert_layer_cp(
		    &test_map.lan, &lan_config, &agent->memory_context
	    ) ||
	    fwtable_insert_layer_cp(
		    &test_map.wan, &wan_config, &agent->memory_context
	    )) {
		test_map_free(agent);
		return -1;
	}

	memset(&test_slot, 0, sizeof(test_slot));
	memset(test_records, 0, sizeof(test_records));
	SET_OFFSET_OF(&test_slot.buffer, (void *)test_records);
	test_map.stash.worker_count = 1;
	test_map.stash.size = sizeof(test_records);
	SET_OFFSET_OF(&test_map.stash.slots, &test_slot);
	return 0;
}

static struct nat64state_lan_key
lan_key(uint16_t proto, uint16_t sport, uint16_t dport) {
	struct nat64state_lan_key key = {0};
	key.hdr.proto = proto;
	key.hdr.src_port = sport;
	key.hdr.dst_port = dport;
	memset(key.src_addr, 0x20, sizeof(key.src_addr));
	memset(key.dst_addr, 0x40, sizeof(key.dst_addr));
	return key;
}

static struct nat64state_wan_key
wan_key(uint16_t proto, uint16_t lport, uint16_t rport) {
	struct nat64state_wan_key key = {0};
	key.hdr.proto = proto;
	key.hdr.src_port = lport;
	key.hdr.dst_port = rport;
	key.local_addr = 0x01020304;
	key.remote_addr = 0x05060708;
	return key;
}

// The lan table is keyed: an inserted session is found by its lan key,
// and a refresh through a racing first packet on another worker keeps the
// allocation the first writer chose.
static int
test_lan_session_identity(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm, 0, "nat64state-lan", NAT64STATE_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	TEST_ASSERT_SUCCESS(
		test_map_build(agent), "nat64state map create failed"
	);
	struct cp_object *cp = &test_map.cp_object;

	struct fwstate_map_link link;
	struct fwstate_map_link wan_link;
	fwstate_map_nat64_object_link(cp, 0, &link, &wan_link);
	TEST_ASSERT_NOT_NULL(link.table, "worker 0 must link the lan table");
	TEST_ASSERT_NOT_NULL(
		wan_link.table, "worker 0 must link the wan table too"
	);
	TEST_ASSERT(link.stash.slot != NULL, "worker 0 must link a stash slot");
	fwstate_map_nat64_object_link(cp, 3, &link, &wan_link);
	TEST_ASSERT(
		link.table != NULL && wan_link.table != NULL &&
			link.stash.slot == NULL,
		"a worker outside the stash keeps the tables but no slot"
	);

	struct nat64state_lan_key key = lan_key(IPPROTO_TCP, 5000, 443);

	struct nat64state_value first = {0};
	first.created_at = 100;
	first.updated_at = 100;
	first.last_ttl = 30ull * 1000000000ull;
	first.ip4 = 0x0a000001;
	first.port = 40000;

	rwlock_t *lock = NULL;
	TEST_ASSERT(
		fwtable_insert(
			link.table, 0, 100, first.last_ttl, &key, &first, &lock
		) >= 0,
		"lan session insert failed"
	);
	rwlock_write_unlock(lock);

	// A refresh whose writer raced the first packet and derived a
	// different allocation must not steal the installed one.
	//
	// Its writer found no entry, as a packet of the same session does
	// while the first one's insert is not committed yet: the session
	// keeps its creation time.
	struct nat64state_value refresh = {0};
	refresh.created_at = 200;
	refresh.updated_at = 200;
	refresh.last_ttl = 30ull * 1000000000ull;
	refresh.ip4 = 0x0a000002;
	refresh.port = 40001;
	refresh.tcp_established = false;

	TEST_ASSERT(
		fwtable_insert(
			link.table,
			0,
			200,
			refresh.last_ttl,
			&key,
			&refresh,
			&lock
		) >= 0,
		"lan session refresh failed"
	);
	rwlock_write_unlock(lock);

	void *valuep = NULL;
	bool from_stale = false;
	TEST_ASSERT(
		fwtable_lookup(
			link.table, 210, &key, &valuep, &lock, &from_stale
		) >= 0,
		"lan session lookup failed"
	);
	rwlock_read_unlock(lock);
	struct nat64state_value *seen = valuep;
	TEST_ASSERT_EQUAL(
		seen->ip4, 0x0a000001, "the first allocation must win"
	);
	TEST_ASSERT_EQUAL(seen->port, 40000, "the first port must win");
	TEST_ASSERT_EQUAL(
		seen->created_at,
		100,
		"a refresh made on finding no entry must keep the creation time"
	);

	// The next refreshes are built from a read of the entry, so they carry
	// its creation time; the second omits what the first brought.
	struct nat64state_value later = {0};
	later.created_at = 100;
	later.updated_at = 230;
	later.last_ttl = 30ull * 1000000000ull;
	later.tcp_established = true;

	TEST_ASSERT(
		fwtable_insert(
			link.table, 0, 230, later.last_ttl, &key, &later, &lock
		) >= 0,
		"lan session later refresh failed"
	);
	rwlock_write_unlock(lock);

	struct nat64state_value quiet = {0};
	quiet.created_at = 100;
	quiet.updated_at = 250;
	quiet.last_ttl = 30ull * 1000000000ull;

	TEST_ASSERT(
		fwtable_insert(
			link.table, 0, 250, quiet.last_ttl, &key, &quiet, &lock
		) >= 0,
		"lan session quiet refresh failed"
	);
	rwlock_write_unlock(lock);

	TEST_ASSERT(
		fwtable_lookup(
			link.table, 260, &key, &valuep, &lock, &from_stale
		) >= 0,
		"lan session lookup failed"
	);
	rwlock_read_unlock(lock);
	seen = valuep;
	TEST_ASSERT_EQUAL(
		seen->ip4,
		0x0a000001,
		"a refresh carrying no allocation must "
		"leave the installed one"
	);
	TEST_ASSERT_EQUAL(
		seen->port,
		40000,
		"a refresh carrying no port must leave the "
		"installed one"
	);
	TEST_ASSERT_EQUAL(
		seen->created_at,
		100,
		"a refresh built from the entry must keep its creation time"
	);
	TEST_ASSERT_EQUAL(
		seen->updated_at, 250, "the refresh timestamp must apply"
	);
	TEST_ASSERT(
		seen->tcp_established,
		"establishment must latch across the refresh that omits it"
	);

	// A key with garbage in its padding bytes is the same key: only the
	// documented fields carry identity.
	struct nat64state_lan_key noisy;
	memset(&noisy, 0xA5, sizeof(noisy));
	noisy.hdr.proto = IPPROTO_TCP;
	noisy.hdr.src_port = 5000;
	noisy.hdr.dst_port = 443;
	memcpy(noisy.src_addr, key.src_addr, 16);
	memcpy(noisy.dst_addr, key.dst_addr, 16);
	TEST_ASSERT(
		fwtable_lookup(
			link.table, 260, &noisy, &valuep, &lock, &from_stale
		) >= 0,
		"a key with garbage padding must find the session"
	);

	// A different key misses.
	struct nat64state_lan_key other = lan_key(IPPROTO_UDP, 5000, 443);
	TEST_ASSERT(
		fwtable_lookup(
			link.table, 260, &other, &valuep, &lock, &from_stale
		) < 0,
		"a different flow must miss"
	);

	test_map_free(agent);
	agent_detach(agent);
	return TEST_SUCCESS;
}

// The wan object keys its table by the translated IPv4 tuple, separate
// from the lan family's key space.
static int
test_wan_session(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm, 0, "nat64state-wan", NAT64STATE_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	TEST_ASSERT_SUCCESS(
		test_map_build(agent), "nat64state map create failed"
	);
	struct cp_object *cp = &test_map.cp_object;

	struct fwstate_map_link unused_link;
	struct fwstate_map_link link;
	fwstate_map_nat64_object_link(cp, 0, &unused_link, &link);
	TEST_ASSERT_NOT_NULL(link.table, "worker 0 must link the wan table");

	struct nat64state_wan_key key = wan_key(IPPROTO_UDP, 40000, 53);

	struct nat64state_value session = {0};
	session.created_at = 10;
	session.updated_at = 10;
	session.last_ttl = 120ull * 1000000000ull;
	memset(session.src6, 0x20, sizeof(session.src6));

	rwlock_t *lock = NULL;
	TEST_ASSERT(
		fwtable_insert(
			link.table,
			0,
			10,
			session.last_ttl,
			&key,
			&session,
			&lock
		) >= 0,
		"wan session insert failed"
	);
	rwlock_write_unlock(lock);

	void *valuep = NULL;
	bool from_stale = false;
	TEST_ASSERT(
		fwtable_lookup(
			link.table, 20, &key, &valuep, &lock, &from_stale
		) >= 0,
		"wan session lookup failed"
	);
	rwlock_read_unlock(lock);
	struct nat64state_value *seen = valuep;
	TEST_ASSERT_EQUAL(
		seen->src6[0], 0x20, "the wan reverse mapping must be found"
	);

	// Garbage padding on the wan key side is the same key too.
	struct nat64state_wan_key noisy_wan;
	memset(&noisy_wan, 0xA5, sizeof(noisy_wan));
	noisy_wan.hdr.proto = IPPROTO_UDP;
	noisy_wan.hdr.src_port = 40000;
	noisy_wan.hdr.dst_port = 53;
	noisy_wan.local_addr = key.local_addr;
	noisy_wan.remote_addr = key.remote_addr;
	TEST_ASSERT(
		fwtable_lookup(
			link.table, 20, &noisy_wan, &valuep, &lock, &from_stale
		) >= 0,
		"a wan key with garbage padding must find the session"
	);

	// The lan key space and the wan key space are separate tables: the
	// lan key does not hit the wan table.
	struct nat64state_lan_key lan = lan_key(IPPROTO_UDP, 40000, 53);
	TEST_ASSERT(
		fwtable_lookup(
			link.table, 20, &lan, &valuep, &lock, &from_stale
		) < 0,
		"a lan key must not hit the wan table"
	);

	test_map_free(agent);
	agent_detach(agent);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	const char *port_names[] = {"01:00.0"};
	const char *devs_to_load[] = {"plain"};
	const char *objs_to_load[] = {FWSTATE_MAP_NAT64_OBJECT_TYPE};

	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 24,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = port_names,
		.device_count = 1,
		.modules = NULL,
		.module_count = 0,
		.devices_to_load = devs_to_load,
		.devices_to_load_count = 1,
		.objects_to_load = objs_to_load,
		.objects_to_load_count = 1,
	};

	struct dataplane_ut *ut = dataplane_ut_new(&cfg);
	if (ut == NULL) {
		fprintf(stderr, "dataplane_ut_new failed\n");
		return 1;
	}

	struct yanet_shm *shm = dataplane_ut_shm(ut);
	if (shm == NULL) {
		fprintf(stderr, "dataplane_ut_shm returned NULL\n");
		dataplane_ut_free(ut);
		return 1;
	}

	int res = test_lan_session_identity(shm);
	if (res == TEST_SUCCESS) {
		res = test_wan_session(shm);
	}

	dataplane_ut_free(ut);

	return (res == TEST_SUCCESS) ? 0 : 1;
}
