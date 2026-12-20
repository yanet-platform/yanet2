#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

#include "common/container_of.h"
#include "lib/classify/compiler/device.h"
#include "lib/classify/compiler/helper.h"
#include "lib/classify/compiler/line.h"
#include "lib/classify/compiler/net4.h"
#include "lib/classify/compiler/net6.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/dataplane/config/zone.h"
#include "modules/forward/dataplane/config.h"
#include "modules/forward/dataplane/dataplane.h"

#include "lib/fuzzing/fuzzing.h"

// The fuzzed configuration holds one rule per filter: l2, IPv4 and IPv6.
#define FORWARD_FUZZ_RULE_COUNT 3

static struct fuzzing_params fuzz_params = {0};

// A rule of the fuzzed configuration: its networks, any device and VLAN.
struct fuzz_rule {
	struct classifier_rule rule;
	const char *target;
	const char *counter;
	uint8_t mode;
	struct filter_net4s src_net4s;
	struct filter_net4s dst_net4s;
	struct filter_net6s src_net6s;
	struct filter_net6s dst_net6s;
};

static void
fuzz_rule_get_devices(
	const struct classifier_rule *rule, struct filter_devices *devices
) {
	(void)rule;
	*devices = (struct filter_devices){0};
}

static void
fuzz_rule_get_vlan_ranges(
	const struct classifier_rule *rule, struct classify_line_ranges *ranges
) {
	(void)rule;
	*ranges = (struct classify_line_ranges){0};
}

static void
fuzz_rule_get_net4_srcs(
	const struct classifier_rule *rule, struct filter_net4s *nets
) {
	*nets = container_of(rule, struct fuzz_rule, rule)->src_net4s;
}

static void
fuzz_rule_get_net4_dsts(
	const struct classifier_rule *rule, struct filter_net4s *nets
) {
	*nets = container_of(rule, struct fuzz_rule, rule)->dst_net4s;
}

static void
fuzz_rule_get_net6_srcs(
	const struct classifier_rule *rule, struct filter_net6s *nets
) {
	*nets = container_of(rule, struct fuzz_rule, rule)->src_net6s;
}

static void
fuzz_rule_get_net6_dsts(
	const struct classifier_rule *rule, struct filter_net6s *nets
) {
	*nets = container_of(rule, struct fuzz_rule, rule)->dst_net6s;
}

CLASSIFY_DEVICE_COMPILE(fuzz_device, fuzz_rule_get_devices)
CLASSIFY_LINE_COMPILE(
	fuzz_vlan, struct classify_attr_line, 4096, fuzz_rule_get_vlan_ranges
)
CLASSIFY_NET4_COMPILE(fuzz_net4_src, fuzz_rule_get_net4_srcs)
CLASSIFY_NET4_COMPILE(fuzz_net4_dst, fuzz_rule_get_net4_dsts)
CLASSIFY_NET6_COMPILE(fuzz_net6_src, fuzz_rule_get_net6_srcs)
CLASSIFY_NET6_COMPILE(fuzz_net6_dst, fuzz_rule_get_net6_dsts)

/*
 * Builds the configuration of the rules as the forward control plane
 * does; a failure leaves what it built to the fuzzer's exit.
 *
 * The targets come first, then the core device and VLAN classes over
 * every rule, the l2 filter decoding the rule without networks, and per
 * family the network pair joined onto the core, the root decoded in
 * place over the rule of that family.
 */
static int
forward_fuzz_build(
	struct forward_module_config *config,
	struct fuzz_rule *rules,
	yanet_error **err
) {
	struct cp_module *cp_module = &config->cp_module;
	struct memory_context *memory_context =
		&cp_module->entity.memory_context;
	const uint32_t count = FORWARD_FUZZ_RULE_COUNT;

	struct forward_target *targets = (struct forward_target *)memory_balloc(
		memory_context, sizeof(struct forward_target) * count
	);
	if (targets == NULL) {
		return -1;
	}
	SET_OFFSET_OF(&config->targets, targets);
	config->target_count = count;
	for (uint32_t idx = 0; idx < count; ++idx) {
		if (cp_module_link_device(
			    cp_module,
			    rules[idx].target,
			    &targets[idx].device_id,
			    err
		    )) {
			return -1;
		}
		targets[idx].mode = rules[idx].mode;
		targets[idx].counter_id = counter_registry_register(
			&cp_module->counter_registry, rules[idx].counter, 2, err
		);
		if (targets[idx].counter_id == (uint64_t)-1) {
			return -1;
		}
	}

	// Rule 0 is the l2 rule, rule 1 the IPv4 one, rule 2 the IPv6 one.
	const struct classifier_rule *all[] = {
		&rules[0].rule, &rules[1].rule, &rules[2].rule
	};
	const struct classifier_rule *l2[] = {&rules[0].rule, NULL, NULL};
	const struct classifier_rule *ip4[] = {NULL, &rules[1].rule, NULL};
	const struct classifier_rule *ip6[] = {NULL, NULL, &rules[2].rule};

	struct classifier dev = {0};
	struct classifier vlan = {0};
	struct classifier core = {0};
	struct classifier src4 = {0};
	struct classifier dst4 = {0};
	struct classifier nets4 = {0};
	struct classifier root4 = {0};
	struct classifier src6 = {0};
	struct classifier dst6 = {0};
	struct classifier nets6 = {0};
	struct classifier root6 = {0};

	struct fwd_classifier_core *cls_core = &config->classifier_core;
	struct fwd_classifier_net4 *cls_net4 = &config->classifier_net4;
	struct fwd_classifier_net6 *cls_net6 = &config->classifier_net6;
	int rc = classify_fuzz_device_compile(
			 memory_context,
			 "l2:device",
			 all,
			 count,
			 &cls_core->dev_attr,
			 &dev
		 ) ||
		 classify_fuzz_vlan_compile(
			 memory_context,
			 "l2:vlan",
			 all,
			 count,
			 &cls_core->vlan_attr,
			 &vlan
		 ) ||
		 classify_join(
			 memory_context,
			 "l2:joint",
			 &dev,
			 &vlan,
			 count,
			 &cls_core->joint,
			 &core
		 ) ||
		 classify_decode(
			 memory_context,
			 "l2:rules",
			 &core,
			 l2,
			 count,
			 &config->filter_vlan.rule_map
		 ) ||
		 classify_fuzz_net4_src_compile(
			 memory_context,
			 "ip4:net4_src",
			 ip4,
			 count,
			 &cls_net4->src_attr,
			 &src4
		 ) ||
		 classify_fuzz_net4_dst_compile(
			 memory_context,
			 "ip4:net4_dst",
			 ip4,
			 count,
			 &cls_net4->dst_attr,
			 &dst4
		 ) ||
		 classify_join(
			 memory_context,
			 "ip4:nets_joint",
			 &src4,
			 &dst4,
			 count,
			 &cls_net4->joint,
			 &nets4
		 ) ||
		 classify_join(
			 memory_context,
			 "ip4:root_joint",
			 &core,
			 &nets4,
			 count,
			 &config->filter_ip4.root_joint,
			 &root4
		 ) ||
		 classify_decode_joint(
			 &root4, ip4, count, &config->filter_ip4.root_joint
		 ) ||
		 classify_fuzz_net6_src_compile(
			 memory_context,
			 "ip6:net6_src",
			 ip6,
			 count,
			 &cls_net6->src_attr,
			 &src6
		 ) ||
		 classify_fuzz_net6_dst_compile(
			 memory_context,
			 "ip6:net6_dst",
			 ip6,
			 count,
			 &cls_net6->dst_attr,
			 &dst6
		 ) ||
		 classify_join(
			 memory_context,
			 "ip6:nets_joint",
			 &src6,
			 &dst6,
			 count,
			 &cls_net6->joint,
			 &nets6
		 ) ||
		 classify_join(
			 memory_context,
			 "ip6:root_joint",
			 &core,
			 &nets6,
			 count,
			 &config->filter_ip6.root_joint,
			 &root6
		 ) ||
		 classify_decode_joint(
			 &root6, ip6, count, &config->filter_ip6.root_joint
		 );

	struct classifier *stages[] = {
		&dev,
		&vlan,
		&core,
		&src4,
		&dst4,
		&nets4,
		&root4,
		&src6,
		&dst6,
		&nets6,
		&root6,
	};
	for (size_t idx = 0; idx < sizeof(stages) / sizeof(stages[0]); ++idx) {
		classifier_fini(stages[idx], memory_context, count);
	}
	return rc ? -1 : 0;
}

static int
forward_test_config(struct cp_module **cp_module, yanet_error **err) {
	struct forward_module_config *config =
		(struct forward_module_config *)memory_balloc(
			&fuzz_params.mctx, sizeof(struct forward_module_config)
		);

	if (!config) {
		return -ENOMEM;
	}

	memset(config, 0, sizeof(struct forward_module_config));

	// Initialize cp_module fields.
	strtcpy(config->cp_module.name,
		"forward_test",
		sizeof(config->cp_module.name));
	memory_context_init_from(
		&config->cp_module.entity.memory_context,
		&fuzz_params.mctx,
		"forward_test"
	);

	config->cp_module.dp_module_idx = 0;
	config->cp_module.entity.agent = NULL;

	// Initialize counter registry.
	//
	// Needed by the rule counters the build registers.
	if (counter_registry_init(
		    &config->cp_module.counter_registry,
		    &config->cp_module.entity.memory_context
	    )) {
		goto fail;
	}

	// 127.0.0.0/24.
	struct net4 net4 = {
		.addr = {127, 0, 0, 0},
		.mask = {255, 255, 255, 0},
	};
	// fe80::/96.
	struct net6 net6 = {
		.addr = {0xfe, 0x80, [15] = 0},
		.mask =
			{0xff,
			 0xff,
			 0xff,
			 0xff,
			 0xff,
			 0xff,
			 0xff,
			 0xff,
			 0xff,
			 0xff,
			 0xff,
			 0xff,
			 [15] = 0},
	};
	// Rules covering the L2, IPv4 and IPv6 filter paths.
	struct fuzz_rule rules[FORWARD_FUZZ_RULE_COUNT] = {
		{.target = "dev1", .counter = "cnt_l2", .mode = FORWARD_MODE_OUT
		},
		{.target = "dev1",
		 .counter = "cnt_v4",
		 .mode = FORWARD_MODE_IN,
		 .src_net4s = {.items = &net4, .count = 1},
		 .dst_net4s = {.items = &net4, .count = 1}},
		{.target = "dev0",
		 .counter = "cnt_v6",
		 .mode = FORWARD_MODE_IN,
		 .src_net6s = {.items = &net6, .count = 1},
		 .dst_net6s = {.items = &net6, .count = 1}},
	};

	if (forward_fuzz_build(config, rules, err) != 0) {
		goto fail;
	}

	// Set up counter storage, because "forward_handle_packets" accesses
	// counters.
	if (counter_registry_link(
		    &config->cp_module.counter_registry, NULL, err
	    )) {
		goto fail;
	}

	struct counter_storage *cs = counter_storage_spawn(
		&fuzz_params.mctx, NULL, &config->cp_module.counter_registry
	);
	if (cs == NULL) {
		goto fail;
	}
	SET_OFFSET_OF(&fuzz_params.module_ectx.counter_storage, cs);
	fuzz_params.module_ectx.abs_counter_storage = cs;

	// The handler reads the core class of a packet's VLAN out of the
	// module's prepared buffer, which the execution-context commit
	// resolves.
	//
	// The hand-built module context never runs one, so the fuzzer runs
	// it over a buffer of its own: the zeroed module device id classifies
	// every packet as of module device zero, and the empty device target
	// table drops every routed packet safely.
	struct forward_prepared *prepared = memory_balloc(
		&fuzz_params.mctx, sizeof(struct forward_prepared)
	);
	if (prepared == NULL) {
		goto fail;
	}
	memset(prepared, 0, sizeof(*prepared));
	SET_OFFSET_OF(&fuzz_params.module_ectx.module_prepared, prepared);
	fuzz_params.module_ectx.abs_module_prepared = prepared;
	if (fuzz_params.module->commit_ectx_handler(
		    &fuzz_params.module_ectx, &config->cp_module
	    ) != 0) {
		memory_bfree(&fuzz_params.mctx, prepared, sizeof(*prepared));
		goto fail;
	}

	*cp_module = (struct cp_module *)config;
	return 0;

fail:
	// Frees directly against the harness arena: the hand-built
	// configuration has no owning agent a module free could release.
	cp_module_fini(&config->cp_module);
	memory_bfree(
		&fuzz_params.mctx, config, sizeof(struct forward_module_config)
	);
	return -EINVAL;
}

static int
fuzz_setup(yanet_error **err) {
	if (fuzzing_params_init(
		    &fuzz_params, "forward fuzzing", new_module_forward
	    ) != 0) {
		return EXIT_FAILURE;
	}

	// Create a minimal "dp_worker" for counter access.
	fuzz_params.worker =
		memory_balloc(&fuzz_params.mctx, sizeof(struct dp_worker));
	if (fuzz_params.worker == NULL) {
		return EXIT_FAILURE;
	}
	memset(fuzz_params.worker, 0, sizeof(struct dp_worker));

	return forward_test_config(&fuzz_params.cp_module, err);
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
