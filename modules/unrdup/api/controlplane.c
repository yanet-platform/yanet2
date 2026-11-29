#include <netinet/in.h>
#include <stdlib.h>
#include <string.h>

#include "config.h"
#include "controlplane.h"

#include "common/container_of.h"
#include "common/memory_address.h"
#include "lib/errors/errors.h"

#include "lib/classify/compiler/helper.h"
#include "lib/classify/compiler/net4.h"
#include "lib/classify/compiler/net6.h"
#include "lib/classify/compiler/u16_ranges.h"
#include "lib/controlplane/agent/agent.h"

// One slot per compiled rule: the rule and everything it points at live
// together so the whole batch is a single allocation.
struct unrdup_rule_slot {
	struct classifier_rule rule;
	struct net4 net4;
	struct net6 net6;
	struct filter_u16_span port;
	struct unrdup_endpoint endpoint;
};

// The attributes borrow the VIP and the port of a rule from its slot.
static inline void
unrdup_rule_get_net4_srcs(
	const struct classifier_rule *rule, struct filter_net4s *nets
) {
	struct unrdup_rule_slot *slot =
		container_of(rule, struct unrdup_rule_slot, rule);
	nets->items = &slot->net4;
	nets->count = 1;
}

static inline void
unrdup_rule_get_net6_srcs(
	const struct classifier_rule *rule, struct filter_net6s *nets
) {
	struct unrdup_rule_slot *slot =
		container_of(rule, struct unrdup_rule_slot, rule);
	nets->items = &slot->net6;
	nets->count = 1;
}

static inline void
unrdup_rule_get_port_srcs(
	const struct classifier_rule *rule, struct filter_u16_ranges *ranges
) {
	const struct unrdup_rule_slot *slot =
		container_of(rule, struct unrdup_rule_slot, rule);
	ranges->items = &slot->port;
	ranges->count = 1;
}

CLASSIFY_NET4_COMPILE(unrdup_net4_src, unrdup_rule_get_net4_srcs)
CLASSIFY_NET6_COMPILE(unrdup_net6_src, unrdup_rule_get_net6_srcs)
CLASSIFY_U16_RANGES_COMPILE(
	unrdup_port_src, struct classify_attr_port, unrdup_rule_get_port_srcs
)

static void
unrdup_services_free(
	struct memory_context *memory_context,
	struct unrdup_service *services,
	uint64_t service_count
) {
	for (uint64_t idx = 0; idx < service_count; ++idx) {
		struct unrdup_peer *peers = ADDR_OF(&services[idx].peers);
		if (peers != NULL) {
			memory_bfree(
				memory_context,
				peers,
				sizeof(struct unrdup_peer) *
					services[idx].peer_count
			);
		}
	}

	memory_bfree(
		memory_context,
		services,
		sizeof(struct unrdup_service) * service_count
	);
}

// Releases a family's classifier with its block; safe on a missing one and
// on a partially compiled one.
static void
unrdup_classifier_free(
	struct memory_context *memory_context,
	enum ip_family family,
	void *classifier
) {
	if (classifier == NULL) {
		return;
	}

	if (family == ip_family_ip4) {
		struct unrdup_classifier_ip4 *cls = classifier;
		classify_attr_net4_free(memory_context, &cls->src_attr);
		classify_attr_port_free(memory_context, &cls->port_attr);
		value_table_free(&cls->root_joint);
		vline_free(&cls->rule_map);
		memory_bfree(memory_context, cls, sizeof(*cls));
		return;
	}

	struct unrdup_classifier_ip6 *cls = classifier;
	classify_attr_net6_free(memory_context, &cls->src_attr);
	classify_attr_port_free(memory_context, &cls->port_attr);
	value_table_free(&cls->root_joint);
	vline_free(&cls->rule_map);
	memory_bfree(memory_context, cls, sizeof(*cls));
}

static void
unrdup_endpoints_free(
	struct memory_context *memory_context,
	struct unrdup_endpoint *endpoints,
	uint64_t endpoint_count
) {
	if (endpoints == NULL) {
		return;
	}

	memory_bfree(
		memory_context,
		endpoints,
		sizeof(struct unrdup_endpoint) * endpoint_count
	);
}

static void
unrdup_module_config_data_init(struct unrdup_module_config *config) {
	memset(&config->source4, 0, sizeof(config->source4));
	memset(&config->source6, 0, sizeof(config->source6));

	SET_OFFSET_OF(&config->services, NULL);
	config->service_count = 0;

	SET_OFFSET_OF(&config->classifier4, NULL);
	SET_OFFSET_OF(&config->classifier6, NULL);

	SET_OFFSET_OF(&config->endpoints4, NULL);
	config->endpoint4_count = 0;
	SET_OFFSET_OF(&config->endpoints6, NULL);
	config->endpoint6_count = 0;
}

static uint32_t
unrdup_proto_bit(uint8_t proto) {
	if (proto == IPPROTO_TCP) {
		return UNRDUP_PROTO_TCP_BIT;
	}
	if (proto == IPPROTO_UDP) {
		return UNRDUP_PROTO_UDP_BIT;
	}

	return 0;
}

// What one family contributes to a published configuration.
struct unrdup_family_view {
	void *classifier;
	struct unrdup_endpoint *endpoints;
	uint64_t endpoint_count;
};

static void
unrdup_family_view_free(
	struct memory_context *memory_context,
	enum ip_family family,
	struct unrdup_family_view *view
) {
	unrdup_classifier_free(memory_context, family, view->classifier);
	unrdup_endpoints_free(
		memory_context, view->endpoints, view->endpoint_count
	);
	memset(view, 0, sizeof(*view));
}

// Endpoints of one VIP and port share a rule, so a service reachable over both
// transports on one port stays a single match carrying both bits.
static void
unrdup_slots_add(
	struct unrdup_rule_slot *slots,
	uint64_t *count,
	const struct unrdup_service_config *service_config,
	uint64_t service_idx,
	const struct unrdup_port_config *port_config,
	enum ip_family family
) {
	uint32_t bit = unrdup_proto_bit(port_config->proto);
	if (bit == 0) {
		return;
	}

	int is4 = family == ip_family_ip4;
	size_t addr_len = is4 ? NET4_LEN : NET6_LEN;

	for (uint64_t idx = 0; idx < *count; ++idx) {
		struct unrdup_rule_slot *slot = slots + idx;
		const uint8_t *addr = is4 ? slot->net4.addr : slot->net6.addr;

		if (slot->port.from == port_config->port &&
		    memcmp(addr, &service_config->vip, addr_len) == 0) {
			slot->endpoint.proto_mask |= bit;
			return;
		}
	}

	struct unrdup_rule_slot *slot = slots + *count;

	slot->port.from = port_config->port;
	slot->port.to = port_config->port;

	if (is4) {
		memcpy(slot->net4.addr, service_config->vip.v4.bytes, NET4_LEN);
		memset(slot->net4.mask, 0xff, NET4_LEN);
	} else {
		memcpy(slot->net6.addr, service_config->vip.v6.bytes, NET6_LEN);
		memset(slot->net6.mask, 0xff, NET6_LEN);
	}

	slot->endpoint.service_idx = service_idx;
	slot->endpoint.proto_mask = bit;

	*count += 1;
}

void
unrdup_module_config_data_fini(struct unrdup_module_config *config) {
	struct memory_context *memory_context =
		&config->cp_module.entity.memory_context;

	struct unrdup_family_view view4 = {
		.classifier = ADDR_OF(&config->classifier4),
		.endpoints = ADDR_OF(&config->endpoints4),
		.endpoint_count = config->endpoint4_count,
	};
	unrdup_family_view_free(memory_context, ip_family_ip4, &view4);
	SET_OFFSET_OF(&config->classifier4, NULL);
	SET_OFFSET_OF(&config->endpoints4, NULL);
	config->endpoint4_count = 0;

	struct unrdup_family_view view6 = {
		.classifier = ADDR_OF(&config->classifier6),
		.endpoints = ADDR_OF(&config->endpoints6),
		.endpoint_count = config->endpoint6_count,
	};
	unrdup_family_view_free(memory_context, ip_family_ip6, &view6);
	SET_OFFSET_OF(&config->classifier6, NULL);
	SET_OFFSET_OF(&config->endpoints6, NULL);
	config->endpoint6_count = 0;

	struct unrdup_service *services = ADDR_OF(&config->services);
	if (services != NULL) {
		unrdup_services_free(
			memory_context, services, config->service_count
		);
		SET_OFFSET_OF(&config->services, NULL);
		config->service_count = 0;
	}
}

struct cp_module *
unrdup_module_config_new(
	struct agent *agent, const char *name, yanet_error **err
) {
	struct unrdup_module_config *config =
		(struct unrdup_module_config *)memory_balloc(
			&agent->memory_context,
			sizeof(struct unrdup_module_config)
		);
	if (config == NULL) {
		yanet_error_add(err, "failed to allocate config");
		return NULL;
	}

	if (cp_module_init(&config->cp_module, agent, "unrdup", name, err)) {
		yanet_error_add(err, "failed to init module");
		memory_bfree(
			&agent->memory_context,
			config,
			sizeof(struct unrdup_module_config)
		);
		return NULL;
	}

	unrdup_module_config_data_init(config);

	if (unrdup_module_config_register_counters(&config->cp_module, err)) {
		unrdup_module_config_destroy(&config->cp_module);
		return NULL;
	}

	return &config->cp_module;
}

int
unrdup_module_config_register_counters(
	struct cp_module *cp_module, yanet_error **err
) {
	struct unrdup_module_config *config =
		container_of(cp_module, struct unrdup_module_config, cp_module);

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
			&cp_module->counter_registry,
			counters[idx].name,
			counters[idx].size,
			err
		);
		if (id == (uint64_t)-1) {
			yanet_error_add(
				err,
				"failed to register counter '%s'",
				counters[idx].name
			);
			return -1;
		}

		*counters[idx].dst = id;
	}

	return 0;
}

void
unrdup_module_config_destroy(struct cp_module *cp_module) {
	struct unrdup_module_config *config =
		container_of(cp_module, struct unrdup_module_config, cp_module);

	unrdup_module_config_data_fini(config);

	struct agent *agent = ADDR_OF(&cp_module->entity.agent);

	cp_module_fini(cp_module);

	memory_bfree(
		&agent->memory_context,
		config,
		sizeof(struct unrdup_module_config)
	);
}

int
unrdup_module_config_free(struct cp_module *cp_module, yanet_error **err) {
	if (cp_module_try_destroy(cp_module, err)) {
		return -1;
	}

	struct agent *owner = ADDR_OF(&cp_module->entity.agent);

	unrdup_module_config_destroy(cp_module);
	agent_destroy_released(owner);
	return 0;
}

int
unrdup_module_config_set_source(
	struct cp_module *cp_module,
	enum ip_family family,
	const uint8_t *addr,
	const uint8_t *mask,
	yanet_error **err
) {
	struct unrdup_module_config *config =
		container_of(cp_module, struct unrdup_module_config, cp_module);

	if (family == ip_family_ip4) {
		memcpy(config->source4.v4.addr, addr, NET4_LEN);
		memcpy(config->source4.v4.mask, mask, NET4_LEN);
		return 0;
	}

	if (family == ip_family_ip6) {
		memcpy(config->source6.v6.addr, addr, NET6_LEN);
		memcpy(config->source6.v6.mask, mask, NET6_LEN);
		return 0;
	}

	yanet_error_add(err, "unknown address family %d", family);
	return -1;
}

static int
unrdup_service_init(
	struct memory_context *memory_context,
	struct unrdup_service *service,
	const struct unrdup_service_config *service_config
) {
	if (service_config->peer_count == 0) {
		return 0;
	}

	size_t size = sizeof(struct unrdup_peer) * service_config->peer_count;

	struct unrdup_peer *peers =
		(struct unrdup_peer *)memory_balloc(memory_context, size);
	if (peers == NULL) {
		return -1;
	}

	for (uint64_t idx = 0; idx < service_config->peer_count; ++idx) {
		peers[idx].addr = service_config->peers[idx].addr;
		peers[idx].family = service_config->peers[idx].family;
	}

	SET_OFFSET_OF(&service->peers, peers);
	service->peer_count = service_config->peer_count;

	return 0;
}

/*
 * Compiles a family's endpoint classifier: the VIP and the port of every
 * rule, joined and decoded into the rule index, which is the endpoint's.
 *
 * The classifier keeps relative pointers into itself, so it is built in a
 * block of its own and published by swapping the pointer. The compile
 * stages are released here either way, and so is a partial classifier.
 */
static void *
unrdup_classifier_new(
	struct memory_context *memory_context,
	enum ip_family family,
	const struct classifier_rule **rule_ptrs,
	uint32_t rule_count
) {
	int is4 = family == ip_family_ip4;
	size_t size = is4 ? sizeof(struct unrdup_classifier_ip4)
			  : sizeof(struct unrdup_classifier_ip6);

	void *classifier = memory_balloc(memory_context, size);
	if (classifier == NULL) {
		return NULL;
	}
	memset(classifier, 0, size);

	struct unrdup_classifier_ip4 *cls4 = classifier;
	struct unrdup_classifier_ip6 *cls6 = classifier;

	struct classifier stage_net = {0};
	struct classifier stage_port = {0};
	struct classifier stage_endpoint = {0};
	int rc = -1;

	if (is4) {
		if (classify_unrdup_net4_src_compile(
			    memory_context,
			    "ip4:net4_src",
			    rule_ptrs,
			    rule_count,
			    &cls4->src_attr,
			    &stage_net
		    )) {
			goto out;
		}
	} else {
		if (classify_unrdup_net6_src_compile(
			    memory_context,
			    "ip6:net6_src",
			    rule_ptrs,
			    rule_count,
			    &cls6->src_attr,
			    &stage_net
		    )) {
			goto out;
		}
	}

	if (classify_unrdup_port_src_compile(
		    memory_context,
		    is4 ? "ip4:port_src" : "ip6:port_src",
		    rule_ptrs,
		    rule_count,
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
		    rule_count,
		    is4 ? &cls4->root_joint : &cls6->root_joint,
		    &stage_endpoint
	    )) {
		goto out;
	}

	if (classify_decode(
		    memory_context,
		    is4 ? "ip4:rules" : "ip6:rules",
		    &stage_endpoint,
		    rule_ptrs,
		    rule_count,
		    is4 ? &cls4->rule_map : &cls6->rule_map
	    )) {
		goto out;
	}

	rc = 0;

out:
	classifier_fini(&stage_net, memory_context, rule_count);
	classifier_fini(&stage_port, memory_context, rule_count);
	classifier_fini(&stage_endpoint, memory_context, rule_count);

	if (rc != 0) {
		unrdup_classifier_free(memory_context, family, classifier);
		return NULL;
	}
	return classifier;
}

static int
unrdup_family_publish(
	struct cp_module *cp_module,
	const struct unrdup_service_config *service_configs,
	uint64_t service_count,
	enum ip_family family,
	const char *name,
	struct unrdup_family_view *view,
	yanet_error **err
) {
	struct memory_context *memory_context =
		&cp_module->entity.memory_context;

	memset(view, 0, sizeof(*view));

	uint64_t capacity = 0;
	for (uint64_t idx = 0; idx < service_count; ++idx) {
		if (service_configs[idx].family == family) {
			capacity += service_configs[idx].port_count;
		}
	}

	if (capacity == 0) {
		return 0;
	}

	struct unrdup_rule_slot *slots =
		calloc(capacity, sizeof(struct unrdup_rule_slot));
	const struct classifier_rule **rule_ptrs =
		calloc(capacity, sizeof(struct classifier_rule *));
	if (slots == NULL || rule_ptrs == NULL) {
		yanet_error_add(err, "failed to allocate %s rules", name);
		goto error_slots;
	}

	uint64_t count = 0;
	for (uint64_t idx = 0; idx < service_count; ++idx) {
		const struct unrdup_service_config *service_config =
			service_configs + idx;
		if (service_config->family != family) {
			continue;
		}

		for (uint64_t port_idx = 0;
		     port_idx < service_config->port_count;
		     ++port_idx) {
			unrdup_slots_add(
				slots,
				&count,
				service_config,
				idx,
				service_config->ports + port_idx,
				family
			);
		}
	}

	if (count == 0) {
		free(rule_ptrs);
		free(slots);
		return 0;
	}

	size_t size = sizeof(struct unrdup_endpoint) * count;
	struct unrdup_endpoint *endpoints =
		(struct unrdup_endpoint *)memory_balloc(memory_context, size);
	if (endpoints == NULL) {
		yanet_error_add(err, "failed to allocate %s endpoints", name);
		goto error_slots;
	}

	for (uint64_t idx = 0; idx < count; ++idx) {
		endpoints[idx] = slots[idx].endpoint;
		rule_ptrs[idx] = &slots[idx].rule;
	}

	void *classifier = unrdup_classifier_new(
		memory_context, family, rule_ptrs, (uint32_t)count
	);
	if (classifier == NULL) {
		yanet_error_add(
			err, "failed to compile the %s classifier", name
		);
		goto error_endpoints;
	}

	view->classifier = classifier;
	view->endpoints = endpoints;
	view->endpoint_count = count;

	free(rule_ptrs);
	free(slots);

	return 0;

error_endpoints:
	memory_bfree(memory_context, endpoints, size);
error_slots:
	free(rule_ptrs);
	free(slots);
	return -1;
}

int
unrdup_module_config_update_services(
	struct cp_module *cp_module,
	const struct unrdup_service_config *service_configs,
	uint64_t service_count,
	yanet_error **err
) {
	struct unrdup_module_config *config =
		container_of(cp_module, struct unrdup_module_config, cp_module);
	struct memory_context *memory_context =
		&cp_module->entity.memory_context;

	if (service_count == 0) {
		unrdup_module_config_data_fini(config);
		return 0;
	}

	size_t size = sizeof(struct unrdup_service) * service_count;

	struct unrdup_service *services =
		(struct unrdup_service *)memory_balloc(memory_context, size);
	if (services == NULL) {
		yanet_error_add(err, "failed to allocate services");
		return -1;
	}

	memset(services, 0, size);

	for (uint64_t idx = 0; idx < service_count; ++idx) {
		if (unrdup_service_init(
			    memory_context,
			    services + idx,
			    service_configs + idx
		    )) {
			yanet_error_add(
				err, "failed to allocate service %lu", idx
			);
			unrdup_services_free(
				memory_context, services, service_count
			);
			return -1;
		}
	}

	struct unrdup_family_view view4;
	struct unrdup_family_view view6;

	if (unrdup_family_publish(
		    cp_module,
		    service_configs,
		    service_count,
		    ip_family_ip4,
		    "ip4",
		    &view4,
		    err
	    )) {
		unrdup_services_free(memory_context, services, service_count);
		return -1;
	}

	if (unrdup_family_publish(
		    cp_module,
		    service_configs,
		    service_count,
		    ip_family_ip6,
		    "ip6",
		    &view6,
		    err
	    )) {
		unrdup_family_view_free(memory_context, ip_family_ip4, &view4);
		unrdup_services_free(memory_context, services, service_count);
		return -1;
	}

	unrdup_module_config_data_fini(config);

	SET_OFFSET_OF(&config->services, services);
	config->service_count = service_count;

	SET_OFFSET_OF(&config->classifier4, view4.classifier);
	SET_OFFSET_OF(&config->endpoints4, view4.endpoints);
	config->endpoint4_count = view4.endpoint_count;

	SET_OFFSET_OF(&config->classifier6, view6.classifier);
	SET_OFFSET_OF(&config->endpoints6, view6.endpoints);
	config->endpoint6_count = view6.endpoint_count;

	return 0;
}
