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
 * Four knobs in seconds, one per lifetime a session has here, as RFC
 * 6146 gives them: a UDP session's (3.5.1), an ICMP query session's
 * (3.5.3), and the two of a TCP session a client opens (3.5.2.2) — the
 * transitory one it ages on until the remote answers it, and again once
 * both ends have closed it or a reset has parked it, and the established
 * one once the remote has answered. Zero selects each knob's default.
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
// RFC 6146 3.5.2.2 and 4: four minutes for the transitory timeout of a
// TCP session a client opened, and never less.
#define NAT64STATE_TCP_TRANSITORY_DEFAULT 240
#define NAT64STATE_TCP_TRANSITORY_MIN 240
// RFC 6146 3.5.2.2 and 4: two hours for an established TCP session, and
// a probe buying it four minutes more before it is dropped.
//
// No probe is sent here: a session is dropped when its timeout runs
// out. So its timeout holds the two hours of the RFC and the four
// minutes a probe adds to them: two hours and four minutes at least,
// which is the default too.
#define NAT64STATE_TCP_ESTABLISHED_DEFAULT 7440
#define NAT64STATE_TCP_ESTABLISHED_MIN 7440
// The largest timeout a knob can represent: a value above it would be
// narrowed into the knob and read as a smaller one.
#define NAT64STATE_TIMEOUT_MAX 65535

_Static_assert(
	NAT64STATE_TIMEOUT_MAX <= UINT16_MAX,
	"the timeout cap must stay representable in the uint16_t knob"
);

/**
 * @brief Value of a session entry in either table
 *
 * A lan entry carries the pool allocation, an address and a port, chosen
 * at flow creation; a wan entry carries the original IPv6 source and
 * client port a return packet translates back to, under the NAT64 prefix
 * the outbound packet actually used — with several prefixes configured,
 * each session returns under the one it left with. The fields of the
 * other side stay zeroed.
 */
struct nat64state_value {
	/** Timestamp when the connection on the session's tuple was created:
	 * a client SYN that restarts the session begins a new one.
	 *
	 * A refresh carries the creation time of the entry it was built from,
	 * and a client SYN that restarts a session stamps the entry with the
	 * time of its packet, or one tick past the old connection where the
	 * two share a stamp. A refresh with an older time speaks for the
	 * connection that ended, the client SYN that made the connection stored
	 * aside: one built before the new connection began, one made on finding
	 * no entry in a stamp the tick moved past. One with the time stored or
	 * a later one merges as its refresh, taking the creation time stored.
	 */
	uint64_t created_at;
	/** Timestamp of the last refresh of the connection stored, which
	 * no older refresh and no refresh of another connection moves */
	uint64_t updated_at;
	/** TTL (ns) the last refresh of the connection stored asked for
	 *
	 * The slot expires at updated_at + last_ttl only while the newest
	 * packet's insert is what last set its deadline, asking for the TTL
	 * its refresh carries: an older refresh or one of another connection
	 * landing last sets another, as does a second insert where the merge
	 * changed the lifetime. */
	uint64_t last_ttl : 48;
	/** Whether the refresh opens a new connection on the session's
	 * tuple, a SYN from the client.
	 *
	 * RFC 6146 3.5.2.2 handles no port reuse: it keeps a closed session
	 * and moves one a reset parked back to established. A client that
	 * closed its half may have lost the port, and a reset frees it at
	 * once, so a client SYN makes a session the client has closed, or a
	 * reset ended, stored or the SYN's own, start over: its closing state
	 * and establishment go, no latch of the SYN's in their place. A
	 * session neither happened to takes the SYN as its own packet, and
	 * the flag does not latch: the newest packet stored sets it anew.
	 */
	uint64_t reopening : 1;
	uint64_t _pad0 : 15;
	/** Whether the TCP session is established: once set, stays set
	 * until a client SYN starts a new connection on the tuple.
	 *
	 * It is to be set when the remote's SYN answers the session (RFC
	 * 6146 3.5.2.2), and on no other packet. */
	bool tcp_established;
	/** Whether each end has closed its half of the TCP session, the
	 * client's and the remote's: one entry holds both halves.
	 *
	 * Each is set by a FIN from that end, one sharing a client SYN's packet
	 * excepted, whether or not the remote has answered the session: the
	 * latch records what happened, and a session both ends closed before
	 * that ends on the transitory timeout as any closed one. The session
	 * ages on the transitory timeout once both are set, and the packets
	 * after that do not extend it; until then a half-closed session keeps
	 * the lifetime it had, since the open half may still carry data (RFC
	 * 6146 3.5.2.2). */
	bool lan_closed;
	bool wan_closed;
	/** Whether the refresh carries a reset: it parks a session neither
	 * end has closed on the transitory timeout (RFC 6146 3.5.2.2).
	 *
	 * A half-closed established session takes a reset as one of its
	 * packets, which leaves its lifetime alone. The flag does not latch:
	 * the newest packet of the connection stored sets it anew, so a refresh
	 * that is not a reset ends the parking, as a peer that keeps sending
	 * has not taken the reset; a client SYN makes the session start over,
	 * as on one the client closed. An older refresh, or one built before a
	 * reopening, leaves it: whether the peer went on past the reset is
	 * for a later packet of the connection to say.
	 */
	bool reset;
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

// A session value stays one 64-byte block, so that an entry aligned to
// a cache line never straddles two of them.
//
// A field that does not fit goes into the spare bits of the TTL word, as
// the reopening flag does.
_Static_assert(
	sizeof(struct nat64state_value) == 64,
	"a session value must stay in one 64-byte block"
);

/**
 * @brief The lifetimes a session of a stateful NAT64 instance ages on
 *
 * A UDP session and an ICMP query session each have a lifetime of their
 * own. A TCP session ages as established while the remote has answered
 * it and not both ends have closed it, unless a reset parks it first:
 * a reset parks a session no end has closed, while a half-closed one
 * takes it as any of its packets (RFC 6146 3.5.2.2). Every other TCP
 * session is transitory, one the remote has not answered and one both
 * ends have closed included. A session of any other protocol ages as an
 * ICMP query does.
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
 * @param proto IP protocol number, ICMP standing for both its families
 * @param tcp_established whether the remote has answered the TCP session
 * @param lan_closed whether the client has closed its half of the session
 * @param wan_closed whether the remote has closed its half of the session
 * @param reset whether the refresh carries a reset
 *
 * @return the lifetime the session ages on
 */
static inline enum nat64state_lifetime
nat64state_lifetime(
	uint16_t proto,
	bool tcp_established,
	bool lan_closed,
	bool wan_closed,
	bool reset
) {
	if (proto == IPPROTO_TCP) {
		bool both_closed = lan_closed && wan_closed;
		bool half_closed = lan_closed != wan_closed;
		if (tcp_established && !both_closed &&
		    (!reset || half_closed)) {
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
 * @param proto IP protocol number, ICMP standing for both its families
 * @param tcp_established whether the remote has answered the TCP session
 * @param lan_closed whether the client has closed its half of the session
 * @param wan_closed whether the remote has closed its half of the session
 * @param reset whether the refresh carries a reset
 * @param timeouts the timeout knobs
 *
 * @return TTL in nanoseconds
 */
static inline uint64_t
nat64state_entry_ttl(
	uint16_t proto,
	bool tcp_established,
	bool lan_closed,
	bool wan_closed,
	bool reset,
	const struct nat64state_timeouts *t
) {
	uint16_t seconds;
	switch (nat64state_lifetime(
		proto, tcp_established, lan_closed, wan_closed, reset
	)) {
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

/**
 * @brief Whether a refresh is the client SYN that made the connection
 * stored: its read-back, or a twin of its burst
 *
 * A client SYN built from a read carries the creation time of the
 * connection before, while its own merge dates the one it makes from
 * its packet or later. That session carries the SYN's reopening and
 * its reset, and is dated at or after the packet.
 *
 * @param stored the entry as stored
 * @param refresh the refresh about to be inserted
 *
 * @return whether the refresh is that client SYN
 */
static inline bool
nat64state_refresh_made_connection(
	const struct nat64state_value *stored,
	const struct nat64state_value *refresh
) {
	return refresh->reopening && stored->reopening &&
	       stored->reset == refresh->reset &&
	       stored->created_at >= refresh->updated_at;
}

/**
 * @brief The TTL a refresh asks for: the timeout of the session's
 * lifetime, or the time left to its deadline, none once reached
 *
 * A closed session or one a reset parked is not extended by a refresh that
 * leaves it so (RFC 6146 3.5.2.2), and a closed one never past its lifetime's
 * timeout from the entry's time; nor any session by one but its newest packet.
 *
 * @param stored the entry as stored, or NULL for a session not found
 * @param refresh the refresh about to be inserted
 * @param now the time the TTL counts from
 * @param full_ttl the timeout of the session's lifetime, resolved
 *
 * @return TTL in nanoseconds
 */
static inline uint64_t
nat64state_refresh_ttl(
	const struct nat64state_value *stored,
	const struct nat64state_value *refresh,
	uint64_t now,
	uint64_t full_ttl
) {
	if (stored == NULL) {
		return full_ttl;
	}
	// Whether the merge is the refresh's to decide: of the connection
	// stored, and not the older packet.
	//
	// A client SYN that restarted the session made the connection
	// stored, which is dated from its packet: it decides still.
	bool newest = refresh->updated_at >= stored->updated_at &&
		      (refresh->created_at >= stored->created_at ||
		       nat64state_refresh_made_connection(stored, refresh));
	// A client SYN that decides restarts a session the client has
	// closed or one a reset ended.
	if (refresh->reopening && newest) {
		return full_ttl;
	}
	// A session both ends have closed, and one a reset left on the
	// transitory lifetime.
	//
	// An established session a FIN and a reset touched in that order
	// keeps its lifetime.
	bool closed = stored->lan_closed && stored->wan_closed;
	bool parked =
		stored->reset && !(stored->tcp_established &&
				   (stored->lan_closed != stored->wan_closed));
	// A refresh that does not decide, or leaves such a session as it
	// is, extends no deadline.
	if (!newest || closed || (parked && refresh->reset)) {
		uint64_t deadline = stored->updated_at + stored->last_ttl;
		// A closed session gets no more than the timeout of its
		// lifetime from the time of the entry.
		//
		// The read-back of a refresh whose merge closed the session
		// finds it on the deadline its own insert set, of the lifetime
		// its packet saw: a FIN that found a half still open asks for
		// that session's timeout, and its own half closes the session.
		uint64_t shut = stored->updated_at + full_ttl;
		if (closed && shut < deadline) {
			deadline = shut;
		}
		return deadline > now ? deadline - now : 0;
	}
	return full_ttl;
}
