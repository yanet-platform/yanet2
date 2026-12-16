// Egress backing resolution at execution-context build.
//
// The backing table translates a registry device slot into the physical
// port of the same name, so the write stage never needs the two device
// namespaces to agree on numbering. The scenarios register devices in
// an order deliberately crossed against the port topology and read the
// built table, the emitting handlers' device ids and the worker's
// receive slot back out of the generated context.

#include <stdint.h>
#include <stdio.h>
#include <string.h>

#include "common/memory.h"
#include "common/memory_address.h"
#include "common/test_assert.h"

#include "lib/controlplane/config/cp_device.h"
#include "lib/controlplane/config/econtext.h"
#include "lib/controlplane/config/registry.h"
#include "lib/controlplane/config/registry_sanitize.h"
#include "lib/controlplane/config/zone.h"
#include "lib/counters/counters.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/worker/pipeline_round.h"
#include "lib/logging/log.h"
#include "lib/tests/dataplane/fixture.h"

// Registry capacity for the test generation: three devices in the
// crossed order, plus headroom for a hole.
#define BACKING_TEST_REGISTRY_CAPACITY 4

// Workers whose transmit buckets one scenario tells apart.
#define BACKING_TEST_BUCKET_WORKERS 8

// Wires the controlplane side the execution-context build reads: the
// three memory contexts on the fixture allocator, the dataplane config
// back reference, and one port-backed device type for the registry
// entries to point at.
static int
backing_test_cp_config_init(
	struct dataplane_test_fixture *fixture, struct cp_config *cp_config
) {
	struct dp_config *cfg = &fixture->dp_config;
	memset(cp_config, 0, sizeof(*cp_config));

	memory_context_init(
		&cp_config->memory_context,
		"backing_cp",
		&fixture->block_allocator
	);
	memory_context_init(
		&cp_config->ectx_memory_context,
		"backing_cp_ectx",
		&fixture->block_allocator
	);
	memory_context_init(
		&cp_config->counter_storage_memory_context,
		"backing_cp_counters",
		&fixture->block_allocator
	);
	SET_OFFSET_OF(&cp_config->dp_config, cfg);

	struct dp_device *dp_devices = (struct dp_device *)memory_balloc(
		&cfg->memory_context, sizeof(struct dp_device)
	);
	TEST_ASSERT_NOT_NULL(dp_devices, "dp_devices alloc failed");
	memset(dp_devices, 0, sizeof(struct dp_device));
	SET_OFFSET_OF(&cfg->dp_devices, dp_devices);
	cfg->device_count = 1;

	return TEST_SUCCESS;
}

// Registers one device under the given name, with empty pipeline
// entries and an initialized counter registry, occupying the next free
// registry slot.
static int
backing_test_add_device(
	struct dataplane_test_fixture *fixture,
	struct cp_config_gen *gen,
	struct cp_device *cp_device,
	const char *name
) {
	struct dp_config *cfg = &fixture->dp_config;
	memset(cp_device, 0, sizeof(*cp_device));
	registry_item_init(&cp_device->entity.config_item);
	snprintf(cp_device->type, sizeof(cp_device->type), "%s", "test");
	snprintf(cp_device->name, sizeof(cp_device->name), "%s", name);
	cp_device->dp_device_idx = 0;
	memory_context_init(
		&cp_device->entity.memory_context,
		name,
		&fixture->block_allocator
	);
	if (counter_registry_init(
		    &cp_device->counter_registry, &cfg->memory_context
	    )) {
		return -1;
	}

	struct cp_device_entry *entries[2];
	for (size_t side = 0; side < 2; ++side) {
		entries[side] = (struct cp_device_entry *)memory_balloc(
			&cfg->memory_context, sizeof(struct cp_device_entry)
		);
		TEST_ASSERT_NOT_NULL(
			entries[side], "device entry alloc failed"
		);
		memset(entries[side], 0, sizeof(struct cp_device_entry));
	}
	SET_OFFSET_OF(&cp_device->input_pipelines, entries[0]);
	SET_OFFSET_OF(&cp_device->output_pipelines, entries[1]);

	int ret = registry_insert(
		&gen->device_registry.entity_registry.registry,
		NULL,
		&cp_device->entity.config_item
	);
	registry_sanitize_index(
		&gen->device_registry.entity_registry.registry, NULL
	);
	return ret;
}

// Builds a generation whose registries live on the fixture memory
// context.
static int
backing_test_gen_init(
	struct dp_config *cfg,
	struct cp_config *cp_config,
	struct cp_config_gen *gen
) {
	memset(gen, 0, sizeof(*gen));
	gen->gen = 1;
	SET_OFFSET_OF(&gen->cp_config, cp_config);

	if (registry_init(
		    &cfg->memory_context,
		    NULL,
		    &gen->module_registry.entity_registry.registry,
		    BACKING_TEST_REGISTRY_CAPACITY
	    )) {
		return -1;
	}
	SET_OFFSET_OF(
		&gen->module_registry.entity_registry.memory_context,
		&cfg->memory_context
	);

	if (registry_init(
		    &cfg->memory_context,
		    NULL,
		    &gen->device_registry.entity_registry.registry,
		    BACKING_TEST_REGISTRY_CAPACITY
	    )) {
		return -1;
	}
	SET_OFFSET_OF(
		&gen->device_registry.entity_registry.memory_context,
		&cfg->memory_context
	);

	if (registry_init(
		    &cfg->memory_context,
		    NULL,
		    &gen->object_registry.entity_registry.registry,
		    BACKING_TEST_REGISTRY_CAPACITY
	    )) {
		return -1;
	}
	SET_OFFSET_OF(
		&gen->object_registry.entity_registry.memory_context,
		&cfg->memory_context
	);

	return 0;
}

// Verifies that a generation whose device registration order is
// crossed against the port topology still resolves every egress to the
// port of the same name, marks port-less devices as such, and resolves
// each physical port's receive slot through the reverse backing table.
static int
test_backing_resolves_crossed_registration_order(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "backing_test", 2),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	// The physical topology: port zero answers to "portA", port one to
	// "portB". The registry below deliberately lists them backwards.
	struct dp_port *ports = ADDR_OF(&cfg->dp_topology.devices);
	snprintf(
		ports[0].device_name,
		sizeof(ports[0].device_name),
		"%s",
		"portA"
	);
	snprintf(
		ports[1].device_name,
		sizeof(ports[1].device_name),
		"%s",
		"portB"
	);

	struct cp_config cp_config;
	struct cp_config_gen gen;
	struct cp_device port_b, user_x, port_a;
	TEST_ASSERT_SUCCESS(
		backing_test_cp_config_init(&fixture, &cp_config),
		"cp_config init failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_gen_init(cfg, &cp_config, &gen), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_add_device(&fixture, &gen, &port_b, "portB"),
		"add portB failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_add_device(&fixture, &gen, &user_x, "userX"),
		"add userX failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_add_device(&fixture, &gen, &port_a, "portA"),
		"add portA failed"
	);

	// The worker's single assignment polls physical port zero, "portA".
	struct dp_worker worker;
	memset(&worker, 0, sizeof(worker));
	struct dp_worker_assignment *assignments =
		(struct dp_worker_assignment *)memory_balloc(
			&cfg->memory_context,
			sizeof(struct dp_worker_assignment)
		);
	TEST_ASSERT_NOT_NULL(assignments, "assignment alloc failed");
	*assignments = (struct dp_worker_assignment){
		.device_id = 0,
		.queue_id = 0,
	};
	worker.assignment_count = 1;
	SET_OFFSET_OF(&worker.assignments, assignments);
	struct dp_worker **workers = (struct dp_worker **)memory_balloc(
		&cfg->memory_context, sizeof(struct dp_worker *)
	);
	TEST_ASSERT_NOT_NULL(workers, "worker array alloc failed");
	SET_OFFSET_OF(workers, &worker);
	SET_OFFSET_OF(&cfg->workers, workers);
	cfg->worker_count = 1;

	yanet_error *err = NULL;
	struct config_gen_ectx **ectxs =
		config_gen_ectxs_create(&gen, NULL, 1, &err);
	TEST_ASSERT_NOT_NULL(ectxs, "execution context build failed");

	struct config_gen_ectx *ectx = ADDR_OF(ectxs);
	const uint16_t *backing = ADDR_OF(&ectx->egress_backing);
	TEST_ASSERT_EQUAL(
		backing[0], 1, "portB must back onto physical port one"
	);
	TEST_ASSERT_EQUAL(
		backing[1], UINT16_MAX, "userX has no port counterpart"
	);
	TEST_ASSERT_EQUAL(
		backing[2], 0, "portA must back onto physical port zero"
	);
	const uint16_t *backing_registry = ADDR_OF(&ectx->backing_registry);
	TEST_ASSERT_EQUAL(
		backing_registry[0],
		2,
		"physical port zero's registry slot is portA"
	);
	TEST_ASSERT_EQUAL(
		backing_registry[1],
		0,
		"physical port one's registry slot is portB"
	);

	struct device_ectx **device_ptrs = ADDR_OF(&ectx->device_ptrs);
	for (uint64_t idx = 0; idx < ectx->device_count; ++idx) {
		struct device_ectx *device_ectx = ADDR_OF(device_ptrs + idx);
		if (device_ectx == NULL) {
			continue;
		}
		TEST_ASSERT_EQUAL(
			device_ectx->device_id,
			idx,
			"a device context carries its registry slot"
		);
	}

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// What a terminal scenario keeps alive on its own stack: the
// execution context points back into all of it.
struct backing_test_terminal_setup {
	struct cp_config cp_config;
	struct cp_config_gen gen;
	struct cp_device port_b;
	struct cp_device user_x;
	struct cp_device port_a;
	struct dp_worker worker;
};

// Builds the crossed three-device generation over two physical ports and
// resolves its absolute hot-path tables, as the publishing process does.
//
// The registry slots come out in registration order — portB, userX,
// portA — and only portA and portB answer to a port. The worker polls
// physical port zero. The context is returned with every transmit bucket
// empty and the caller tears the fixture down.
static int
backing_test_terminal_context(
	struct dataplane_test_fixture *fixture,
	struct backing_test_terminal_setup *setup,
	struct config_gen_ectx **ectx_out
) {
	memset(setup, 0, sizeof(*setup));
	struct dp_config *cfg = &fixture->dp_config;

	struct dp_port *ports = ADDR_OF(&cfg->dp_topology.devices);
	snprintf(
		ports[0].device_name,
		sizeof(ports[0].device_name),
		"%s",
		"portA"
	);
	snprintf(
		ports[1].device_name,
		sizeof(ports[1].device_name),
		"%s",
		"portB"
	);

	TEST_ASSERT_SUCCESS(
		backing_test_cp_config_init(fixture, &setup->cp_config),
		"cp_config init failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_gen_init(cfg, &setup->cp_config, &setup->gen),
		"gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_add_device(
			fixture, &setup->gen, &setup->port_b, "portB"
		),
		"add portB failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_add_device(
			fixture, &setup->gen, &setup->user_x, "userX"
		),
		"add userX failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_add_device(
			fixture, &setup->gen, &setup->port_a, "portA"
		),
		"add portA failed"
	);

	// The worker's single assignment polls physical port zero, "portA".
	struct dp_worker_assignment *assignments =
		(struct dp_worker_assignment *)memory_balloc(
			&cfg->memory_context,
			sizeof(struct dp_worker_assignment)
		);
	TEST_ASSERT_NOT_NULL(assignments, "assignment alloc failed");
	*assignments = (struct dp_worker_assignment){
		.device_id = 0,
		.queue_id = 0,
	};
	setup->worker.assignment_count = 1;
	SET_OFFSET_OF(&setup->worker.assignments, assignments);
	struct dp_worker **workers = (struct dp_worker **)memory_balloc(
		&cfg->memory_context, sizeof(struct dp_worker *)
	);
	TEST_ASSERT_NOT_NULL(workers, "worker array alloc failed");
	SET_OFFSET_OF(workers, &setup->worker);
	SET_OFFSET_OF(&cfg->workers, workers);
	cfg->worker_count = 1;

	yanet_error *err = NULL;
	struct config_gen_ectx **ectxs =
		config_gen_ectxs_create(&setup->gen, NULL, 1, &err);
	TEST_ASSERT_NOT_NULL(ectxs, "execution context build failed");
	struct config_gen_ectx *ectx = ADDR_OF(ectxs);
	ectx->abs_egress_backing = ADDR_OF(&ectx->egress_backing);
	ectx->abs_tx_buckets = ADDR_OF(&ectx->tx_buckets);

	*ectx_out = ectx;
	return TEST_SUCCESS;
}

// The counters of a device entry as a test provides them: the row of six
// of two values the entry reaches from its one handle.
//
// The transmit counter is the third of the row and the drop counter the
// fourth.
struct backing_test_entry_counters {
	uint64_t values[12];
};

// Gives an entry a row of counters that start at zero.
static void
backing_test_bind_counters(
	struct device_entry_ectx *entry,
	struct backing_test_entry_counters *counters
) {
	memset(counters, 0, sizeof(*counters));
	entry->counter_packet = (struct counter_value_handle *)counters->values;
}

// The values of the transmit counter of a row: the third, behind two.
static uint64_t *
backing_test_transmit(struct backing_test_entry_counters *counters) {
	return counters->values + 2 * 2;
}

// The values of the drop counter of a row: the fourth, behind three.
static uint64_t *
backing_test_drop(struct backing_test_entry_counters *counters) {
	return counters->values + 2 * 3;
}

// Verifies that the output-entry terminal resolves the whole entry's
// egress from the entry's device.
//
// A port-backed entry lands every finisher in its port's bucket, and a
// port-less entry drops its finishers on the front's drop list with the
// entry's counters accounting them.
static int
test_terminal_egress_resolves_per_entry(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "backing_test", 2),
		"fixture init failed"
	);

	struct backing_test_terminal_setup setup;
	struct config_gen_ectx *ectx = NULL;
	TEST_ASSERT_SUCCESS(
		backing_test_terminal_context(&fixture, &setup, &ectx),
		"terminal context build failed"
	);

	struct device_ectx **device_ptrs = ADDR_OF(&ectx->device_ptrs);

	// A port-backed entry: portA is registry slot two, physical zero.
	struct device_entry_ectx *backed =
		ADDR_OF(&ADDR_OF(device_ptrs + 2)->output_pipelines);
	struct backing_test_entry_counters backed_counters;
	backing_test_bind_counters(backed, &backed_counters);

	struct packet first, second;
	memset(&first, 0, sizeof(first));
	memset(&second, 0, sizeof(second));
	first.data_len = 100;
	second.data_len = 60;

	struct packet_front front;
	packet_front_init(&front);
	packet_front_output(&front, &first);
	packet_front_output(&front, &second);
	backing_test_transmit(&backed_counters)[0] = 2;
	backing_test_transmit(&backed_counters)[1] = 160;

	worker_entry_terminal_egress(ectx, backed, &front);

	TEST_ASSERT_EQUAL(
		0, packet_front_output_count(&front), "the output list drains"
	);
	TEST_ASSERT_EQUAL(
		0,
		packet_front_output_bytes(&front),
		"the output byte total drains with the list"
	);
	TEST_ASSERT_EQUAL(
		0, packet_front_drop_count(&front), "nothing drops on a port"
	);
	TEST_ASSERT_EQUAL(
		packet_list_first(ectx->abs_tx_buckets + 0),
		&first,
		"the entry's finishers land in its port's bucket in order"
	);
	TEST_ASSERT_EQUAL(
		packet_list_count(ectx->abs_tx_buckets + 0),
		2,
		"the whole output list lands"
	);
	TEST_ASSERT_EQUAL(
		first.next, &second, "the finishers keep their order"
	);
	TEST_ASSERT_EQUAL(
		second.next, NULL, "the bucket ends at the last finisher"
	);
	TEST_ASSERT_EQUAL(
		packet_list_first(ectx->abs_tx_buckets + 1),
		NULL,
		"nothing lands in the other port's bucket"
	);
	TEST_ASSERT_EQUAL(
		backing_test_transmit(&backed_counters)[0],
		2,
		"a full port keeps its transmit accounting"
	);
	TEST_ASSERT_EQUAL(
		backing_test_drop(&backed_counters)[0],
		0,
		"a full port drops nothing"
	);

	// A port-less entry: userX is registry slot one, no port answers to
	// its name.
	struct device_entry_ectx *dangling =
		ADDR_OF(&ADDR_OF(device_ptrs + 1)->output_pipelines);
	struct backing_test_entry_counters dangling_counters;
	backing_test_bind_counters(dangling, &dangling_counters);

	struct packet third;
	memset(&third, 0, sizeof(third));
	third.data_len = 40;

	packet_front_init(&front);
	packet_front_output(&front, &third);
	backing_test_transmit(&dangling_counters)[0] = 1;
	backing_test_transmit(&dangling_counters)[1] = 40;

	worker_entry_terminal_egress(ectx, dangling, &front);

	TEST_ASSERT_EQUAL(
		1, packet_front_drop_count(&front), "the finisher drops"
	);
	TEST_ASSERT_EQUAL(
		40, packet_front_drop_bytes(&front), "dropped bytes add up"
	);
	TEST_ASSERT_EQUAL(
		backing_test_drop(&dangling_counters)[0],
		1,
		"the entry's drop counter saw the packet"
	);
	TEST_ASSERT_EQUAL(
		backing_test_drop(&dangling_counters)[1],
		40,
		"the entry's drop counter saw the bytes"
	);
	TEST_ASSERT_EQUAL(
		backing_test_transmit(&dangling_counters)[0],
		0,
		"the transmit accounting gave the dropped packet back"
	);

	// A later finisher joins the drop list behind the drop the entry
	// made itself, and the entry's drop counter counts the finisher
	// only.
	struct packet earlier;
	memset(&earlier, 0, sizeof(earlier));
	earlier.data_len = 10;
	packet_front_init(&front);
	packet_front_drop(&front, &earlier);
	packet_front_output(&front, &third);
	backing_test_transmit(&dangling_counters)[0] = 1;
	backing_test_transmit(&dangling_counters)[1] = 40;

	worker_entry_terminal_egress(ectx, dangling, &front);

	TEST_ASSERT_EQUAL(
		0, packet_front_output_count(&front), "the output list drains"
	);
	TEST_ASSERT_EQUAL(
		2, packet_front_drop_count(&front), "the drop list keeps both"
	);
	TEST_ASSERT_EQUAL(
		50,
		packet_front_drop_bytes(&front),
		"the dropped bytes add up over both drops"
	);
	TEST_ASSERT_EQUAL(
		packet_list_first(&front.drop),
		&earlier,
		"the earlier drop leads"
	);
	TEST_ASSERT_EQUAL(
		earlier.next, &third, "the finisher follows the earlier drop"
	);
	TEST_ASSERT_EQUAL(
		third.next, NULL, "the drop list ends at the finisher"
	);
	TEST_ASSERT_EQUAL(
		backing_test_drop(&dangling_counters)[0],
		2,
		"the drop counter counts both finishers"
	);
	TEST_ASSERT_EQUAL(
		backing_test_drop(&dangling_counters)[1],
		80,
		"the drop counter counts both finishers' bytes"
	);
	TEST_ASSERT_EQUAL(
		backing_test_transmit(&dangling_counters)[0],
		0,
		"the transmit accounting gave both packets back"
	);
	TEST_ASSERT_EQUAL(
		backing_test_transmit(&dangling_counters)[1],
		0,
		"the transmit bytes balance"
	);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that the terminal reports a landed packet exactly when it
// put one in a bucket.
//
// A terminal with nothing to finish and one that only drops report
// false, so the write stage, which walks the buckets only for a round
// whose terminals reported true, never misses a packet and an idle
// round never pays for the walk.
static int
test_terminal_egress_reports_bucketed_packets(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "backing_test", 2),
		"fixture init failed"
	);

	struct backing_test_terminal_setup setup;
	struct config_gen_ectx *ectx = NULL;
	TEST_ASSERT_SUCCESS(
		backing_test_terminal_context(&fixture, &setup, &ectx),
		"terminal context build failed"
	);

	struct device_ectx **device_ptrs = ADDR_OF(&ectx->device_ptrs);

	// A port-backed entry: portA is registry slot two, physical zero.
	struct device_entry_ectx *backed =
		ADDR_OF(&ADDR_OF(device_ptrs + 2)->output_pipelines);
	struct backing_test_entry_counters backed_counters;
	backing_test_bind_counters(backed, &backed_counters);

	// A port-less entry: userX is registry slot one, no port answers to
	// its name.
	struct device_entry_ectx *dangling =
		ADDR_OF(&ADDR_OF(device_ptrs + 1)->output_pipelines);
	struct backing_test_entry_counters dangling_counters;
	backing_test_bind_counters(dangling, &dangling_counters);

	// An entry that ran on its deadline with nothing to finish.
	struct packet_front front;
	packet_front_init(&front);
	TEST_ASSERT(
		!worker_entry_terminal_egress(ectx, backed, &front),
		"a terminal with nothing to finish reports no packet"
	);

	// A port-less entry sends its finishers to the drop list.
	struct packet dropped;
	memset(&dropped, 0, sizeof(dropped));
	dropped.data_len = 40;
	packet_front_output(&front, &dropped);
	TEST_ASSERT(
		!worker_entry_terminal_egress(ectx, dangling, &front),
		"a terminal that only drops reports no packet"
	);
	TEST_ASSERT_EQUAL(
		packet_front_drop_count(&front), 1, "the finisher drops"
	);

	// A port-backed entry lands its finishers in its port's bucket.
	struct packet first, second;
	memset(&first, 0, sizeof(first));
	memset(&second, 0, sizeof(second));
	first.data_len = 100;
	second.data_len = 60;
	packet_front_init(&front);
	packet_front_output(&front, &first);
	packet_front_output(&front, &second);
	TEST_ASSERT(
		worker_entry_terminal_egress(ectx, backed, &front),
		"a terminal that lands a finisher reports it"
	);
	TEST_ASSERT_EQUAL(
		packet_list_first(ectx->abs_tx_buckets + 0),
		&first,
		"the finishers land in the entry's port bucket"
	);

	// A later run of the entry lands its finishers behind the ones
	// still waiting for the write stage.
	struct packet late;
	memset(&late, 0, sizeof(late));
	late.data_len = 10;
	packet_front_init(&front);
	packet_front_output(&front, &late);
	TEST_ASSERT(
		worker_entry_terminal_egress(ectx, backed, &front),
		"a terminal that lands behind earlier packets reports it"
	);
	TEST_ASSERT_EQUAL(
		packet_list_count(ectx->abs_tx_buckets + 0),
		3,
		"the bucket holds the finishers of both runs"
	);
	TEST_ASSERT_EQUAL(
		first.next, &second, "the earlier finishers keep their order"
	);
	TEST_ASSERT_EQUAL(
		second.next, &late, "the later finisher follows them"
	);
	TEST_ASSERT_EQUAL(late.next, NULL, "the bucket ends at the last one");

	// After the write stage's walk the buckets are empty; a round that
	// only drops still reports nothing.
	packet_list_init(ectx->abs_tx_buckets + 0);
	packet_front_init(&front);
	packet_front_output(&front, &dropped);
	TEST_ASSERT(
		!worker_entry_terminal_egress(ectx, dangling, &front),
		"a drop-only round after a transmit reports no packet"
	);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// The transmit buckets of every worker start on a cache line of their
// own.
//
// A one-port topology gives each worker a single bucket, far shorter
// than a cache line, and the allocator hands the blocks of the workers
// out back to back. The buckets stay clear of their neighbours only
// when the array takes a whole line.
static int
test_tx_buckets_own_their_cache_lines(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "backing_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	struct dp_port *ports = ADDR_OF(&cfg->dp_topology.devices);
	snprintf(
		ports[0].device_name,
		sizeof(ports[0].device_name),
		"%s",
		"portA"
	);

	struct cp_config cp_config;
	struct cp_config_gen gen;
	struct cp_device port_a;
	TEST_ASSERT_SUCCESS(
		backing_test_cp_config_init(&fixture, &cp_config),
		"cp_config init failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_gen_init(cfg, &cp_config, &gen), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		backing_test_add_device(&fixture, &gen, &port_a, "portA"),
		"add portA failed"
	);

	yanet_error *err = NULL;
	struct config_gen_ectx **ectxs = config_gen_ectxs_create(
		&gen, NULL, BACKING_TEST_BUCKET_WORKERS, &err
	);
	TEST_ASSERT_NOT_NULL(ectxs, "execution context build failed");

	uintptr_t line_mask = YANET_CACHE_LINE_SIZE - 1;
	uintptr_t lines[BACKING_TEST_BUCKET_WORKERS];
	for (uint32_t worker_idx = 0; worker_idx < BACKING_TEST_BUCKET_WORKERS;
	     ++worker_idx) {
		struct config_gen_ectx *ectx = ADDR_OF(ectxs + worker_idx);
		TEST_ASSERT_EQUAL(
			ectx->tx_bucket_count, 1, "one port gives one bucket"
		);
		uintptr_t buckets = (uintptr_t)ADDR_OF(&ectx->tx_buckets);
		TEST_ASSERT_EQUAL(
			buckets & line_mask,
			0,
			"the buckets of worker %u start on a cache line",
			worker_idx
		);
		lines[worker_idx] = buckets & ~line_mask;
		for (uint32_t other = 0; other < worker_idx; ++other) {
			TEST_ASSERT(
				lines[worker_idx] != lines[other],
				"the buckets of workers %u and %u share a "
				"cache line",
				other,
				worker_idx
			);
		}
	}

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

int
main(void) {
	if (test_backing_resolves_crossed_registration_order() !=
	    TEST_SUCCESS) {
		return 1;
	}
	if (test_terminal_egress_resolves_per_entry() != TEST_SUCCESS) {
		return 1;
	}
	if (test_terminal_egress_reports_bucketed_packets() != TEST_SUCCESS) {
		return 1;
	}
	if (test_tx_buckets_own_their_cache_lines() != TEST_SUCCESS) {
		return 1;
	}
	printf("backing tests passed\n");
	return 0;
}
