#pragma once

#include <stdbool.h>
#include <stdint.h>

#include <netinet/in.h>

#include "types.h"

/**
 * @file nat64state.h
 * @brief Session keys and values of the stateful NAT64 map objects
 * (nat64state_lan_map, nat64state_wan_map).
 *
 * The lan table is keyed by the original IPv6 flow and answers "which pool
 * identity does this client flow translate to". The wan table is keyed by
 * the translated IPv4 flow and answers "which IPv6 client does this return
 * packet belong to". Both live in fwstate map objects and expire through
 * the same layer-sweep machinery as firewall state.
 *
 * A map object holds the tables of exactly one module instance: two
 * instances never share one, so the keys need no instance discriminator.
 * The wan key already carries the instance's pool address besides.
 */

/**
 * @brief Key of a lan-table (IPv6) session entry
 *
 * The transport fields are host-order and shared with the fw_state_key_hdr
 * layout so the same 5-tuple helpers apply. Addresses are network-order
 * bytes.
 */
struct nat64state_lan_key {
	struct fw_state_key_hdr hdr; /**< proto, source port, destination port
					 as seen on the IPv6 side */
	uint8_t src_addr[16];	     /**< IPv6 client address */
	uint8_t dst_addr[16];	     /**< IPv6 destination (prefix + IPv4) */
};

/**
 * @brief Key of a wan-table (IPv4) session entry
 *
 * hdr.src_port is the allocated local (pool) port and hdr.dst_port the
 * remote port, matching the translated packet's tuple.
 */
struct nat64state_wan_key {
	struct fw_state_key_hdr hdr; /**< proto, local port, remote port */
	uint32_t local_addr;	     /**< pool IPv4 address (network order) */
	uint32_t remote_addr;	     /**< remote IPv4 address (network order) */
};

/**
 * @brief The session timeouts of a stateful NAT64 instance
 *
 * Four knobs in seconds, one per lifetime RFC 6146 gives a session: a
 * UDP session's (3.5.1), an ICMP query session's (3.5.3), and the two of
 * a TCP session (3.5.2.2) — the transitory one it ages on until the
 * remote answers it, and again once both ends have closed it or a reset
 * has parked it, and the established one once the remote has answered.
 * Zero selects each knob's default.
 *
 * The minimum the RFC states for a lifetime is a constant here as well;
 * the request boundary holds the same number, and a test keeps the two
 * equal.
 */
struct nat64state_timeouts {
	uint16_t udp_timeout;
	uint16_t icmp_timeout;
	uint16_t tcp_transitory;
	uint16_t tcp_established;
};

// RFC 6146 3.5.1 and 4: five minutes by default, and never less than two.
#define NAT64STATE_UDP_DEFAULT 300
#define NAT64STATE_UDP_MIN 120
// RFC 6146 3.5.3 and 4: a minute, with no minimum stated.
#define NAT64STATE_ICMP_DEFAULT 60
// RFC 6146 3.5.2.2 and 4: a TCP session lives four minutes in every state
// but the established one, and never less; in that one it lives two hours
// at least. The default is that two-hour timer followed by the transitory
// one, the two the RFC adds up to what an idle established connection
// gets.
#define NAT64STATE_TCP_TRANSITORY_DEFAULT 240
#define NAT64STATE_TCP_TRANSITORY_MIN 240
#define NAT64STATE_TCP_ESTABLISHED_DEFAULT 7440
#define NAT64STATE_TCP_ESTABLISHED_MIN 7200
// The largest timeout the uint16_t knob can represent; the config
// boundary refuses larger values instead of silently narrowing them.
#define NAT64STATE_TIMEOUT_MAX 65535

_Static_assert(
	NAT64STATE_TIMEOUT_MAX <= UINT16_MAX,
	"the timeout cap must stay representable in the uint16_t knob"
);

/**
 * @brief Value of a session entry in either table
 *
 * A lan entry carries the pool allocation (ip4 + port) chosen at flow
 * creation; a wan entry carries the original IPv6 source (src6) a return
 * packet translates back to, under the NAT64 prefix (prefix) the
 * outbound packet actually used — with several prefixes configured, each
 * session returns under the one it left with. The fields of the other
 * side stay zeroed.
 */
struct nat64state_value {
	/** Timestamp when the session was created */
	uint64_t created_at;
	/** Timestamp of the last refresh retained in the map */
	uint64_t updated_at;
	/** TTL (ns) of the last refresh; expiry is updated_at + last_ttl */
	uint64_t last_ttl : 48;
	uint64_t _pad0 : 16;
	/** Whether the TCP session is established: once set, stays set.
	 * The module sets it when the remote's SYN answers the session (RFC
	 * 6146 3.5.2.2), and on no other packet. An established session
	 * ages on the established timeout for as long as fewer than both
	 * ends have closed it and no reset has parked it. */
	bool tcp_established;
	/** Whether each end has closed its half of the TCP session: the
	 * client's on the lan side, the remote's on the wan side, each set
	 * by a FIN from that end. The session ages on the transitory
	 * timeout once both are set; until then a half-closed session keeps
	 * the lifetime it had, since the open half may still carry data
	 * (RFC 6146 3.5.2.2). */
	bool lan_closed;
	bool wan_closed;
	/** Whether a reset parks the session on the transitory timeout (RFC
	 * 6146 3.5.2.2). It is the one state that does not latch: the next
	 * segment that is not a reset ends the parking, as a peer that keeps
	 * sending has not taken the reset. */
	bool reset;
	/** Carried by the refresh of a segment that opens a new connection
	 * on the session's tuple, a SYN from the client. The merge then
	 * drops the closing state it stored: the connection before is over,
	 * and the session ages as the new one runs. */
	bool reopening;
	/** Pool IPv4 address (network order) of the lan-side allocation */
	uint32_t ip4;
	/** Pool port (host order) of the lan-side allocation */
	uint16_t port;
	/** Original client source port (host order) the wan-side reverse
	 * mapping restores on return traffic */
	uint16_t cli_port;
	/** Original IPv6 client address of the wan-side reverse mapping */
	uint8_t src6[16];
	/** The NAT64 prefix (12 bytes) the outbound packet used */
	uint8_t prefix[12];
};

/**
 * @brief The lifetimes a session of a stateful NAT64 instance ages on
 *
 * A UDP session and an ICMP query session each have a lifetime of their
 * own. A TCP session ages as established while the remote has answered
 * it, fewer than both ends have closed it and no reset has parked it
 * (RFC 6146 3.5.2.2); every other TCP session is transitory, one the
 * remote has not answered and one both ends have closed included.
 */
enum nat64state_lifetime {
	NAT64STATE_LIFETIME_UDP,
	NAT64STATE_LIFETIME_ICMP,
	NAT64STATE_LIFETIME_TRANSITORY,
	NAT64STATE_LIFETIME_ESTABLISHED,
};

/**
 * @brief The lifetime one session ages on
 *
 * @param proto IP protocol number of the session, ICMP standing for both
 *   ICMP families
 * @param tcp_established whether the remote has answered the TCP session
 * @param both_closed whether both ends have closed the TCP session
 * @param reset whether a reset parks the session
 *
 * @return the lifetime the session ages on
 */
static inline enum nat64state_lifetime
nat64state_lifetime(
	uint16_t proto, bool tcp_established, bool both_closed, bool reset
) {
	if (proto == IPPROTO_TCP) {
		if (tcp_established && !both_closed && !reset) {
			return NAT64STATE_LIFETIME_ESTABLISHED;
		}
		return NAT64STATE_LIFETIME_TRANSITORY;
	}
	return proto == IPPROTO_UDP ? NAT64STATE_LIFETIME_UDP
				    : NAT64STATE_LIFETIME_ICMP;
}

/**
 * @brief One timeout knob resolved: its value, or its default when unset
 *
 * @param value the knob as configured
 * @param fallback the knob's default
 *
 * @return the timeout in seconds
 */
static inline uint16_t
nat64state_timeout(uint16_t value, uint16_t fallback) {
	return value ? value : fallback;
}

/**
 * @brief The session TTL of a stateful NAT64 instance: the knob of the
 * lifetime the session ages on, resolved
 *
 * A zero knob selects its default rather than an already-expired session.
 *
 * @param proto IP protocol number of the session
 * @param tcp_established whether the remote has answered the TCP session
 * @param both_closed whether both ends have closed the TCP session
 * @param reset whether a reset parks the session
 * @param timeouts the timeout knobs
 *
 * @return TTL in nanoseconds
 */
static inline uint64_t
nat64state_entry_ttl(
	uint16_t proto,
	bool tcp_established,
	bool both_closed,
	bool reset,
	const struct nat64state_timeouts *t
) {
	uint16_t seconds;
	switch (nat64state_lifetime(proto, tcp_established, both_closed, reset)
	) {
	case NAT64STATE_LIFETIME_UDP:
		seconds = nat64state_timeout(
			t->udp_timeout, NAT64STATE_UDP_DEFAULT
		);
		break;
	case NAT64STATE_LIFETIME_ICMP:
		seconds = nat64state_timeout(
			t->icmp_timeout, NAT64STATE_ICMP_DEFAULT
		);
		break;
	case NAT64STATE_LIFETIME_TRANSITORY:
		seconds = nat64state_timeout(
			t->tcp_transitory, NAT64STATE_TCP_TRANSITORY_DEFAULT
		);
		break;
	default:
		seconds = nat64state_timeout(
			t->tcp_established, NAT64STATE_TCP_ESTABLISHED_DEFAULT
		);
		break;
	}
	return (uint64_t)seconds * 1000000000ull;
}
