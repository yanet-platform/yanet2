#include <errno.h>
#include <netinet/in.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "lib/dataplane/config/zone.h"
#include "modules/unrdup/dataplane/config.h"
#include "modules/unrdup/dataplane/dataplane.h"

#include "common/container_of.h"
#include "common/strutils.h"
#include "lib/classify/compiler/helper.h"
#include "lib/classify/compiler/net4.h"
#include "lib/classify/compiler/net6.h"
#include "lib/classify/compiler/u16_ranges.h"
#include "lib/fuzzing/fuzzing.h"

static struct fuzzing_params fuzz_params = {0};

#define FUZZ_SERVICE_PORT 443

static const uint8_t fuzz_vip4[NET4_LEN] = {192, 0, 2, 1};
static const uint8_t fuzz_vip6[NET6_LEN] = {
	0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1
};

static const uint8_t fuzz_peer4[NET4_LEN] = {10, 0, 0, 10};
static const uint8_t fuzz_peer6[NET6_LEN] = {
	0x20, 0x01, 0x0d, 0xb8, 0, 0xb, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x11
};

static const uint8_t fuzz_source4[NET4_LEN] = {10, 0, 0, 1};
static const uint8_t fuzz_mask4[NET4_LEN] = {0xff, 0xff, 0xff, 0xfc};
static const uint8_t fuzz_source6[NET6_LEN] = {
	0x20, 0x01, 0x0d, 0xb8, 0, 0xa, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0
};
static const uint8_t fuzz_mask6[NET6_LEN] = {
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
	0xff,
	0,
	0,
	0,
	0
};

#define UNRDUP_FUZZ_ARENA_SIZE (1 << 24)

static void *unrdup_fuzz_arena;
static struct block_allocator unrdup_fuzz_ba;
static struct memory_context unrdup_fuzz_mctx;

static int
unrdup_fuzz_memory_init(void) {
	if (unrdup_fuzz_arena != NULL) {
		return 0;
	}

	unrdup_fuzz_arena = malloc(UNRDUP_FUZZ_ARENA_SIZE);
	if (unrdup_fuzz_arena == NULL) {
		return -ENOMEM;
	}

	block_allocator_init(&unrdup_fuzz_ba);
	block_allocator_put_arena(
		&unrdup_fuzz_ba, unrdup_fuzz_arena, UNRDUP_FUZZ_ARENA_SIZE
	);

	return memory_context_init(
		&unrdup_fuzz_mctx, "unrdup_fuzz", &unrdup_fuzz_ba
	);
}

// The one classifier rule of a family: its VIP and the service port, whose
// endpoint is the first and only one.
struct unrdup_fuzz_rule {
	struct classifier_rule rule;
	struct net4 net4;
	struct net6 net6;
	struct filter_u16_span port;
};

static inline void
unrdup_fuzz_get_net4_srcs(
	const struct classifier_rule *rule, struct filter_net4s *nets
) {
	struct unrdup_fuzz_rule *fuzz_rule =
		container_of(rule, struct unrdup_fuzz_rule, rule);
	nets->items = &fuzz_rule->net4;
	nets->count = 1;
}

static inline void
unrdup_fuzz_get_net6_srcs(
	const struct classifier_rule *rule, struct filter_net6s *nets
) {
	struct unrdup_fuzz_rule *fuzz_rule =
		container_of(rule, struct unrdup_fuzz_rule, rule);
	nets->items = &fuzz_rule->net6;
	nets->count = 1;
}

static inline void
unrdup_fuzz_get_port_srcs(
	const struct classifier_rule *rule, struct filter_u16_ranges *ranges
) {
	const struct unrdup_fuzz_rule *fuzz_rule =
		container_of(rule, struct unrdup_fuzz_rule, rule);
	ranges->items = &fuzz_rule->port;
	ranges->count = 1;
}

CLASSIFY_NET4_COMPILE(unrdup_fuzz_net4_src, unrdup_fuzz_get_net4_srcs)
CLASSIFY_NET6_COMPILE(unrdup_fuzz_net6_src, unrdup_fuzz_get_net6_srcs)
CLASSIFY_U16_RANGES_COMPILE(
	unrdup_fuzz_port_src,
	struct classify_attr_port,
	unrdup_fuzz_get_port_srcs
)

/*
 * Compiles a family's classifier of its one rule as the control plane does:
 * the VIP and the port, joined and decoded into the endpoint.
 */
static int
unrdup_fuzz_classifier_init(
	struct memory_context *memory_context,
	int is4,
	struct unrdup_fuzz_rule *fuzz_rule,
	void *classifier
) {
	struct unrdup_classifier_ip4 *cls4 = classifier;
	struct unrdup_classifier_ip6 *cls6 = classifier;
	const struct classifier_rule *rules[] = {&fuzz_rule->rule};

	struct classifier stage_net = {0};
	struct classifier stage_port = {0};
	struct classifier stage_endpoint = {0};
	int rc = -1;

	if (is4 ? classify_unrdup_fuzz_net4_src_compile(
			  memory_context,
			  "ip4:net4_src",
			  rules,
			  1,
			  &cls4->src_attr,
			  &stage_net
		  )
		: classify_unrdup_fuzz_net6_src_compile(
			  memory_context,
			  "ip6:net6_src",
			  rules,
			  1,
			  &cls6->src_attr,
			  &stage_net
		  )) {
		goto out;
	}
	if (classify_unrdup_fuzz_port_src_compile(
		    memory_context,
		    is4 ? "ip4:port_src" : "ip6:port_src",
		    rules,
		    1,
		    is4 ? &cls4->port_attr : &cls6->port_attr,
		    &stage_port
	    )) {
		goto out;
	}
	if (classify_join(
		    memory_context,
		    is4 ? "ip4:root_joint" : "ip6:root_joint",
		    &stage_net,
		    &stage_port,
		    1,
		    is4 ? &cls4->root_joint : &cls6->root_joint,
		    &stage_endpoint
	    )) {
		goto out;
	}
	if (classify_decode(
		    memory_context,
		    is4 ? "ip4:rules" : "ip6:rules",
		    &stage_endpoint,
		    rules,
		    1,
		    is4 ? &cls4->rule_map : &cls6->rule_map
	    )) {
		goto out;
	}
	rc = 0;

out:
	classifier_fini(&stage_net, memory_context, 1);
	classifier_fini(&stage_port, memory_context, 1);
	classifier_fini(&stage_endpoint, memory_context, 1);
	return rc;
}

static void *
unrdup_fuzz_zalloc(struct memory_context *memory_context, size_t size) {
	void *block = memory_balloc(memory_context, size);
	if (block != NULL) {
		memset(block, 0, size);
	}
	return block;
}

/*
 * Builds the configuration the fuzzer runs; a failed setup ends the fuzzer,
 * so nothing is released on the way out.
 *
 * It holds both sources, an IPv4 and an IPv6 service with a peer of each
 * family, and per family the endpoint of the service port over TCP and UDP
 * with its classifier.
 */
static int
unrdup_test_config(struct cp_module **cp_module, yanet_error **err) {
	if (unrdup_fuzz_memory_init()) {
		return -ENOMEM;
	}

	struct unrdup_module_config *config = unrdup_fuzz_zalloc(
		&unrdup_fuzz_mctx, sizeof(struct unrdup_module_config)
	);
	if (config == NULL) {
		return -ENOMEM;
	}

	strtcpy(config->cp_module.name,
		"unrdup_test",
		sizeof(config->cp_module.name));
	memory_context_init_from(
		&config->cp_module.entity.memory_context,
		&unrdup_fuzz_mctx,
		"unrdup_test"
	);
	struct memory_context *memory_context =
		&config->cp_module.entity.memory_context;

	memcpy(config->source4.v4.addr, fuzz_source4, NET4_LEN);
	memcpy(config->source4.v4.mask, fuzz_mask4, NET4_LEN);
	memcpy(config->source6.v6.addr, fuzz_source6, NET6_LEN);
	memcpy(config->source6.v6.mask, fuzz_mask6, NET6_LEN);

	struct unrdup_peer *peers = unrdup_fuzz_zalloc(
		memory_context, 2 * sizeof(struct unrdup_peer)
	);
	struct unrdup_service *services = unrdup_fuzz_zalloc(
		memory_context, 2 * sizeof(struct unrdup_service)
	);
	struct unrdup_endpoint *endpoints4 = unrdup_fuzz_zalloc(
		memory_context, sizeof(struct unrdup_endpoint)
	);
	struct unrdup_endpoint *endpoints6 = unrdup_fuzz_zalloc(
		memory_context, sizeof(struct unrdup_endpoint)
	);
	struct unrdup_classifier_ip4 *classifier4 = unrdup_fuzz_zalloc(
		memory_context, sizeof(struct unrdup_classifier_ip4)
	);
	struct unrdup_classifier_ip6 *classifier6 = unrdup_fuzz_zalloc(
		memory_context, sizeof(struct unrdup_classifier_ip6)
	);
	if (peers == NULL || services == NULL || endpoints4 == NULL ||
	    endpoints6 == NULL || classifier4 == NULL || classifier6 == NULL) {
		return -ENOMEM;
	}

	peers[0].family = ip_family_ip4;
	memcpy(peers[0].addr.v4.bytes, fuzz_peer4, NET4_LEN);
	peers[1].family = ip_family_ip6;
	memcpy(peers[1].addr.v6.bytes, fuzz_peer6, NET6_LEN);

	for (uint64_t idx = 0; idx < 2; ++idx) {
		services[idx].peer_count = 2;
		SET_OFFSET_OF(&services[idx].peers, peers);
	}
	SET_OFFSET_OF(&config->services, services);
	config->service_count = 2;

	uint32_t both = UNRDUP_PROTO_TCP_BIT | UNRDUP_PROTO_UDP_BIT;
	endpoints4->service_idx = 0;
	endpoints4->proto_mask = both;
	endpoints6->service_idx = 1;
	endpoints6->proto_mask = both;

	struct unrdup_fuzz_rule rule4;
	memset(&rule4, 0, sizeof(rule4));
	memcpy(rule4.net4.addr, fuzz_vip4, NET4_LEN);
	memset(rule4.net4.mask, 0xff, NET4_LEN);
	rule4.port.from = FUZZ_SERVICE_PORT;
	rule4.port.to = FUZZ_SERVICE_PORT;

	struct unrdup_fuzz_rule rule6;
	memset(&rule6, 0, sizeof(rule6));
	memcpy(rule6.net6.addr, fuzz_vip6, NET6_LEN);
	memset(rule6.net6.mask, 0xff, NET6_LEN);
	rule6.port.from = FUZZ_SERVICE_PORT;
	rule6.port.to = FUZZ_SERVICE_PORT;

	if (unrdup_fuzz_classifier_init(
		    memory_context, 1, &rule4, classifier4
	    ) ||
	    unrdup_fuzz_classifier_init(
		    memory_context, 0, &rule6, classifier6
	    )) {
		return -EINVAL;
	}
	SET_OFFSET_OF(&config->classifier4, classifier4);
	SET_OFFSET_OF(&config->endpoints4, endpoints4);
	config->endpoint4_count = 1;
	SET_OFFSET_OF(&config->classifier6, classifier6);
	SET_OFFSET_OF(&config->endpoints6, endpoints6);
	config->endpoint6_count = 1;

	if (counter_registry_init(
		    &config->cp_module.counter_registry, &fuzz_params.mctx
	    )) {
		return -ENOMEM;
	}

	struct {
		const char *name;
		uint64_t size;
		uint64_t *dst;
	} counters[] = {
		{"unrdup_redistributed", 2, &config->redistributed_counter_id},
		{"unrdup_tunneled_received",
		 2,
		 &config->tunneled_received_counter_id},
		{"unrdup_clones_sent", 2, &config->clones_sent_counter_id},
		{"unrdup_clone_failed", 1, &config->clone_failed_counter_id},
		{"unrdup_encap_failed", 1, &config->encap_failed_counter_id},
		{"unrdup_peer_no_source", 1, &config->peer_no_source_counter_id
		},
		{"unrdup_unserved", 1, &config->unserved_counter_id},
		{"unrdup_misaddressed", 1, &config->misaddressed_counter_id},
		{"unrdup_malformed", 1, &config->malformed_counter_id},
	};
	for (size_t idx = 0; idx < sizeof(counters) / sizeof(counters[0]);
	     ++idx) {
		uint64_t id = counter_registry_register(
			&config->cp_module.counter_registry,
			counters[idx].name,
			counters[idx].size,
			err
		);
		if (id == (uint64_t)-1) {
			return -ENOMEM;
		}
		*counters[idx].dst = id;
	}

	if (counter_registry_link(
		    &config->cp_module.counter_registry, NULL, err
	    )) {
		return -EINVAL;
	}

	struct counter_storage *counter_storage = counter_storage_spawn(
		&fuzz_params.mctx, NULL, &config->cp_module.counter_registry
	);
	if (counter_storage == NULL) {
		return -ENOMEM;
	}
	SET_OFFSET_OF(
		&fuzz_params.module_ectx.counter_storage, counter_storage
	);
	fuzz_params.module_ectx.abs_counter_storage = counter_storage;

	*cp_module = &config->cp_module;
	return 0;
}

static int
fuzz_setup(yanet_error **err) {
	if (fuzzing_params_init(
		    &fuzz_params, "unrdup fuzzing", new_module_unrdup
	    ) != 0) {
		return EXIT_FAILURE;
	}

	fuzz_params.worker =
		memory_balloc(&fuzz_params.mctx, sizeof(struct dp_worker));
	if (fuzz_params.worker == NULL) {
		return EXIT_FAILURE;
	}
	memset(fuzz_params.worker, 0, sizeof(struct dp_worker));
	fuzz_params.worker->rx_mempool = fuzz_params.mempool;

	return unrdup_test_config(&fuzz_params.cp_module, err);
}

int
LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) { // NOLINT
	if (fuzz_params.module == NULL) {
		yanet_error *err = NULL;
		if (fuzz_setup(&err) != 0) {
			exit(1);
		}
	}

	return fuzzing_process_packet(&fuzz_params, data, size);
}
