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
#include "modules/mirror/dataplane/config.h"
#include "modules/mirror/dataplane/dataplane.h"

#include "lib/fuzzing/fuzzing.h"

// Mirror module filter compilation needs more memory than the default 1 MB
// arena.
//
// ASAN redzones inflate allocations significantly, so 16 MB is needed for
// fuzzing builds.
#define MIRROR_EXTRA_ARENA_SIZE (16 << 20)

// The fuzzed configuration holds one rule per classifier: l2, IPv4 and
// IPv6.
#define MIRROR_FUZZ_RULE_COUNT 3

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
 * Builds the configuration of the rules as the mirror control plane
 * does; a failure leaves what it built to the fuzzer's exit.
 *
 * The targets come first, then per projection the device and VLAN classes
 * joined, for a family joined with the network pair as well, and decoded
 * over the rule of that projection.
 */
static int
mirror_fuzz_build(
	struct mirror_module_config *config,
	struct fuzz_rule *rules,
	yanet_error **err
) {
	struct cp_module *cp_module = &config->cp_module;
	struct memory_context *memory_context =
		&cp_module->entity.memory_context;
	const uint32_t count = MIRROR_FUZZ_RULE_COUNT;

	struct mirror_target *targets = (struct mirror_target *)memory_balloc(
		memory_context, sizeof(struct mirror_target) * count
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
	const struct classifier_rule *l2[] = {&rules[0].rule, NULL, NULL};
	const struct classifier_rule *ip4[] = {NULL, &rules[1].rule, NULL};
	const struct classifier_rule *ip6[] = {NULL, NULL, &rules[2].rule};

	struct classifier dev2 = {0};
	struct classifier vlan2 = {0};
	struct classifier root2 = {0};
	struct classifier dev4 = {0};
	struct classifier vlan4 = {0};
	struct classifier dev_vlan4 = {0};
	struct classifier src4 = {0};
	struct classifier dst4 = {0};
	struct classifier nets4 = {0};
	struct classifier root4 = {0};
	struct classifier dev6 = {0};
	struct classifier vlan6 = {0};
	struct classifier dev_vlan6 = {0};
	struct classifier src6 = {0};
	struct classifier dst6 = {0};
	struct classifier nets6 = {0};
	struct classifier root6 = {0};

	struct mirror_classifier_vlan *cls_l2 = &config->classifier_vlan;
	struct mirror_classifier_ip4 *cls_ip4 = &config->classifier_ip4;
	struct mirror_classifier_ip6 *cls_ip6 = &config->classifier_ip6;
	int rc = classify_fuzz_device_compile(
			 memory_context,
			 "l2:device",
			 l2,
			 count,
			 &cls_l2->dev_attr,
			 &dev2
		 ) ||
		 classify_fuzz_vlan_compile(
			 memory_context,
			 "l2:vlan",
			 l2,
			 count,
			 &cls_l2->vlan_attr,
			 &vlan2
		 ) ||
		 classify_join(
			 memory_context,
			 "l2:joint",
			 &dev2,
			 &vlan2,
			 count,
			 &cls_l2->joint,
			 &root2
		 ) ||
		 classify_decode(
			 memory_context,
			 "l2:rules",
			 &root2,
			 l2,
			 count,
			 &cls_l2->rule_map
		 ) ||
		 classify_fuzz_device_compile(
			 memory_context,
			 "ip4:device",
			 ip4,
			 count,
			 &cls_ip4->dev_attr,
			 &dev4
		 ) ||
		 classify_fuzz_vlan_compile(
			 memory_context,
			 "ip4:vlan",
			 ip4,
			 count,
			 &cls_ip4->vlan_attr,
			 &vlan4
		 ) ||
		 classify_join(
			 memory_context,
			 "ip4:dev_vlan_joint",
			 &dev4,
			 &vlan4,
			 count,
			 &cls_ip4->dev_vlan_joint,
			 &dev_vlan4
		 ) ||
		 classify_fuzz_net4_src_compile(
			 memory_context,
			 "ip4:net4_src",
			 ip4,
			 count,
			 &cls_ip4->net4_src_attr,
			 &src4
		 ) ||
		 classify_fuzz_net4_dst_compile(
			 memory_context,
			 "ip4:net4_dst",
			 ip4,
			 count,
			 &cls_ip4->net4_dst_attr,
			 &dst4
		 ) ||
		 classify_join(
			 memory_context,
			 "ip4:nets_joint",
			 &src4,
			 &dst4,
			 count,
			 &cls_ip4->nets_joint,
			 &nets4
		 ) ||
		 classify_join(
			 memory_context,
			 "ip4:root_joint",
			 &dev_vlan4,
			 &nets4,
			 count,
			 &cls_ip4->root_joint,
			 &root4
		 ) ||
		 classify_decode(
			 memory_context,
			 "ip4:rules",
			 &root4,
			 ip4,
			 count,
			 &cls_ip4->rule_map
		 ) ||
		 classify_fuzz_device_compile(
			 memory_context,
			 "ip6:device",
			 ip6,
			 count,
			 &cls_ip6->dev_attr,
			 &dev6
		 ) ||
		 classify_fuzz_vlan_compile(
			 memory_context,
			 "ip6:vlan",
			 ip6,
			 count,
			 &cls_ip6->vlan_attr,
			 &vlan6
		 ) ||
		 classify_join(
			 memory_context,
			 "ip6:dev_vlan_joint",
			 &dev6,
			 &vlan6,
			 count,
			 &cls_ip6->dev_vlan_joint,
			 &dev_vlan6
		 ) ||
		 classify_fuzz_net6_src_compile(
			 memory_context,
			 "ip6:net6_src",
			 ip6,
			 count,
			 &cls_ip6->net6_src_attr,
			 &src6
		 ) ||
		 classify_fuzz_net6_dst_compile(
			 memory_context,
			 "ip6:net6_dst",
			 ip6,
			 count,
			 &cls_ip6->net6_dst_attr,
			 &dst6
		 ) ||
		 classify_join(
			 memory_context,
			 "ip6:nets_joint",
			 &src6,
			 &dst6,
			 count,
			 &cls_ip6->nets_joint,
			 &nets6
		 ) ||
		 classify_join(
			 memory_context,
			 "ip6:root_joint",
			 &dev_vlan6,
			 &nets6,
			 count,
			 &cls_ip6->root_joint,
			 &root6
		 ) ||
		 classify_decode(
			 memory_context,
			 "ip6:rules",
			 &root6,
			 ip6,
			 count,
			 &cls_ip6->rule_map
		 );

	struct classifier *stages[] = {
		&dev2,
		&vlan2,
		&root2,
		&dev4,
		&vlan4,
		&dev_vlan4,
		&src4,
		&dst4,
		&nets4,
		&root4,
		&dev6,
		&vlan6,
		&dev_vlan6,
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
mirror_test_config(struct cp_module **cp_module, yanet_error **err) {
	struct mirror_module_config *config =
		(struct mirror_module_config *)memory_balloc(
			&fuzz_params.mctx, sizeof(struct mirror_module_config)
		);

	if (!config) {
		return -ENOMEM;
	}

	memset(config, 0, sizeof(struct mirror_module_config));

	// Initialize cp_module fields.
	strtcpy(config->cp_module.name,
		"mirror_test",
		sizeof(config->cp_module.name));
	memory_context_init_from(
		&config->cp_module.entity.memory_context,
		&fuzz_params.mctx,
		"mirror_test"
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
	struct fuzz_rule rules[MIRROR_FUZZ_RULE_COUNT] = {
		{.target = "dev1", .counter = "cnt_l2", .mode = MIRROR_MODE_OUT
		},
		{.target = "dev1",
		 .counter = "cnt_v4",
		 .mode = MIRROR_MODE_IN,
		 .src_net4s = {.items = &net4, .count = 1},
		 .dst_net4s = {.items = &net4, .count = 1}},
		{.target = "dev0",
		 .counter = "cnt_v6",
		 .mode = MIRROR_MODE_IN,
		 .src_net6s = {.items = &net6, .count = 1},
		 .dst_net6s = {.items = &net6, .count = 1}},
	};

	if (mirror_fuzz_build(config, rules, err) != 0) {
		goto fail;
	}

	// Set up counter storage, because "mirror_handle_packets" accesses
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

	// The device classification and routing resolve through the context:
	// the hand-built module context never runs the execution-context
	// commit, so the zeroed module device id classifies every packet as
	// module device zero and the empty device target table drops every
	// routed packet safely.

	*cp_module = (struct cp_module *)config;
	return 0;

fail:
	// Frees directly against the harness arena: the hand-built
	// configuration has no owning agent a module free could release.
	cp_module_fini(&config->cp_module);
	memory_bfree(
		&fuzz_params.mctx, config, sizeof(struct mirror_module_config)
	);
	return -EINVAL;
}

static int
fuzz_setup(yanet_error **err) {
	if (fuzzing_params_init(
		    &fuzz_params, "mirror fuzzing", new_module_mirror
	    ) != 0) {
		return EXIT_FAILURE;
	}

	// Add extra memory arena for filter compilation.
	void *arena = malloc(MIRROR_EXTRA_ARENA_SIZE);
	if (arena == NULL) {
		return EXIT_FAILURE;
	}
	block_allocator_put_arena(
		&fuzz_params.ba, arena, MIRROR_EXTRA_ARENA_SIZE
	);

	// Create a minimal "dp_worker" for counter access and packet cloning.
	fuzz_params.worker =
		memory_balloc(&fuzz_params.mctx, sizeof(struct dp_worker));
	if (fuzz_params.worker == NULL) {
		return EXIT_FAILURE;
	}
	memset(fuzz_params.worker, 0, sizeof(struct dp_worker));

	// The mirror handler clones every packet from this mempool.
	fuzz_params.worker->rx_mempool = fuzz_params.mempool;

	return mirror_test_config(&fuzz_params.cp_module, err);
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
