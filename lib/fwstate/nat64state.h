#pragma once

#include <stdbool.h>
#include <stdint.h>

#include <netinet/in.h>

#include "types.h"

/**
 * @file nat64state.h
 * @brief Session keys and values of the stateful NAT64 map object
 * (`nat64state_map`).
 *
 * The lan table is keyed by the original IPv6 flow and answers "which pool
 * identity does this client flow translate to". The wan table is keyed by
 * the translated IPv4 flow and answers "which IPv6 client does this return
 * packet belong to". Both live in the map object and expire through the
 * same layer-sweep machinery as firewall state.
 *
 * A map object holds the tables of one module instance only, so the keys
 * need no instance discriminator; the wan key carries the pool address
 * too. The contract of a session map is recorded in `docs/nat64state.md`.
 */

/**
 * @brief Key of a lan-table (IPv6) session entry
 *
 * The transport fields are host-order and shared with the fw_state_key_hdr
 * layout so the same 5-tuple helpers apply. Addresses are network-order
 * bytes. An ICMP query carries its identifier in both port fields, being a
 * 3-tuple as RFC 6146 3.5.3 keys it.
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
 * The source port is the allocated local (pool) port and the destination
 * port is the remote port, matching the translated packet's tuple. An
 * ICMP query carries its allocated identifier in both.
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
 * A lan entry carries the pool allocation (address and port) chosen at
 * flow creation; a wan entry carries the original IPv6 source a return
 * packet translates back to. Both carry the client port and the NAT64
 * prefix the outbound packet used — with several prefixes configured,
 * each session returns under the one it left with. The lan entry's
 * client address and the wan entry's allocation stay zeroed, and a
 * merge keeps all of these fields as the entry's first write set them.
 */
struct nat64state_value {
	/** Timestamp when the connection on the session's tuple was created:
	 * a client SYN that restarts the session begins a new one.
	 *
	 * A refresh carries the creation time of the entry it was built from.
	 * A restarting client SYN stamps the entry with its packet's time, or
	 * one tick past the stored stamp (the carried one when found over) if
	 * not later. A refresh with an older time speaks for the ended
	 * connection, the SYN that made the stored one aside: one built before
	 * the restart, or made on finding no entry in a stamp the tick moved
	 * past. One at or after the stored time merges as its refresh.
	 */
	uint64_t created_at;
	/** Timestamp of the last refresh of the connection stored, which
	 * no older refresh and no refresh of another connection moves */
	uint64_t updated_at;
	/** TTL (ns) the newest packet of the connection stored asked for, or
	 * that of an older answer or a client SYN restarting the session late
	 *
	 * The slot expires where the entry's time and this TTL meet only while
	 * the newest packet's insert is what last set its deadline, asking for
	 * the TTL its refresh carries: an older refresh or one of another
	 * connection landing last sets another, as does a second insert where
	 * the merge changed the lifetime. The answer's stays with a session
	 * the merge leaves aging as established. */
	uint64_t last_ttl : 48;
	/** Whether the refresh opens a new connection on the session's
	 * tuple, a SYN from the client.
	 *
	 * RFC 6146 3.5.2.2 handles no port reuse: it keeps a closed session and
	 * moves one a reset parked back to established. A client that closed
	 * its half may have lost the port, and a reset frees it at once, so a
	 * client SYN restarts a session the client closed, one a stored reset
	 * parked, or any session when the SYN carries a reset: its closing
	 * state and establishment go, no latch of the SYN's in their place. A
	 * session none of these apply to takes the SYN as its own packet, and
	 * the flag does not latch: the deciding packet sets it anew.
	 */
	uint64_t reopening : 1;
	/** Whether a client SYN found a session to start over: the client's
	 * half closed, a reset parked it, or the SYN itself carries a reset
	 *
	 * Asked of the entry the SYN read and carried with its refresh: a
	 * packet committed before the SYN may have closed the client's half or
	 * ended a parking since, so the entry alone cannot tell which came
	 * first. When set, the SYN restarts that connection whether it lands
	 * earlier or later; a SYN with a reset that made the session on
	 * finding no entry, or read a twin at its stamp, leaves it clear.
	 * The entry holds the deciding packet's value; nothing reads it there.
	 */
	uint64_t found_over : 1;
	/** Whether the refresh is a TCP FIN for a half an answered entry still
	 * had open when read
	 *
	 * Carried so a first FIN's read-back leaves the timer of an answered
	 * session alone after its own insert latched the half, a reset in its
	 * segment alike. Leave it clear on an unanswered read (where the
	 * unanswered check keeps the deadline and a racing answer restores the
	 * established timeout), and on a data packet or retransmitted FIN. The
	 * entry holds the deciding packet's value; nothing reads it there.
	 */
	uint64_t first_fin : 1;
	/** Whether the TCP session is established: once set, stays set
	 * until a client SYN starts a new connection on the tuple.
	 *
	 * It is to be set when the remote's SYN answers the session (RFC
	 * 6146 3.5.2.2), and on no other packet. */
	uint64_t tcp_established : 1;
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
	uint64_t lan_closed : 1;
	uint64_t wan_closed : 1;
	/** Whether the refresh carries a reset: it parks a session on the
	 * transitory timeout, a half-closed answered session excepted
	 *
	 * RFC 6146 3.5.2.2 has a half-closed established session take a reset
	 * as any of its packets, timer and lifetime alike. The flag does not
	 * latch: the newest packet of the connection stored sets it anew, so a
	 * non-reset refresh ends the parking and a client SYN restarts a parked
	 * session. A late client SYN that found the session over starts a new
	 * connection with its own reset state; any other older refresh, or one
	 * built before a reopening, leaves it.
	 */
	uint64_t reset : 1;
	uint64_t _pad0 : 9;
	/** TCP flags every segment the client sent on the connection carried,
	 * ORed together
	 *
	 * A refresh carries those of its own packet alone, in the byte of the
	 * direction it came from; a merge takes them as it takes the refresh's
	 * latches, and a client SYN restarting the session starts them over as
	 * well. One that brings a lan entry up to its session carries that
	 * session's too. A packet of another protocol carries none. */
	uint8_t lan_flags;
	/** TCP flags every segment the remote sent on the connection carried,
	 * kept as the client's */
	uint8_t wan_flags;
	/** Spare: a refresh carries it zero */
	uint16_t _pad1;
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
// the per-packet flags, the latches and the reset do, or into the spare
// bytes after the TCP flags.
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
 * @brief Whether a reset parks a TCP session on the transitory timeout
 *
 * It parks a session no end has closed, and one the remote never
 * answered. A session the remote answered takes a reset as one of its
 * packets where an end has closed a half (RFC 6146 3.5.2.2).
 *
 * @param tcp_established whether the remote has answered the TCP session
 * @param lan_closed whether the client has closed its half of the session
 * @param wan_closed whether the remote has closed its half of the session
 * @param reset whether the deciding packet carried a reset
 *
 * @return whether the reset parks the session
 */
static inline bool
nat64state_reset_parks(
	bool tcp_established, bool lan_closed, bool wan_closed, bool reset
) {
	return reset && !(tcp_established && (lan_closed != wan_closed));
}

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
		bool parked = nat64state_reset_parks(
			tcp_established, lan_closed, wan_closed, reset
		);
		if (tcp_established && !both_closed && !parked) {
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
 * @param t the timeout knobs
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
 * Asked of the entry the refresh was built from and again of the entry as it
 * stands; a packet resetting no timer gets the time left (RFC 6146 3.5.2.2).
 *
 * @param proto IP protocol number, ICMP standing for both its families
 * @param stored the entry as stored, or NULL for a session not found
 * @param refresh the refresh about to be inserted
 * @param now the time the TTL counts from
 * @param full_ttl the timeout of the lifetime the merge leaves, resolved
 *
 * @return TTL in nanoseconds
 */
static inline uint64_t
nat64state_refresh_ttl(
	uint16_t proto,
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
	// stored, which is dated from its packet: it is still of that
	// connection, and decides when not older.
	bool own = refresh->created_at >= stored->created_at ||
		   nat64state_refresh_made_connection(stored, refresh);
	bool newest = refresh->updated_at >= stored->updated_at && own;
	// A client SYN that decides, or an older one of the connection stored
	// that found the session over, asks for the full timeout.
	//
	// Once a late restart advances the entry's creation time, its read-back
	// falls through and asks for the time left to the entry's deadline.
	if (refresh->reopening &&
	    (newest || (refresh->found_over &&
			refresh->created_at >= stored->created_at))) {
		return full_ttl;
	}
	// A session both ends have closed, and one a reset parked.
	bool closed = stored->lan_closed && stored->wan_closed;
	bool parked = nat64state_reset_parks(
		stored->tcp_established,
		stored->lan_closed,
		stored->wan_closed,
		stored->reset
	);
	// The remote's answer, the older packet, asks for the whole timeout.
	//
	// Only where a half of the session stays open and no reset parked
	// it. A client SYN carrying the establishment it read is no answer.
	if (!refresh->reopening && refresh->tcp_established &&
	    !stored->tcp_established && own && !closed && !parked) {
		return full_ttl;
	}
	// A packet no timer is reset on (RFC 6146 3.5.2.2).
	//
	// A FIN leaves the deadline of an answered session alone while a half
	// of it stays open and no reset parked it, a reset in its own packet
	// alike: the transition is the FIN's, and it sets no timer. The mark
	// carried on a first FIN keeps its read-back from resetting the timer
	// after its insert latched the half. While the remote has not answered,
	// only the client's SYN and the remote's answer reset the timer.
	bool unanswered = proto == IPPROTO_TCP && !stored->tcp_established &&
			  !refresh->tcp_established;
	bool fin = refresh->first_fin ||
		   (refresh->lan_closed && !stored->lan_closed) ||
		   (refresh->wan_closed && !stored->wan_closed);
	bool shuts = (refresh->lan_closed || stored->lan_closed) &&
		     (refresh->wan_closed || stored->wan_closed);
	bool resets_nothing = unanswered || (fin && !shuts && !parked);
	// A refresh that does not decide, leaves such a session as it is,
	// or resets no timer, extends no deadline.
	if (!newest || closed || (parked && refresh->reset) || resets_nothing) {
		uint64_t deadline = stored->updated_at + stored->last_ttl;
		// A closed session gets no more than the timeout of its
		// lifetime from the time of the entry.
		//
		// The read-back of a refresh whose merge closed the session
		// finds it on the deadline its own insert set where the first
		// ask was measured against the session the packet saw: a FIN
		// that found a half still open takes that session's timeout,
		// and its own half closes the session.
		uint64_t shut = stored->updated_at + full_ttl;
		if (closed && shut < deadline) {
			deadline = shut;
		}
		return deadline > now ? deadline - now : 0;
	}
	return full_ttl;
}
