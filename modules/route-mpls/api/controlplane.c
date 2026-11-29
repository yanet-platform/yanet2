#include "controlplane.h"

#include <errno.h>
#include <inttypes.h>

#include "config.h"

#include "common/container_of.h"
#include "common/memory_address.h"
#include "lib/errors/errors.h"

#include "lib/controlplane/agent/agent.h"

#include "lib/filter/compiler.h"

FILTER_COMPILER_DECLARE(FILTER_IP4_TAG, net4_dst);
FILTER_COMPILER_DECLARE(FILTER_IP6_TAG, net6_dst);

static inline uint64_t
target_memory_size(uint64_t nexthop_map_size) {
	return sizeof(struct target) + sizeof(uint64_t) * nexthop_map_size;
}

// Returns the most slots a selection map can have: a target and its map
// share one allocator block.
static inline uint64_t
target_map_size_max(void) {
	return (MEMORY_BLOCK_ALLOCATOR_MAX_SIZE - sizeof(struct target)) /
	       sizeof(uint64_t);
}

static void
route_mpls_module_config_fini(struct module_config *config) {
	struct memory_context *memory_context =
		&config->cp_module.entity.memory_context;

	filter_free(&config->filter_ip6, FILTER_IP6_TAG);
	memset(&config->filter_ip6, 0, sizeof(config->filter_ip6));
	filter_free(&config->filter_ip4, FILTER_IP4_TAG);
	memset(&config->filter_ip4, 0, sizeof(config->filter_ip4));

	// A failed update finalizes the config and its destroy finalizes it
	// again, so the second pass must find no targets left.
	struct target **targets = ADDR_OF(&config->targets);
	if (targets == NULL) {
		return;
	}

	for (uint64_t idx = 0; idx < config->target_count; ++idx) {
		struct target *target = ADDR_OF(targets + idx);
		if (target == NULL) {
			continue;
		}

		if (ADDR_OF(&target->nexthops) != NULL) {
			memory_bfree(
				memory_context,
				ADDR_OF(&target->nexthops),
				sizeof(struct nexthop) * target->nexthop_count
			);
		}
		SET_OFFSET_OF(&target->nexthops, NULL);

		memory_bfree(
			memory_context,
			target,
			target_memory_size(target->nexthop_map_size)
		);
	}
	memory_bfree(
		memory_context,
		targets,
		sizeof(struct target *) * config->target_count
	);
	SET_OFFSET_OF(&config->targets, NULL);
	config->target_count = 0;
}

static void
route_mpls_module_config_destroy(struct cp_module *cp_module) {
	struct module_config *config =
		container_of(cp_module, struct module_config, cp_module);

	route_mpls_module_config_fini(config);

	struct agent *agent = ADDR_OF(&cp_module->entity.agent);

	cp_module_fini(cp_module);

	memory_bfree(
		&agent->memory_context, config, sizeof(struct module_config)
	);
}

struct cp_module *
route_mpls_module_config_new(
	struct agent *agent, const char *name, yanet_error **err
) {
	struct module_config *config = (struct module_config *)memory_balloc(
		&agent->memory_context, sizeof(struct module_config)
	);
	if (config == NULL) {
		yanet_error_add(err, "failed to allocate config");
		return NULL;
	}

	if (cp_module_init(
		    &config->cp_module, agent, "route-mpls", name, err
	    )) {
		yanet_error_add(err, "failed to init module");
		memory_bfree(
			&agent->memory_context,
			config,
			sizeof(struct module_config)
		);
		return NULL;
	}

	memset(&config->filter_ip4, 0, sizeof(config->filter_ip4));
	memset(&config->filter_ip6, 0, sizeof(config->filter_ip6));
	config->target_count = 0;
	SET_OFFSET_OF(&config->targets, NULL);

	return &config->cp_module;
}

int
route_mpls_module_config_free(struct cp_module *cp_module, yanet_error **err) {
	if (cp_module_try_destroy(cp_module, err)) {
		return -1;
	}

	struct agent *owner = ADDR_OF(&cp_module->entity.agent);

	route_mpls_module_config_destroy(cp_module);
	agent_destroy_released(owner);
	return 0;
}

typedef int (*route_mpls_rule_check_func)(
	const struct route_mpls_rule *route_mpls_rule
);

static void
make_filter_rules(
	struct route_mpls_rule *route_mpls_rules,
	uint32_t route_mpls_rule_count,
	struct filter_rule *filter_rules
) {
	for (uint32_t route_mpls_rule_idx = 0;
	     route_mpls_rule_idx < route_mpls_rule_count;
	     ++route_mpls_rule_idx) {
		struct route_mpls_rule *route_mpls_rule =
			route_mpls_rules + route_mpls_rule_idx;

		struct filter_rule *filter_rule =
			filter_rules + route_mpls_rule_idx;

		memset(filter_rule, 0, sizeof(struct filter_rule));

		filter_rule->net4.dst_count = route_mpls_rule->net4s.count;
		filter_rule->net4.dsts = route_mpls_rule->net4s.items;

		filter_rule->net6.dst_count = route_mpls_rule->net6s.count;
		filter_rule->net6.dsts = route_mpls_rule->net6s.items;
	}
}

static uint32_t
filter_route_mpls_rules(
	struct route_mpls_rule *route_mpls_rules,
	uint32_t route_mpls_rule_count,
	const struct filter_rule *filter_rules,
	const struct filter_rule **filter_rule_ptrs,
	route_mpls_rule_check_func check
) {
	uint32_t filter_rule_idx = 0;
	for (uint32_t route_mpls_rule_idx = 0;
	     route_mpls_rule_idx < route_mpls_rule_count;
	     ++route_mpls_rule_idx) {
		struct route_mpls_rule *route_mpls_rule =
			route_mpls_rules + route_mpls_rule_idx;

		if (!check(route_mpls_rule)) {
			filter_rule_ptrs[route_mpls_rule_idx] = NULL;
		} else {
			filter_rule_ptrs[route_mpls_rule_idx] =
				filter_rules + route_mpls_rule_idx;
			++filter_rule_idx;
		}
	}

	return filter_rule_idx;
}

static int
check_route_mpls_rule_ip4(const struct route_mpls_rule *route_mpls_rule) {
	return route_mpls_rule->net4s.count;
}

static int
check_route_mpls_rule_ip6(const struct route_mpls_rule *route_mpls_rule) {
	return route_mpls_rule->net6s.count;
}

static int
route_mpls_module_init_ip4(
	struct cp_module *cp_module,
	struct route_mpls_rule *route_mpls_rules,
	uint64_t route_mpls_rule_count,
	const struct filter_rule *filter_rules,
	const struct filter_rule **filter_rule_ptrs,
	yanet_error **err
) {
	struct module_config *config =
		container_of(cp_module, struct module_config, cp_module);

	filter_route_mpls_rules(
		route_mpls_rules,
		route_mpls_rule_count,
		filter_rules,
		filter_rule_ptrs,
		check_route_mpls_rule_ip4
	);

	int rc = filter_init(
		&config->filter_ip4,
		FILTER_IP4_TAG,
		filter_rule_ptrs,
		route_mpls_rule_count,
		&cp_module->entity.memory_context,
		"filter_ip4",
		err
	);
	if (rc) {
		yanet_error_add(err, "failed to init filter_ip4");
	}
	return rc;
}

static int
route_mpls_module_init_ip6(
	struct cp_module *cp_module,
	struct route_mpls_rule *route_mpls_rules,
	uint64_t route_mpls_rule_count,
	const struct filter_rule *filter_rules,
	const struct filter_rule **filter_rule_ptrs,
	yanet_error **err
) {
	struct module_config *config =
		container_of(cp_module, struct module_config, cp_module);

	filter_route_mpls_rules(
		route_mpls_rules,
		route_mpls_rule_count,
		filter_rules,
		filter_rule_ptrs,
		check_route_mpls_rule_ip6
	);

	int rc = filter_init(
		&config->filter_ip6,
		FILTER_IP6_TAG,
		filter_rule_ptrs,
		route_mpls_rule_count,
		&cp_module->entity.memory_context,
		"filter_ip6",
		err
	);
	if (rc) {
		yanet_error_add(err, "failed to init filter_ip6");
	}
	return rc;
}

static struct target *
route_mpls_rule_target_new(
	struct cp_module *cp_module,
	struct counter_registry *routes_registry,
	struct route_mpls_rule *route_mpls_rule,
	yanet_error **err
) {
	struct memory_context *memory_context =
		&cp_module->entity.memory_context;

	// The map takes one slot per unit of weight, so the sum is bounded as
	// it grows: a sum that wrapped would size the map below the slots the
	// fill loop below writes.
	uint64_t map_size = 0;

	for (uint64_t nexthop_idx = 0;
	     nexthop_idx < route_mpls_rule->nexthop_count;
	     ++nexthop_idx) {
		struct route_mpls_nexthop *nexthop =
			route_mpls_rule->nexthops + nexthop_idx;
		if (nexthop->weight > target_map_size_max() - map_size) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_INVALID_ARGUMENT,
				"nexthop weights of a rule exceed the %" PRIu64
				" slots one selection map holds",
				target_map_size_max()
			);
			errno = E2BIG;
			return NULL;
		}
		map_size += nexthop->weight;
	}

	struct target *target = (struct target *)memory_balloc(
		memory_context, target_memory_size(map_size)
	);
	if (target == NULL) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_RESOURCE_EXHAUSTED,
			"failed to allocate a selection map of %" PRIu64
			" slots",
			map_size
		);
		return NULL;
	}

	memset(target, 0, target_memory_size(map_size));
	target->nexthop_map_size = map_size;

	struct nexthop *nexthops = (struct nexthop *)memory_balloc(
		memory_context,
		sizeof(struct nexthop) * route_mpls_rule->nexthop_count
	);
	if (nexthops == NULL) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_RESOURCE_EXHAUSTED,
			"failed to allocate %" PRIu64 " nexthops",
			route_mpls_rule->nexthop_count
		);
		goto error_target;
	}

	memset(nexthops,
	       0,
	       sizeof(struct nexthop) * route_mpls_rule->nexthop_count);
	SET_OFFSET_OF(&target->nexthops, nexthops);
	target->nexthop_count = route_mpls_rule->nexthop_count;

	uint64_t map_pos = 0;

	for (uint64_t idx = 0; idx < route_mpls_rule->nexthop_count; ++idx) {
		struct route_mpls_nexthop *route_mpls_nexthop =
			route_mpls_rule->nexthops + idx;

		if ((nexthops[idx].counter_id = counter_registry_register(
			     routes_registry,
			     route_mpls_nexthop->counter,
			     2,
			     err
		     )) == COUNTER_INVALID) {
			goto error_counter;
		}

		if (route_mpls_nexthop->kind == ROUTE_MPLS_TYPE_V4) {
			nexthops[idx].type = ROUTE_TYPE_V4;
			memcpy(nexthops[idx].ip4_tunnel.src,
			       route_mpls_nexthop->ip4_tunnel.src,
			       4);
			memcpy(nexthops[idx].ip4_tunnel.dst,
			       route_mpls_nexthop->ip4_tunnel.dst,
			       4);
		} else if (route_mpls_nexthop->kind == ROUTE_MPLS_TYPE_V6) {
			nexthops[idx].type = ROUTE_TYPE_V6;
			memcpy(nexthops[idx].ip6_tunnel.src,
			       route_mpls_nexthop->ip6_tunnel.src,
			       16);
			memcpy(nexthops[idx].ip6_tunnel.dst,
			       route_mpls_nexthop->ip6_tunnel.dst,
			       16);
		} else {
			nexthops[idx].type = ROUTE_TYPE_NONE;
		}

		nexthops[idx].mpls_label = route_mpls_nexthop->mpls_label;

		for (uint64_t weight_idx = 0;
		     weight_idx < route_mpls_nexthop->weight;
		     ++weight_idx) {
			target->nexthop_map[map_pos++] = idx;
		}
	}

	return target;

error_counter:
	memory_bfree(
		memory_context,
		ADDR_OF(&target->nexthops),
		sizeof(struct nexthop) * route_mpls_rule->nexthop_count
	);

error_target:
	memory_bfree(memory_context, target, target_memory_size(map_size));
	return NULL;
}

int
route_mpls_module_config_update(
	struct cp_module *cp_module,
	struct route_mpls_rule *route_mpls_rules,
	uint64_t route_mpls_rule_count,
	yanet_error **err
) {
	struct memory_context *memory_context =
		&cp_module->entity.memory_context;

	struct module_config *config =
		container_of(cp_module, struct module_config, cp_module);

	// An empty ruleset or a rule without nexthops would size an allocation
	// at zero bytes, which the allocator refuses as if memory ran out.
	if (route_mpls_rule_count == 0) {
		yanet_error_add_kind(
			err, YANET_ERROR_INVALID_ARGUMENT, "no rules to install"
		);
		return -1;
	}
	for (uint64_t idx = 0; idx < route_mpls_rule_count; ++idx) {
		if (route_mpls_rules[idx].nexthop_count == 0) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_INVALID_ARGUMENT,
				"rule %" PRIu64 " has no nexthops",
				idx
			);
			return -1;
		}
	}

	// Per-nexthop counters live in a dedicated "routes" registry so they
	// are separated from the module's predefined counters in the
	// per-worker storages and the counter storage registry.
	struct counter_registry *routes_registry = cp_module_counter_registry(
		cp_module, "routes", &config->routes_registry_idx, err
	);
	if (routes_registry == NULL) {
		goto error;
	}

	struct target **targets = (struct target **)memory_balloc(
		memory_context, sizeof(struct target *) * route_mpls_rule_count
	);

	if (targets == NULL) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_RESOURCE_EXHAUSTED,
			"failed to allocate %" PRIu64 " rule targets",
			route_mpls_rule_count
		);
		return -1;
	}
	memset(targets, 0, sizeof(struct target *) * route_mpls_rule_count);
	SET_OFFSET_OF(&config->targets, targets);
	config->target_count = route_mpls_rule_count;

	for (uint64_t idx = 0; idx < route_mpls_rule_count; ++idx) {
		struct target *target = route_mpls_rule_target_new(
			cp_module, routes_registry, route_mpls_rules + idx, err
		);

		if (target == NULL) {
			goto error;
		}

		SET_OFFSET_OF(targets + idx, target);
	}

	// Create per filter rule list
	struct filter_rule *filter_rules = (struct filter_rule *)malloc(
		sizeof(struct filter_rule) * route_mpls_rule_count
	);
	if (filter_rules == NULL) {
		yanet_error_add(err, "failed to allocate filter rules");
		goto error;
	}

	make_filter_rules(
		route_mpls_rules, route_mpls_rule_count, filter_rules
	);

	const struct filter_rule **filter_rule_ptrs =
		(const struct filter_rule **)malloc(
			sizeof(struct filter_rule *) * route_mpls_rule_count
		);
	if (filter_rule_ptrs == NULL) {
		yanet_error_add(err, "failed to allocate filter rule pointers");
		goto error_rules;
	}

	if (route_mpls_module_init_ip4(
		    cp_module,
		    route_mpls_rules,
		    route_mpls_rule_count,
		    filter_rules,
		    filter_rule_ptrs,
		    err
	    )) {
		goto error_rule_ptrs;
	}

	if (route_mpls_module_init_ip6(
		    cp_module,
		    route_mpls_rules,
		    route_mpls_rule_count,
		    filter_rules,
		    filter_rule_ptrs,
		    err
	    )) {
		goto error_rule_ptrs;
	}

	free(filter_rule_ptrs);
	free(filter_rules);

	return 0;

error_rule_ptrs:
	free(filter_rule_ptrs);

error_rules:
	free(filter_rules);

error:

	route_mpls_module_config_fini(config);

	return -1;
}
