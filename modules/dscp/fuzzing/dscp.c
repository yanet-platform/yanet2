#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

#include "modules/dscp/dataplane/config.h"
#include "modules/dscp/dataplane/dataplane.h"

#include "common/lpm.h"
#include "lib/fuzzing/fuzzing.h"

static struct fuzzing_params fuzz_params = {0};

// Prepares the four empty prefix trees of a configuration under the
// memory context, in the dataplane's order and names.
//
// A tree that cannot be prepared frees the trees before it.
static int
dscp_fuzz_trees_init(
	struct dscp_module_config *config, struct memory_context *memory_context
) {
	if (lpm_init(&config->source_lpm_v4, memory_context, "source_lpm_v4")) {
		return -1;
	}
	if (lpm_init(&config->source_lpm_v6, memory_context, "source_lpm_v6")) {
		lpm_free(&config->source_lpm_v4);
		return -1;
	}
	if (lpm_init(
		    &config->destination_lpm_v4,
		    memory_context,
		    "destination_lpm_v4"
	    )) {
		lpm_free(&config->source_lpm_v6);
		lpm_free(&config->source_lpm_v4);
		return -1;
	}
	if (lpm_init(
		    &config->destination_lpm_v6,
		    memory_context,
		    "destination_lpm_v6"
	    )) {
		lpm_free(&config->destination_lpm_v4);
		lpm_free(&config->source_lpm_v6);
		lpm_free(&config->source_lpm_v4);
		return -1;
	}
	return 0;
}

// Frees the four prefix trees of a configuration.
static void
dscp_fuzz_trees_fini(struct dscp_module_config *config) {
	lpm_free(&config->source_lpm_v4);
	lpm_free(&config->source_lpm_v6);
	lpm_free(&config->destination_lpm_v4);
	lpm_free(&config->destination_lpm_v6);
}

static int
dscp_test_config(struct cp_module **cp_module) {
	struct dscp_module_config *config =
		(struct dscp_module_config *)memory_balloc(
			&fuzz_params.mctx, sizeof(struct dscp_module_config)
		);

	if (!config) {
		return -ENOMEM;
	}

	// Initialize cp_module fields
	strtcpy(config->cp_module.name,
		"dscp_test",
		sizeof(config->cp_module.name));
	memory_context_init_from(
		&config->cp_module.entity.memory_context,
		&fuzz_params.mctx,
		"dscp_test"
	);

	config->cp_module.dp_module_idx = 0;
	config->cp_module.entity.agent = NULL;

	struct memory_context *memory_context =
		&config->cp_module.entity.memory_context;
	if (dscp_fuzz_trees_init(config, memory_context)) {
		goto error_config;
	}

	// Sources 0.0.0.0/1 and ::/1.
	if (lpm_insert(
		    &config->source_lpm_v4,
		    4,
		    (uint8_t[4]){0},
		    (uint8_t[4]){0x7f, 0xff, 0xff, 0xff},
		    1
	    ) ||
	    lpm_insert(
		    &config->source_lpm_v6,
		    16,
		    (uint8_t[16]){0},
		    (uint8_t[16]){0x7f, [1 ... 15] = 0xff},
		    1
	    )) {
		goto error_data;
	}
	config->has_source_prefixes = 1;

	// Destinations 127.0.0.0/24 and fe80::/96.
	if (lpm_insert(
		    &config->destination_lpm_v4,
		    4,
		    (uint8_t[4]){127, 0, 0, 0},
		    (uint8_t[4]){127, 0, 0, 0xff},
		    1
	    ) ||
	    lpm_insert(
		    &config->destination_lpm_v6,
		    16,
		    (uint8_t[16]){0xfe, 0x80},
		    (uint8_t[16]){0xfe, 0x80, [12 ... 15] = 0xff},
		    1
	    )) {
		goto error_data;
	}
	config->has_destination_prefixes = 1;

	config->dscp.flag = DSCP_MARK_DEFAULT;
	config->dscp.mark = 46;

	*cp_module = (struct cp_module *)config;
	return 0;

error_data:
	dscp_fuzz_trees_fini(config);

error_config:
	memory_bfree(
		&fuzz_params.mctx, config, sizeof(struct dscp_module_config)
	);
	return -EINVAL;
}

static int
fuzz_setup() {
	if (fuzzing_params_init(
		    &fuzz_params, "dscp fuzzing", new_module_dscp
	    ) != 0) {
		return EXIT_FAILURE;
	}

	return dscp_test_config(&fuzz_params.cp_module);
}

int
LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) { // NOLINT
	if (fuzz_params.module == NULL) {
		if (fuzz_setup() != 0) {
			exit(1); // Proper setup is essential for continuing
		}
	}

	return fuzzing_process_packet(&fuzz_params, data, size);
}
