#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

#include <rte_ip.h>
#include <rte_mbuf.h>

#include "modules/nat64/dataplane/config.h"
#include "modules/nat64/dataplane/nat64dp.h"

#include "common/lpm.h"
#include "common/memory.h"
#include "common/memory_address.h"
#include "common/strutils.h"

#include "lib/fuzzing/fuzzing.h"

static struct fuzzing_params fuzz_params = {0};

// The module's state of the one execution context that runs the target.
static struct nat64_prepared fuzz_prepared;

// The IPv6 prefix 2001:db8::/96 the mappings synthesize addresses in.
static const uint8_t fuzz_prefix[12] = {0x20, 0x01, 0x0d, 0xb8};

// The mappings of 198.51.100.1-4 to 2001:db8::4 down to 2001:db8::1.
static const struct {
	uint8_t ip4[4];
	uint8_t ip6[16];
} fuzz_mappings[] = {
	{{198, 51, 100, 1}, {0x20, 0x01, 0x0d, 0xb8, [15] = 4}},
	{{198, 51, 100, 2}, {0x20, 0x01, 0x0d, 0xb8, [15] = 3}},
	{{198, 51, 100, 3}, {0x20, 0x01, 0x0d, 0xb8, [15] = 2}},
	{{198, 51, 100, 4}, {0x20, 0x01, 0x0d, 0xb8, [15] = 1}},
};

#define FUZZ_MAPPING_COUNT (sizeof(fuzz_mappings) / sizeof(fuzz_mappings[0]))

/*
 * Builds the configuration the target translates by, as the control plane
 * lays it out: the prefix and the mappings in arrays of the capacity their
 * growth reaches, both found through their prefix trees.
 *
 * A failure leaves the memory to the process, which exits.
 */
static int
nat64_fuzz_config(struct cp_module **cp_module) {
	struct nat64_module_config *config =
		memory_balloc(&fuzz_params.mctx, sizeof(*config));
	if (config == NULL) {
		return -ENOMEM;
	}
	memset(config, 0, sizeof(*config));
	strtcpy(config->cp_module.name,
		"nat64_test",
		sizeof(config->cp_module.name));
	memory_context_init_from(
		&config->cp_module.entity.memory_context,
		&fuzz_params.mctx,
		"nat64_test"
	);
	config->mtu.ipv4 = 1450;
	config->mtu.ipv6 = 1280;

	struct memory_context *memory_context =
		&config->cp_module.entity.memory_context;
	if (lpm_init(&config->mappings.v4_to_v6, memory_context, "v4_to_v6") ||
	    lpm_init(&config->mappings.v6_to_v4, memory_context, "v6_to_v4") ||
	    lpm_init(
		    &config->prefixes.v6_prefixes, memory_context, "v6_prefixes"
	    )) {
		return -ENOMEM;
	}

	struct nat64_prefix *prefixes =
		memory_balloc(memory_context, sizeof(*prefixes));
	struct ip4to6 *mappings = memory_balloc(
		memory_context, FUZZ_MAPPING_COUNT * sizeof(*mappings)
	);
	if (prefixes == NULL || mappings == NULL) {
		return -ENOMEM;
	}

	memcpy(prefixes[0].prefix, fuzz_prefix, sizeof(fuzz_prefix));
	SET_OFFSET_OF(&config->prefixes.prefixes, prefixes);
	config->prefixes.count = 1;
	if (lpm_insert(
		    &config->prefixes.v6_prefixes,
		    sizeof(fuzz_prefix),
		    fuzz_prefix,
		    fuzz_prefix,
		    0
	    )) {
		return -ENOMEM;
	}

	for (uint32_t idx = 0; idx < FUZZ_MAPPING_COUNT; idx++) {
		mappings[idx] = (struct ip4to6){.prefix_index = 0};
		memcpy(&mappings[idx].ip4, fuzz_mappings[idx].ip4, 4);
		memcpy(mappings[idx].ip6, fuzz_mappings[idx].ip6, 16);
		if (lpm_insert(
			    &config->mappings.v6_to_v4,
			    16,
			    fuzz_mappings[idx].ip6,
			    fuzz_mappings[idx].ip6,
			    idx
		    ) ||
		    lpm_insert(
			    &config->mappings.v4_to_v6,
			    4,
			    fuzz_mappings[idx].ip4,
			    fuzz_mappings[idx].ip4,
			    idx
		    )) {
			return -ENOMEM;
		}
	}
	SET_OFFSET_OF(&config->mappings.list, mappings);
	config->mappings.count = FUZZ_MAPPING_COUNT;

	*cp_module = &config->cp_module;
	return 0;
}

static int
fuzz_setup() {
	if (fuzzing_params_init(
		    &fuzz_params, "nat64 fuzzing", new_module_nat64
	    ) != 0) {
		return EXIT_FAILURE;
	}

	// Place the context's state where the module's handler finds it.
	memset(&fuzz_prepared, 0, sizeof(fuzz_prepared));
	SET_OFFSET_OF(&fuzz_params.module_ectx.module_prepared, &fuzz_prepared);
	fuzz_params.module_ectx.abs_module_prepared = &fuzz_prepared;

	return nat64_fuzz_config(&fuzz_params.cp_module);
}

RTE_LOG_REGISTER_DEFAULT(nat64test_logtype, EMERG);
#define RTE_LOGTYPE_NAT64_TEST nat64test_logtype

int
LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) { // NOLINT
	if (fuzz_params.module == NULL) {
		// Disable all logging during fuzzing to avoid spam
		rte_log_set_global_level(RTE_LOG_EMERG);
		rte_log_set_level(RTE_LOGTYPE_NAT64_TEST, RTE_LOG_EMERG);

		if (fuzz_setup() != 0) {
			exit(1); // Proper setup is essential for continuing
		}
	}

	return fuzzing_process_packet(&fuzz_params, data, size);
}
