#pragma once

#include <stdint.h>

#include "common/cache.h"

#include "lib/controlplane/config/cp_module.h"
#include "lib/fwstate/nat64state.h"
#include "objects/fwstate/api/fwstate_map_object.h"

#define NAT64S_MODULE_NAME "nat64s"

// The index of an object link a configuration does not carry. The link
// accessor returns none for it, so a context links no table.
#define NAT64S_OBJECT_LINK_NONE UINT64_MAX

// The network of a NAT64 prefix, in bytes: a /96.
#define NAT64S_PREFIX_LEN 12

// How many neighbouring ports a fresh allocation probes for a free
// external tuple before its session is dropped.
#define NAT64S_MAX_PORT_PROBES 64

// How long a wan entry its packet left unpaired stays: the client's lan
// entry found no room, so the session never opened.
//
// A quick retransmission of the client still finds the entry and completes
// the pair; a remote that never saw the first packet reaches the client
// through it for no longer than this.
#define NAT64S_UNPAIRED_TTL_NS 1000000000ull

// Slots of the module's counters, each registered by name in this order.
enum nat64s_stat {
	NAT64S_TRANSLATED_V6_TO_V4 = 0,
	NAT64S_TRANSLATED_V4_TO_V6,
	NAT64S_WAN_STATE_MISS,
	NAT64S_NO_STATE_LINK,
	NAT64S_POOL_EMPTY,
	NAT64S_NO_PREFIX,
	NAT64S_HAIRPIN_LOOP,
	NAT64S_NOT_SYN,
	NAT64S_INSERT_FAILED,
	NAT64S_FRAGMENTED,
	NAT64S_MALFORMED,
	NAT64S_ICMP_UNSUPPORTED,
	NAT64S_NON_GLOBAL,
	NAT64S_SESSION_GONE,
	NAT64S_HAIRPINNED,
	NAT64S_HAIRPIN_MISSED,
	NAT64S_STAT_COUNT,
};

/**
 * @brief Configuration of one stateful NAT64 instance
 *
 * Routing around the instance is the pipeline's business: a configuration
 * carries only the instance's name, the prefixes, the pool, the port window,
 * the session lifetimes, the MTU limits, the ids of its counters and the link
 * to the session tables.
 */
struct nat64s_module_config {
	struct cp_module cp_module;

	// The NAT64 prefixes, the first 12 bytes of each, in the module's
	// memory.
	//
	// A packet is translated under the prefix its destination lies under,
	// and its session returns under that prefix. A source or destination no
	// router forwards is refused under every prefix, and so is a
	// destination standing for such an address. Under the well-known prefix
	// a non-global address is refused as well, whatever the configuration
	// carries.
	struct {
		uint8_t *list;
		uint64_t count;
	} prefixes;

	// The public IPv4 pool in network byte order, kept sorted, in the
	// module's memory.
	//
	// A new session takes one address of it by a hash of the client's
	// endpoint. A session is served while its address is one of the pool's
	// and its prefix one of the configured ones: an update that takes
	// either away leaves the session unserved on both sides, its packets
	// dropped and counted, for as long as its entries live.
	struct {
		uint32_t *pool;
		uint64_t count;
	} pool;

	// The translated source-port window, half-open, in host order. The
	// upper bound reaches 65536, so that the window may end with 65535.
	uint32_t port_lo;
	uint32_t port_hi;

	// The four session lifetimes of the instance, in seconds; zero selects
	// the default of each.
	struct nat64state_timeouts timeouts;

	// The MTU limits the translation works with, in bytes.
	//
	// The builder replaces zero with the family's default; the translation
	// itself reads zero as no limit.
	struct {
		uint16_t ipv4;
		uint16_t ipv6;
	} mtu;

	// The index of the linked session map in the configuration's object
	// links.
	//
	// The map holds the lan table, keyed by the original IPv6 flow, and the
	// wan table, keyed by the translated IPv4 flow. Without a link the
	// module drops every packet, counting it: without session state the
	// return path cannot be answered.
	uint64_t map_object_link_idx;

	// The ids of the module's counters, one per slot of the counter
	// enumeration.
	uint64_t counter_ids[NAT64S_STAT_COUNT];
};

// The bytes of a context's state that follow the line of the
// identifications.
#define NAT64S_PREPARED_BODY_SIZE                                              \
	(2 * sizeof(struct fwstate_map_link) +                                 \
	 NAT64S_STAT_COUNT * sizeof(uint64_t *) + sizeof(uint64_t))

/**
 * @brief Per-worker state of the module, resolved when its execution
 * context is built
 *
 * A context carries the lan and wan table of the linked map with their
 * stash links, the addresses of its own counters and the block of
 * identifications its translations take. Without a linked map both tables
 * are NULL, and every packet is dropped. The identifications take a line of
 * their own: every context advances its identification on each of its
 * translations, so the state of the other contexts does not share that
 * line. The whole state is a whole number of lines.
 */
struct nat64s_prepared {
	uint16_t identification;
	uint16_t end;
	uint8_t _identification_line
		[YANET_CACHE_LINE_SIZE - 2 * sizeof(uint16_t)];
	struct fwstate_map_link lan;
	struct fwstate_map_link wan;

	// One address per counter slot. A counter the worker's storage does
	// not carry counts into the unset slot, where it is lost.
	uint64_t *stats[NAT64S_STAT_COUNT];
	uint64_t unset;
	uint8_t
		_tail[YANET_CACHE_LINE_SIZE -
		      NAT64S_PREPARED_BODY_SIZE % YANET_CACHE_LINE_SIZE];
};

_Static_assert(
	sizeof(struct nat64s_prepared) % YANET_CACHE_LINE_SIZE == 0,
	"the state of a context must take whole cache lines"
);
