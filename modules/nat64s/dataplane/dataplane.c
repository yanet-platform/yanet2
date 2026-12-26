/**
 * @file dataplane.c
 * @brief Stateful NAT64 module dataplane.
 *
 * The RFC 7915 packet translation is the shared core of
 * lib/dataplane/packet/nat64; this module owns the session policy. An IPv6
 * flow translates to a public IPv4 address of the pool and is recorded in
 * both tables of the linked session map: the lan table keyed by the
 * original IPv6 flow, the wan table keyed by the translated IPv4 flow.
 * Return traffic finds its client through the wan table. Every packet of a
 * session but an ICMP error refreshes both entries with its own latches and
 * TCP flags; a lan entry that fell behind its wan entry takes what it lacks.
 */

/* System headers */
#include <netinet/icmp6.h>
#include <netinet/ip_icmp.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

/* DPDK headers */
#include <rte_common.h>
#include <rte_config.h>
#include <rte_ether.h>
#include <rte_icmp.h>
#include <rte_ip.h>
#include <rte_log.h>
#include <rte_mbuf.h>
#include <rte_tcp.h>
#include <rte_udp.h>

#include "yanet_build_config.h"

/* Project headers */
#include "common/container_of.h"
#include "common/memory_address.h"
#include "lib/counters/counters.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/icmp.h"
#include "lib/dataplane/packet/nat64/nat64.h"
#include "lib/dataplane/packet/nat64/nat64_log.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/fwstate/stash_ectx.h"
#include "lib/statemap/fwtable.h"

#include "objects/fwstate/api/fwstate_map_nat64_object.h"

#include "modules/nat64s/dataplane/config.h"
#include "modules/nat64s/dataplane/dataplane.h"

struct nat64s_module {
	struct module module;
};

// 64-bit FNV-1a over the key bytes.
//
// It picks the pool address and the port of a new session, the same on every
// worker for the same flow.
static inline uint64_t
nat64s_key_hash(const void *data, size_t len) {
	const uint8_t *bytes = data;
	uint64_t hash = 0xcbf29ce484222325ull;
	for (size_t i = 0; i < len; ++i) {
		hash ^= bytes[i];
		hash *= 0x100000001b3ull;
	}
	return hash;
}

static inline void
nat64s_stats_bump(
	const struct nat64s_prepared *prepared, enum nat64s_stat stat
) {
	uint64_t *value = prepared->stats[stat];
	if (value != NULL) {
		++*value;
	}
}

// Release the bucket lock a table lookup returned: a hit in a layer past
// the second carries none.
static inline void
nat64s_lookup_unlock(rwlock_t *lock) {
	if (lock != NULL) {
		rwlock_read_unlock(lock);
	}
}

// Release the bucket lock an insert returned.
//
// One that found no room leaves its bucket write-locked just the same, so
// the release is not optional: a bucket kept locked hangs every later
// packet that hashes to it.
static inline void
nat64s_insert_unlock(rwlock_t *lock) {
	if (lock != NULL) {
		rwlock_write_unlock(lock);
	}
}

// The client's transport identity of a lan key: protocol, address and
// source port, without the destination.
//
// The external address and port of a new session derive from it alone, so
// one client endpoint starts from the same external identity towards every
// destination. That identity is reserved per session, not per endpoint: a
// port of it taken towards one remote moves that session to a neighbouring
// port, while the endpoint's sessions towards other remotes keep the
// derived one.
struct nat64s_client_tuple {
	uint16_t proto;
	uint16_t src_port;
	uint8_t src_addr[16];
};

// The first port of the window that has the parity of the source port.
//
// RFC 6146 3.5.1.1 has the parity of a source port kept, for applications
// such as RTP and RTCP that pair their ports by it. A window that holds no
// port of that parity starts the search over at its first port.
static inline uint16_t
nat64s_window_port_of_parity(
	const struct nat64s_module_config *config, uint16_t sport
) {
	// The window may end one past the last port a 16-bit field carries,
	// so the first port is counted wide before it is cut to a port.
	uint32_t first = config->port_lo + ((sport ^ config->port_lo) & 1);
	if (first >= config->port_hi) {
		return (uint16_t)config->port_lo;
	}
	return (uint16_t)first;
}

// The translated port of a new session.
//
// Its own source port when it already lies in the window, else a hash-derived
// port of the window among those of the source port's parity. Both are keyed by
// the client tuple alone, so every destination of the same client endpoint
// starts from one external port.
static inline uint16_t
nat64s_alloc_port(
	const struct nat64s_module_config *config,
	const struct nat64s_client_tuple *client,
	uint16_t sport
) {
	if (sport >= config->port_lo && sport < config->port_hi) {
		return sport;
	}
	uint16_t first = nat64s_window_port_of_parity(config, sport);
	// The ports of one parity lie two apart: half the window from its
	// first one of them, rounded up.
	uint32_t count = (config->port_hi - first + 1) / 2;
	return (uint16_t)(first +
			  2 * (nat64s_key_hash(client, sizeof(*client)) % count)
	);
}

// Byte offsets of the port and checksum fields in a transport header, by
// protocol; the port of an ICMP echo is its identifier.
enum nat64s_field_off {
	NAT64S_OFF_TCP_SRC_PORT = 0,
	NAT64S_OFF_TCP_DST_PORT = 2,
	NAT64S_OFF_TCP_CKSUM = 16,
	NAT64S_OFF_UDP_SRC_PORT = 0,
	NAT64S_OFF_UDP_DST_PORT = 2,
	NAT64S_OFF_UDP_CKSUM = 6,
	NAT64S_OFF_ICMP_ID = 4,
	NAT64S_OFF_ICMP_CKSUM = 2,
};

// Which port of a transport header is addressed: its source or its
// destination.
enum nat64s_port_kind {
	NAT64S_PORT_SOURCE = 0,
	NAT64S_PORT_DEST = 1,
};

// Where the IP packet ends as its header declares it, capped at the end of
// the mbuf's first segment.
//
// Bytes may follow that end in the frame, a padding or a forged tail. No
// header of the packet lies in them: one reaching into them is cut short.
// The parser saw to it that the declared end lies within the frame.
static inline size_t
nat64s_packet_end(struct packet *packet) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	size_t offset = packet->network_header.offset;
	size_t end;
	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		const struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
			mbuf, const struct rte_ipv4_hdr *, offset
		);
		end = offset + rte_be_to_cpu_16(ipv4->total_length);
	} else {
		const struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
			mbuf, const struct rte_ipv6_hdr *, offset
		);
		end = offset + sizeof(*ipv6) +
		      rte_be_to_cpu_16(ipv6->payload_len);
	}
	size_t data_len = rte_pktmbuf_data_len(mbuf);
	return end < data_len ? end : data_len;
}

// Whether bytes of the packet lie in it whole, from the offset to the
// length, inside its declared end.
static inline bool
nat64s_packet_fits(struct packet *packet, size_t offset, size_t len) {
	return offset + len <= nat64s_packet_end(packet);
}

// Whether the first bytes of the transport header lie in the packet as its
// IP header declares it, in the first segment.
//
// Every transport field this module touches is read in that segment.
static inline bool
nat64s_transport_fits(struct packet *packet, size_t len) {
	return nat64s_packet_fits(packet, packet->transport_header.offset, len);
}

// Rewrite one port of the packet's transport header, an echo's identifier
// for the ICMP families, before the translation.
//
// The translation computes the checksums of the translated packet over the
// rewritten value, which holds for no packet behind a Fragment header: those
// are refused before. The whole fixed header lies in the first segment,
// since the packet's transport identity was read from it.
static inline void
nat64s_rewrite_port(
	struct packet *packet, enum nat64s_port_kind port_kind, uint16_t port
) {
	size_t port_off = 0;
	switch (packet->transport_header.type) {
	case IPPROTO_TCP:
		port_off = (port_kind == NAT64S_PORT_SOURCE)
				   ? NAT64S_OFF_TCP_SRC_PORT
				   : NAT64S_OFF_TCP_DST_PORT;
		break;
	case IPPROTO_UDP:
		port_off = (port_kind == NAT64S_PORT_SOURCE)
				   ? NAT64S_OFF_UDP_SRC_PORT
				   : NAT64S_OFF_UDP_DST_PORT;
		break;
	default:
		port_off = NAT64S_OFF_ICMP_ID;
		break;
	}
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	rte_be16_t *field = rte_pktmbuf_mtod_offset(
		mbuf, rte_be16_t *, packet->transport_header.offset + port_off
	);
	*field = rte_cpu_to_be_16(port);
}

// Rewrite one 16-bit field of a transport header and repair its checksum by
// the incremental update of RFC 1624.
//
// Only UDP treats a zero checksum as omitted (RFC 768, RFC 7915 4.5); TCP and
// ICMP are repaired all the same. A checksum the packet does not hold, one
// a quote cut short of it, has nothing to repair. A checksum carried to zero
// is written as all ones: zero is what a datagram without a checksum carries.
static inline void
nat64s_patch_be16(
	rte_be16_t *field, uint16_t next, rte_be16_t *cksum, bool preserve_zero
) {
	uint16_t old = rte_be_to_cpu_16(*field);
	if (old == next) {
		return;
	}
	*field = rte_cpu_to_be_16(next);
	if (cksum == NULL || (preserve_zero && *cksum == 0)) {
		return;
	}
	uint32_t sum = (uint32_t)(~rte_be_to_cpu_16(*cksum) & 0xffff) +
		       (~old & 0xffff) + next;
	while (sum >> 16) {
		sum = (sum & 0xffff) + (sum >> 16);
	}
	uint16_t carried = (~sum) & 0xffff;
	*cksum = rte_cpu_to_be_16(carried ? carried : 0xffff);
}

// The checksum of the transport header quoted in an error, or NULL when the
// quote is cut short of it.
static inline rte_be16_t *
nat64s_quoted_checksum(
	struct packet *packet, size_t transport_off, uint16_t proto
) {
	size_t cksum_off = proto == IPPROTO_TCP	  ? NAT64S_OFF_TCP_CKSUM
			   : proto == IPPROTO_UDP ? NAT64S_OFF_UDP_CKSUM
						  : NAT64S_OFF_ICMP_CKSUM;
	if (!nat64s_packet_fits(
		    packet, transport_off, cksum_off + sizeof(rte_be16_t)
	    )) {
		return NULL;
	}
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	return rte_pktmbuf_mtod_offset(
		mbuf, rte_be16_t *, transport_off + cksum_off
	);
}

// Rewrite one port of the transport header quoted in an error.
//
// The receiver must see the tuple that existed on its own side of the
// translator. The identifier of an echo serves as either port. The checksum
// of the header is repaired for the port it covers, as the translation
// carries the sender's checksum on from the header as it stands rewritten.
// The header lies in the packet as far as its ports: they were read.
static inline void
nat64s_patch_quoted_port(
	struct packet *packet,
	size_t transport_off,
	uint16_t proto,
	enum nat64s_port_kind port_kind,
	uint16_t port
) {
	size_t port_off;
	switch (proto) {
	case IPPROTO_TCP:
		port_off = (port_kind == NAT64S_PORT_SOURCE)
				   ? NAT64S_OFF_TCP_SRC_PORT
				   : NAT64S_OFF_TCP_DST_PORT;
		break;
	case IPPROTO_UDP:
		port_off = (port_kind == NAT64S_PORT_SOURCE)
				   ? NAT64S_OFF_UDP_SRC_PORT
				   : NAT64S_OFF_UDP_DST_PORT;
		break;
	default:
		port_off = NAT64S_OFF_ICMP_ID;
		break;
	}
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	rte_be16_t *field = rte_pktmbuf_mtod_offset(
		mbuf, rte_be16_t *, transport_off + port_off
	);
	nat64s_patch_be16(
		field,
		port,
		nat64s_quoted_checksum(packet, transport_off, proto),
		proto == IPPROTO_UDP
	);
}

// The TCP flags of the packet as they ride the wire; a packet of another
// protocol, or a header cut short of its flag byte, carries none.
static inline uint8_t
nat64s_tcp_flags(struct packet *packet) {
	if (packet->transport_header.type != IPPROTO_TCP) {
		return 0;
	}
	if (!nat64s_transport_fits(
		    packet, offsetof(struct rte_tcp_hdr, tcp_flags) + 1
	    )) {
		return 0;
	}
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_tcp_hdr *, packet->transport_header.offset
	);
	return tcp->tcp_flags;
}

// The configured NAT64 prefix an address lies under, or NULL when it lies
// under none.
//
// With several prefixes configured, each session uses the one its destination
// actually sits under.
static inline const uint8_t *
nat64s_dst_prefix(
	const struct nat64s_module_config *config, const uint8_t *dst_addr
) {
	uint8_t *prefixes = ADDR_OF(&config->prefixes.list);
	for (uint64_t i = 0; i < config->prefixes.count; ++i) {
		if (memcmp(dst_addr,
			   prefixes + i * NAT64S_PREFIX_LEN,
			   NAT64S_PREFIX_LEN) == 0) {
			return prefixes + i * NAT64S_PREFIX_LEN;
		}
	}
	return NULL;
}

// The Well-Known Prefix of RFC 6052, 64:ff9b::/96, in network order.
static const uint8_t nat64s_well_known_prefix[NAT64S_PREFIX_LEN] = {
	0x00, 0x64, 0xff, 0x9b, 0, 0, 0, 0, 0, 0, 0, 0
};

// An IPv4 address in network order, from its octets.
#define NAT64S_IPV4(a, b, c, d)                                                \
	RTE_BE32(                                                              \
		((uint32_t)(a) & 0xff) << 24 | ((uint32_t)(b) & 0xff) << 16 |  \
		((uint32_t)(c) & 0xff) << 8 | ((uint32_t)(d) & 0xff)           \
	)

// The IPv4 blocks RFC 5735 reserves without global reachability, and the shared
// address space of RFC 6598, in network order.
//
// They are the blocks a network-specific prefix reaches and the Well-Known
// Prefix does not. The blocks no router forwards a packet under are left to
// the forwardability check. Two addresses of the IETF protocol assignments
// block are global all the same and listed apart.
static const struct nat64s_ipv4_range {
	rte_be32_t network;
	rte_be32_t mask;
} nat64s_non_global[] = {
	{NAT64S_IPV4(10, 0, 0, 0), NAT64S_IPV4(255, 0, 0, 0)},
	{NAT64S_IPV4(100, 64, 0, 0), NAT64S_IPV4(255, 192, 0, 0)},
	{NAT64S_IPV4(172, 16, 0, 0), NAT64S_IPV4(255, 240, 0, 0)},
	{NAT64S_IPV4(192, 0, 0, 0), NAT64S_IPV4(255, 255, 255, 0)},
	{NAT64S_IPV4(192, 0, 2, 0), NAT64S_IPV4(255, 255, 255, 0)},
	{NAT64S_IPV4(192, 88, 99, 0), NAT64S_IPV4(255, 255, 255, 0)},
	{NAT64S_IPV4(192, 168, 0, 0), NAT64S_IPV4(255, 255, 0, 0)},
	{NAT64S_IPV4(198, 18, 0, 0), NAT64S_IPV4(255, 254, 0, 0)},
	{NAT64S_IPV4(198, 51, 100, 0), NAT64S_IPV4(255, 255, 255, 0)},
	{NAT64S_IPV4(203, 0, 113, 0), NAT64S_IPV4(255, 255, 255, 0)},
};

// The anycast addresses the IETF protocol assignments block holds for the
// whole Internet.
static const rte_be32_t nat64s_global_anycast[] = {
	NAT64S_IPV4(192, 0, 0, 9),
	NAT64S_IPV4(192, 0, 0, 10),
};

// Whether an IPv4 address is one a router forwards a unicast packet
// under, as its source or its destination.
//
// No such packet travels under this network, the loopback or a multicast
// group, the link-local block (RFC 3927 2.7) or the reserved block holding
// the broadcast address, whatever prefix stands for the address. Any other
// translates under a network-specific prefix, a private one among them:
// reaching it is what such a prefix is for.
static inline bool
nat64s_v4_forwardable(uint32_t ipv4) {
	return (ipv4 & NAT64S_IPV4(255, 0, 0, 0)) != NAT64S_IPV4(0, 0, 0, 0) &&
	       (ipv4 & NAT64S_IPV4(255, 0, 0, 0)) !=
		       NAT64S_IPV4(127, 0, 0, 0) &&
	       (ipv4 & NAT64S_IPV4(255, 255, 0, 0)) !=
		       NAT64S_IPV4(169, 254, 0, 0) &&
	       (ipv4 & NAT64S_IPV4(240, 0, 0, 0)) !=
		       NAT64S_IPV4(224, 0, 0, 0) &&
	       (ipv4 & NAT64S_IPV4(240, 0, 0, 0)) != NAT64S_IPV4(240, 0, 0, 0);
}

// Whether an address is the Well-Known Prefix around an IPv4 address no
// global traffic uses.
//
// That prefix stands for global addresses only (RFC 6052 3.1), whatever the
// configuration carries, so such a source or destination is refused. A
// network-specific prefix stands for the private blocks as well. An address
// of a block no router forwards is refused as a remote under any prefix, and
// under the Well-Known Prefix as a source.
static inline bool
nat64s_wkp_hides_non_global(const uint8_t addr[16]) {
	if (memcmp(addr, nat64s_well_known_prefix, NAT64S_PREFIX_LEN) != 0) {
		return false;
	}
	rte_be32_t ipv4;
	memcpy(&ipv4, addr + NAT64S_PREFIX_LEN, sizeof(ipv4));
	for (size_t j = 0; j < sizeof(nat64s_global_anycast) /
				       sizeof(nat64s_global_anycast[0]);
	     ++j) {
		if (ipv4 == nat64s_global_anycast[j]) {
			return false;
		}
	}
	if (!nat64s_v4_forwardable(ipv4)) {
		return true;
	}
	for (size_t i = 0;
	     i < sizeof(nat64s_non_global) / sizeof(nat64s_non_global[0]);
	     ++i) {
		if ((ipv4 & nat64s_non_global[i].mask) ==
		    nat64s_non_global[i].network) {
			return true;
		}
	}
	return false;
}

// Whether an IPv6 address is one a router forwards a packet under, as its
// source or its destination.
//
// A router forwards no packet that carries the unspecified, the loopback,
// a link-local, a multicast, an IPv4-compatible or an IPv4-mapped address
// as either. The translation would give such a packet a pool source and
// send it on, so it is refused before it can take a session.
static inline bool
nat64s_addr_forwardable(const uint8_t addr[16]) {
	// Multicast, then link-local unicast, whose first ten bits are
	// 1111111010.
	if (addr[0] == 0xff || (addr[0] == 0xfe && (addr[1] & 0xc0) == 0x80)) {
		return false;
	}
	// The first twelve bytes zero: the unspecified address, the loopback
	// one and the IPv4-compatible ones (RFC 4291 2.5.5).
	static const uint8_t zero[12];
	if (memcmp(addr, zero, sizeof(zero)) == 0) {
		return false;
	}
	// An IPv4-mapped address: ten zero bytes, then two of ones.
	static const uint8_t zero10[10];
	return memcmp(addr, zero10, sizeof(zero10)) != 0 || addr[10] != 0xff ||
	       addr[11] != 0xff;
}

// Whether an IPv6 packet carries a Fragment header before its transport
// header, an atomic fragment included.
//
// The parser flags only the parts of a fragmented datagram, an offset or the
// more flag; unchecked, an atomic fragment would reach the tables as an
// ordinary packet. The translation carries the checksum of a packet behind a
// Fragment header over instead of computing it, so a port rewritten in one
// would leave the checksum wrong. The walk follows the chain the parser
// walked and stops where the parser's did, reading no header that lies
// beyond the declared payload or the first segment.
static inline bool
nat64s_has_fragment_header(struct packet *packet) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	const struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		mbuf, const struct rte_ipv6_hdr *, packet->network_header.offset
	);
	uint32_t offset =
		(uint32_t)packet->network_header.offset + sizeof(*ipv6);
	uint32_t payload_end = offset + rte_be_to_cpu_16(ipv6->payload_len);
	uint32_t data_len = rte_pktmbuf_data_len(mbuf);
	uint8_t next = ipv6->proto;
	while (next == IPPROTO_HOPOPTS || next == IPPROTO_ROUTING ||
	       next == IPPROTO_DSTOPTS || next == IPPROTO_AH) {
		// The bounds the parser holds a header to before it reads one.
		if (offset + 8 > payload_end || offset + 8 > data_len) {
			return false;
		}
		const struct yanet_ipv6_ext_2byte *ext =
			rte_pktmbuf_mtod_offset(
				mbuf,
				const struct yanet_ipv6_ext_2byte *,
				offset
			);
		if (next == IPPROTO_AH) {
			offset += (2 + ext->extension_length) * 4;
		} else {
			offset += (1 + ext->extension_length) * 8;
		}
		next = ext->next_header;
	}
	return next == IPPROTO_FRAGMENT;
}

// Whether an address is one of the pool's.
//
// The pool is kept sorted, so the answer costs a binary search however
// large the pool grows.
static inline bool
nat64s_pool_has(const struct nat64s_module_config *config, uint32_t address) {
	const uint32_t *pool = ADDR_OF(&config->pool.pool);
	size_t low = 0;
	size_t high = config->pool.count;
	while (low < high) {
		size_t mid = low + (high - low) / 2;
		if (pool[mid] < address) {
			low = mid + 1;
		} else {
			high = mid;
		}
	}
	return low < config->pool.count && pool[low] == address;
}

// Whether the configuration still serves a session: its public address is
// one of the pool's, and its prefix one of the prefixes.
//
// An update takes either away without touching the session tables, so a
// packet that finds its session's entry asks this before it is served.
static inline bool
nat64s_session_served(
	const struct nat64s_module_config *config,
	uint32_t address,
	const uint8_t prefix[NAT64S_PREFIX_LEN]
) {
	if (!nat64s_pool_has(config, address)) {
		return false;
	}
	return nat64s_dst_prefix(config, prefix) != NULL;
}

// The identifications of one block.
//
// A context takes its identifications a block at a time: the hot path
// touches no word another context may write, and one block lost at a
// configuration swap, where every context's state is built anew, is all
// the scheme costs.
#define NAT64S_IDENTIFICATION_BLOCK 64

// The module's sequence of identifications, in blocks.
//
// One sequence for the whole module, taken from a block at a time by every
// execution context: translations of different workers and different
// configuration generations never share an identification until the
// sequence wraps. It outlives the configuration generations, which build
// every context's state anew: a new generation numbers from the first block
// the last one did not take, so no router still holding fragments meets a
// new datagram under their identification.
static uint32_t nat64s_identification_blocks;

// See to it that the context holds as many identifications as a translation
// takes.
//
// A block holding less is left behind: what remains of it is never used,
// as the context numbers on from a new one.
static void
nat64s_refill_identifications(struct nat64s_prepared *prepared, uint16_t need) {
	if ((uint16_t)(prepared->end - prepared->identification) >= need) {
		return;
	}
	uint16_t block = (uint16_t)(__atomic_add_fetch(
					    &nat64s_identification_blocks,
					    NAT64S_IDENTIFICATION_BLOCK,
					    __ATOMIC_RELAXED
				    ) -
				    NAT64S_IDENTIFICATION_BLOCK);
	prepared->identification = block;
	prepared->end = (uint16_t)(block + NAT64S_IDENTIFICATION_BLOCK);
}

// The translation context of a context of the module, counting what the
// translation refuses as malformed into the counter given.
//
// The identifications are the context's own and each translation advances
// them, so its state is written here.
static inline struct nat64_ctx
nat64s_ctx(
	const struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	uint64_t *malformed
) {
	return (struct nat64_ctx){
		.mtu_ipv4 = config->mtu.ipv4,
		.mtu_ipv6 = config->mtu.ipv6,
		.malformed = malformed,
		.identification = &prepared->identification,
	};
}

// Translate the packet to IPv4: 0, or -1 when the translation refuses it.
static int
nat64s_translate_to_v4(
	const struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	struct packet *packet,
	uint32_t src4
) {
	struct nat64_ctx ctx =
		nat64s_ctx(config, prepared, prepared->stats[NAT64S_MALFORMED]);
	nat64s_refill_identifications(prepared, 1);
	if (nat64_translate_v6_to_v4(&ctx, packet, src4, NULL) != 0) {
		return -1;
	}
	return 0;
}

// Count the refusal of an error by the translation.
//
// The translation counts a packet it finds malformed itself, into the
// counter it is given for the time of one translation. Whatever else it
// refuses, it refuses without counting.
static void
nat64s_count_refused_error(struct nat64s_prepared *prepared, uint64_t refused) {
	nat64s_stats_bump(
		prepared, refused ? NAT64S_MALFORMED : NAT64S_ICMP_UNSUPPORTED
	);
}

// Translate an ICMPv6 error to IPv4 under the public address: 0, or -1 when
// the translation refuses it, which is counted.
//
// An error takes two identifications, its own and the one of the datagram it
// quotes. Its quote is addressed to the public address, which the
// translation takes as the quoted destination.
static int
nat64s_translate_error_to_v4(
	const struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	struct packet *packet,
	uint32_t src4
) {
	uint64_t refused = 0;
	struct nat64_ctx ctx = nat64s_ctx(config, prepared, &refused);
	nat64s_refill_identifications(prepared, 2);
	if (nat64_translate_v6_to_v4(&ctx, packet, src4, &src4) != 0) {
		nat64s_count_refused_error(prepared, refused);
		return -1;
	}
	return 0;
}

// Translate the packet to IPv6: 0, or -1 when the translation refuses it.
static int
nat64s_translate_to_v6(
	const struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	struct packet *packet,
	uint8_t *prefix,
	uint8_t *src6
) {
	struct nat64_ctx ctx =
		nat64s_ctx(config, prepared, prepared->stats[NAT64S_MALFORMED]);
	if (nat64_translate_v4_to_v6(&ctx, packet, prefix, src6) != 0) {
		return -1;
	}
	return 0;
}

// Translate an ICMPv4 error to IPv6, to the session's client under its
// prefix: 0, or -1 when the translation refuses it, which is counted.
static int
nat64s_translate_error_to_v6(
	const struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	struct packet *packet,
	uint8_t *prefix,
	uint8_t *src6
) {
	uint64_t refused = 0;
	struct nat64_ctx ctx = nat64s_ctx(config, prepared, &refused);
	if (nat64_translate_v4_to_v6(&ctx, packet, prefix, src6) != 0) {
		nat64s_count_refused_error(prepared, refused);
		return -1;
	}
	return 0;
}

// The transport identity of a packet: protocol number and the two 16-bit
// ports, source and destination, echo identifiers for ICMP.
//
// The whole fixed header has to lie in the packet as its IP header
// declares it, in the first segment, or -1 is returned: the translation
// reads and rewrites the header's checksum there, so a header cut short
// or continuing in a later segment is refused, its ports present or not.
// An error is told apart by its caller first: it carries no flow of its
// own.
static inline int
nat64s_transport_of(
	struct packet *packet,
	uint16_t *proto,
	uint16_t *src_port,
	uint16_t *dst_port
) {
	size_t end = nat64s_packet_end(packet);
	uint16_t off = packet->transport_header.offset;
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	*proto = packet->transport_header.type;
	switch (*proto) {
	case IPPROTO_TCP: {
		if (off + sizeof(struct rte_tcp_hdr) > end) {
			return -1;
		}
		struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_tcp_hdr *,
			packet->transport_header.offset
		);
		*src_port = rte_be_to_cpu_16(tcp->src_port);
		*dst_port = rte_be_to_cpu_16(tcp->dst_port);
		return 0;
	}
	case IPPROTO_UDP: {
		if (off + sizeof(struct rte_udp_hdr) > end) {
			return -1;
		}
		struct rte_udp_hdr *udp = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_udp_hdr *,
			packet->transport_header.offset
		);
		*src_port = rte_be_to_cpu_16(udp->src_port);
		*dst_port = rte_be_to_cpu_16(udp->dst_port);
		return 0;
	}
	case IPPROTO_ICMPV6:
	case IPPROTO_ICMP: {
		if (off + sizeof(struct rte_icmp_hdr) > end) {
			return -1;
		}
		struct yanet_icmp6_hdr *icmp = rte_pktmbuf_mtod_offset(
			mbuf,
			struct yanet_icmp6_hdr *,
			packet->transport_header.offset
		);
		*src_port = rte_be_to_cpu_16(icmp->yanet_icmp6_id);
		*dst_port = *src_port;
		return 0;
	}
	default:
		return -1;
	}
}

// The session-table protocol of a transport family.
//
// Both ICMP families share one value, so the session an ICMPv6 echo creates is
// found by its translated ICMPv4 reply.
static inline uint16_t
nat64s_session_proto(uint16_t proto) {
	return proto == IPPROTO_ICMPV6 ? IPPROTO_ICMP : proto;
}

// Whether the protocol is an ICMP family: an echo keys on its identifier
// and has no remote port of its own.
static inline bool
nat64s_is_icmp(uint16_t proto) {
	return proto == IPPROTO_ICMPV6 || proto == IPPROTO_ICMP;
}

// Whether an ICMP packet that is no error is an echo, a request or a reply:
// the one message besides an error the translation carries.
//
// Any other one, a neighbour discovery message among them, is dropped and
// counted as unsupported by the caller: the translation would refuse it
// without counting it.
static inline bool
nat64s_is_icmp_echo(struct packet *packet) {
	if (!nat64s_transport_fits(packet, sizeof(struct rte_icmp_hdr))) {
		return false;
	}
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	struct yanet_icmp6_hdr *icmp = rte_pktmbuf_mtod_offset(
		mbuf, struct yanet_icmp6_hdr *, packet->transport_header.offset
	);
	uint8_t type = icmp->icmp6_type;
	if (packet->transport_header.type == IPPROTO_ICMPV6) {
		return type == ICMP6_ECHO_REQUEST || type == ICMP6_ECHO_REPLY;
	}
	return type == ICMP_ECHO || type == ICMP_ECHOREPLY;
}

// Whether the packet is an ICMP error of its own IP family: one of the three
// ICMPv4 types in IPv4, or one of the four ICMPv6 ones in IPv6.
//
// An error carries no flow of its own: its session is found through the
// packet it quotes. A header cut short is none: the packet drops as
// malformed, as any other whose transport header is not whole. A message of
// the other family is none either, one the translation would carry through
// as it stands, and so is one of a type reserved for errors: both are
// dropped with the messages the translation does not carry.
static inline bool
nat64s_is_icmp_error(struct packet *packet) {
	uint16_t proto = packet->transport_header.type;
	if (!nat64s_is_icmp(proto)) {
		return false;
	}
	uint16_t family = proto == IPPROTO_ICMP ? RTE_ETHER_TYPE_IPV4
						: RTE_ETHER_TYPE_IPV6;
	if (packet->network_header.type != rte_cpu_to_be_16(family)) {
		return false;
	}
	if (!nat64s_transport_fits(packet, sizeof(struct rte_icmp_hdr))) {
		return false;
	}
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	struct yanet_icmp6_hdr *icmp = rte_pktmbuf_mtod_offset(
		mbuf, struct yanet_icmp6_hdr *, packet->transport_header.offset
	);
	if (proto == IPPROTO_ICMP) {
		return icmp->icmp6_type == ICMP_DEST_UNREACH ||
		       icmp->icmp6_type == ICMP_TIME_EXCEEDED ||
		       icmp->icmp6_type == ICMP_PARAMPROB;
	}
	return icmp->icmp6_type >= ICMP6_DST_UNREACH &&
	       icmp->icmp6_type <= ICMP6_PARAM_PROB;
}

// The ports of the transport header quoted in an error, the identifier of
// an echo serving as both; false when the quote is cut short of them.
//
// The quote is read as far as the error packet declares itself, whatever
// bytes the frame carries behind that end.
static inline bool
nat64s_embedded_ports(
	struct packet *packet,
	size_t transport_off,
	uint16_t proto,
	uint16_t *src_port,
	uint16_t *dst_port
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (nat64s_is_icmp(proto)) {
		// The identifier sits four bytes into the header.
		if (!nat64s_packet_fits(
			    packet,
			    transport_off,
			    NAT64S_OFF_ICMP_ID + sizeof(rte_be16_t)
		    )) {
			return false;
		}
		const rte_be16_t *identifier = rte_pktmbuf_mtod_offset(
			mbuf,
			const rte_be16_t *,
			transport_off + NAT64S_OFF_ICMP_ID
		);
		*src_port = rte_be_to_cpu_16(*identifier);
		*dst_port = *src_port;
		return true;
	}
	// A TCP header and a UDP one both open with their two ports.
	if (!nat64s_packet_fits(
		    packet, transport_off, 2 * sizeof(rte_be16_t)
	    )) {
		return false;
	}
	const struct rte_udp_hdr *ports = rte_pktmbuf_mtod_offset(
		mbuf, const struct rte_udp_hdr *, transport_off
	);
	*src_port = rte_be_to_cpu_16(ports->src_port);
	*dst_port = rte_be_to_cpu_16(ports->dst_port);
	return true;
}

// Whether the ICMP message quoted in an error is an echo, of the family
// given: the one message of that family a session is keyed on.
//
// An error about an error quotes another error, which the translation
// carries none of. The data bytes of that quoted error, read as an
// identifier, would else name the session of an echo. Its type byte lies in
// the packet: the identifier was read four bytes behind it.
static inline bool
nat64s_quoted_icmp_is_echo(
	struct packet *packet, size_t transport_off, uint16_t family
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	const uint8_t *type =
		rte_pktmbuf_mtod_offset(mbuf, const uint8_t *, transport_off);
	if (family == IPPROTO_ICMP) {
		return *type == ICMP_ECHO || *type == ICMP_ECHOREPLY;
	}
	return *type == ICMP6_ECHO_REQUEST || *type == ICMP6_ECHO_REPLY;
}

// What the TCP segment of a packet carries that a session keeps: its flags as
// they ride the wire, and the three of them the tables ask about apart.
//
// A packet of another protocol carries none.
struct nat64s_segment {
	uint8_t flags;
	bool syn;
	bool fin;
	bool reset;
};

static inline struct nat64s_segment
nat64s_segment_of(struct packet *packet, uint16_t proto) {
	struct nat64s_segment segment = {0};
	if (proto != IPPROTO_TCP) {
		return segment;
	}
	segment.flags = nat64s_tcp_flags(packet);
	segment.syn = (segment.flags & RTE_TCP_SYN_FLAG) != 0;
	segment.fin = (segment.flags & RTE_TCP_FIN_FLAG) != 0;
	segment.reset = (segment.flags & RTE_TCP_RST_FLAG) != 0;
	return segment;
}

// The identity of a client's half of a session, as the wan entry holds it.
struct nat64s_session_identity {
	const uint8_t *src6;
	const uint8_t *prefix;
	uint16_t cli_port;
};

// Whether a stored entry is the given client's under the given prefix.
//
// Read on the entry found under a candidate external tuple, that
// settles whether the tuple is the session's: the key carries the rest of
// the flow, protocol, remote port and remote address, so only this client
// towards this remote can have written it.
static inline bool
nat64s_entry_is_clients(
	const struct nat64state_value *stored,
	const struct nat64s_session_identity *identity
) {
	return stored != NULL && stored->cli_port == identity->cli_port &&
	       memcmp(stored->src6, identity->src6, 16) == 0 &&
	       memcmp(stored->prefix, identity->prefix, NAT64S_PREFIX_LEN) == 0;
}

// The wan entry the probes found to be the session's own, and so kept the
// port of.
struct nat64s_kept_wan {
	bool kept;
	struct nat64state_value entry;
};

// Find a free external port for a new session, stepping from the allocated
// one for a bounded number of probes.
//
// The port found is written back, and into the key. The probes stay among
// the ports of the allocated one's parity as long as one is left to try (RFC
// 6146 3.5.1.1), wrapping from the last of the parity to its first, then walk
// the other parity as far as the budget reaches. A port the session's own
// entry holds is kept and that entry is copied out: a first packet whose lan
// entry found no room, and another worker on it, stay on one port. Returns
// false when every probed port is taken towards the remote by another
// session.
static inline bool
nat64s_probe_wan_port(
	struct nat64s_prepared *prepared,
	const struct nat64s_module_config *config,
	uint64_t now,
	struct nat64state_wan_key *wan_key,
	uint16_t *port,
	const struct nat64s_session_identity *identity,
	struct nat64s_kept_wan *kept
) {
	uint32_t tries = config->port_hi - config->port_lo;
	if (tries > NAT64S_MAX_PORT_PROBES) {
		tries = NAT64S_MAX_PORT_PROBES;
	}
	// The ports of one parity lie two apart: half the window from its
	// first one of them, rounded up.
	uint16_t parity_first = nat64s_window_port_of_parity(config, *port);
	uint32_t same_count = (config->port_hi - parity_first + 1) / 2;
	uint16_t other_first =
		nat64s_window_port_of_parity(config, (uint16_t)(*port ^ 1));
	for (uint32_t probe = 0; probe < tries; probe++) {
		void *found = NULL;
		rwlock_t *lock = NULL;
		bool from_stale = false;
		int64_t taken = fwtable_lookup(
			prepared->wan.table,
			now,
			wan_key,
			&found,
			&lock,
			&from_stale
		);
		bool own =
			taken >= 0 && nat64s_entry_is_clients(found, identity);
		if (own) {
			kept->kept = true;
			kept->entry = *(const struct nat64state_value *)found;
		}
		nat64s_lookup_unlock(lock);
		if (taken < 0 || own) {
			return true;
		}
		// Past the top of the window the step starts over: the window
		// may end one past the last port a 16-bit field carries.
		//
		// The step returns to the first port of the parity walked; the
		// last port of the allocated one's parity hands over to the
		// other.
		uint16_t wrap =
			probe + 1 < same_count ? parity_first : other_first;
		if ((uint32_t)*port + 2 >= config->port_hi ||
		    probe + 1 == same_count) {
			*port = wrap;
		} else {
			*port = (uint16_t)(*port + 2);
		}
		wan_key->hdr.src_port = *port;
		// An echo's key moves on both ports: its remote port is the
		// same identifier as its local one.
		if (nat64s_is_icmp(wan_key->hdr.proto)) {
			wan_key->hdr.dst_port = *port;
		}
	}
	return false;
}

// The refresh a client's packet brings to both tables of its session: the
// latches and the flags of that packet alone.
//
// A client's packet establishes nothing. Its SYN may open a new connection
// on the tuple, and says whether it found the session to start over: the
// client's half closed, a reset parked, or its own reset ending it. A FIN
// sharing a SYN's packet closes nothing, and a first FIN is marked only on
// a read of an answered session whose client's half was still open.
static inline struct nat64state_value
nat64s_client_refresh(
	const struct nat64state_value *stored,
	const struct nat64s_segment *segment,
	uint64_t now
) {
	struct nat64state_value refresh = {0};
	refresh.created_at = stored != NULL ? stored->created_at : now;
	refresh.updated_at = now;
	refresh.reopening = segment->syn;
	refresh.found_over = segment->syn && stored != NULL &&
			     (stored->lan_closed ||
			      nat64state_reset_parks(
				      stored->tcp_established,
				      stored->lan_closed,
				      stored->wan_closed,
				      stored->reset
			      ) ||
			      segment->reset);
	refresh.first_fin = segment->fin && !segment->syn && stored != NULL &&
			    stored->tcp_established && !stored->lan_closed;
	refresh.lan_closed = segment->fin && !segment->syn;
	refresh.reset = segment->reset;
	refresh.lan_flags = segment->flags;
	return refresh;
}

// The refresh a remote's packet brings to both tables of its session.
//
// The remote's SYN answering the client's, with or without its ACK,
// establishes the session: the simultaneous open RFC 6146 3.5.2.2 counts as
// established. Nothing else does, so a session the remote has not answered
// ages on the transitory timeout whatever else either side sends.
static inline struct nat64state_value
nat64s_remote_refresh(
	const struct nat64state_value *stored,
	const struct nat64s_segment *segment,
	bool establishes,
	uint64_t now
) {
	struct nat64state_value refresh = {0};
	refresh.created_at = stored->created_at;
	refresh.updated_at = now;
	refresh.tcp_established = establishes;
	refresh.first_fin =
		segment->fin && stored->tcp_established && !stored->wan_closed;
	refresh.wan_closed = segment->fin;
	refresh.reset = segment->reset;
	refresh.wan_flags = segment->flags;
	return refresh;
}

// The timeout of the lifetime a client's packet leaves its session on.
//
// A restarting SYN leaves the session unanswered. Any other packet leaves
// the latches of the entry as read, with its own FIN closing the client's
// half and its own reset parking the session.
static inline uint64_t
nat64s_client_full_ttl(
	const struct nat64s_module_config *config,
	const struct nat64state_value *stored,
	const struct nat64state_value *refresh,
	uint16_t proto
) {
	bool established = false;
	bool lan_closed = false;
	bool wan_closed = false;
	if (stored != NULL && !refresh->found_over) {
		established = stored->tcp_established;
		lan_closed = stored->lan_closed || refresh->lan_closed;
		wan_closed = stored->wan_closed;
	}
	return nat64state_entry_ttl(
		proto,
		established,
		lan_closed,
		wan_closed,
		refresh->reset,
		&config->timeouts
	);
}

// The timeout of the lifetime a remote's packet leaves its session on.
//
// The latches of the entry as read, established by the remote's answer, with
// its own FIN closing the remote's half and its own reset parking the session.
static inline uint64_t
nat64s_remote_full_ttl(
	const struct nat64s_module_config *config,
	const struct nat64state_value *stored,
	const struct nat64s_segment *segment,
	bool establishes,
	uint16_t proto
) {
	return nat64state_entry_ttl(
		proto,
		stored->tcp_established || establishes,
		stored->lan_closed,
		stored->wan_closed || segment->fin,
		segment->reset,
		&config->timeouts
	);
}

// What the writes of one packet to the session tables share.
struct nat64s_write {
	uint16_t worker_idx;
	uint64_t now;
	uint16_t proto;
	// The timeout of the lifetime the packet's latches leave on the session
	// as it read it.
	uint64_t full_ttl;
	// The configuration's timeouts, for a read-back to time an entry by
	// the session it holds.
	const struct nat64state_timeouts *timeouts;
};

// An entry an insert wrote, with the lock the insert left taken.
struct nat64s_written {
	rwlock_t *lock;
	fwmap_t *layer;
	int64_t idx;
};

// Insert a refresh on the timeout it carries.
//
// The bucket's lock stays taken on success, for the caller to read the
// entry back from the layer written; a table that has no room has its lock
// released and reports false.
static inline bool
nat64s_put_refresh(
	fwtable_t *table,
	const void *key,
	const struct nat64state_value *refresh,
	const struct nat64s_write *write,
	struct nat64s_written *written
) {
	*written = (struct nat64s_written){0};
	written->idx = fwtable_insert_in_head(
		table,
		write->worker_idx,
		write->now,
		refresh->last_ttl,
		key,
		refresh,
		&written->lock,
		&written->layer
	);
	if (written->idx < 0) {
		nat64s_insert_unlock(written->lock);
		return false;
	}
	return true;
}

// The entry an insert wrote, read under the lock the insert left taken.
static inline const struct nat64state_value *
nat64s_written_entry(const struct nat64s_written *written) {
	return (const struct nat64state_value *)fwmap_get_value(
		written->layer, (uint32_t)written->idx
	);
}

static inline void
nat64s_written_unlock(struct nat64s_written *written) {
	rwlock_write_unlock(written->lock);
	written->lock = NULL;
}

// Whether the wan entry a client's packet would refresh is its session's.
static inline bool
nat64s_wan_entry_is_clients(void *identity, const void *stored) {
	return nat64s_entry_is_clients(
		(const struct nat64state_value *)stored,
		(const struct nat64s_session_identity *)identity
	);
}

// Open the wan entry of a session, or refresh the entry of the session
// that holds the tuple.
//
// Another session's first packet may take a tuple the probes found free
// before this packet writes. The entry holding the tuple is asked, under
// the head bucket's lock and before anything is written, whether the packet
// is its session's: another's is left as it is and the packet is dropped,
// as one that found no room. No lock is left taken on a drop.
static inline bool
nat64s_open_wan(
	fwtable_t *table,
	const struct nat64state_wan_key *key,
	const struct nat64state_value *refresh,
	const struct nat64s_write *write,
	struct nat64s_written *written,
	const struct nat64s_session_identity *identity
) {
	*written = (struct nat64s_written){0};
	written->idx = fwtable_insert_in_head_if(
		table,
		write->worker_idx,
		write->now,
		refresh->last_ttl,
		key,
		refresh,
		&written->lock,
		&written->layer,
		nat64s_wan_entry_is_clients,
		(void *)identity
	);
	if (written->idx < 0) {
		nat64s_insert_unlock(written->lock);
		return false;
	}
	return true;
}

// Whether a lan entry lacks what its session holds, as a remote's packet
// read it in the wan entry.
//
// A lan write that found no room leaves the entry gone or short of what the
// wan entry holds. The remote's next packet brings its refresh alone, and
// the entry is left short of all that the packet does not carry itself:
// the answer, a closed half, the flags sent before. Only an entry of the
// snapshot's connection is judged: a restart committing since the packet
// read the wan entry leaves the snapshot speaking for the connection
// before, whose latches and timeout are not the entry's.
static inline bool
nat64s_lan_entry_behind(
	const struct nat64state_value *lan,
	const struct nat64state_value *session
) {
	if (lan->created_at != session->created_at) {
		return false;
	}
	return (session->tcp_established && !lan->tcp_established) ||
	       (session->lan_closed && !lan->lan_closed) ||
	       (session->wan_closed && !lan->wan_closed) ||
	       ((session->lan_flags & ~lan->lan_flags) != 0) ||
	       ((session->wan_flags & ~lan->wan_flags) != 0);
}

// Join the latches and the flags of the session to an entry or a refresh.
static inline void
nat64s_take_session(
	struct nat64state_value *value, const struct nat64state_value *session
) {
	value->tcp_established =
		value->tcp_established || session->tcp_established;
	value->lan_closed = value->lan_closed || session->lan_closed;
	value->wan_closed = value->wan_closed || session->wan_closed;
	value->lan_flags |= session->lan_flags;
	value->wan_flags |= session->wan_flags;
}

// Ask for the refresh's timeout again from the entry as it stands, and
// insert once more where that differs or the lan entry is behind its session.
//
// A packet of the session may commit between a refresh's read and its
// insert, and the entry written may hold latches the one read lacks; the
// deadline of the slot is to follow the session as it stands then. The
// lock the insert left taken is released, and the second insert is the
// last: a read-back after it would again find a packet committing in
// between. A lan entry behind the session given is brought up to it by
// that insert, and timed as that insert leaves it.
static inline bool
nat64s_settle_refresh(
	fwtable_t *table,
	const void *key,
	const struct nat64state_value *refresh,
	const struct nat64s_write *write,
	struct nat64s_written *written,
	const struct nat64state_value *session
) {
	const struct nat64state_value *stored = nat64s_written_entry(written);
	// The refresh as the second insert carries it.
	struct nat64state_value again = *refresh;
	// The entry as the second insert leaves it.
	struct nat64state_value caught_up;
	uint64_t ttl = refresh->last_ttl;
	bool behind = false;
	if (stored != NULL) {
		behind = session != NULL &&
			 nat64s_lan_entry_behind(stored, session);
		if (behind) {
			caught_up = *stored;
			nat64s_take_session(&caught_up, session);
			nat64s_take_session(&again, session);
			stored = &caught_up;
		}
		// Timed by the session as the inserts leave it.
		ttl = nat64state_refresh_ttl(
			write->proto,
			stored,
			refresh,
			write->now,
			nat64state_entry_ttl(
				write->proto,
				stored->tcp_established,
				stored->lan_closed,
				stored->wan_closed,
				stored->reset,
				write->timeouts
			)
		);
	}
	nat64s_written_unlock(written);
	if (!behind && ttl == refresh->last_ttl) {
		return true;
	}
	again.last_ttl = ttl;
	rwlock_t *lock = NULL;
	int64_t idx = fwtable_insert_in_head(
		table,
		write->worker_idx,
		write->now,
		ttl,
		key,
		&again,
		&lock,
		NULL
	);
	nat64s_insert_unlock(lock);
	return idx >= 0;
}

// Shorten the life of a wan entry whose lan entry was not written behind it, to
// the moment a retransmission of the client may still complete the pair.
//
// The packet this entry records was dropped, so no remote is to reach the
// client through it; only the pair a retransmission may yet complete is
// awaited.
static inline void
nat64s_retire_unpaired_wan(
	struct nat64s_prepared *prepared,
	const struct nat64s_write *write,
	const struct nat64state_wan_key *wan_key,
	const struct nat64state_value *wan_refresh
) {
	struct nat64state_value unpaired = *wan_refresh;
	unpaired.last_ttl = NAT64S_UNPAIRED_TTL_NS;
	rwlock_t *lock = NULL;
	fwtable_insert_in_head(
		prepared->wan.table,
		write->worker_idx,
		write->now,
		NAT64S_UNPAIRED_TTL_NS,
		wan_key,
		&unpaired,
		&lock,
		NULL
	);
	nat64s_insert_unlock(lock);
}

// What the wan side is told of where a packet comes from.
//
// A packet off the IPv4 interface brings nothing. One through the hairpin
// brings its origin: the client that sent a datagram, by address and port,
// or an error, which names no client: its origin is the unspecified address,
// which none has, and counts as hairpinned all the same.
struct nat64s_sender {
	const uint8_t *src6;
	uint16_t port;
};

static const uint8_t nat64s_unspecified[16] = {0};

// The origin of a hairpinned error.
static const struct nat64s_sender nat64s_error_sender = {
	.src6 = nat64s_unspecified
};

// The lan side of an ICMPv6 error: the session of the packet it quotes, and
// the translation under that session's public address.
//
// An error arriving from the lan side was sent to the remote, so the packet
// it quotes is one the remote sent towards the client, as the client
// received it; the quote is rewritten to the public tuple the remote sent
// to. Whoever sends the error, the client or a router on the way to it,
// it leaves under the public address: the sender's own maps to no IPv4 one.
// An error creates and refreshes nothing: one about a flow no session holds
// is dropped, not resurrected.
static int
nat64s_handle_v6_error(
	struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	uint64_t now,
	struct packet *packet
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	size_t quote_off =
		packet->transport_header.offset + sizeof(struct rte_icmp_hdr);
	struct rte_ipv6_hdr *outer = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);
	// An error is addressed to the sender of the packet it quotes: the
	// remote, under one of the configured prefixes.
	if (nat64s_dst_prefix(config, outer->dst_addr.a) == NULL) {
		nat64s_stats_bump(prepared, NAT64S_NO_PREFIX);
		return -1;
	}
	if (!nat64s_packet_fits(
		    packet, quote_off, sizeof(struct rte_ipv6_hdr)
	    )) {
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	struct rte_ipv6_hdr *quoted =
		rte_pktmbuf_mtod_offset(mbuf, struct rte_ipv6_hdr *, quote_off);
	if (memcmp(outer->dst_addr.a, quoted->src_addr.a, 16) != 0) {
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	// The quoted ports are read straight behind the fixed header, where
	// an extension header would lie instead.
	uint16_t next = quoted->proto;
	if (next != IPPROTO_TCP && next != IPPROTO_UDP &&
	    next != IPPROTO_ICMPV6) {
		nat64s_stats_bump(prepared, NAT64S_ICMP_UNSUPPORTED);
		return -1;
	}
	uint16_t proto = nat64s_session_proto(next);
	size_t transport_off = quote_off + sizeof(*quoted);
	uint16_t sport = 0;
	uint16_t dport = 0;
	if (!nat64s_embedded_ports(
		    packet, transport_off, proto, &sport, &dport
	    )) {
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	if (nat64s_is_icmp(proto) &&
	    !nat64s_quoted_icmp_is_echo(packet, transport_off, next)) {
		nat64s_stats_bump(prepared, NAT64S_ICMP_UNSUPPORTED);
		return -1;
	}

	// The quoted packet is the remote's answer to a flow of the client's:
	// its lan key is that flow, which runs the other way.
	struct nat64state_lan_key key = {
		.hdr = {.proto = proto, .src_port = dport, .dst_port = sport},
	};
	rte_memcpy(key.src_addr, quoted->dst_addr.a, sizeof(key.src_addr));
	rte_memcpy(key.dst_addr, quoted->src_addr.a, sizeof(key.dst_addr));

	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	if (fwtable_lookup(
		    prepared->lan.table, now, &key, &found, &lock, &from_stale
	    ) < 0) {
		nat64s_stats_bump(prepared, NAT64S_WAN_STATE_MISS);
		return -1;
	}
	struct nat64state_value session_entry =
		*(const struct nat64state_value *)found;
	nat64s_lookup_unlock(lock);
	if (!nat64s_session_served(
		    config, session_entry.ip4, session_entry.prefix
	    )) {
		nat64s_stats_bump(prepared, NAT64S_SESSION_GONE);
		return -1;
	}

	// The quote shows the tuple the remote sent to: the allocated port,
	// its checksum repaired for it.
	//
	// The translation addresses the quote to the session's public address.
	nat64s_patch_quoted_port(
		packet,
		transport_off,
		proto,
		NAT64S_PORT_DEST,
		session_entry.port
	);

	if (nat64s_translate_error_to_v4(
		    config, prepared, packet, session_entry.ip4
	    ) != 0) {
		return -1;
	}
	nat64s_stats_bump(prepared, NAT64S_TRANSLATED_V6_TO_V4);
	return 0;
}

// The wan side of an ICMPv4 error: the session of the outbound packet it
// quotes, and the translation back to that session's client.
//
// An error arriving from the wan side was sent to the session's public
// address, so the packet it quotes is the client's own, outbound one, with
// its source port the allocated one. The quote is rewritten to the port the
// client knows its flow by, and the error translates to the client, from
// its sender under the session's prefix. An error creates and refreshes
// nothing.
static int
nat64s_handle_v4_error(
	struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	uint64_t now,
	struct packet *packet,
	bool hairpinned
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	size_t quote_off =
		packet->transport_header.offset + sizeof(struct rte_icmp_hdr);
	if (!nat64s_packet_fits(
		    packet, quote_off, sizeof(struct rte_ipv4_hdr)
	    )) {
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	struct rte_ipv4_hdr *quoted =
		rte_pktmbuf_mtod_offset(mbuf, struct rte_ipv4_hdr *, quote_off);
	struct rte_ipv4_hdr *outer = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, packet->network_header.offset
	);
	// An error is addressed to the sender of the packet it quotes, the
	// session's public address.
	if (outer->dst_addr != quoted->src_addr) {
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	size_t header_len = (quoted->version_ihl & RTE_IPV4_HDR_IHL_MASK) *
			    RTE_IPV4_IHL_MULTIPLIER;
	// A quote declaring a header shorter than the least one is malformed.
	//
	// One with options or one of a fragment is none of a session's: the
	// translation writes every header a session sends without options, and
	// the lan side drops every fragment.
	if (header_len < sizeof(struct rte_ipv4_hdr)) {
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	if (header_len > sizeof(struct rte_ipv4_hdr)) {
		nat64s_stats_bump(prepared, NAT64S_ICMP_UNSUPPORTED);
		return -1;
	}
	// A quote declaring less than its own header holds no packet.
	if (rte_be_to_cpu_16(quoted->total_length) < header_len) {
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	if (quoted->fragment_offset &
	    rte_cpu_to_be_16(RTE_IPV4_HDR_OFFSET_MASK | RTE_IPV4_HDR_MF_FLAG)) {
		nat64s_stats_bump(prepared, NAT64S_ICMP_UNSUPPORTED);
		return -1;
	}
	uint16_t next = quoted->next_proto_id;
	if (next != IPPROTO_TCP && next != IPPROTO_UDP &&
	    next != IPPROTO_ICMP) {
		nat64s_stats_bump(prepared, NAT64S_ICMP_UNSUPPORTED);
		return -1;
	}
	uint16_t proto = nat64s_session_proto(next);
	size_t transport_off = quote_off + header_len;
	uint16_t sport = 0;
	uint16_t dport = 0;
	if (!nat64s_embedded_ports(
		    packet, transport_off, proto, &sport, &dport
	    )) {
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	if (nat64s_is_icmp(proto) &&
	    !nat64s_quoted_icmp_is_echo(packet, transport_off, next)) {
		nat64s_stats_bump(prepared, NAT64S_ICMP_UNSUPPORTED);
		return -1;
	}
	// The addresses of the pool are the module's own: an error off the
	// IPv4 interface comes from none of them.
	//
	// Nor does it quote a hairpin flow, which is addressed to one. The
	// hairpin alone brings such an error.
	if (!hairpinned && (nat64s_pool_has(config, outer->src_addr) ||
			    nat64s_pool_has(config, quoted->dst_addr))) {
		nat64s_stats_bump(prepared, NAT64S_WAN_STATE_MISS);
		return -1;
	}

	struct nat64state_wan_key key = {
		.hdr = {.proto = proto, .src_port = sport, .dst_port = dport},
		.local_addr = quoted->src_addr,
		.remote_addr = quoted->dst_addr,
	};

	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	if (fwtable_lookup(
		    prepared->wan.table, now, &key, &found, &lock, &from_stale
	    ) < 0) {
		nat64s_stats_bump(prepared, NAT64S_WAN_STATE_MISS);
		return -1;
	}
	struct nat64state_value session_entry =
		*(const struct nat64state_value *)found;
	nat64s_lookup_unlock(lock);
	if (!nat64s_session_served(
		    config, key.local_addr, session_entry.prefix
	    )) {
		nat64s_stats_bump(prepared, NAT64S_SESSION_GONE);
		return -1;
	}

	// The error's own source is held to what the remote of an outbound
	// packet is.
	//
	// The translation embeds it under the session's prefix as the source
	// the client sees: no router sends an error from an address it
	// forwards no packet under, and the well-known prefix stands for global
	// addresses alone.
	uint8_t source6[16] = {0};
	rte_memcpy(source6, session_entry.prefix, NAT64S_PREFIX_LEN);
	rte_memcpy(
		source6 + NAT64S_PREFIX_LEN, &outer->src_addr, sizeof(uint32_t)
	);
	if (nat64s_wkp_hides_non_global(source6) ||
	    !nat64s_v4_forwardable(outer->src_addr)) {
		nat64s_stats_bump(prepared, NAT64S_NON_GLOBAL);
		return -1;
	}

	nat64s_patch_quoted_port(
		packet,
		transport_off,
		proto,
		NAT64S_PORT_SOURCE,
		session_entry.cli_port
	);
	if (nat64s_translate_error_to_v6(
		    config,
		    prepared,
		    packet,
		    session_entry.prefix,
		    session_entry.src6
	    ) != 0) {
		return -1;
	}
	nat64s_stats_bump(prepared, NAT64S_TRANSLATED_V4_TO_V6);
	return 0;
}

static int
nat64s_handle_v4(
	struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	uint16_t worker_idx,
	uint64_t now,
	struct packet *packet,
	const struct nat64s_sender *sender
);

// Hairpin a packet the lan side translated when its destination is one of
// the pool's addresses (RFC 6146 3.8).
//
// Its outgoing tuple becomes an incoming one: the wan side processes it as
// any packet it receives, which translates it back to the client the
// address stands for. The rule of that side holds: the client must have a
// session towards the sender's external tuple, and nothing is created on a
// packet's behalf. A packet that side refuses is dropped, its refusal
// counted there and the hairpin counted as missed.
static int
nat64s_hairpin(
	struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	uint16_t worker_idx,
	uint64_t now,
	struct packet *packet,
	const struct nat64s_sender *sender
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, packet->network_header.offset
	);
	if (!nat64s_pool_has(config, ipv4->dst_addr)) {
		return 0;
	}
	if (nat64s_handle_v4(
		    config, prepared, worker_idx, now, packet, sender
	    )) {
		nat64s_stats_bump(prepared, NAT64S_HAIRPIN_MISSED);
		return -1;
	}
	nat64s_stats_bump(prepared, NAT64S_HAIRPINNED);
	return 0;
}

// The lan side: translate an IPv6 flow to IPv4, creating or refreshing
// its session in both tables; an ICMP error only takes its quote's session.
//
// A new session picks its public address from the pool by a hash of the
// client endpoint, and its port inside the configured window; an existing
// one keeps its allocation. The wan entry goes first, as the lan entry
// records the port the session settles on, and a wan entry left without a
// lan entry behind it is retired at once. A packet addressed to one of the
// pool's addresses is hairpinned: translated like any other, it is then
// handed to the wan side as if it had arrived there.
static int
nat64s_handle_v6(
	struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	uint16_t worker_idx,
	uint64_t now,
	struct packet *packet
) {
	if (prepared->lan.table == NULL || prepared->wan.table == NULL) {
		nat64s_stats_bump(prepared, NAT64S_NO_STATE_LINK);
		return -1;
	}

	// An atomic fragment raises no flag of the parser and reaches this far:
	// it is refused as every fragment is.
	if (nat64s_has_fragment_header(packet)) {
		nat64s_stats_bump(prepared, NAT64S_FRAGMENTED);
		return -1;
	}

	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	struct rte_ipv6_hdr *ipv6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);

	// A source inside a configured prefix loops: translated again, the
	// packet would loop once more (RFC 6146 3.5).
	if (nat64s_dst_prefix(config, ipv6->src_addr.a) != NULL) {
		nat64s_stats_bump(prepared, NAT64S_HAIRPIN_LOOP);
		return -1;
	}
	// A source or destination no router forwards is refused before it can
	// take a session, whatever prefixes the configuration carries.
	//
	// So is a source standing for a non-global address under the well-known
	// prefix.
	if (!nat64s_addr_forwardable(ipv6->src_addr.a) ||
	    nat64s_wkp_hides_non_global(ipv6->src_addr.a) ||
	    !nat64s_addr_forwardable(ipv6->dst_addr.a)) {
		nat64s_stats_bump(prepared, NAT64S_NON_GLOBAL);
		return -1;
	}

	if (nat64s_is_icmp_error(packet)) {
		if (nat64s_handle_v6_error(config, prepared, now, packet)) {
			return -1;
		}
		// An error about a packet a peer sent through the hairpin is
		// hairpinned too, to that peer.
		return nat64s_hairpin(
			config,
			prepared,
			worker_idx,
			now,
			packet,
			&nat64s_error_sender
		);
	}

	uint16_t proto = 0;
	uint16_t sport = 0;
	uint16_t dport = 0;
	if (nat64s_transport_of(packet, &proto, &sport, &dport)) {
		LOG_DBG(NAT64,
			"nat64s: transport header not whole in the first "
			"segment\n");
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	// Of the ICMP messages that are no error only an echo of the packet's
	// family passes: every other one is dropped and counted here.
	if (packet->transport_header.type == IPPROTO_ICMP ||
	    (packet->transport_header.type == IPPROTO_ICMPV6 &&
	     !nat64s_is_icmp_echo(packet))) {
		nat64s_stats_bump(prepared, NAT64S_ICMP_UNSUPPORTED);
		return -1;
	}

	uint16_t session_proto = nat64s_session_proto(proto);

	struct nat64state_lan_key key = {
		.hdr = {.proto = session_proto,
			.src_port = sport,
			.dst_port = dport},
	};
	rte_memcpy(key.src_addr, ipv6->src_addr.a, 16);
	rte_memcpy(key.dst_addr, ipv6->dst_addr.a, 16);

	const uint8_t *dst_prefix = nat64s_dst_prefix(config, ipv6->dst_addr.a);
	if (dst_prefix == NULL) {
		// The destination embeds under no configured prefix: nothing
		// to translate.
		nat64s_stats_bump(prepared, NAT64S_NO_PREFIX);
		return -1;
	}
	uint32_t remote_addr = 0;
	rte_memcpy(&remote_addr, &ipv6->dst_addr.a[12], sizeof(remote_addr));
	if (nat64s_wkp_hides_non_global(ipv6->dst_addr.a) ||
	    !nat64s_v4_forwardable(remote_addr)) {
		nat64s_stats_bump(prepared, NAT64S_NON_GLOBAL);
		return -1;
	}

	struct nat64s_segment segment = nat64s_segment_of(packet, proto);

	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	bool created = fwtable_lookup(
			       prepared->lan.table,
			       now,
			       &key,
			       &found,
			       &lock,
			       &from_stale
		       ) < 0;
	// The entry is copied under the lookup's lock and read from the copy.
	//
	// A packet of another worker may rewrite the entry meanwhile, and its
	// latches are asked about more than once below.
	struct nat64state_value stored_entry;
	if (!created) {
		stored_entry = *(const struct nat64state_value *)found;
	}
	nat64s_lookup_unlock(lock);
	const struct nat64state_value *stored = created ? NULL : &stored_entry;

	// The allocation of the session: the one its entry holds, or a fresh
	// one for a session this packet opens.
	//
	// The identity of an entry is that of its own side alone, and stays so
	// on every refresh.
	struct nat64state_value refresh =
		nat64s_client_refresh(stored, &segment, now);
	if (!created) {
		refresh.ip4 = stored->ip4;
		refresh.port = stored->port;
		rte_memcpy(refresh.prefix, stored->prefix, NAT64S_PREFIX_LEN);
		if (!nat64s_session_served(
			    config, refresh.ip4, refresh.prefix
		    )) {
			nat64s_stats_bump(prepared, NAT64S_SESSION_GONE);
			return -1;
		}
	} else {
		// RFC 6146 3.5.2.2: a TCP session is created by a SYN alone,
		// so a spoofed sender cannot open one with bare data.
		if (proto == IPPROTO_TCP && !segment.syn) {
			nat64s_stats_bump(prepared, NAT64S_NOT_SYN);
			return -1;
		}
		if (config->pool.count == 0) {
			nat64s_stats_bump(prepared, NAT64S_POOL_EMPTY);
			return -1;
		}
		const uint32_t *pool = ADDR_OF(&config->pool.pool);
		struct nat64s_client_tuple client = {
			.proto = session_proto,
			.src_port = key.hdr.src_port,
		};
		rte_memcpy(
			client.src_addr,
			ipv6->src_addr.a,
			sizeof(client.src_addr)
		);
		refresh.ip4 =
			pool[nat64s_key_hash(&client, sizeof(client)) %
			     config->pool.count];
		refresh.port = nat64s_alloc_port(config, &client, sport);
		rte_memcpy(refresh.prefix, dst_prefix, NAT64S_PREFIX_LEN);
	}
	refresh.cli_port = sport;

	// The wan entry of the session.
	//
	// An echo is answered under the identifier it left with, so both ports
	// of its wan key are the allocated one.
	uint16_t remote_port = dport;
	if (nat64s_is_icmp(session_proto)) {
		remote_port = refresh.port;
	}
	struct nat64state_wan_key wan_key = {
		.hdr =
			{
				.proto = session_proto,
				.src_port = refresh.port,
				.dst_port = remote_port,
			},
		.local_addr = refresh.ip4,
		.remote_addr = remote_addr,
	};

	// The client's address is kept apart from the packet: the translation
	// rewrites the network header it was read from.
	uint8_t src6[16];
	rte_memcpy(src6, ipv6->src_addr.a, sizeof(src6));
	struct nat64s_session_identity identity = {
		.src6 = src6,
		.prefix = refresh.prefix,
		.cli_port = sport,
	};

	// The external tuple is unique per session: a port already taken
	// towards this remote is probed past before anything is recorded.
	//
	// Another flow takes it through the same in-window source port or a
	// hash collision. A flow that finds every probed port taken gives up: a
	// shared tuple would hand its return traffic to another client.
	struct nat64s_kept_wan kept = {0};
	if (created && !nat64s_probe_wan_port(
			       prepared,
			       config,
			       now,
			       &wan_key,
			       &refresh.port,
			       &identity,
			       &kept
		       )) {
		nat64s_stats_bump(prepared, NAT64S_INSERT_FAILED);
		return -1;
	}

	// The lan entry is gone while the session's wan entry lives on.
	//
	// As after a lan insert that found no room. The refresh is then built
	// from the session the wan entry holds, as it would have been from the
	// lan entry.
	if (kept.kept) {
		stored = &kept.entry;
		refresh = nat64s_client_refresh(stored, &segment, now);
		refresh.ip4 = wan_key.local_addr;
		refresh.port = wan_key.hdr.src_port;
		refresh.cli_port = stored->cli_port;
		rte_memcpy(refresh.prefix, stored->prefix, NAT64S_PREFIX_LEN);
	}

	struct nat64s_write write = {
		.worker_idx = worker_idx,
		.now = now,
		.proto = session_proto,
		.timeouts = &config->timeouts,
		.full_ttl = nat64s_client_full_ttl(
			config, stored, &refresh, session_proto
		),
	};

	// Both entries are refreshed on every packet: the client's next packet
	// reads the lan entry alone, return traffic the wan entry alone.
	struct nat64state_value wan_refresh = refresh;
	wan_refresh.ip4 = 0;
	wan_refresh.port = 0;
	rte_memcpy(wan_refresh.src6, src6, sizeof(wan_refresh.src6));
	// The wan entry is asked about the session as this packet read it;
	// the read-back below asks about the wan entry itself.
	wan_refresh.last_ttl = nat64state_refresh_ttl(
		session_proto, stored, &wan_refresh, now, write.full_ttl
	);

	// The packet translates before anything is recorded, under the port
	// the session is to store.
	//
	// The translation refuses some packets itself, a routing header of the
	// deprecated type 0 or a header chain it rejects, and such a packet
	// must not take session slots: a slot taken for a packet that never
	// leaves stays taken until its timeout runs out.
	if (refresh.port != sport) {
		nat64s_rewrite_port(packet, NAT64S_PORT_SOURCE, refresh.port);
	}
	if (nat64s_translate_to_v4(config, prepared, packet, refresh.ip4) !=
	    0) {
		return -1;
	}

	// Two first packets can race onto a tuple both found free: the loser
	// publishes no lan entry of its own.
	//
	// Between two client endpoints that entry would send the second
	// client's packets under the first one's external tuple, and between
	// two prefixes of one endpoint its replies would return under the
	// winner's prefix, to a flow that never opened.
	struct nat64s_written written;
	if (!nat64s_open_wan(
		    prepared->wan.table,
		    &wan_key,
		    &wan_refresh,
		    &write,
		    &written,
		    &identity
	    )) {
		nat64s_stats_bump(prepared, NAT64S_INSERT_FAILED);
		return -1;
	}
	bool paired = nat64s_settle_refresh(
		prepared->wan.table,
		&wan_key,
		&wan_refresh,
		&write,
		&written,
		NULL
	);

	refresh.last_ttl = nat64state_refresh_ttl(
		session_proto, stored, &refresh, now, write.full_ttl
	);
	// A recovered session is seeded into its empty lan slot as the wan
	// entry held it, for the refresh to merge into.
	//
	// A first write of a SYN's refresh alone would date the connection at
	// this packet, and the remote's refreshes, dated at the connection
	// the wan entry holds, would pass the lan entry by as another
	// connection's. The seed takes the identity of the lan side alone.
	bool lan_written = paired;
	if (lan_written && kept.kept) {
		struct nat64state_value seed = kept.entry;
		seed.ip4 = refresh.ip4;
		seed.port = refresh.port;
		memset(seed.src6, 0, sizeof(seed.src6));
		seed.reopening = false;
		seed.last_ttl = refresh.last_ttl;
		lan_written = nat64s_put_refresh(
			prepared->lan.table, &key, &seed, &write, &written
		);
		if (lan_written) {
			nat64s_written_unlock(&written);
		}
	}
	lan_written =
		lan_written &&
		nat64s_put_refresh(
			prepared->lan.table, &key, &refresh, &write, &written
		) &&
		nat64s_settle_refresh(
			prepared->lan.table,
			&key,
			&refresh,
			&write,
			&written,
			NULL
		);
	if (!lan_written) {
		if (paired) {
			nat64s_retire_unpaired_wan(
				prepared, &write, &wan_key, &wan_refresh
			);
		}
		nat64s_stats_bump(prepared, NAT64S_INSERT_FAILED);
		return -1;
	}

	// Both entries stand behind the packet already translated.
	nat64s_stats_bump(prepared, NAT64S_TRANSLATED_V6_TO_V4);

	const struct nat64s_sender sender = {.src6 = src6, .port = sport};
	return nat64s_hairpin(
		config, prepared, worker_idx, now, packet, &sender
	);
}

// The wan side: return traffic and hairpinned traffic find their client
// through the wan table, refresh the session and translate back.
//
// A miss is an attack on the pool, a reply whose session expired or, for a
// hairpin, a client without a session towards the sender: dropped all the
// same, and nothing is created from this side. The lan entry is refreshed
// too, since it is what the client's next packet looks up. A hairpinned
// packet names the client it came from: its own segment coming back
// establishes nothing. An ICMP error only takes its quote's session.
static int
nat64s_handle_v4(
	struct nat64s_module_config *config,
	struct nat64s_prepared *prepared,
	uint16_t worker_idx,
	uint64_t now,
	struct packet *packet,
	const struct nat64s_sender *sender
) {
	if (prepared->lan.table == NULL || prepared->wan.table == NULL) {
		nat64s_stats_bump(prepared, NAT64S_NO_STATE_LINK);
		return -1;
	}

	if (nat64s_is_icmp_error(packet)) {
		return nat64s_handle_v4_error(
			config, prepared, now, packet, sender != NULL
		);
	}

	uint16_t proto = 0;
	uint16_t sport = 0;
	uint16_t dport = 0;
	if (nat64s_transport_of(packet, &proto, &sport, &dport)) {
		LOG_DBG(NAT64,
			"nat64s: transport header not whole in the first "
			"segment\n");
		nat64s_stats_bump(prepared, NAT64S_MALFORMED);
		return -1;
	}
	// Of the ICMP messages that are no error only an echo of the packet's
	// family passes: every other one is dropped and counted here.
	if (packet->transport_header.type == IPPROTO_ICMPV6 ||
	    (packet->transport_header.type == IPPROTO_ICMP &&
	     !nat64s_is_icmp_echo(packet))) {
		nat64s_stats_bump(prepared, NAT64S_ICMP_UNSUPPORTED);
		return -1;
	}

	uint16_t session_proto = nat64s_session_proto(proto);

	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	struct rte_ipv4_hdr *ipv4 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, packet->network_header.offset
	);

	// The addresses of the pool are the module's own: no packet off the
	// IPv4 interface carries one as its source. The hairpin alone does.
	if (sender == NULL && nat64s_pool_has(config, ipv4->src_addr)) {
		nat64s_stats_bump(prepared, NAT64S_WAN_STATE_MISS);
		return -1;
	}

	struct nat64state_wan_key key = {
		.hdr = {.proto = session_proto,
			.src_port = dport,
			.dst_port = sport},
		.local_addr = ipv4->dst_addr,
		.remote_addr = ipv4->src_addr,
	};

	void *found = NULL;
	rwlock_t *lock = NULL;
	bool from_stale = false;
	if (fwtable_lookup(
		    prepared->wan.table, now, &key, &found, &lock, &from_stale
	    ) < 0) {
		nat64s_stats_bump(prepared, NAT64S_WAN_STATE_MISS);
		return -1;
	}
	// The entry is copied under the lookup's lock and read from the copy.
	//
	// A packet of another worker may rewrite the entry meanwhile, and its
	// latches are asked about more than once below.
	struct nat64state_value session_entry =
		*(const struct nat64state_value *)found;
	const struct nat64state_value *session = &session_entry;
	uint8_t src6[16];
	uint8_t prefix[NAT64S_PREFIX_LEN];
	uint16_t cli_port = session->cli_port;
	// A hairpinned packet finding the session of the client that sent it is
	// that client's own segment coming back: its SYN establishes nothing.
	const bool senders_own = sender != NULL &&
				 session->cli_port == sender->port &&
				 memcmp(session->src6, sender->src6, 16) == 0;
	rte_memcpy(src6, session->src6, sizeof(src6));
	rte_memcpy(prefix, session->prefix, sizeof(prefix));
	nat64s_lookup_unlock(lock);

	if (!nat64s_session_served(config, key.local_addr, prefix)) {
		nat64s_stats_bump(prepared, NAT64S_SESSION_GONE);
		return -1;
	}

	// The remote's SYN answering the handshake establishes the session;
	// its FIN closes the remote's half, and its reset parks the session.
	struct nat64s_segment segment = nat64s_segment_of(packet, proto);
	const bool establishes = segment.syn && !senders_own;
	struct nat64state_value refresh =
		nat64s_remote_refresh(session, &segment, establishes, now);
	struct nat64s_write write = {
		.worker_idx = worker_idx,
		.now = now,
		.proto = session_proto,
		.timeouts = &config->timeouts,
		.full_ttl = nat64s_remote_full_ttl(
			config, session, &segment, establishes, session_proto
		),
	};

	// The packet translates before anything is refreshed, under the port
	// the client knows its flow by.
	//
	// The translation refuses some packets itself, one carrying a
	// source-route option or one whose options it cannot read, and such a
	// packet must not keep a session alive: a remote would else hold a
	// half-open mapping with packets that never reach the client.
	if (cli_port != dport) {
		nat64s_rewrite_port(packet, NAT64S_PORT_DEST, cli_port);
	}
	if (nat64s_translate_to_v6(config, prepared, packet, prefix, src6) !=
	    0) {
		return -1;
	}

	// The wan entry keeps the identity of its session.
	//
	// The merge holds it for an entry found; a slot another key took since
	// the lookup is written whole, and takes it from the refresh.
	struct nat64state_value wan_refresh = refresh;
	wan_refresh.cli_port = cli_port;
	rte_memcpy(wan_refresh.src6, src6, sizeof(wan_refresh.src6));
	rte_memcpy(wan_refresh.prefix, prefix, sizeof(wan_refresh.prefix));
	wan_refresh.last_ttl = nat64state_refresh_ttl(
		session_proto, session, &wan_refresh, now, write.full_ttl
	);
	struct nat64s_written written;
	if (!nat64s_put_refresh(
		    prepared->wan.table, &key, &wan_refresh, &write, &written
	    ) ||
	    !nat64s_settle_refresh(
		    prepared->wan.table,
		    &key,
		    &wan_refresh,
		    &write,
		    &written,
		    NULL
	    )) {
		nat64s_stats_bump(prepared, NAT64S_INSERT_FAILED);
		return -1;
	}

	// The key of the lan entry is the client's original flow, rebuilt from
	// what the session stores.
	//
	// An echo's original flow carried its own identifier as both ports.
	uint16_t lan_remote_port =
		nat64s_is_icmp(session_proto) ? cli_port : sport;
	struct nat64state_lan_key lan_key = {
		.hdr =
			{
				.proto = session_proto,
				.src_port = cli_port,
				.dst_port = lan_remote_port,
			},
	};
	rte_memcpy(lan_key.src_addr, src6, sizeof(lan_key.src_addr));
	rte_memcpy(lan_key.dst_addr, prefix, NAT64S_PREFIX_LEN);
	rte_memcpy(
		lan_key.dst_addr + NAT64S_PREFIX_LEN,
		&key.remote_addr,
		sizeof(uint32_t)
	);

	// A lan entry that already expired is recreated into an empty slot,
	// where no merge runs.
	//
	// The refresh so carries the external identity of the session: it is
	// part of the key this path matched.
	struct nat64state_value lan_refresh = refresh;
	lan_refresh.ip4 = key.local_addr;
	lan_refresh.port = key.hdr.src_port;
	lan_refresh.cli_port = cli_port;
	rte_memcpy(lan_refresh.prefix, prefix, sizeof(lan_refresh.prefix));
	// The lan entry is asked about the session as the wan entry read it.
	//
	// The read-back below asks about the lan entry itself, and brings it up
	// to that session where a lan write that found no room left it behind.
	lan_refresh.last_ttl = nat64state_refresh_ttl(
		session_proto, session, &lan_refresh, now, write.full_ttl
	);
	if (!nat64s_put_refresh(
		    prepared->lan.table,
		    &lan_key,
		    &lan_refresh,
		    &write,
		    &written
	    ) ||
	    !nat64s_settle_refresh(
		    prepared->lan.table,
		    &lan_key,
		    &lan_refresh,
		    &write,
		    &written,
		    session
	    )) {
		nat64s_stats_bump(prepared, NAT64S_INSERT_FAILED);
		return -1;
	}

	nat64s_stats_bump(prepared, NAT64S_TRANSLATED_V4_TO_V6);
	return 0;
}

static void
nat64s_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	struct nat64s_module_config *config = container_of(
		module_ectx->abs_cp_module,
		struct nat64s_module_config,
		cp_module
	);
	struct nat64s_prepared *prepared = module_ectx->abs_module_prepared;
	uint16_t worker_idx = (uint16_t)dp_worker->idx;
	uint64_t now = dp_worker->current_time;

	struct packet *packet;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		int result = -1;

		// Every fragment of a fragmented datagram is refused, the first
		// one included.
		//
		// The parts after the first carry no transport identity to key
		// a session on, and the translation carries a fragment's
		// checksum over, which a rewritten port would leave wrong.
		if ((packet->flags & (1 << PACKET_FLAG_FRAGMENTED)) != 0) {
			nat64s_stats_bump(prepared, NAT64S_FRAGMENTED);
			result = -1;
		} else if (packet->network_header.type ==
			   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			result = nat64s_handle_v4(
				config, prepared, worker_idx, now, packet, NULL
			);
		} else if (packet->network_header.type ==
			   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			result = nat64s_handle_v6(
				config, prepared, worker_idx, now, packet
			);
		}

		if (result) {
			packet_front_drop(packet_front, packet);
		} else {
			packet_front_output(packet_front, packet);
		}
	}
}

// Resolve the linked map into the context's table links, and the config's
// counters into the worker's own storage.
static int
nat64s_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct nat64s_module_config *config =
		container_of(cp_module, struct nat64s_module_config, cp_module);
	struct nat64s_prepared *prepared = module_ectx->abs_module_prepared;
	if (prepared == NULL) {
		return 0;
	}

	// The shared core increments its counter through the address it is
	// given, so none of the addresses may stay null.
	//
	// A counter the worker's storage does not carry counts into the
	// context's own slot, where it is lost.
	for (size_t slot = 0; slot < NAT64S_STAT_COUNT; ++slot) {
		prepared->stats[slot] = counter_get_address(
			config->counter_ids[slot],
			module_ectx->abs_counter_storage
		);
		if (prepared->stats[slot] == NULL) {
			prepared->stats[slot] = &prepared->unset;
		}
	}

	// The link index of a configuration that links no map lies past every
	// link, and resolves to none.
	const struct cp_object *map_object = NULL;
	struct module_object_link_ectx *link = object_link_get_address(
		module_ectx, config->map_object_link_idx
	);
	if (link != NULL) {
		map_object = link->abs_object_ectx->abs_cp_object;
	}

	uint64_t worker_idx = fwstate_stash_worker_idx(module_ectx);
	fwstate_map_nat64_object_link(
		map_object, worker_idx, &prepared->lan, &prepared->wan
	);
	return 0;
}

struct module *
new_module_nat64s(void) {
	struct nat64s_module *module =
		(struct nat64s_module *)malloc(sizeof(*module));

	if (module == NULL) {
		RTE_LOG(ERR, NAT64, "nat64s: failed to allocate module\n");
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so heap
	// garbage must not survive in the ones this constructor leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(
		module->module.name,
		sizeof(module->module.name),
		"%s",
		NAT64S_MODULE_NAME
	);
	module->module.handler = nat64s_handle_packets;
	module->module.commit_ectx_handler = nat64s_module_commit_ectx;
	module->module.prepared_size = sizeof(struct nat64s_prepared);

	return &module->module;
}
