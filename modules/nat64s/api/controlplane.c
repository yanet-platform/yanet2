/* Control-plane API of the stateful NAT64 module: create, fill and
 * destroy module configurations in the agent's shared memory. */

/* System headers */
#include <errno.h>
#include <stdlib.h>
#include <string.h>

/* Project headers */
#include "controlplane.h"
#include "lib/controlplane/config/cp_module.h"

/* Common headers */
#include "common/container_of.h"
#include "common/memory_address.h"
#include "lib/errors/errors.h"
#include "lib/logging/log.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/zone.h"

#include "objects/fwstate/api/fwstate_map_nat64_object.h"

#include "modules/nat64s/dataplane/config.h"

// Order of two pool addresses, whatever the host's byte order: the
// addresses are compared as the unsigned words the shared memory holds.
static int
nat64s_pool_order(const void *a, const void *b) {
	uint32_t one = *(const uint32_t *)a;
	uint32_t other = *(const uint32_t *)b;
	return (one > other) - (one < other);
}

// Typed destructor: frees the pool array and the module block. Runs only
// on a dangling config, after nat64s_module_config_free wins the
// try-destroy race.
static void
nat64s_module_config_destroy(struct cp_module *cp_module) {
	struct nat64s_module_config *config =
		container_of(cp_module, struct nat64s_module_config, cp_module);
	struct memory_context *memory_context =
		&cp_module->entity.memory_context;

	uint8_t *prefixes = ADDR_OF(&config->prefixes.list);
	if (prefixes != NULL) {
		memory_bfree(
			memory_context,
			prefixes,
			NAT64S_PREFIX_LEN * config->prefixes.count
		);
	}

	uint32_t *pool = ADDR_OF(&config->pool.pool);
	if (pool != NULL) {
		memory_bfree(
			memory_context,
			pool,
			sizeof(uint32_t) * config->pool.count
		);
	}

	// Capture agent before fini zeroes it.
	struct agent *agent = ADDR_OF(&cp_module->entity.agent);

	cp_module_fini(cp_module);

	memory_bfree(
		&agent->memory_context,
		config,
		sizeof(struct nat64s_module_config)
	);
}

struct cp_module *
nat64s_module_config_create(
	struct agent *agent, const char *name, yanet_error **err
) {
	struct nat64s_module_config *config =
		(struct nat64s_module_config *)memory_balloc(
			&agent->memory_context,
			sizeof(struct nat64s_module_config)
		);
	if (config == NULL) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_RESOURCE_EXHAUSTED,
			"failed to allocate config"
		);
		return NULL;
	}

	// balloc does not initialize: zero the enclosing struct so the
	// counters and the links start from zero, not from shared-memory
	// garbage.
	memset(config, 0, sizeof(*config));

	if (cp_module_init(
		    &config->cp_module, agent, NAT64S_MODULE_TYPE, name, err
	    )) {
		yanet_error_add(err, "failed to init module");
		memory_bfree(
			&agent->memory_context,
			config,
			sizeof(struct nat64s_module_config)
		);
		return NULL;
	}

	// The module's counters, by name; the slot of each is its place in
	// the stat enumeration.
	static const char *const counter_names[NAT64S_STAT_COUNT] = {
		[NAT64S_TRANSLATED_V6_TO_V4] = "nat64s_translated_v6_to_v4",
		[NAT64S_TRANSLATED_V4_TO_V6] = "nat64s_translated_v4_to_v6",
		[NAT64S_WAN_STATE_MISS] = "nat64s_wan_state_miss",
		[NAT64S_NO_STATE_LINK] = "nat64s_no_state_link",
		[NAT64S_POOL_EMPTY] = "nat64s_pool_empty",
		[NAT64S_NO_PREFIX] = "nat64s_no_prefix",
		[NAT64S_HAIRPIN_LOOP] = "nat64s_hairpin_loop",
		[NAT64S_NOT_SYN] = "nat64s_not_syn",
		[NAT64S_INSERT_FAILED] = "nat64s_insert_failed",
		[NAT64S_FRAGMENTED] = "nat64s_fragmented",
		[NAT64S_MALFORMED] = "nat64s_malformed",
		[NAT64S_ICMP_UNSUPPORTED] = "nat64s_icmp_unsupported",
		[NAT64S_NON_GLOBAL] = "nat64s_non_global",
		[NAT64S_SESSION_GONE] = "nat64s_session_gone",
		[NAT64S_HAIRPINNED] = "nat64s_hairpinned",
		[NAT64S_HAIRPIN_MISSED] = "nat64s_hairpin_missed",
	};
	for (size_t slot = 0; slot < NAT64S_STAT_COUNT; ++slot) {
		uint64_t id = counter_registry_register(
			&config->cp_module.counter_registry,
			counter_names[slot],
			1,
			err
		);
		if (id == (uint64_t)-1) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_RESOURCE_EXHAUSTED,
				"failed to register counter '%s'",
				counter_names[slot]
			);
			// Nothing has observed the module yet, so the block is
			// freed here rather than through the type destructor.
			cp_module_fini(&config->cp_module);
			memory_bfree(
				&agent->memory_context,
				config,
				sizeof(struct nat64s_module_config)
			);
			return NULL;
		}
		config->counter_ids[slot] = id;
	}

	config->pool.pool = NULL;
	config->pool.count = 0;
	config->prefixes.list = NULL;
	config->prefixes.count = 0;
	config->map_object_link_idx = NAT64S_OBJECT_LINK_NONE;

	return &config->cp_module;
}

int
nat64s_module_config_free(struct cp_module *cp_module, yanet_error **err) {
	if (cp_module_try_destroy(cp_module, err)) {
		return -1;
	}

	struct agent *owner = ADDR_OF(&cp_module->entity.agent);

	nat64s_module_config_destroy(cp_module);
	agent_destroy_released(owner);
	return 0;
}

int
nat64s_module_config_update(
	struct cp_module *cp_module,
	const struct nat64s_module_update *update,
	yanet_error **err
) {
	struct nat64s_module_config *config =
		container_of(cp_module, struct nat64s_module_config, cp_module);
	struct memory_context *memory_context =
		&cp_module->entity.memory_context;

	// More prefixes than a config holds are refused before anything of the
	// current config is released, so the refusal leaves it whole.
	if (update->prefix_count > NAT64S_PREFIX_MAX) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_INVALID_ARGUMENT,
			"a config holds at most %d prefixes, %llu given",
			NAT64S_PREFIX_MAX,
			(unsigned long long)update->prefix_count
		);
		return -1;
	}

	// A repeated update replaces the arrays whole: free what a prior
	// call allocated so the replacement cannot leak.
	uint8_t *old_prefixes = ADDR_OF(&config->prefixes.list);
	if (old_prefixes != NULL) {
		memory_bfree(
			memory_context,
			old_prefixes,
			NAT64S_PREFIX_LEN * config->prefixes.count
		);
	}
	uint32_t *old_pool = ADDR_OF(&config->pool.pool);
	if (old_pool != NULL) {
		memory_bfree(
			memory_context,
			old_pool,
			sizeof(uint32_t) * config->pool.count
		);
	}
	config->prefixes.list = NULL;
	config->prefixes.count = 0;
	config->pool.pool = NULL;
	config->pool.count = 0;

	if (update->prefix_count > 0 && update->prefixes != NULL) {
		uint8_t *prefixes = memory_balloc(
			memory_context, NAT64S_PREFIX_LEN * update->prefix_count
		);
		if (prefixes == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_RESOURCE_EXHAUSTED,
				"failed to allocate the prefixes"
			);
			return -1;
		}
		memcpy(prefixes,
		       update->prefixes,
		       NAT64S_PREFIX_LEN * update->prefix_count);
		SET_OFFSET_OF(&config->prefixes.list, prefixes);
		config->prefixes.count = update->prefix_count;
	}

	if (update->pool_count > 0 && update->pool != NULL) {
		uint32_t *pool = memory_balloc(
			memory_context, sizeof(uint32_t) * update->pool_count
		);
		if (pool == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_RESOURCE_EXHAUSTED,
				"failed to allocate the pool"
			);
			return -1;
		}
		memcpy(pool, update->pool, sizeof(uint32_t) * update->pool_count
		);
		// The pool is kept sorted: the dataplane looks an address up in
		// it on every packet of a session.
		qsort(pool,
		      update->pool_count,
		      sizeof(uint32_t),
		      nat64s_pool_order);
		SET_OFFSET_OF(&config->pool.pool, pool);
		config->pool.count = update->pool_count;
	}

	// The bounds are held to what a 16-bit port field carries, the upper
	// bound excluded.
	uint32_t port_lo = update->port_lo;
	uint32_t port_hi = update->port_hi;
	if (port_lo >= NAT64S_PORT_HI_MAX) {
		port_lo = 1024;
	}
	if (port_hi > NAT64S_PORT_HI_MAX) {
		port_hi = NAT64S_PORT_HI_MAX;
	}

	// A window with hi <= lo or the zeroes selects the default range.
	config->port_lo = (port_hi > port_lo) ? port_lo : 1024;
	config->port_hi = (port_hi > port_lo) ? port_hi : NAT64S_PORT_HI_MAX;

	// The timeouts arrive narrowed to their knob already, the largest
	// value it represents included. Zero stays zero: the dataplane
	// resolves each knob's zero to that knob's own default.
	config->timeouts.udp_timeout = update->timeouts.udp_timeout;
	config->timeouts.icmp_timeout = update->timeouts.icmp_timeout;
	config->timeouts.tcp_transitory = update->timeouts.tcp_transitory;
	config->timeouts.tcp_established = update->timeouts.tcp_established;

	// Zero selects the defaults; the translation core's length
	// arithmetic assumes a nonzero limit, and holds the IPv6 difference
	// in a signed 16-bit number.
	config->mtu.ipv4 = update->mtu_ipv4 ? update->mtu_ipv4 : 1450;
	config->mtu.ipv6 = update->mtu_ipv6
				   ? (update->mtu_ipv6 < NAT64S_MTU_IPV6_MAX
					      ? update->mtu_ipv6
					      : NAT64S_MTU_IPV6_MAX)
				   : 1280;

	// The session map link replaces the one of an earlier update, which
	// is released with it: a configuration updated twice declares its
	// latest map alone and keeps no room for the one before.
	cp_module_clear_objects(cp_module);
	config->map_object_link_idx = NAT64S_OBJECT_LINK_NONE;

	if (update->map_name != NULL && update->map_name[0] != '\0') {
		if (cp_module_link_object(
			    cp_module,
			    FWSTATE_MAP_NAT64_OBJECT_TYPE,
			    update->map_name,
			    &config->map_object_link_idx,
			    err
		    )) {
			return -1;
		}
	}

	return 0;
}

// Find a module config, other than exclude_config, in the generation
// given, that links the named session map, and copy its name into
// holder; zero when one does, -1 when none does.
static int
map_holder_in_gen(
	struct cp_config_gen *config_gen,
	const char *map_name,
	const char *exclude_config,
	char holder[CP_MODULE_NAME_LEN]
) {
	// A link stores the type and the name cut to their fields, and so
	// does a module of its own name: the comparisons match them cut the
	// same way.
	char map[CP_OBJECT_NAME_LEN];
	strtcpy(map, map_name, sizeof(map));
	char excluded[CP_MODULE_NAME_LEN];
	strtcpy(excluded, exclude_config, sizeof(excluded));

	// A link is matched by identity, to the very object: a same-named
	// object of another kind is nobody's session map.
	struct cp_object *map_object = cp_config_gen_lookup_object(
		config_gen, FWSTATE_MAP_NAT64_OBJECT_TYPE, map
	);
	int found = 0;
	uint64_t module_count =
		cp_module_registry_size(&config_gen->module_registry);
	for (uint64_t idx = 0; idx < module_count && !found; ++idx) {
		struct cp_module *module =
			cp_config_gen_get_module(config_gen, idx);
		if (module == NULL ||
		    strncmp(module->name, excluded, CP_MODULE_NAME_LEN) == 0) {
			continue;
		}

		const struct cp_module_object *linked =
			ADDR_OF(&module->objects);
		for (uint64_t link_idx = 0; link_idx < module->object_count;
		     ++link_idx) {
			struct cp_object *linked_object =
				cp_config_gen_lookup_object(
					config_gen,
					linked[link_idx].type,
					linked[link_idx].name
				);
			if (linked_object != NULL &&
			    linked_object == map_object) {
				strtcpy(holder, module->name, CP_MODULE_NAME_LEN
				);
				found = 1;
				break;
			}
		}
	}
	return found ? 0 : -1;
}

int
nat64s_module_config_map_holder(
	struct agent *agent,
	const char *map_name,
	const char *exclude_config,
	char holder[CP_MODULE_NAME_LEN]
) {
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	cp_config_lock(cp_config);

	int found = map_holder_in_gen(
		cp_config_current_gen(cp_config),
		map_name,
		exclude_config,
		holder
	);

	cp_config_unlock(cp_config);

	if (found != 0) {
		errno = ENOENT;
		return -1;
	}
	return 0;
}

struct map_exclusive_arg {
	const char *map_name;
	const char *config_name;
};

// Refuse a generation in which a module config other than the one being
// published links its session map
//
// The claim a config takes on its map ahead of the publication is read
// from the published configuration, and two control planes may each read
// it before either publishes. The generation about to be installed is
// what the dataplane holds next, whoever published its parts: it is the
// one place the claim is seen to hold exactly once.
static int
map_exclusive_in_gen(
	struct cp_config_gen *config_gen, void *opaque, yanet_error **err
) {
	struct map_exclusive_arg *arg = opaque;
	char holder[CP_MODULE_NAME_LEN];
	if (map_holder_in_gen(
		    config_gen, arg->map_name, arg->config_name, holder
	    ) != 0) {
		return 0;
	}
	yanet_error_add_kind(
		err,
		YANET_ERROR_FAILED_PRECONDITION,
		"session map '%s' is linked by module '%s:%s'",
		arg->map_name,
		NAT64S_MODULE_TYPE,
		holder
	);
	return -1;
}

int
nat64s_publish_module(
	struct agent *agent, struct cp_module *cp_module, yanet_error **err
) {
	struct nat64s_module_config *config =
		container_of(cp_module, struct nat64s_module_config, cp_module);
	struct cp_module *modules[] = {cp_module};

	// A config linking no map claims nothing: the plain update.
	if (config->map_object_link_idx == NAT64S_OBJECT_LINK_NONE) {
		return agent_update_modules(agent, 1, modules, err);
	}

	const struct cp_module_object *link =
		ADDR_OF(&cp_module->objects) + config->map_object_link_idx;
	struct map_exclusive_arg arg = {
		.map_name = link->name,
		.config_name = cp_module->name,
	};
	if (cp_config_update_modules_validated(
		    ADDR_OF(&agent->dp_config),
		    ADDR_OF(&agent->cp_config),
		    1,
		    modules,
		    map_exclusive_in_gen,
		    &arg,
		    err
	    ) != 0) {
		return -1;
	}
	return 0;
}

struct nat64state_timeouts
nat64s_module_config_timeouts(struct cp_module *cp_module) {
	const struct nat64s_module_config *config =
		container_of(cp_module, struct nat64s_module_config, cp_module);
	return config->timeouts;
}

int
nat64s_module_config_sessions(
	struct agent *agent,
	const char *config_name,
	int64_t pos,
	uint32_t *limit,
	uint64_t now,
	uint32_t count,
	struct nat64s_session *out,
	int64_t *next
) {
	// A module's name is stored cut to its field, so the lookup matches
	// it cut the same way.
	char name[CP_MODULE_NAME_LEN];
	strtcpy(name, config_name, sizeof(name));
	*next = pos;

	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	cp_config_lock(cp_config);

	struct cp_config_gen *config_gen = cp_config_current_gen(cp_config);
	struct cp_module *module = cp_config_gen_lookup_module(
		config_gen, NAT64S_MODULE_TYPE, name
	);
	if (module == NULL) {
		cp_config_unlock(cp_config);
		errno = ENOENT;
		return -1;
	}
	struct nat64s_module_config *config =
		container_of(module, struct nat64s_module_config, cp_module);
	if (config->map_object_link_idx == NAT64S_OBJECT_LINK_NONE) {
		cp_config_unlock(cp_config);
		errno = ENODATA;
		return -1;
	}

	// A published config links an object its generation holds: the
	// publish refused one naming a map that was missing.
	const struct cp_module_object *link =
		&ADDR_OF(&module->objects)[config->map_object_link_idx];
	struct cp_object *object =
		cp_config_gen_lookup_object(config_gen, link->type, link->name);
	if (*limit == 0) {
		*limit = fwstate_map_nat64_object_lan_slots(object);
	}

	// The walk hands pointers into the table's layer store, which a
	// reclamation frees once the lock is released: every entry is copied
	// out here, under the lock, a window at a time.
	uint32_t collected = 0;
	while (collected < count) {
		struct fwstate_nat64_session window[64];
		uint32_t batch = count - collected;
		if (batch > 64) {
			batch = 64;
		}
		uint32_t read = fwstate_map_nat64_object_lan_walk(
			object, pos, *limit, now, batch, window, next
		);
		for (uint32_t idx = 0; idx < read; ++idx) {
			out[collected].key =
				*(const struct nat64state_lan_key *)window[idx]
					 .key;
			out[collected].value = *window[idx].value;
			++collected;
		}
		pos = *next;
		// A walk that returns less than it was asked has reached its
		// end.
		if (read < batch) {
			break;
		}
	}

	cp_config_unlock(cp_config);
	return (int)collected;
}
