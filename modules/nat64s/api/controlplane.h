#pragma once

#include <stdint.h>

#include "lib/controlplane/config/defines.h"
#include "lib/errors/errors.h"
#include "lib/fwstate/nat64state.h"

struct agent;
struct cp_module;
struct yanet_shm;

// The type nat64s module configs are registered under.
#define NAT64S_MODULE_TYPE "nat64s"

/* The largest exclusive upper bound of the translated source-port
 * window: one past the last port a 16-bit field carries. */
#define NAT64S_PORT_HI_MAX 65536

/* The largest IPv6 MTU limit the translation carries: it keeps the
 * difference between the limit and a packet's length as a signed 16-bit
 * number. */
#define NAT64S_MTU_IPV6_MAX 32767

/* The largest number of NAT64 prefixes one config holds. Every packet
 * scans them for its source and again for its destination, so their count
 * bounds what a packet costs. */
#define NAT64S_PREFIX_MAX 16

/* The whole replaceable state of one nat64s module config. An update
 * applies to a freshly created config; the map name links the session
 * map (NULL or empty links none). */
struct nat64s_module_update {
	/* NAT64 prefixes for v4->v6 destinations, NAT64S_PREFIX_LEN bytes
	 * each */
	const uint8_t *prefixes;
	uint64_t prefix_count;
	/* Public IPv4 pool in network byte order */
	const uint32_t *pool;
	uint64_t pool_count;
	struct nat64state_timeouts timeouts;
	/* Translated source-port window [port_lo, port_hi). The upper bound
	 * reaches NAT64S_PORT_HI_MAX, so that the window may end with port
	 * 65535. An absent or all-zero window selects the default
	 * [1024, NAT64S_PORT_HI_MAX). */
	uint32_t port_lo;
	uint32_t port_hi;
	uint16_t mtu_ipv4;
	uint16_t mtu_ipv6;
	/* Name of the linked nat64state_map object */
	const char *map_name;
};

/**
 * Create a nat64s module configuration in the agent's shared memory.
 * The returned config is empty (no pool, no links) and must be filled by
 * nat64s_module_config_update before it is published.
 */
struct cp_module *
nat64s_module_config_create(
	struct agent *agent, const char *name, yanet_error **err
);

/**
 * Destroy a dangling nat64s module configuration and return its memory.
 * Returns -1 with errno EAGAIN while a live generation still references
 * the config.
 */
int
nat64s_module_config_free(struct cp_module *cp_module, yanet_error **err);

/**
 * Fill a freshly created nat64s module configuration: copy the
 * prefixes, pool, the four session timeouts and MTU limits, and link the
 * session map. Zero timeout knobs select their defaults; a NULL or empty
 * name links nothing. An IPv6 MTU limit above NAT64S_MTU_IPV6_MAX is held
 * down to it.
 */
int
nat64s_module_config_update(
	struct cp_module *cp_module,
	const struct nat64s_module_update *update,
	yanet_error **err
);

// One session of a page read from a config's session map: the lan
// entry's key and value, copied out of the table under the configuration
// lock.
struct nat64s_session {
	struct nat64state_lan_key key;
	struct nat64state_value value;
};

/**
 * Read one page of the sessions of a published nat64s config from the map
 * it links, as the lan walk of the map object reads them: up to count
 * sessions live at now from slot pos up to limit, and the slot to resume
 * from in next.
 *
 * The page is read under the configuration lock, which every generation
 * barrier takes as well, so no layer of the map is freed underneath the
 * read; the entries are copied out before the lock is released. A limit
 * of zero is replaced by the slot count of the map's active lan layer.
 * Returns the number of sessions copied, -1 with errno ENOENT when no
 * config of the name is published and with ENODATA when the config links
 * no map.
 */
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
);

/**
 * Find a published module config, other than exclude_config, that links
 * the named session map, and copy its name into holder.
 *
 * A session map serves one instance: two configs on one map would
 * translate through each other's pool and prefix. The published
 * configuration is the authority on who links what, whoever published it,
 * so the configs of an earlier control plane are seen as well. Reads that
 * configuration under its lock. Returns 0 with the holder's name when a
 * config links the map, -1 with errno ENOENT when none does.
 */
int
nat64s_module_config_map_holder(
	struct agent *agent,
	const char *map_name,
	const char *exclude_config,
	char holder[CP_MODULE_NAME_LEN]
);

/**
 * Publish the module config to the dataplane, refusing the publication
 * when another module config would link its session map in the
 * generation about to be installed.
 *
 * The check runs under the configuration lock, on the generation as it
 * will be published, so the claim of two control planes on one map — each
 * reading the published configuration before either publishes — holds
 * once: the later publication fails. Returns 0 on success, -1 with a
 * failed-precondition error naming the holder otherwise. A config linking
 * no map is published like any module.
 */
int
nat64s_publish_module(
	struct agent *agent, struct cp_module *cp_module, yanet_error **err
);

/**
 * The session timeouts the configuration holds, as its last update set
 * them: each knob as it was given, zero included.
 */
struct nat64state_timeouts
nat64s_module_config_timeouts(struct cp_module *cp_module);
