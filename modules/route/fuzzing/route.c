#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

#include "common/lpm.h"
#include "common/memory.h"
#include "common/memory_address.h"

#include "modules/route/dataplane/config.h"
#include "modules/route/dataplane/dataplane.h"

#include "lib/fuzzing/fuzzing.h"

static struct fuzzing_params fuzz_params = {0};

// The table object the config links, wired to the module through the
// execution context the way a published generation carries it.
static struct route_fib_object fuzz_fib;
static struct object_ectx fuzz_object_ectx;
static struct module_object_link_ectx fuzz_object_link;

// Frees the table's arrays and trees; a part never allocated is skipped.
static void
route_test_fib_free(struct memory_context *memory_context) {
	struct route_fib *fib = &fuzz_fib.fib;
	if (fib->route_count) {
		memory_bfree(
			memory_context,
			ADDR_OF(&fib->routes),
			sizeof(struct route)
		);
	}
	if (fib->route_index_count) {
		memory_bfree(
			memory_context,
			ADDR_OF(&fib->route_indexes),
			sizeof(uint64_t)
		);
	}
	if (fib->route_list_count) {
		memory_bfree(
			memory_context,
			ADDR_OF(&fib->route_lists),
			sizeof(struct route_list)
		);
	}
	lpm_free(&fib->lpm_v6);
	lpm_free(&fib->lpm_v4);
}

/*
 * Builds the table the control plane would for one counted nexthop serving
 * 127.0.0.0/24 and fe80::/96: one route, one route list of it and both
 * trees mapping the prefixes to the list.
 */
static int
route_test_fib(yanet_error **err) {
	memset(&fuzz_fib, 0, sizeof(fuzz_fib));
	struct memory_context *memory_context =
		&fuzz_fib.cp_object.entity.memory_context;
	memory_context_init_from(
		memory_context, &fuzz_params.mctx, "route_test_fib"
	);
	if (counter_registry_init(
		    &fuzz_fib.cp_object.link_counter_registry, memory_context
	    )) {
		return -1;
	}
	struct route_fib *fib = &fuzz_fib.fib;
	if (lpm_init(&fib->lpm_v4, memory_context, "lpm_v4")) {
		return -1;
	}
	if (lpm_init(&fib->lpm_v6, memory_context, "lpm_v6")) {
		lpm_free(&fib->lpm_v4);
		return -1;
	}

	uint64_t counter_id = counter_registry_register(
		&fuzz_fib.cp_object.link_counter_registry, "nexthop", 2, err
	);
	if (counter_id == COUNTER_INVALID) {
		goto error_table;
	}

	struct route *routes = (struct route *)memory_balloc(
		memory_context, sizeof(struct route)
	);
	if (routes == NULL) {
		goto error_table;
	}
	routes[0] = (struct route){
		.dst_addr = {.addr = {0x01, 0x02, 0x03, 0x04, 0x05, 0x06}},
		.src_addr = {.addr = {0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c}},
		.device_id = 0,
		.counter_id = counter_id,
	};
	SET_OFFSET_OF(&fib->routes, routes);
	fib->route_count = 1;

	uint64_t *route_indexes =
		(uint64_t *)memory_balloc(memory_context, sizeof(uint64_t));
	if (route_indexes == NULL) {
		goto error_table;
	}
	route_indexes[0] = 0;
	SET_OFFSET_OF(&fib->route_indexes, route_indexes);
	fib->route_index_count = 1;

	struct route_list *route_lists = (struct route_list *)memory_balloc(
		memory_context, sizeof(struct route_list)
	);
	if (route_lists == NULL) {
		goto error_table;
	}
	route_lists[0] = (struct route_list){.start = 0, .count = 1};
	SET_OFFSET_OF(&fib->route_lists, route_lists);
	fib->route_list_count = 1;

	// Destinations 127.0.0.0/24 and fe80::/96 map to the one route list.
	if (lpm_insert(
		    &fib->lpm_v4,
		    4,
		    (uint8_t[4]){127, 0, 0, 0},
		    (uint8_t[4]){127, 0, 0, 0xff},
		    0
	    ) ||
	    lpm_insert(
		    &fib->lpm_v6,
		    16,
		    (uint8_t[16]){0xfe, 0x80},
		    (uint8_t[16]){0xfe, 0x80, [12 ... 15] = 0xff},
		    0
	    )) {
		goto error_table;
	}

	// The handler resolves the link's counter storage on every batch, so
	// the link needs one spawned from the object's registry.
	if (counter_registry_link(
		    &fuzz_fib.cp_object.link_counter_registry, NULL, err
	    )) {
		goto error_table;
	}
	struct counter_storage *link_storage = counter_storage_spawn(
		&fuzz_params.mctx,
		NULL,
		&fuzz_fib.cp_object.link_counter_registry
	);
	if (link_storage == NULL) {
		goto error_table;
	}

	memset(&fuzz_object_ectx, 0, sizeof(fuzz_object_ectx));
	memset(&fuzz_object_link, 0, sizeof(fuzz_object_link));
	SET_OFFSET_OF(&fuzz_object_ectx.cp_object, &fuzz_fib.cp_object);
	fuzz_object_ectx.abs_cp_object = &fuzz_fib.cp_object;
	SET_OFFSET_OF(&fuzz_object_link.object_ectx, &fuzz_object_ectx);
	fuzz_object_link.abs_object_ectx = &fuzz_object_ectx;
	SET_OFFSET_OF(&fuzz_object_link.counter_storage, link_storage);
	// The handler reads the absolute twins only, as the publishing
	// process fills them.
	fuzz_object_link.abs_counter_storage = link_storage;
	fuzz_params.module_ectx.object_link_count = 1;
	SET_OFFSET_OF(&fuzz_params.module_ectx.object_links, &fuzz_object_link);
	fuzz_params.module_ectx.abs_object_links = &fuzz_object_link;

	return 0;

error_table:
	route_test_fib_free(memory_context);
	return -1;
}

// Registers the module counters every route module counts, in the order
// and size the control plane registers them.
static int
route_test_register_counters(
	struct route_module_config *config, yanet_error **err
) {
	struct {
		const char *name;
		uint64_t *id;
	} counters[] = {
		{"route_forwarded_v4", &config->counters_v4.forwarded},
		{"route_forwarded_v6", &config->counters_v6.forwarded},
		{"route_drop_no_route_v4", &config->counters_v4.drop_no_route},
		{"route_drop_no_route_v6", &config->counters_v6.drop_no_route},
		{"route_drop_ttl_expired_v4",
		 &config->counters_v4.drop_ttl_expired},
		{"route_drop_ttl_expired_v6",
		 &config->counters_v6.drop_ttl_expired},
		{"route_drop_non_ip", &config->drop_non_ip_counter_id},
		{"route_drop_empty_route_list_v4",
		 &config->counters_v4.drop_empty_route_list},
		{"route_drop_empty_route_list_v6",
		 &config->counters_v6.drop_empty_route_list},
		{"route_drop_device_unresolved_v4",
		 &config->counters_v4.drop_device_unresolved},
		{"route_drop_device_unresolved_v6",
		 &config->counters_v6.drop_device_unresolved},
	};
	for (size_t idx = 0; idx < sizeof(counters) / sizeof(counters[0]);
	     ++idx) {
		*counters[idx].id = counter_registry_register(
			&config->cp_module.counter_registry,
			counters[idx].name,
			2,
			err
		);
		if (*counters[idx].id == COUNTER_INVALID) {
			return -1;
		}
	}
	return 0;
}

static int
route_test_config(struct cp_module **cp_module, yanet_error **err) {
	struct route_module_config *config =
		(struct route_module_config *)memory_balloc(
			&fuzz_params.mctx, sizeof(struct route_module_config)
		);

	if (!config) {
		return -ENOMEM;
	}

	// Initialize cp_module fields
	strtcpy(config->cp_module.name,
		"route_test",
		sizeof(config->cp_module.name));
	memory_context_init_from(
		&config->cp_module.entity.memory_context,
		&fuzz_params.mctx,
		"route_test"
	);

	config->cp_module.dp_module_idx = 0;
	config->cp_module.entity.agent = NULL;
	config->cp_module.device_count = 0;
	SET_OFFSET_OF(&config->cp_module.devices, NULL);

	// The table sits behind the only object link of the context.
	config->fib_link_idx = 0;

	if (counter_registry_init(
		    &config->cp_module.counter_registry,
		    &config->cp_module.entity.memory_context
	    )) {
		goto error_config;
	}

	// Set up counter storage, because route_handle_packets accesses
	// counters on every outcome.
	if (route_test_register_counters(config, err)) {
		goto error_config;
	}

	if (counter_registry_link(
		    &config->cp_module.counter_registry, NULL, err
	    )) {
		goto error_config;
	}

	struct counter_storage *cs = counter_storage_spawn(
		&fuzz_params.mctx, NULL, &config->cp_module.counter_registry
	);
	if (cs == NULL) {
		goto error_config;
	}
	SET_OFFSET_OF(&fuzz_params.module_ectx.counter_storage, cs);
	fuzz_params.module_ectx.abs_counter_storage = cs;

	*cp_module = (struct cp_module *)config;
	return 0;

error_config:
	memory_bfree(
		&fuzz_params.mctx, config, sizeof(struct route_module_config)
	);
	return -EINVAL;
}

static int
fuzz_setup(yanet_error **err) {
	if (fuzzing_params_init(
		    &fuzz_params, "route fuzzing", new_module_route
	    ) != 0) {
		return EXIT_FAILURE;
	}

	if (route_test_fib(err) != 0) {
		return EXIT_FAILURE;
	}

	if (route_test_config(&fuzz_params.cp_module, err) != 0) {
		return EXIT_FAILURE;
	}

	// The zeroed module_ectx leaves the module with no device targets, so
	// every routed packet resolves nothing and drops.
	// TODO: For more comprehensive fuzzing, we should:
	// - Provide real device target tables to cover the routing paths
	// This would allow packets to actually be routed instead of always
	// being dropped
	return 0;
}

int
LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) { // NOLINT
	if (fuzz_params.module == NULL) {
		yanet_error *err = NULL;
		if (fuzz_setup(&err) != 0) {
			exit(1); // Proper setup is essential for continuing
		}
	}

	return fuzzing_process_packet(&fuzz_params, data, size);
}
