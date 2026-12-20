/*
 * Behavior of the stateful-NAT64 session value ops, the lifetime
 * selector, and a full-width TTL sharing its word with flags.
 *
 * A session's identity survives refreshes and promotions, its latches and TCP
 * flags until a client SYN reopens one the client closed or a reset parked. A
 * refresh built before a reopening leaves the entry alone, a non-older SYN's
 * read-back aside; one made on finding no entry merges as its own once stamped
 * at or after the entry began; one not the newest undoes nothing and extends no
 * deadline, an older answer or a late restart aside. A session ages on its
 * lifetime's timeout, a zero knob its default; a closed or parked one, an older
 * answer included, or a packet resetting no timer, on the time left.
 */

#include "common/test_assert.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/fwstate/nat64state.h"
#include "lib/fwstate/ops.h"
#include "lib/logging/log.h"

#include <string.h>

// The flags of a TCP segment, in the order RFC 9293 lays its header out.
#define TCP_FIN 0x01u
#define TCP_SYN 0x02u
#define TCP_RST 0x04u
#define TCP_PSH 0x08u
#define TCP_ACK 0x10u
#define TCP_ECE 0x40u

// A session value created and last refreshed at the same instant, with
// the given pool allocation, a TTL of 42 and every session flag clear.
static struct nat64state_value
session_value(uint64_t now, uint32_t ip4, uint16_t port) {
	struct nat64state_value v = {0};
	v.created_at = now;
	v.updated_at = now;
	v.last_ttl = 42;
	v.ip4 = ip4;
	v.port = port;
	return v;
}

// A refresh of the given entry at the given time: it carries the entry's
// creation time, as one built from a read of it does, and no state.
static struct nat64state_value
refresh_of(const struct nat64state_value *stored, uint64_t now) {
	struct nat64state_value v = session_value(now, 0, 0);
	v.created_at = stored->created_at;
	return v;
}

// A session the remote answered at 100: the client opened it with a SYN
// and the remote answered with a SYN and an ACK.
static struct nat64state_value
answered_session(void) {
	struct nat64state_value v = session_value(100, 0x01020304, 40000);
	v.tcp_established = true;
	v.lan_flags = TCP_SYN;
	v.wan_flags = TCP_SYN | TCP_ACK;
	return v;
}

// A session the remote answered and both ends have closed, created at
// 110 and last refreshed at 150.
static struct nat64state_value
closed_session(void) {
	struct nat64state_value v = session_value(110, 0x01020304, 40000);
	v.tcp_established = true;
	v.lan_closed = true;
	v.wan_closed = true;
	v.updated_at = 150;
	return v;
}

// Verifies that a session ages on the timeout of its lifetime, the knob
// when set and the default when zero, and that the least are the RFC's.
static int
run_entry_ttl_test(void) {
	const uint64_t sec = 1000000000ull;
	const struct nat64state_timeouts set = {
		.udp_timeout = 400,
		.icmp_timeout = 50,
		.tcp_transitory = 300,
		.tcp_established = 8000,
	};
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_UDP, false, false, false, false, &set
		) == 400ull * sec,
		"a UDP session must age on the UDP timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_ICMP, false, false, false, false, &set
		) == 50ull * sec,
		"an ICMP query session must age on the ICMP timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_ICMPV6, false, false, false, false, &set
		) == 50ull * sec,
		"the other ICMP family must age on the ICMP timeout as well"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_GRE, false, false, false, false, &set
		) == 50ull * sec,
		"a session of any other protocol must age on the ICMP timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, false, false, false, false, &set
		) == 300ull * sec,
		"a TCP session the remote has not answered must age on the "
		"transitory timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, false, false, false, &set
		) == 8000ull * sec,
		"an established TCP session must age on the established timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, true, true, false, &set
		) == 300ull * sec,
		"a TCP session both ends closed must age on the transitory "
		"timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, false, true, true, false, &set
		) == 300ull * sec,
		"a closed TCP session ages on the transitory timeout even if "
		"it never established"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, false, false, true, &set
		) == 300ull * sec,
		"a reset must park an established TCP session on the "
		"transitory "
		"timeout"
	);

	// A half-closed session keeps the established timeout, a reset being
	// one of its packets (RFC 6146 3.5.2.2).
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, true, false, false, &set
		) == 8000ull * sec,
		"a session the client has closed must keep the established "
		"timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, false, true, false, &set
		) == 8000ull * sec,
		"a session the remote has closed must keep the established "
		"timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, true, false, true, &set
		) == 8000ull * sec,
		"a reset on a session the client has closed must leave it on "
		"the established timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, false, true, true, &set
		) == 8000ull * sec,
		"a reset on a session the remote has closed must leave it on "
		"the established timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, false, true, false, true, &set
		) == 300ull * sec,
		"a reset on a half-closed session never established must leave "
		"it transitory"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, true, true, true, &set
		) == 300ull * sec,
		"a reset on a closed session must leave it transitory"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_UDP, false, true, true, true, &set
		) == 400ull * sec,
		"the closing halves and a reset never move a UDP session off "
		"its own timeout"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_ICMPV6, true, true, true, true, &set
		) == 50ull * sec,
		"the closing halves and a reset never move an ICMP query "
		"session off its own timeout"
	);

	// A zero knob selects its default. The numbers are literals here, not
	// the header's defaults again, so that a changed default fails here.
	//
	// Five minutes for a UDP session, a minute for an ICMP query, four
	// for a transitory TCP session and two hours and four minutes for an
	// idle established one.
	const struct nat64state_timeouts zero = {0};
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_UDP, false, false, false, false, &zero
		) == 300ull * sec,
		"a zero UDP knob must select its default, not an expired "
		"session"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_ICMP, false, false, false, false, &zero
		) == 60ull * sec,
		"a zero ICMP knob must select its default"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, false, false, false, false, &zero
		) == 240ull * sec,
		"a zero transitory knob must select its default for an "
		"unanswered session"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, true, true, false, &zero
		) == 240ull * sec,
		"a zero transitory knob must select its default for a closed "
		"session"
	);
	TEST_ASSERT(
		nat64state_entry_ttl(
			IPPROTO_TCP, true, false, false, false, &zero
		) == 7440ull * sec,
		"a zero established knob must select its default"
	);

	// The least timeouts are the RFC's, pinned as literals.
	//
	// An established session is dropped when its timeout runs out, not
	// probed first, so its least timeout is the whole two hours and four
	// minutes.
	TEST_ASSERT(
		NAT64STATE_UDP_MIN == 120,
		"the least UDP timeout must be the RFC's two minutes"
	);
	TEST_ASSERT(
		NAT64STATE_TCP_TRANSITORY_MIN == 240,
		"the least transitory timeout must be the RFC's four minutes"
	);
	TEST_ASSERT(
		NAT64STATE_TCP_ESTABLISHED_MIN == 7440,
		"an established session is not probed: its least timeout must "
		"be the RFC's two hours and four minutes"
	);
	return TEST_SUCCESS;
}

// Verifies that a refresh leaving a session closed or parked, resetting
// no timer, or older (answer or late restart aside) asks the time left.
//
// The deadline is the one stored, none of it left once reached, save that a
// closed session's never runs past its lifetime's timeout from the entry's
// time. A refresh that resets a timer asks for the whole timeout, as one ending
// a parking does. A read-back asks for what its insert set, unless the merge
// moved the lifetime or a newer packet committed: a non-older client SYN that
// restarted the session asks for the lifetime it produced, and a FIN whose
// merge closed it for the transitory timeout within the entry's bound.
static int
run_closed_or_parked_refresh_asks_time_left_test(void) {
	const uint64_t timeout = 240ull * 1000000000ull;
	// A data packet, a client SYN and a reset as refreshes, stamped 110.
	struct nat64state_value packet = session_value(110, 0, 0);
	struct nat64state_value syn = session_value(110, 0, 0);
	syn.reopening = true;
	struct nat64state_value rst = session_value(110, 0, 0);
	rst.reset = true;
	// The same data packet as the older one, and as a refresh of another
	// connection.
	struct nat64state_value older_packet = packet;
	older_packet.updated_at = 90;
	struct nat64state_value other = packet;
	other.created_at = 50;

	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, NULL, &packet, 110, timeout
		) == timeout,
		"a session not found must ask for the whole timeout"
	);

	struct nat64state_value live = session_value(100, 1, 2);
	live.tcp_established = true;
	// A refresh built from a read, and a reset of the entry's own stamp.
	struct nat64state_value read = refresh_of(&live, 110);
	struct nat64state_value own_stamp_rst = rst;
	own_stamp_rst.updated_at = 100;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &packet, 110, timeout
		) == timeout,
		"a session not closed must ask for the whole timeout"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &read, 110, timeout
		) == timeout,
		"a refresh built from a read must ask for the whole timeout"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &own_stamp_rst, 110, timeout
		) == timeout,
		"a reset of the entry's own stamp must ask for the whole "
		"timeout"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &rst, 110, timeout
		) == timeout,
		"the reset that parks a session must ask for the whole timeout"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &older_packet, 110, timeout
		) == 42 - 10,
		"an older packet must move no deadline of a live session"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &other, 110, timeout
		) == 42 - 10,
		"a refresh of another connection must move no deadline of a "
		"live session"
	);

	struct nat64state_value half = live;
	half.lan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &half, &packet, 110, timeout
		) == timeout,
		"a session the client has closed must ask for the whole timeout"
	);
	struct nat64state_value touched_half = half;
	touched_half.reset = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &touched_half, &rst, 110, timeout
		) == timeout,
		"a reset on a half-closed session must ask for the whole "
		"timeout"
	);
	// A session the remote has not answered, which the client closed and
	// a reset then parked.
	struct nat64state_value unanswered = session_value(100, 0, 0);
	unanswered.lan_closed = true;
	unanswered.reset = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &unanswered, &rst, 110, timeout
		) == 42 - 10,
		"a reset on a half-closed session the remote has not answered "
		"must ask for the time left"
	);

	struct nat64state_value remote_half = live;
	remote_half.wan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &remote_half, &packet, 110, timeout
		) == timeout,
		"a session the remote has closed must ask for the whole timeout"
	);
	struct nat64state_value touched_remote_half = remote_half;
	touched_remote_half.reset = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &touched_remote_half, &rst, 110, timeout
		) == timeout,
		"a reset on a session the remote has closed must ask for the "
		"whole timeout"
	);

	// The entry keeps the helper's short TTL.
	//
	// The time left is counted from the deadline stored, which its last
	// refresh set: neither from the timeout of this refresh nor from the
	// session's creation, earlier than that refresh.
	struct nat64state_value closed = half;
	closed.created_at = 60;
	closed.wan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &closed, &packet, 110, timeout
		) == 42 - 10,
		"a closed session must ask only for the time left to its "
		"deadline"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &closed, &syn, 110, timeout
		) == timeout,
		"a client SYN must ask for the whole timeout"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &closed, &packet, 142, timeout
		) == 0,
		"a closed session at its deadline must ask for no time"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &closed, &packet, 147, timeout
		) == 0,
		"a closed session past its deadline must ask for no time"
	);
	// Without a late-restart mark, a refresh that is not the connection's
	// newest packet leaves the session to the entry as stored.
	struct nat64state_value older_syn = syn;
	older_syn.updated_at = 90;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &closed, &older_syn, 110, timeout
		) == 42 - 10,
		"an older client SYN must leave a closed session closed"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &closed, &other, 110, timeout
		) == 42 - 10,
		"a refresh of another connection must leave a closed session "
		"closed"
	);
	struct nat64state_value own_stamp_syn = refresh_of(&closed, 100);
	own_stamp_syn.reopening = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &closed, &own_stamp_syn, 110, timeout
		) == timeout,
		"a client SYN of the closed session's own stamp must ask for "
		"the whole timeout"
	);

	// A session a reset parked keeps its deadline against another reset,
	// and against any older refresh without a late-restart mark.
	struct nat64state_value parked = live;
	parked.reset = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked, &packet, 110, timeout
		) == timeout,
		"a packet that is not a reset must ask for the whole timeout"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked, &syn, 110, timeout
		) == timeout,
		"a client SYN must ask for the whole timeout"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked, &rst, 110, timeout
		) == 42 - 10,
		"another reset must ask only for the time left to the deadline"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked, &older_packet, 110, timeout
		) == 42 - 10,
		"an older packet must not end the parking"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked, &other, 110, timeout
		) == 42 - 10,
		"a refresh of another connection must not end the parking"
	);

	// The read-back of a reset's insert asks for what the insert did, so
	// that repeated resets keep the deadline the parking set.
	struct nat64state_value entry = live;
	rst.last_ttl = timeout;
	fwmap_update_value_nat64state(&entry, &rst, false, sizeof(entry));
	TEST_ASSERT(entry.reset, "the first reset must park the session");
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &entry, &rst, 110, timeout
		) == timeout,
		"the read-back of the parking reset must ask for what its "
		"insert did"
	);
	struct nat64state_value again = refresh_of(&entry, 120);
	again.reset = true;
	again.last_ttl = nat64state_refresh_ttl(
		IPPROTO_TCP, &entry, &again, 120, timeout
	);
	TEST_ASSERT(
		again.last_ttl == timeout - 10,
		"a second reset must ask for the time left to the deadline"
	);
	fwmap_update_value_nat64state(&entry, &again, false, sizeof(entry));
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &entry, &again, 120, timeout
		) == timeout - 10,
		"the read-back of a second reset must ask for what its "
		"insert did"
	);
	// The read-back of a restarting client SYN asks for the lifetime
	// produced.
	//
	// The SYN dates the new connection from its packet: the read-back
	// finds that connection, not the deadline its first insert set on
	// what it read.
	const uint64_t established = 7440ull * 1000000000ull;
	struct nat64state_value ended = live;
	ended.reset = true;
	ended.updated_at = 110;
	struct nat64state_value reopen = refresh_of(&ended, 120);
	reopen.reopening = true;
	reopen.last_ttl = established;
	fwmap_update_value_nat64state(&ended, &reopen, false, sizeof(ended));
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &ended, &reopen, 120, timeout
		) == timeout,
		"the read-back of a restarting client SYN must ask for the "
		"lifetime produced"
	);
	// The entry takes that lifetime: the read-back is of the connection
	// the SYN made, not of the one before.
	struct nat64state_value made_session = ended;
	reopen.last_ttl = timeout;
	fwmap_update_value_nat64state(&ended, &reopen, false, sizeof(ended));
	TEST_ASSERT(
		ended.updated_at == 120 && ended.last_ttl == timeout,
		"the read-back of a restarting client SYN must bring the time "
		"and the TTL it asked for"
	);
	struct nat64state_value promoted_read;
	fwmap_promote_value_nat64state(
		&promoted_read, &reopen, &made_session, sizeof(promoted_read)
	);
	TEST_ASSERT(
		promoted_read.updated_at == 120 &&
			promoted_read.last_ttl == timeout,
		"the read-back of a restarting client SYN must bring the time "
		"and the TTL it asked for in a stale layer"
	);

	// A client SYN of the connection the restart made lands as the
	// older packet.
	//
	// It carries the establishment a read before the restart would, and
	// is no answer: it asks for the time left, and its merge leaves the
	// new connection alone. Of the connection stored, only the SYN it
	// carries keeps it from the whole timeout.
	struct nat64state_value newer_packet = refresh_of(&ended, 130);
	fwmap_update_value_nat64state(
		&ended, &newer_packet, false, sizeof(ended)
	);
	struct nat64state_value twin = refresh_of(&ended, 120);
	twin.reopening = true;
	twin.tcp_established = true;
	twin.last_ttl = established;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &ended, &twin, 120, established
		) == ended.updated_at + ended.last_ttl - 120,
		"a client SYN of the connection the restart made, the older "
		"packet, must ask for the time left"
	);
	fwmap_update_value_nat64state(&ended, &twin, false, sizeof(ended));
	TEST_ASSERT(
		ended.updated_at == 130 &&
			ended.last_ttl == newer_packet.last_ttl &&
			!ended.tcp_established,
		"a client SYN of the connection the restart made, the older "
		"packet, must leave the new connection alone"
	);

	// The same for a client SYN carrying a reset, which leaves a
	// session nothing latches on.
	//
	// Only that SYN decides: one of another connection leaves the
	// deadline its first insert set, whatever it carries and whenever
	// it is stamped.
	struct nat64state_value shut = session_value(100, 0x01020304, 40000);
	shut.lan_closed = true;
	struct nat64state_value made = refresh_of(&shut, 100);
	made.reopening = true;
	made.reset = true;
	made.last_ttl = established;
	fwmap_update_value_nat64state(&shut, &made, false, sizeof(shut));
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &shut, &made, 100, timeout
		) == timeout,
		"the read-back of a client SYN carrying a reset that restarted "
		"a session must ask for the lifetime produced"
	);

	// A client SYN of another connection is one its stamp made no entry
	// for: built from a read of the connection before.
	struct nat64state_value plain = session_value(100, 0, 0);
	plain.created_at = 50;
	plain.reopening = true;
	struct nat64state_value with_reset = session_value(100, 0, 0);
	with_reset.created_at = 50;
	with_reset.reopening = true;
	with_reset.reset = true;
	struct nat64state_value plain_rst = session_value(100, 0, 0);
	plain_rst.created_at = 50;
	plain_rst.reset = true;
	struct nat64state_value later = with_reset;
	later.updated_at = 160;
	const struct {
		const char *name;
		struct nat64state_value refresh;
		uint64_t now;
	} others[] = {
		{"a plain client SYN of another connection, at the session's "
		 "stamp",
		 plain,
		 100},
		{"a client SYN carrying a reset of another connection, of a "
		 "later stamp",
		 later,
		 160},
		{"a reset of another connection, at the session's stamp",
		 plain_rst,
		 100},
	};
	for (size_t i = 0; i < sizeof(others) / sizeof(others[0]); i++) {
		TEST_ASSERT(
			nat64state_refresh_ttl(
				IPPROTO_TCP,
				&shut,
				&others[i].refresh,
				others[i].now,
				timeout
			) == shut.updated_at + shut.last_ttl - others[i].now,
			"%s must leave the deadline of the session a client "
			"SYN "
			"carrying a reset made alone",
			others[i].name
		);
	}

	// A session a client SYN left as it was is not a connection a client
	// SYN made.
	//
	// A plain packet of the connection before, at the session's stamp,
	// decides nothing there.
	struct nat64state_value kept = live;
	kept.reopening = true;
	struct nat64state_value stray = session_value(100, 0, 0);
	stray.created_at = 50;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &kept, &stray, 100, timeout
		) == kept.updated_at + kept.last_ttl - 100,
		"a plain packet of the connection before must leave the "
		"deadline "
		"of a session a client SYN left as it was alone"
	);

	// A session a plain reset parked was not made by a client SYN.
	//
	// A client SYN carrying a reset of another connection decides
	// nothing there, its stamp alike.
	struct nat64state_value parked_live = live;
	parked_live.reset = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked_live, &with_reset, 100, timeout
		) == 42,
		"a client SYN carrying a reset of another connection must "
		"leave the deadline of a session a reset parked alone"
	);
	// The read-back of a refresh whose merge closed the session asks
	// for the lifetime the session came to.
	//
	// The FIN's first ask here is measured against the session it read,
	// a half of it open: it takes the established timeout, not the
	// timeout of the lifetime its merge leaves, and its own insert set
	// that deadline. The read-back bounds the session by the transitory
	// timeout, from the time of the entry, and asks for the same again.
	struct nat64state_value fin = refresh_of(&half, 110);
	fin.wan_closed = true;
	fin.last_ttl = established;
	struct nat64state_value fin_entry = half;
	fwmap_update_value_nat64state(
		&fin_entry, &fin, false, sizeof(fin_entry)
	);
	TEST_ASSERT(
		fin_entry.lan_closed && fin_entry.wan_closed,
		"the FIN must close the session the client closed"
	);
	struct nat64state_value fin_read = fin;
	fin_read.lan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &fin_entry, &fin_read, 110, timeout
		) == timeout,
		"the read-back of a FIN that closed the session must ask for "
		"the transitory timeout"
	);
	fin_read.last_ttl = timeout;
	fwmap_update_value_nat64state(
		&fin_entry, &fin_read, false, sizeof(fin_entry)
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &fin_entry, &fin_read, 110, timeout
		) == timeout,
		"the read-back of the second insert must ask for the same time"
	);

	// The same when the FIN lands as the older packet.
	//
	// The entry keeps the time and the TTL of its newest packet, the
	// established timeout a data packet of the half-closed session asked,
	// and the read-back bounds the session from that time.
	struct nat64state_value raced = half;
	struct nat64state_value fresh = refresh_of(&half, 130);
	fresh.last_ttl = established;
	struct nat64state_value late_fin = refresh_of(&half, 110);
	late_fin.wan_closed = true;
	fwmap_update_value_nat64state(&raced, &fresh, false, sizeof(raced));
	fwmap_update_value_nat64state(&raced, &late_fin, false, sizeof(raced));
	TEST_ASSERT(
		raced.lan_closed && raced.wan_closed && raced.updated_at == 130,
		"an older FIN must close the session and leave the entry's time"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &raced, &fin_read, 110, timeout
		) == 130 + timeout - 110,
		"the read-back of an older FIN that closed the session must "
		"ask for the transitory timeout from the entry's time"
	);

	// The bound adds no time: a refresh of a closed session asks for no
	// more than the time left to the deadline the close left.
	struct nat64state_value shut_again = refresh_of(&closed, 100);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &closed, &shut_again, 100, timeout
		) == 42,
		"a refresh of a closed session at the entry's stamp must ask "
		"for the time left to its deadline only"
	);

	// The bound is for a closed session alone.
	//
	// An older reset asking for the transitory timeout leaves the
	// established deadline of a live session as it is.
	struct nat64state_value held = live;
	held.last_ttl = established;
	struct nat64state_value old_reset = session_value(90, 0, 0);
	old_reset.reset = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &held, &old_reset, 110, timeout
		) == established - 10,
		"an older reset must leave the deadline of a live session alone"
	);
	// A refresh of the connection that ended lands after a restart
	// with a later stamp, carrying that connection's TTL.
	//
	// It leaves the new connection's time and TTL alone, so that its
	// own read-back asks for the time left to the new connection's
	// deadline, not for the TTL it carries.
	struct nat64state_value ended2 = live;
	ended2.reset = true;
	ended2.last_ttl = established;
	struct nat64state_value anew = refresh_of(&ended2, 110);
	anew.reopening = true;
	anew.last_ttl = timeout;
	fwmap_update_value_nat64state(&ended2, &anew, false, sizeof(ended2));
	struct nat64state_value lagging = session_value(120, 0, 0);
	lagging.created_at = 100;
	lagging.tcp_established = true;
	lagging.last_ttl = established;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &ended2, &lagging, 120, established
		) == timeout - 10,
		"a refresh of the connection that ended must ask for the time "
		"left to the new connection's deadline"
	);
	fwmap_update_value_nat64state(&ended2, &lagging, false, sizeof(ended2));
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &ended2, &lagging, 120, established
		) == timeout - 10,
		"the read-back of a refresh of the connection that ended must "
		"ask for the same time again"
	);

	// A correction can land after a newer packet: a client SYN
	// restarted the session between a closing FIN's two inserts.
	//
	// The refresh is of the connection that ended by then. It asks for
	// the time left to the new connection's deadline, and its merge
	// leaves that connection alone.
	struct nat64state_value restarting = half;
	restarting.wan_closed = true;
	struct nat64state_value new_syn = refresh_of(&restarting, 120);
	new_syn.reopening = true;
	new_syn.last_ttl = timeout;
	fwmap_update_value_nat64state(
		&restarting, &new_syn, false, sizeof(restarting)
	);
	TEST_ASSERT(
		restarting.created_at == 120 && restarting.updated_at == 120 &&
			restarting.last_ttl == timeout,
		"a client SYN must restart the closed session"
	);
	struct nat64state_value stray_fin = refresh_of(&half, 110);
	stray_fin.wan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &restarting, &stray_fin, 125, established
		) == timeout - 5,
		"a correction landing after a restart must ask for the time "
		"left to the new connection's deadline"
	);
	fwmap_update_value_nat64state(
		&restarting, &stray_fin, false, sizeof(restarting)
	);
	TEST_ASSERT(
		restarting.updated_at == 120 && restarting.last_ttl == timeout,
		"a correction landing after a restart must leave the new "
		"connection alone"
	);
	return TEST_SUCCESS;
}

// Verifies that a client SYN of another connection leaves the time and
// the TTL of the session a client SYN made, in an update as in a promotion.
//
// The read-back of the restarting client SYN carries the creation time
// of the connection before, as a refresh built before the restart does,
// and brings the time and the TTL it asked for. The reset the session
// holds and the stamp tell the two apart: a client SYN of another
// connection whose reset is not the session's, or stamped later than the
// session is dated, brings no time and no TTL, and so does a reset that
// is no client SYN.
static int
run_stray_client_syn_leaves_the_time_and_ttl_test(void) {
	const uint64_t timeout = 240ull * 1000000000ull;
	const uint64_t established = 7440ull * 1000000000ull;
	// A session a client SYN carrying a reset made start over, at the
	// stamp of the connection before.
	//
	// The new one is dated a tick past it, and holds the reset and the
	// TTL the SYN asked for.
	struct nat64state_value shut = session_value(100, 0x01020304, 40000);
	shut.lan_closed = true;
	struct nat64state_value made = refresh_of(&shut, 100);
	made.reopening = true;
	made.reset = true;
	made.last_ttl = established;
	fwmap_update_value_nat64state(&shut, &made, false, sizeof(shut));
	TEST_ASSERT(
		shut.created_at == 101 && shut.updated_at == 100 &&
			shut.reopening && shut.reset &&
			shut.last_ttl == established,
		"a client SYN carrying a reset must date the connection it "
		"made a tick past the one before, and hold its reset and "
		"the TTL it asked for"
	);

	// Its read-back brings the time and the TTL it asked for.
	//
	// It is stamped no later than the session is dated and carries the
	// reset the session holds. The time is the session's own already:
	// the TTL tells.
	struct nat64state_value read_back = made;
	read_back.last_ttl = timeout;
	struct nat64state_value merged = shut;
	fwmap_update_value_nat64state(
		&merged, &read_back, false, sizeof(merged)
	);
	TEST_ASSERT(
		merged.updated_at == 100 && merged.last_ttl == timeout,
		"the read-back of the client SYN that made the session must "
		"bring the TTL it asked for, in an update"
	);
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &read_back, &shut, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.updated_at == 100 && promoted.last_ttl == timeout,
		"the read-back of the client SYN that made the session must "
		"bring the TTL it asked for, in a promotion"
	);

	// Refreshes of the connection that ended, built from a read before
	// the restart and landing after it.
	//
	// Each differs from that read-back by one mark alone: the first by
	// its reset, the second by its stamp, the last by being no client
	// SYN. All leave the time and the TTL of the session alone.
	struct nat64state_value plain = session_value(100, 0, 0);
	plain.created_at = 50;
	plain.reopening = true;
	struct nat64state_value with_reset = session_value(100, 0, 0);
	with_reset.created_at = 50;
	with_reset.reopening = true;
	with_reset.reset = true;
	struct nat64state_value later = with_reset;
	later.updated_at = 160;
	struct nat64state_value plain_rst = session_value(100, 0, 0);
	plain_rst.created_at = 50;
	plain_rst.reset = true;
	const struct {
		const char *name;
		struct nat64state_value refresh;
	} strays[] = {
		{"a plain client SYN of another connection, at the session's "
		 "stamp",
		 plain},
		{"a client SYN carrying a reset of another connection, of a "
		 "later stamp",
		 later},
		{"a reset of another connection, at the session's stamp",
		 plain_rst},
	};
	for (size_t i = 0; i < sizeof(strays) / sizeof(strays[0]); i++) {
		merged = shut;
		fwmap_update_value_nat64state(
			&merged, &strays[i].refresh, false, sizeof(merged)
		);
		TEST_ASSERT(
			merged.updated_at == shut.updated_at,
			"the time of the session a client SYN made must "
			"survive %s, in an update",
			strays[i].name
		);
		TEST_ASSERT(
			merged.last_ttl == shut.last_ttl,
			"the TTL of the session a client SYN made must survive "
			"%s, in an update",
			strays[i].name
		);
		fwmap_promote_value_nat64state(
			&promoted, &strays[i].refresh, &shut, sizeof(promoted)
		);
		TEST_ASSERT(
			promoted.updated_at == shut.updated_at,
			"the time of the session a client SYN made must "
			"survive %s, in a promotion",
			strays[i].name
		);
		TEST_ASSERT(
			promoted.last_ttl == shut.last_ttl,
			"the TTL of the session a client SYN made must survive "
			"%s, in a promotion",
			strays[i].name
		);
	}
	return TEST_SUCCESS;
}

// Verifies that a TTL of full width shares one word with the per-packet flags
// and the latches without touching them, in an update as in a promotion.
//
// The entry is read back after each refresh with the TTL the refresh
// carried, narrower or wider than the stored one, and with the flags a
// refresh sets and the one after it clears. The latches sit in the same
// word and the flags of the two directions in the bytes after it: a
// refresh setting every one of them leaves the TTL whole.
static int
run_full_width_ttl_test(void) {
	const uint64_t widest = 0xffffffffffffull;

	struct nat64state_value slot;
	struct nat64state_value first = session_value(100, 1, 2);
	fwmap_update_value_nat64state(&slot, &first, true, sizeof(slot));
	TEST_ASSERT(
		slot.last_ttl == 42, "a first write must take the refresh's TTL"
	);

	struct nat64state_value reopened = refresh_of(&first, 200);
	reopened.last_ttl = widest;
	reopened.reopening = true;
	reopened.found_over = true;
	reopened.first_fin = true;
	reopened.lan_flags = 0xffu;
	fwmap_update_value_nat64state(&slot, &reopened, false, sizeof(slot));
	TEST_ASSERT(
		slot.last_ttl == widest,
		"a refresh must be read back with the whole TTL it carried"
	);
	TEST_ASSERT(
		slot.reopening && slot.found_over && slot.first_fin,
		"a refresh must set its per-packet flags over the TTL"
	);
	TEST_ASSERT(
		slot.lan_flags == 0xffu && slot.wan_flags == 0,
		"a refresh must set the flags of its direction over the TTL"
	);

	struct nat64state_value reopened_slot = slot;
	struct nat64state_value data = refresh_of(&slot, 300);
	fwmap_update_value_nat64state(&slot, &data, false, sizeof(slot));
	TEST_ASSERT(
		!slot.reopening && !slot.found_over && !slot.first_fin,
		"a plain refresh must clear the per-packet flags alone"
	);
	TEST_ASSERT(
		slot.lan_flags == 0xffu && slot.wan_flags == 0,
		"a plain refresh must keep the flags stored"
	);
	TEST_ASSERT(
		slot.last_ttl == 42,
		"a narrower TTL of a refresh must replace the stored one"
	);

	// The remote's answer carries every latch and every flag of its
	// direction under the widest TTL.
	struct nat64state_value answer = refresh_of(&slot, 350);
	answer.last_ttl = widest;
	answer.tcp_established = true;
	answer.lan_closed = true;
	answer.reset = true;
	answer.wan_flags = 0xffu;
	struct nat64state_value answered_slot = slot;
	fwmap_update_value_nat64state(&slot, &answer, false, sizeof(slot));
	TEST_ASSERT(
		slot.last_ttl == widest && slot.tcp_established &&
			slot.lan_closed && !slot.wan_closed && slot.reset,
		"a refresh must set its latches over the TTL"
	);
	TEST_ASSERT(
		slot.lan_flags == 0xffu && slot.wan_flags == 0xffu,
		"a refresh must keep the flags of the other direction and add "
		"its own"
	);

	// The stale layer is the entry as each refresh found it.
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &reopened, &first, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.last_ttl == widest,
		"a promotion must take the TTL of its refresh"
	);
	TEST_ASSERT(
		promoted.reopening && promoted.found_over && promoted.first_fin,
		"a promotion must take the per-packet flags of its refresh"
	);
	TEST_ASSERT(
		promoted.lan_flags == 0xffu && promoted.wan_flags == 0,
		"a promotion must take the flags of its refresh"
	);
	fwmap_promote_value_nat64state(
		&promoted, &data, &reopened_slot, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.last_ttl == 42,
		"a promotion must take the narrower TTL of its refresh"
	);
	TEST_ASSERT(
		!promoted.reopening && !promoted.found_over &&
			!promoted.first_fin,
		"a promotion must not carry the per-packet flags of the stale "
		"layer"
	);
	TEST_ASSERT(
		promoted.lan_flags == 0xffu && promoted.wan_flags == 0,
		"a promotion must keep the flags of the stale layer"
	);
	fwmap_promote_value_nat64state(
		&promoted, &answer, &answered_slot, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.last_ttl == widest && promoted.tcp_established &&
			promoted.lan_closed && promoted.reset,
		"a promotion must set the latches of its refresh over the TTL"
	);
	TEST_ASSERT(
		promoted.lan_flags == 0xffu && promoted.wan_flags == 0xffu,
		"a promotion must join the flags of the stale layer with those "
		"of its refresh"
	);
	return TEST_SUCCESS;
}

// Verifies that the TCP flags of a segment join the byte of its own
// direction alone and stay there, in an update as in a promotion.
static int
run_segment_flags_accumulate_per_direction_test(void) {
	// A session the client opened with a SYN: its byte holds that alone.
	struct nat64state_value entry = session_value(100, 0x01020304, 40000);
	entry.lan_flags = TCP_SYN;

	// The remote's answer carries its own flags and none of the client's.
	struct nat64state_value answer = refresh_of(&entry, 110);
	answer.tcp_established = true;
	answer.wan_flags = TCP_SYN | TCP_ACK;
	fwmap_update_value_nat64state(&entry, &answer, false, sizeof(entry));
	TEST_ASSERT(
		entry.wan_flags == (TCP_SYN | TCP_ACK),
		"the remote's segment must be kept in the remote's byte"
	);
	TEST_ASSERT(
		entry.lan_flags == TCP_SYN,
		"the remote's segment must leave the client's byte alone"
	);

	// A segment of each direction adds its flags to its own byte: the
	// client's data and FIN, then the remote's FIN.
	struct nat64state_value client_data = refresh_of(&entry, 120);
	client_data.lan_flags = TCP_ACK | TCP_PSH;
	fwmap_update_value_nat64state(
		&entry, &client_data, false, sizeof(entry)
	);
	struct nat64state_value lan_fin = refresh_of(&entry, 130);
	lan_fin.lan_closed = true;
	lan_fin.lan_flags = TCP_ACK | TCP_FIN;
	fwmap_update_value_nat64state(&entry, &lan_fin, false, sizeof(entry));
	TEST_ASSERT(
		entry.lan_flags == (TCP_SYN | TCP_ACK | TCP_PSH | TCP_FIN),
		"the client's segments must add their flags to the client's "
		"byte"
	);
	TEST_ASSERT(
		entry.wan_flags == (TCP_SYN | TCP_ACK),
		"the client's segments must leave the remote's byte alone"
	);
	struct nat64state_value wan_fin = refresh_of(&entry, 140);
	wan_fin.wan_closed = true;
	wan_fin.wan_flags = TCP_ACK | TCP_FIN;
	fwmap_update_value_nat64state(&entry, &wan_fin, false, sizeof(entry));
	TEST_ASSERT(
		entry.wan_flags == (TCP_SYN | TCP_ACK | TCP_FIN),
		"the remote's FIN must add its flags to the remote's byte"
	);
	TEST_ASSERT(
		entry.lan_flags == (TCP_SYN | TCP_ACK | TCP_PSH | TCP_FIN),
		"the remote's FIN must leave the client's byte alone"
	);

	// The same segment merged again changes nothing, and a client segment
	// of before the last one, merged again after it, as well.
	struct nat64state_value again = entry;
	fwmap_update_value_nat64state(&again, &wan_fin, false, sizeof(again));
	fwmap_update_value_nat64state(
		&again, &client_data, false, sizeof(again)
	);
	TEST_ASSERT(
		memcmp(&again, &entry, sizeof(again)) == 0,
		"a segment merged twice must add its flags once"
	);

	// A refresh that carries no flags, as one of another protocol does,
	// moves neither byte.
	struct nat64state_value other = refresh_of(&entry, 150);
	fwmap_update_value_nat64state(&entry, &other, false, sizeof(entry));
	TEST_ASSERT(
		entry.lan_flags == (TCP_SYN | TCP_ACK | TCP_PSH | TCP_FIN) &&
			entry.wan_flags == (TCP_SYN | TCP_ACK | TCP_FIN),
		"a refresh carrying no flags must leave both bytes alone"
	);

	// A promotion joins the bytes of the stale layer and of its refresh
	// the same way, whichever direction each of them brings.
	struct nat64state_value stale = session_value(100, 0x01020304, 40000);
	stale.lan_flags = TCP_SYN;
	struct nat64state_value late_answer = refresh_of(&stale, 300);
	late_answer.tcp_established = true;
	late_answer.wan_flags = TCP_SYN | TCP_ACK;
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &late_answer, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.lan_flags == TCP_SYN &&
			promoted.wan_flags == (TCP_SYN | TCP_ACK),
		"a promotion must join the stale layer's client byte with the "
		"remote flags its refresh brings"
	);

	struct nat64state_value answered = stale;
	answered.tcp_established = true;
	answered.wan_flags = TCP_SYN | TCP_ACK;
	answered.updated_at = 110;
	struct nat64state_value late_data = refresh_of(&answered, 300);
	late_data.lan_flags = TCP_ACK | TCP_PSH;
	fwmap_promote_value_nat64state(
		&promoted, &late_data, &answered, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.lan_flags == (TCP_SYN | TCP_ACK | TCP_PSH) &&
			promoted.wan_flags == (TCP_SYN | TCP_ACK),
		"a promotion must join the stale layer's remote byte with the "
		"client flags its refresh brings"
	);

	// A refresh repeating the flags of the stale layer adds nothing.
	struct nat64state_value repeated = refresh_of(&answered, 300);
	repeated.lan_flags = TCP_SYN;
	repeated.wan_flags = TCP_SYN | TCP_ACK;
	fwmap_promote_value_nat64state(
		&promoted, &repeated, &answered, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.lan_flags == TCP_SYN &&
			promoted.wan_flags == (TCP_SYN | TCP_ACK),
		"a promotion must add nothing of a refresh repeating the flags "
		"of the stale layer"
	);
	return TEST_SUCCESS;
}

// Verifies that a client SYN restarting a session starts its flags over
// in an update as in a promotion, a SYN landing late alike.
//
// The connection it opens holds the SYN's flags alone and nothing of the
// remote: the session closed, a reset parked, the SYN carrying a reset, the
// SYN landing late, and late on a parking a later packet already ended.
static int
run_restarting_syn_starts_the_flags_over_test(void) {
	// A closed session both ends of which sent more than a SYN.
	struct nat64state_value shut = answered_session();
	shut.lan_closed = true;
	shut.wan_closed = true;
	shut.lan_flags |= TCP_ACK | TCP_FIN;
	shut.wan_flags |= TCP_FIN;

	// The SYN of the new connection, carrying its packet's flags alone.
	struct nat64state_value syn = refresh_of(&shut, 110);
	syn.reopening = true;
	syn.lan_flags = TCP_SYN | TCP_ECE;

	struct nat64state_value restarted = shut;
	fwmap_update_value_nat64state(
		&restarted, &syn, false, sizeof(restarted)
	);
	TEST_ASSERT(
		restarted.lan_flags == (TCP_SYN | TCP_ECE),
		"a restarting client SYN must leave its own flags alone in the "
		"client's byte"
	);
	TEST_ASSERT(
		restarted.wan_flags == 0,
		"a restarting client SYN must start the remote's byte empty"
	);

	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &syn, &shut, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.lan_flags == (TCP_SYN | TCP_ECE) &&
			promoted.wan_flags == 0,
		"a restarting client SYN must start the flags over in a "
		"promotion"
	);

	// The SYN's own reset restarts a session the remote alone closed:
	// the new connection holds the SYN's flags as well.
	struct nat64state_value remote_half = answered_session();
	remote_half.wan_closed = true;
	remote_half.lan_flags |= TCP_ACK;
	struct nat64state_value rst_syn = refresh_of(&remote_half, 120);
	rst_syn.reopening = true;
	rst_syn.reset = true;
	rst_syn.lan_flags = TCP_SYN | TCP_RST | TCP_ECE;
	struct nat64state_value rst_restarted = remote_half;
	fwmap_update_value_nat64state(
		&rst_restarted, &rst_syn, false, sizeof(rst_restarted)
	);
	fwmap_promote_value_nat64state(
		&promoted, &rst_syn, &remote_half, sizeof(promoted)
	);
	TEST_ASSERT(
		rst_restarted.lan_flags == (TCP_SYN | TCP_RST | TCP_ECE) &&
			rst_restarted.wan_flags == 0 &&
			promoted.lan_flags == (TCP_SYN | TCP_RST | TCP_ECE) &&
			promoted.wan_flags == 0,
		"a client SYN whose own reset restarts the session must start "
		"the flags over, in an update and in a promotion"
	);

	// A stored reset parked the session, no end having closed: a client
	// SYN found it over and starts the connection over with its own flags.
	struct nat64state_value parked = answered_session();
	parked.reset = true;
	parked.lan_flags |= TCP_ACK;
	parked.wan_flags |= TCP_ACK | TCP_PSH;
	struct nat64state_value parked_syn = refresh_of(&parked, 120);
	parked_syn.reopening = true;
	parked_syn.found_over = true;
	parked_syn.lan_flags = TCP_SYN | TCP_ECE;
	struct nat64state_value parked_restarted = parked;
	fwmap_update_value_nat64state(
		&parked_restarted, &parked_syn, false, sizeof(parked_restarted)
	);
	fwmap_promote_value_nat64state(
		&promoted, &parked_syn, &parked, sizeof(promoted)
	);
	TEST_ASSERT(
		parked_restarted.lan_flags == (TCP_SYN | TCP_ECE) &&
			parked_restarted.wan_flags == 0 &&
			promoted.lan_flags == (TCP_SYN | TCP_ECE) &&
			promoted.wan_flags == 0,
		"a client SYN that found a session a reset parked must "
		"start the flags over, in an update and in a promotion"
	);

	// The same SYN read the session before the reset landed, and carries
	// no mark: the entry tells, and the connection starts over as well.
	struct nat64state_value unmarked = parked_syn;
	unmarked.found_over = false;
	struct nat64state_value unmarked_merged = parked;
	fwmap_update_value_nat64state(
		&unmarked_merged, &unmarked, false, sizeof(unmarked_merged)
	);
	fwmap_promote_value_nat64state(
		&promoted, &unmarked, &parked, sizeof(promoted)
	);
	TEST_ASSERT(
		unmarked_merged.lan_flags == (TCP_SYN | TCP_ECE) &&
			unmarked_merged.wan_flags == 0 &&
			promoted.lan_flags == (TCP_SYN | TCP_ECE) &&
			promoted.wan_flags == 0,
		"a client SYN that read a session before a reset parked it "
		"must start the flags over, in an update and in a promotion"
	);

	// A plain packet read the closed session and commits first; the SYN
	// that found it over lands after it.
	struct nat64state_value plain = refresh_of(&shut, 120);
	plain.lan_flags = TCP_ACK | TCP_PSH;
	struct nat64state_value later = shut;
	fwmap_update_value_nat64state(&later, &plain, false, sizeof(later));
	TEST_ASSERT(
		later.wan_flags != 0,
		"the packet committing first must leave the remote's byte set"
	);
	struct nat64state_value late = syn;
	late.found_over = true;
	struct nat64state_value merged = later;
	fwmap_update_value_nat64state(&merged, &late, false, sizeof(merged));
	fwmap_promote_value_nat64state(
		&promoted, &late, &later, sizeof(promoted)
	);
	TEST_ASSERT(
		merged.lan_flags == (TCP_SYN | TCP_ECE) &&
			merged.wan_flags == 0 &&
			promoted.lan_flags == (TCP_SYN | TCP_ECE) &&
			promoted.wan_flags == 0,
		"a client SYN that found the session over must start the flags "
		"over where it lands late, in an update and in a promotion"
	);

	// The SYN found a parking, and a packet of that connection ended it
	// before the SYN landed: the mark alone restarts, with the SYN's flags.
	struct nat64state_value ender = refresh_of(&parked, 125);
	ender.lan_flags = TCP_ACK | TCP_PSH;
	struct nat64state_value ended = parked;
	fwmap_update_value_nat64state(&ended, &ender, false, sizeof(ended));
	TEST_ASSERT(
		!ended.reset && ended.wan_flags != 0,
		"the packet committing first must end the parking and keep the "
		"remote's byte"
	);
	struct nat64state_value late_marked = refresh_of(&parked, 120);
	late_marked.reopening = true;
	late_marked.found_over = true;
	late_marked.lan_flags = TCP_SYN | TCP_ECE;
	struct nat64state_value late_merged = ended;
	fwmap_update_value_nat64state(
		&late_merged, &late_marked, false, sizeof(late_merged)
	);
	fwmap_promote_value_nat64state(
		&promoted, &late_marked, &ended, sizeof(promoted)
	);
	TEST_ASSERT(
		late_merged.lan_flags == (TCP_SYN | TCP_ECE) &&
			late_merged.wan_flags == 0 &&
			promoted.lan_flags == (TCP_SYN | TCP_ECE) &&
			promoted.wan_flags == 0,
		"a client SYN that found a parking a packet ended before it "
		"landed must start the flags over, in an update and in a "
		"promotion"
	);
	return TEST_SUCCESS;
}

// Whether both merges of a refresh into a stored entry leave these flags,
// the update and the promotion alike.
static bool
merges_leave_flags(
	const struct nat64state_value *stored,
	const struct nat64state_value *refresh,
	uint8_t lan,
	uint8_t wan
) {
	struct nat64state_value updated = *stored;
	fwmap_update_value_nat64state(
		&updated, refresh, false, sizeof(updated)
	);
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, refresh, stored, sizeof(promoted)
	);
	return updated.lan_flags == lan && updated.wan_flags == wan &&
	       promoted.lan_flags == lan && promoted.wan_flags == wan;
}

// Verifies that every restart starts the flags over, by whichever trigger
// and over whatever state of the entry the SYN read.
//
// A client SYN restarts a session the client closed, one a stored reset
// parked, or any session when the SYN carries a reset or found it over. It
// lands as the newest packet, or late where it carries the mark, a later
// packet having refreshed the entry first. Each of the sixteen states of
// the entry meets each of the four such SYNs, in both merges. A SYN with
// nothing to restart on adds no flag.
static int
run_every_restart_starts_the_flags_over_test(void) {
	for (unsigned state = 0; state < 16; state++) {
		struct nat64state_value stored =
			session_value(100, 0x01020304, 40000);
		stored.lan_closed = state & 1;
		stored.wan_closed = (state >> 1) & 1;
		stored.tcp_established = (state >> 2) & 1;
		stored.reset = (state >> 3) & 1;
		// Both bytes are set, to show a restart drops them.
		stored.lan_flags = TCP_SYN | TCP_ACK;
		stored.wan_flags = TCP_SYN | TCP_ACK | TCP_PSH;

		// A later packet of the connection refreshed the entry first:
		// a SYN stamped before it lands late.
		//
		// The packet carries a reset as the entry does, so that a
		// parking lasts to meet the SYN.
		struct nat64state_value plain = refresh_of(&stored, 110);
		plain.lan_flags = TCP_ACK | TCP_PSH;
		plain.reset = stored.reset;
		struct nat64state_value later = stored;
		fwmap_update_value_nat64state(
			&later, &plain, false, sizeof(later)
		);

		for (unsigned kind = 0; kind < 4; kind++) {
			struct nat64state_value syn = refresh_of(&stored, 120);
			syn.reopening = true;
			syn.reset = kind & 1;
			syn.found_over = (kind >> 1) & 1;
			syn.lan_flags = TCP_SYN | TCP_ECE;

			// The newest packet: the entry and the SYN decide.
			bool restarts = stored.lan_closed || syn.reset ||
					syn.found_over ||
					nat64state_reset_parks(
						stored.tcp_established,
						stored.lan_closed,
						stored.wan_closed,
						stored.reset
					);
			const char *rule;
			if (restarts) {
				rule = "a restart must start the flags over";
			} else {
				rule = "a SYN with nothing to restart on "
				       "must add none";
			}
			TEST_ASSERT(
				merges_leave_flags(
					&stored,
					&syn,
					restarts ? syn.lan_flags
						 : stored.lan_flags,
					restarts ? 0 : stored.wan_flags
				),
				"state %u, SYN %u, the newest packet: %s, "
				"in an update and in a promotion",
				state,
				kind,
				rule
			);

			// Landing late, the mark alone restarts.
			struct nat64state_value late = syn;
			late.updated_at = 100;
			if (syn.found_over) {
				rule = "the flags must start over on the mark";
			} else {
				rule = "a SYN without the mark must add none";
			}
			TEST_ASSERT(
				merges_leave_flags(
					&later,
					&late,
					syn.found_over ? syn.lan_flags
						       : later.lan_flags,
					syn.found_over ? 0 : later.wan_flags
				),
				"state %u, SYN %u, landing late: %s, in an "
				"update and in a promotion",
				state,
				kind,
				rule
			);
		}
	}
	return TEST_SUCCESS;
}

// Verifies what adds nothing to the flags: a client SYN on a session that
// goes on, and a refresh of a connection that ended.
//
// So does the twin of a client SYN carrying a reset, at the stamp of the one
// that made the session. An older segment of the connection stored still
// adds its flags, as its latches count. An update and a promotion agree.
static int
run_live_syn_and_other_connection_add_no_flags_test(void) {
	// A session the remote answered goes on: a client SYN is one of its
	// packets, bringing no latch of its own and no flag either.
	struct nat64state_value live = answered_session();
	struct nat64state_value syn = refresh_of(&live, 110);
	syn.reopening = true;
	syn.lan_flags = TCP_SYN | TCP_ECE;
	struct nat64state_value merged = live;
	fwmap_update_value_nat64state(&merged, &syn, false, sizeof(merged));
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &syn, &live, sizeof(promoted)
	);
	TEST_ASSERT(
		merged.lan_flags == TCP_SYN &&
			merged.wan_flags == (TCP_SYN | TCP_ACK) &&
			promoted.lan_flags == TCP_SYN &&
			promoted.wan_flags == (TCP_SYN | TCP_ACK),
		"a client SYN on a session that goes on must add no flag, in "
		"an update and in a promotion"
	);

	// A later packet refreshed the session first: an older client SYN
	// brings no flag of its own here as well.
	struct nat64state_value data = refresh_of(&live, 120);
	data.lan_flags = TCP_ACK | TCP_PSH;
	struct nat64state_value newer = live;
	fwmap_update_value_nat64state(&newer, &data, false, sizeof(newer));
	struct nat64state_value older_syn = syn;
	struct nat64state_value kept = newer;
	fwmap_update_value_nat64state(&kept, &older_syn, false, sizeof(kept));
	fwmap_promote_value_nat64state(
		&promoted, &older_syn, &newer, sizeof(promoted)
	);
	TEST_ASSERT(
		kept.lan_flags == (TCP_SYN | TCP_ACK | TCP_PSH) &&
			kept.wan_flags == (TCP_SYN | TCP_ACK) &&
			promoted.lan_flags == (TCP_SYN | TCP_ACK | TCP_PSH) &&
			promoted.wan_flags == (TCP_SYN | TCP_ACK),
		"an older client SYN must add no flag, in an update and in a "
		"promotion"
	);

	// The twin of a client SYN carrying a reset, at its own stamp, starts
	// nothing over: the session is the one the first made.
	struct nat64state_value first = session_value(200, 0x01020304, 40000);
	first.reopening = true;
	first.reset = true;
	first.lan_flags = TCP_SYN | TCP_RST;
	struct nat64state_value slot;
	fwmap_update_value_nat64state(&slot, &first, true, sizeof(slot));
	TEST_ASSERT(
		slot.lan_flags == (TCP_SYN | TCP_RST) && slot.wan_flags == 0,
		"a first client SYN carrying a reset must store its flags"
	);
	struct nat64state_value twin = first;
	twin.lan_flags = TCP_SYN | TCP_RST | TCP_ECE;
	struct nat64state_value twinned = slot;
	fwmap_update_value_nat64state(&twinned, &twin, false, sizeof(twinned));
	fwmap_promote_value_nat64state(
		&promoted, &twin, &slot, sizeof(promoted)
	);
	TEST_ASSERT(
		twinned.lan_flags == (TCP_SYN | TCP_RST) &&
			twinned.wan_flags == 0 &&
			promoted.lan_flags == (TCP_SYN | TCP_RST) &&
			promoted.wan_flags == 0,
		"the twin of a client SYN carrying a reset must add no flag, "
		"in an update and in a promotion"
	);

	// An older packet that opens nothing adds the flags it carries, in
	// either byte, as its latches count.
	struct nat64state_value older_data = refresh_of(&live, 105);
	older_data.lan_flags = TCP_ECE;
	older_data.wan_flags = TCP_RST;
	struct nat64state_value counted = newer;
	fwmap_update_value_nat64state(
		&counted, &older_data, false, sizeof(counted)
	);
	fwmap_promote_value_nat64state(
		&promoted, &older_data, &newer, sizeof(promoted)
	);
	TEST_ASSERT(
		counted.lan_flags == (TCP_SYN | TCP_ACK | TCP_PSH | TCP_ECE) &&
			counted.wan_flags == (TCP_SYN | TCP_ACK | TCP_RST) &&
			promoted.lan_flags ==
				(TCP_SYN | TCP_ACK | TCP_PSH | TCP_ECE) &&
			promoted.wan_flags == (TCP_SYN | TCP_ACK | TCP_RST),
		"an older segment of the connection stored must add its flags, "
		"in an update and in a promotion"
	);

	// One repeating flags the session holds adds nothing either.
	struct nat64state_value older_repeat = refresh_of(&live, 106);
	older_repeat.lan_flags = TCP_SYN;
	older_repeat.wan_flags = TCP_ACK;
	struct nat64state_value unchanged = counted;
	fwmap_update_value_nat64state(
		&unchanged, &older_repeat, false, sizeof(unchanged)
	);
	fwmap_promote_value_nat64state(
		&promoted, &older_repeat, &counted, sizeof(promoted)
	);
	TEST_ASSERT(
		memcmp(&unchanged, &counted, sizeof(unchanged)) == 0 &&
			memcmp(&promoted, &counted, sizeof(promoted)) == 0,
		"an older segment repeating the flags stored must add nothing, "
		"in an update and in a promotion"
	);

	// A refresh of the connection before speaks for one that ended: it
	// adds nothing, whichever flags it carries.
	struct nat64state_value current = session_value(200, 0x01020304, 40000);
	current.lan_flags = TCP_SYN;
	current.wan_flags = TCP_SYN | TCP_ACK;
	struct nat64state_value before = refresh_of(&current, 300);
	before.created_at = 100;
	before.lan_flags = TCP_ACK | TCP_FIN;
	before.wan_flags = TCP_FIN;
	struct nat64state_value unmoved = current;
	fwmap_update_value_nat64state(
		&unmoved, &before, false, sizeof(unmoved)
	);
	fwmap_promote_value_nat64state(
		&promoted, &before, &current, sizeof(promoted)
	);
	TEST_ASSERT(
		unmoved.lan_flags == TCP_SYN &&
			unmoved.wan_flags == (TCP_SYN | TCP_ACK) &&
			promoted.lan_flags == TCP_SYN &&
			promoted.wan_flags == (TCP_SYN | TCP_ACK),
		"a refresh of a connection that ended must add no flag, in an "
		"update and in a promotion"
	);
	return TEST_SUCCESS;
}

// Verifies that the closing halves latch independently: a refresh that
// saw one end close keeps the other end's half as the session stored it.
static int
run_refresh_latches_closing_halves_test(void) {
	struct nat64state_value first = session_value(100, 0x01020304, 40000);
	first.tcp_established = true;

	// The lan side closes: the refresh carries that half only.
	struct nat64state_value lan_fin = refresh_of(&first, 110);
	lan_fin.lan_closed = true;
	fwmap_update_value_nat64state(&first, &lan_fin, false, sizeof(first));
	TEST_ASSERT(
		first.lan_closed && !first.wan_closed,
		"one end closing must leave the other half open"
	);

	// The wan side closes later; the refresh knows nothing of the lan
	// half, which the stored entry must still supply.
	//
	// Neither refresh carries the establishment.
	struct nat64state_value wan_fin = refresh_of(&first, 120);
	wan_fin.wan_closed = true;
	fwmap_update_value_nat64state(&first, &wan_fin, false, sizeof(first));
	TEST_ASSERT(
		first.lan_closed && first.wan_closed,
		"both closing halves must survive the second refresh"
	);
	TEST_ASSERT(
		first.tcp_established,
		"establishment must survive refreshes that omit it"
	);
	return TEST_SUCCESS;
}

// Verifies that promotion merges what its refresh brings with what the
// stale layer holds, establishment and closing halves alike.
static int
run_promotion_latches_closing_halves_test(void) {
	struct nat64state_value stale = session_value(100, 0x01020304, 40000);
	stale.tcp_established = true;
	stale.lan_closed = true;
	struct nat64state_value fresh = refresh_of(&stale, 300);
	fresh.wan_closed = true;

	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"promotion must keep the established latch from the stale layer"
	);
	TEST_ASSERT(
		promoted.lan_closed,
		"promotion must keep the lan close of the stale layer"
	);
	TEST_ASSERT(
		promoted.created_at == 100,
		"a refresh that opens nothing must not restamp the stale "
		"session"
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"promotion must take the wan close its refresh brings"
	);

	// A refresh carrying a lan close and no establishment lands on a
	// stale session that is established and open.
	struct nat64state_value open = session_value(100, 0x01020304, 40000);
	open.tcp_established = true;
	struct nat64state_value lan_fin = refresh_of(&open, 300);
	lan_fin.lan_closed = true;
	fwmap_promote_value_nat64state(
		&promoted, &lan_fin, &open, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.lan_closed,
		"promotion must take the lan close its refresh brings"
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"the stale layer's establishment must survive a refresh that "
		"carries none"
	);
	TEST_ASSERT(
		!promoted.wan_closed,
		"a lan close must not close the wan half of a promoted entry"
	);

	// The remote's answer establishes a stale session that was not.
	struct nat64state_value unanswered =
		session_value(100, 0x01020304, 40000);
	struct nat64state_value answer = refresh_of(&unanswered, 300);
	answer.tcp_established = true;
	fwmap_promote_value_nat64state(
		&promoted, &answer, &unanswered, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"promotion must take the establishment its refresh brings"
	);
	return TEST_SUCCESS;
}

// Verifies that a reset does not latch: the newest packet's refresh
// sets the stored flag anew.
static int
run_refresh_decides_reset_test(void) {
	struct nat64state_value entry = session_value(100, 0x01020304, 40000);
	entry.tcp_established = true;

	// Neither refresh below carries the establishment: the stored one
	// must survive on its own.
	struct nat64state_value rst = refresh_of(&entry, 110);
	rst.reset = true;
	fwmap_update_value_nat64state(&entry, &rst, false, sizeof(entry));
	TEST_ASSERT(entry.reset, "a reset must park the stored session");

	struct nat64state_value data = refresh_of(&entry, 120);
	fwmap_update_value_nat64state(&entry, &data, false, sizeof(entry));
	TEST_ASSERT(
		!entry.reset,
		"a refresh that is not a reset must end the parking"
	);
	TEST_ASSERT(
		entry.tcp_established, "the latches must survive the refresh"
	);
	return TEST_SUCCESS;
}

// Verifies that promotion across a layer lets the refresh decide a reset
// as well.
static int
run_promotion_decides_reset_test(void) {
	struct nat64state_value stale = session_value(100, 0x01020304, 40000);
	stale.reset = true;
	struct nat64state_value fresh = refresh_of(&stale, 300);
	fresh.reset = false;

	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.reset,
		"a refresh that is not a reset must end the parking of the "
		"stale "
		"layer"
	);
	TEST_ASSERT(
		promoted.port == 40000,
		"promotion must keep the stale layer's allocation"
	);

	fresh.reset = true;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &stale, sizeof(promoted)
	);
	TEST_ASSERT(promoted.reset, "a reset must park the promoted session");
	return TEST_SUCCESS;
}

// Verifies that a client SYN makes a session the client has closed, or
// one a reset parked, start over, in an update as in a promotion.
//
// A session only the remote has closed stays as it is, a reset stored
// that did not park it alike; the SYN's own reset ends it. The reopening
// is its refresh's alone, as a reset is: the next refresh that opens
// nothing keeps the closes it finds.
static int
run_reopening_restarts_a_closing_session_test(void) {
	struct nat64state_value entry = session_value(100, 0x01020304, 40000);
	entry.tcp_established = true;
	entry.lan_closed = true;
	entry.wan_closed = true;

	// The refresh carries no establishment of its own: the connection it
	// opens is not answered until its remote sends a SYN.
	struct nat64state_value syn = refresh_of(&entry, 110);
	syn.reopening = true;
	fwmap_update_value_nat64state(&entry, &syn, false, sizeof(entry));
	TEST_ASSERT(!entry.lan_closed, "a reopening must forget the lan half");
	TEST_ASSERT(!entry.wan_closed, "a reopening must forget the wan half");
	TEST_ASSERT(
		!entry.tcp_established,
		"a reopening must forget the establishment of the connection "
		"before"
	);
	TEST_ASSERT(
		entry.created_at == 110,
		"a reopening must stamp the entry with the time of its SYN"
	);

	// The client's closing half alone is enough for a session to start
	// over.
	struct nat64state_value half = session_value(100, 0x01020304, 40000);
	half.tcp_established = true;
	half.lan_closed = true;
	fwmap_update_value_nat64state(&half, &syn, false, sizeof(half));
	TEST_ASSERT(
		!half.lan_closed,
		"a reopening must forget the one half a session had closed"
	);
	TEST_ASSERT(
		!half.tcp_established,
		"a session the client has closed must lose its establishment "
		"as "
		"well"
	);

	// The refresh carries latches of its own: the connection it opens
	// starts with none of them.
	//
	// They are a FIN in the SYN's packet, or the state of a read of the
	// entry.
	struct nat64state_value shut = session_value(100, 0x01020304, 40000);
	shut.tcp_established = true;
	shut.lan_closed = true;
	shut.wan_closed = true;
	struct nat64state_value carrying_syn = syn;
	carrying_syn.tcp_established = true;
	carrying_syn.lan_closed = true;
	carrying_syn.wan_closed = true;
	fwmap_update_value_nat64state(
		&shut, &carrying_syn, false, sizeof(shut)
	);
	TEST_ASSERT(
		!shut.tcp_established,
		"a reopening must drop the establishment its refresh carries"
	);
	TEST_ASSERT(
		!shut.lan_closed,
		"a reopening must drop the lan close its refresh carries"
	);
	TEST_ASSERT(
		!shut.wan_closed,
		"a reopening must drop the wan close its refresh carries"
	);

	// A session only the remote has closed stays as it is, a reset stored
	// that did not park it alike; the SYN's own reset ends it.
	//
	// A client SYN is one of its packets (RFC 6146 3.5.2.2).
	struct nat64state_value remote_half =
		session_value(100, 0x01020304, 40000);
	remote_half.tcp_established = true;
	remote_half.wan_closed = true;
	fwmap_update_value_nat64state(
		&remote_half, &syn, false, sizeof(remote_half)
	);
	TEST_ASSERT(
		remote_half.wan_closed,
		"a client SYN must leave the remote's closing half"
	);
	TEST_ASSERT(
		remote_half.tcp_established,
		"a client SYN must not unestablish a session only the remote "
		"has "
		"closed"
	);
	TEST_ASSERT(
		remote_half.created_at == 100,
		"a client SYN must not restamp a session only the remote has "
		"closed"
	);

	// The SYN's own reset ends it.
	struct nat64state_value remote_reset =
		session_value(100, 0x01020304, 40000);
	remote_reset.tcp_established = true;
	remote_reset.wan_closed = true;
	struct nat64state_value rst_on_remote = refresh_of(&remote_reset, 110);
	rst_on_remote.reopening = true;
	rst_on_remote.reset = true;
	fwmap_update_value_nat64state(
		&remote_reset, &rst_on_remote, false, sizeof(remote_reset)
	);
	TEST_ASSERT(
		!remote_reset.tcp_established,
		"a client SYN carrying a reset must unestablish a session only "
		"the remote has closed"
	);
	TEST_ASSERT(
		!remote_reset.wan_closed,
		"a client SYN carrying a reset must end the remote's closing "
		"half"
	);

	// A session a reset parked starts over as well: a client can reuse the
	// port at once after a reset, with no wait for a close to end.
	struct nat64state_value parked = session_value(100, 0x01020304, 40000);
	parked.tcp_established = true;
	parked.reset = true;
	fwmap_update_value_nat64state(&parked, &syn, false, sizeof(parked));
	TEST_ASSERT(
		!parked.tcp_established,
		"a session a reset parked must lose its establishment"
	);
	TEST_ASSERT(
		!parked.reset, "a client SYN must end the parking of a reset"
	);
	TEST_ASSERT(
		parked.created_at == 110,
		"a client SYN must restamp a session a reset parked"
	);

	// A half-closed session a reset did not park takes the SYN as its
	// own packet: the reset stored ends nothing there.
	struct nat64state_value touched_half =
		session_value(100, 0x01020304, 40000);
	touched_half.tcp_established = true;
	touched_half.wan_closed = true;
	touched_half.reset = true;
	fwmap_update_value_nat64state(
		&touched_half, &syn, false, sizeof(touched_half)
	);
	TEST_ASSERT(
		touched_half.tcp_established,
		"a client SYN must keep the establishment of a half-closed "
		"session a reset did not park"
	);
	TEST_ASSERT(
		touched_half.wan_closed,
		"a client SYN must keep the remote's half of a half-closed "
		"session a reset did not park"
	);
	TEST_ASSERT(
		touched_half.created_at == 100,
		"a client SYN must not restamp a half-closed session a reset "
		"did not park"
	);
	TEST_ASSERT(
		!touched_half.reset,
		"a client SYN must end the reset a half-closed session stored"
	);

	// A session the remote never answered, a reset parks with a half
	// closed as well: the SYN starts it over, that half included.
	struct nat64state_value unanswered_half =
		session_value(100, 0x01020304, 40000);
	unanswered_half.wan_closed = true;
	unanswered_half.reset = true;
	fwmap_update_value_nat64state(
		&unanswered_half, &syn, false, sizeof(unanswered_half)
	);
	TEST_ASSERT(
		!unanswered_half.wan_closed,
		"a client SYN must forget the half of an unanswered session a "
		"reset parked"
	);
	TEST_ASSERT(
		unanswered_half.created_at == 110,
		"a client SYN must restamp an unanswered session a reset parked"
	);

	// The same from a stale layer.
	struct nat64state_value unanswered_half_stale =
		session_value(100, 0x01020304, 40000);
	unanswered_half_stale.wan_closed = true;
	unanswered_half_stale.reset = true;
	struct nat64state_value promoted_unanswered_half;
	fwmap_promote_value_nat64state(
		&promoted_unanswered_half,
		&syn,
		&unanswered_half_stale,
		sizeof(promoted_unanswered_half)
	);
	TEST_ASSERT(
		!promoted_unanswered_half.wan_closed,
		"a client SYN must forget the half of an unanswered session a "
		"reset parked in a stale layer"
	);
	TEST_ASSERT(
		promoted_unanswered_half.created_at == 110,
		"a client SYN must restamp an unanswered session a reset "
		"parked "
		"in a stale layer"
	);

	// A reset the SYN carries itself ends the session as well: the first
	// merge starts the connection over, and the second leaves it.
	struct nat64state_value live = session_value(100, 0x01020304, 40000);
	live.tcp_established = true;
	struct nat64state_value rst_syn = refresh_of(&live, 110);
	rst_syn.reopening = true;
	rst_syn.reset = true;
	fwmap_update_value_nat64state(&live, &rst_syn, false, sizeof(live));
	TEST_ASSERT(
		!live.tcp_established,
		"a client SYN carrying a reset must unestablish a live session"
	);
	TEST_ASSERT(
		live.created_at == 110,
		"a client SYN carrying a reset must restamp a live session"
	);
	TEST_ASSERT(
		live.reset,
		"a reset a client SYN carries must stay stored, its packet "
		"being the newest"
	);

	entry.lan_closed = true;
	entry.wan_closed = true;
	struct nat64state_value data = refresh_of(&entry, 120);
	data.tcp_established = true;
	fwmap_update_value_nat64state(&entry, &data, false, sizeof(entry));
	TEST_ASSERT(
		entry.lan_closed && entry.wan_closed,
		"a refresh that opens nothing must keep the closes"
	);
	TEST_ASSERT(
		entry.created_at == 110,
		"a refresh that opens nothing must not restamp the session"
	);
	TEST_ASSERT(
		entry.tcp_established,
		"the remote's answer must establish the reopened connection"
	);
	TEST_ASSERT(
		!entry.reopening,
		"a reopening must not outlast the refresh that carries it"
	);

	struct nat64state_value stale = session_value(100, 0x01020304, 40000);
	stale.tcp_established = true;
	stale.lan_closed = true;
	stale.wan_closed = true;
	struct nat64state_value fresh = refresh_of(&stale, 300);
	fresh.reopening = true;

	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.lan_closed && !promoted.wan_closed,
		"a reopening must forget the closes of the stale layer"
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a reopening must forget the establishment of the stale layer"
	);
	TEST_ASSERT(
		promoted.created_at == 300,
		"a reopening must stamp the promoted entry with the time of "
		"its "
		"SYN"
	);

	// The client's closing half alone is enough here as well.
	struct nat64state_value half_stale = stale;
	half_stale.wan_closed = false;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &half_stale, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.lan_closed,
		"a reopening must forget the half the stale layer had closed"
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a stale session the client has closed must lose its "
		"establishment"
	);

	// The latches the refresh carries are dropped here as well.
	struct nat64state_value carrying_fresh = fresh;
	carrying_fresh.tcp_established = true;
	carrying_fresh.lan_closed = true;
	carrying_fresh.wan_closed = true;
	fwmap_promote_value_nat64state(
		&promoted, &carrying_fresh, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a reopening must drop the establishment its refresh carries "
		"into a stale layer"
	);
	TEST_ASSERT(
		!promoted.lan_closed && !promoted.wan_closed,
		"a reopening must drop the closing halves its refresh carries "
		"into a stale layer"
	);

	// And a stale session only the remote has closed, no reset stored or
	// in the SYN's packet, is left as it is.
	struct nat64state_value remote_half_stale = stale;
	remote_half_stale.lan_closed = false;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &remote_half_stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"a client SYN must leave the closing half of the stale layer"
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a client SYN must not unestablish a stale session only the "
		"remote has closed"
	);
	TEST_ASSERT(
		promoted.created_at == 100,
		"a client SYN must not restamp a stale session only the remote "
		"has closed"
	);

	// A stale session a reset parked starts over here as well.
	struct nat64state_value parked_stale = stale;
	parked_stale.lan_closed = false;
	parked_stale.wan_closed = false;
	parked_stale.reset = true;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &parked_stale, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a stale session a reset parked must lose its establishment"
	);
	TEST_ASSERT(
		promoted.created_at == 300,
		"a client SYN must restamp a stale session a reset parked"
	);
	TEST_ASSERT(
		!promoted.reset, "a client SYN must not carry a stale reset"
	);

	// A half-closed session of the stale layer that a reset did not
	// park takes the SYN as its own packet here as well.
	struct nat64state_value touched_half_stale = parked_stale;
	touched_half_stale.wan_closed = true;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &touched_half_stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"a client SYN must keep the remote's half of a stale "
		"half-closed session a reset did not park"
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a client SYN must keep the establishment of a stale "
		"half-closed session a reset did not park"
	);
	TEST_ASSERT(
		promoted.created_at == 100,
		"a client SYN must not restamp a stale half-closed session a "
		"reset did not park"
	);
	TEST_ASSERT(
		!promoted.reset,
		"a client SYN must end the reset a stale half-closed session "
		"stored, a reset that did not park it"
	);

	struct nat64state_value live_stale =
		session_value(100, 0x01020304, 40000);
	live_stale.tcp_established = true;
	struct nat64state_value rst_fresh = refresh_of(&live_stale, 300);
	rst_fresh.reopening = true;
	rst_fresh.reset = true;
	fwmap_promote_value_nat64state(
		&promoted, &rst_fresh, &live_stale, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a client SYN carrying a reset must unestablish a live session "
		"of the stale layer"
	);
	TEST_ASSERT(
		promoted.created_at == 300,
		"a client SYN carrying a reset must restamp a live session of "
		"the stale layer"
	);

	// The SYN's own reset ends a stale session only the remote has
	// closed as well.
	struct nat64state_value remote_reset_stale = remote_half_stale;
	struct nat64state_value rst_on_remote_fresh =
		refresh_of(&remote_reset_stale, 300);
	rst_on_remote_fresh.reopening = true;
	rst_on_remote_fresh.reset = true;
	fwmap_promote_value_nat64state(
		&promoted,
		&rst_on_remote_fresh,
		&remote_reset_stale,
		sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a client SYN carrying a reset must unestablish a stale "
		"session "
		"only the remote has closed"
	);
	TEST_ASSERT(
		!promoted.wan_closed,
		"a client SYN carrying a reset must end the closing half the "
		"stale layer held"
	);

	fresh.reopening = false;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.lan_closed && promoted.wan_closed,
		"a promotion that opens nothing must keep the closes"
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a promotion that opens nothing must keep the establishment"
	);
	TEST_ASSERT(
		promoted.created_at == 100,
		"a promotion that opens nothing must keep the creation time"
	);
	TEST_ASSERT(
		!promoted.reopening,
		"a reopening must not outlast the promotion that carries it"
	);

	// The stale layer's own reopening is not carried either: the refresh
	// alone sets the flag, as with a reset.
	struct nat64state_value stale_syn =
		session_value(100, 0x01020304, 40000);
	stale_syn.reopening = true;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &stale_syn, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.reopening,
		"a stale reopening must not outlast the promotion that reads it"
	);
	return TEST_SUCCESS;
}

// Verifies that a client SYN on a session the client has not closed and no
// reset parked leaves it as it was, in an update as in a promotion.
//
// The SYN brings no latch of its own, a FIN in its packet included: what
// the session holds stays, and nothing else latches.
static int
run_live_session_survives_a_syn_test(void) {
	struct nat64state_value entry = session_value(100, 0x01020304, 40000);
	entry.tcp_established = true;

	// The refresh is shaped as a reopening and carries no establishment
	// of its own.
	struct nat64state_value syn = refresh_of(&entry, 110);
	syn.reopening = true;
	fwmap_update_value_nat64state(&entry, &syn, false, sizeof(entry));
	TEST_ASSERT(
		entry.tcp_established,
		"a client SYN must not unestablish a live session"
	);

	// The refresh carries latches of its own, a FIN in the SYN's packet
	// or the state of a read of the entry.
	struct nat64state_value carrying = syn;
	carrying.tcp_established = true;
	carrying.lan_closed = true;
	carrying.wan_closed = true;

	struct nat64state_value unanswered =
		session_value(100, 0x01020304, 40000);
	fwmap_update_value_nat64state(
		&unanswered, &carrying, false, sizeof(unanswered)
	);
	TEST_ASSERT(
		!unanswered.tcp_established,
		"a client SYN must bring no establishment of its own"
	);
	TEST_ASSERT(
		!unanswered.lan_closed && !unanswered.wan_closed,
		"a client SYN must bring no closing half of its own"
	);

	// A closing half the session holds is left as it is.
	struct nat64state_value remote_closed =
		session_value(100, 0x01020304, 40000);
	remote_closed.wan_closed = true;
	fwmap_update_value_nat64state(
		&remote_closed, &carrying, false, sizeof(remote_closed)
	);
	TEST_ASSERT(
		remote_closed.wan_closed,
		"a client SYN must leave the closing half the session held"
	);
	TEST_ASSERT(
		!remote_closed.lan_closed,
		"a client SYN must bring no lan close beside a wan close held"
	);

	struct nat64state_value stale = session_value(100, 0x01020304, 40000);
	stale.tcp_established = true;
	struct nat64state_value fresh = refresh_of(&stale, 300);
	fresh.reopening = true;

	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a client SYN must not unestablish a live session of the "
		"stale "
		"layer"
	);

	// The same from a stale layer, with a refresh carrying latches.
	struct nat64state_value carrying_fresh =
		refresh_of(&remote_closed, 300);
	carrying_fresh.reopening = true;
	carrying_fresh.tcp_established = true;
	carrying_fresh.lan_closed = true;
	fwmap_promote_value_nat64state(
		&promoted, &carrying_fresh, &remote_closed, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"a client SYN must leave the closing half the stale session "
		"held"
	);
	TEST_ASSERT(
		!promoted.lan_closed,
		"a client SYN must bring no lan close of its own to a stale "
		"layer"
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a client SYN must bring no establishment of its own to a "
		"stale "
		"layer"
	);
	return TEST_SUCCESS;
}

// Verifies that the same refresh written a second time, as the read-back
// of the update op does, changes nothing, whatever wrote the entry first.
//
// The shapes are those of the scenarios above. A client SYN carrying a
// FIN or a reset is the one that could differ: on a session the client
// has closed or a reset parked, the first merge drops the FIN with the
// connection before, and the second finds one it leaves as it is. A
// reset the SYN carries ends the session on the first merge already.
static int
run_second_merge_changes_nothing_test(void) {
	struct nat64state_value closed = closed_session();
	struct nat64state_value live = session_value(100, 0x01020304, 40000);
	live.tcp_established = true;

	struct nat64state_value data = refresh_of(&closed, 160);
	struct nat64state_value fin = refresh_of(&live, 110);
	fin.wan_closed = true;
	struct nat64state_value rst = refresh_of(&live, 110);
	rst.reset = true;
	struct nat64state_value syn = refresh_of(&live, 110);
	syn.reopening = true;
	syn.lan_closed = true;
	struct nat64state_value parked = session_value(100, 0x01020304, 40000);
	parked.tcp_established = true;
	parked.reset = true;
	struct nat64state_value syn_on_parked = refresh_of(&parked, 110);
	syn_on_parked.reopening = true;
	syn_on_parked.lan_closed = true;
	struct nat64state_value rst_syn = refresh_of(&live, 110);
	rst_syn.reopening = true;
	rst_syn.reset = true;
	// A connection begun in the stamp of the SYN that restarts it, which
	// the first merge dates a tick past.
	struct nat64state_value ended = session_value(100, 0x01020304, 40000);
	ended.lan_closed = true;
	struct nat64state_value own_stamp_syn = refresh_of(&ended, 100);
	own_stamp_syn.reopening = true;
	// A SYN made on finding no entry carries a creation time of its own.
	struct nat64state_value new_syn = session_value(160, 0, 0);
	new_syn.reopening = true;
	new_syn.lan_closed = true;
	struct nat64state_value older_syn = session_value(140, 0, 0);
	older_syn.reopening = true;
	older_syn.lan_closed = true;
	struct nat64state_value new_rst_syn = session_value(160, 0, 0);
	new_rst_syn.reopening = true;
	new_rst_syn.reset = true;

	const struct {
		const char *name;
		struct nat64state_value stored;
		struct nat64state_value refresh;
	} cases[] = {
		{"a data refresh of a closed session", closed, data},
		{"a FIN on a live session", live, fin},
		{"a reset on a live session", live, rst},
		{"a client SYN with a FIN on a live session", live, syn},
		{"a client SYN with a FIN on a session a reset parked",
		 parked,
		 syn_on_parked},
		{"a client SYN carrying a reset on a live session",
		 live,
		 rst_syn},
		{"a client SYN in the stamp of the connection it restarts",
		 ended,
		 own_stamp_syn},
		{"a client SYN carrying a reset on a live session, made on "
		 "finding no entry",
		 live,
		 new_rst_syn},
		{"a client SYN carrying a reset on a session a reset parked, "
		 "made on finding no entry",
		 parked,
		 new_rst_syn},
		{"a client SYN with a FIN on a closed session, made on finding "
		 "no entry",
		 closed,
		 new_syn},
		{"a client SYN with a FIN on a closed session, as the older "
		 "packet",
		 closed,
		 older_syn},
	};
	for (size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
		struct nat64state_value slot = cases[i].stored;
		fwmap_update_value_nat64state(
			&slot, &cases[i].refresh, false, sizeof(slot)
		);
		struct nat64state_value read_back = slot;
		fwmap_update_value_nat64state(
			&slot, &cases[i].refresh, false, sizeof(slot)
		);
		TEST_ASSERT(
			memcmp(&slot, &read_back, sizeof(slot)) == 0,
			"a second merge must leave the entry as the first did: "
			"%s",
			cases[i].name
		);

		struct nat64state_value promoted;
		fwmap_promote_value_nat64state(
			&promoted,
			&cases[i].refresh,
			&cases[i].stored,
			sizeof(promoted)
		);
		struct nat64state_value promoted_back = promoted;
		fwmap_update_value_nat64state(
			&promoted, &cases[i].refresh, false, sizeof(promoted)
		);
		TEST_ASSERT(
			memcmp(&promoted, &promoted_back, sizeof(promoted)) ==
				0,
			"a second merge must leave a promoted entry as the "
			"promotion did: %s",
			cases[i].name
		);

		struct nat64state_value promoted_again;
		fwmap_promote_value_nat64state(
			&promoted_again,
			&cases[i].refresh,
			&promoted,
			sizeof(promoted_again)
		);
		TEST_ASSERT(
			memcmp(&promoted_again, &promoted, sizeof(promoted)) ==
				0,
			"a second promotion must leave the entry as the first "
			"did: %s",
			cases[i].name
		);
	}

	// A client SYN with a FIN or a reset that made the session on finding
	// no entry is written a second time as it was the first.
	const struct {
		const char *name;
		struct nat64state_value refresh;
	} made_cases[] = {
		{"with a FIN", new_syn},
		{"carrying a reset", new_rst_syn},
	};
	for (size_t i = 0; i < sizeof(made_cases) / sizeof(made_cases[0]);
	     i++) {
		struct nat64state_value slot;
		fwmap_update_value_nat64state(
			&slot, &made_cases[i].refresh, true, sizeof(slot)
		);
		struct nat64state_value made = slot;
		fwmap_update_value_nat64state(
			&slot, &made_cases[i].refresh, false, sizeof(slot)
		);
		TEST_ASSERT(
			memcmp(&slot, &made, sizeof(slot)) == 0,
			"a second write must leave a session a client "
			"SYN %s made as the first did",
			made_cases[i].name
		);
	}
	return TEST_SUCCESS;
}

// Verifies that a refresh built before a reopening leaves the new
// connection as it is, in an update as in a promotion.
//
// The creation time is the mark: a refresh carries the one of the entry
// it was built from, and a client SYN that restarts a session stamps the
// entry with the time of its packet, or a tick past the old connection
// where the two share a stamp. The refresh leaves the new connection as
// it is, its time and TTL included, whichever packet is the newer.
static int
run_pre_reopening_refresh_leaves_the_restart_test(void) {
	struct nat64state_value entry = session_value(100, 0x01020304, 40000);
	entry.tcp_established = true;
	entry.lan_closed = true;
	entry.wan_closed = true;

	struct nat64state_value syn = refresh_of(&entry, 110);
	syn.reopening = true;
	fwmap_update_value_nat64state(&entry, &syn, false, sizeof(entry));
	struct nat64state_value just_reopened = entry;

	// A packet of the connection that ended was read before the SYN and
	// lands after it, carrying the state that connection had.
	struct nat64state_value late = refresh_of(&entry, 120);
	late.created_at = 100;
	late.last_ttl = 7;
	late.tcp_established = true;
	late.lan_closed = true;
	late.wan_closed = true;
	late.reset = true;
	fwmap_update_value_nat64state(&entry, &late, false, sizeof(entry));
	TEST_ASSERT(
		!entry.lan_closed,
		"a refresh of the connection that ended must not close the "
		"new connection on the lan side"
	);
	TEST_ASSERT(
		!entry.wan_closed,
		"a refresh of the connection that ended must not close the "
		"new connection on the wan side"
	);
	TEST_ASSERT(
		!entry.tcp_established,
		"a refresh of the connection that ended must not establish the "
		"new connection"
	);
	TEST_ASSERT(
		!entry.reset,
		"a reset of the connection that ended must not park the new "
		"connection"
	);
	TEST_ASSERT(
		entry.reopening,
		"a refresh of the connection that ended must not end the "
		"reopening "
		"the entry carries"
	);
	TEST_ASSERT(
		entry.created_at == 110,
		"a refresh of the connection that ended must not move the "
		"creation "
		"time"
	);
	TEST_ASSERT(
		entry.updated_at == 110,
		"a refresh of the connection that ended must leave the time "
		"of the entry alone"
	);
	TEST_ASSERT(
		entry.last_ttl == 42,
		"a refresh of the connection that ended must leave the TTL of "
		"the entry alone"
	);

	// A refresh of the new connection itself is merged as usual.
	struct nat64state_value fin = refresh_of(&entry, 130);
	fin.wan_closed = true;
	fwmap_update_value_nat64state(&entry, &fin, false, sizeof(entry));
	TEST_ASSERT(
		entry.wan_closed,
		"a refresh of the new connection must merge as usual"
	);
	TEST_ASSERT(
		!entry.lan_closed,
		"the refresh of the new connection must not bring the old "
		"close "
		"back"
	);

	// The same packet lands once more, now that a later one refreshed
	// the entry: it is the older packet, and the entry stays as it is.
	fwmap_update_value_nat64state(&entry, &late, false, sizeof(entry));
	TEST_ASSERT(
		entry.created_at == 110,
		"a refresh of another connection that is the older packet must "
		"not move the creation time"
	);
	TEST_ASSERT(
		!entry.lan_closed,
		"a refresh of another connection that is the older packet must "
		"not bring its lan close"
	);
	TEST_ASSERT(
		!entry.tcp_established,
		"a refresh of another connection that is the older packet must "
		"not bring its establishment"
	);
	TEST_ASSERT(
		!entry.reset,
		"a reset of another connection that is the older packet must "
		"not park the new connection"
	);
	TEST_ASSERT(
		entry.updated_at == 130,
		"a refresh of another connection must not move the time back"
	);
	TEST_ASSERT(
		entry.last_ttl == 42,
		"a refresh of another connection must not move the TTL back"
	);

	// A promotion finds the reopened connection in the stale layer and
	// the refresh made before it: the stale layer's connection stays.
	//
	// The refresh is the older packet here as well: the times stay the
	// stale layer's.
	struct nat64state_value stale = entry;
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &late, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.created_at == 110,
		"a refresh of the connection that ended must not move the "
		"creation "
		"time of the stale layer"
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a refresh of the connection that ended must not bring the "
		"establishment of its time back"
	);
	TEST_ASSERT(
		!promoted.lan_closed,
		"a refresh of the connection that ended must not bring the lan "
		"close of its time back"
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"the stale layer's own closing half must stay"
	);
	TEST_ASSERT(
		!promoted.reset,
		"a reset of the connection that ended must not park the stale "
		"layer"
	);
	TEST_ASSERT(
		promoted.updated_at == 130,
		"a refresh older than the stale layer's last one must not move "
		"the time back"
	);
	TEST_ASSERT(
		promoted.last_ttl == 42,
		"a refresh older than the stale layer's last one must not move "
		"the TTL back"
	);
	TEST_ASSERT(
		promoted.port == 40000,
		"the identity must still come from the stale layer"
	);

	// The stale layer's own reopening survives a refresh of the connection
	// that ended, and its time and TTL survive a newer one alike.
	fwmap_promote_value_nat64state(
		&promoted, &late, &just_reopened, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.reopening,
		"a refresh of the connection that ended must not end the "
		"reopening of the stale layer"
	);
	TEST_ASSERT(
		!promoted.wan_closed,
		"a refresh of the connection that ended must not bring the wan "
		"close of its time back"
	);
	TEST_ASSERT(
		promoted.updated_at == 110,
		"a refresh of the connection that ended must leave the time of "
		"the stale layer alone"
	);
	TEST_ASSERT(
		promoted.last_ttl == 42,
		"a refresh of the connection that ended must leave the TTL of "
		"the stale layer alone"
	);
	return TEST_SUCCESS;
}

// Verifies that a refresh a packet made on finding no entry merges as a
// refresh of the session stored, in an update as in a promotion.
//
// The table merges only onto an entry live at the refresh's stamp,
// which the packet's own lookup missed: here a packet of the same
// session committed the entry after that lookup. Each refresh is
// stamped after the entry began, so the session keeps its creation
// time and its establishment; a client SYN restarts only a session the
// client has closed or a reset parked, and the packet times order the
// two as they order any two refreshes.
static int
run_no_entry_refresh_merges_as_its_session_test(void) {
	struct nat64state_value entry = session_value(100, 0x01020304, 40000);
	entry.tcp_established = true;
	entry.lan_closed = true;
	entry.wan_closed = true;
	entry.reset = true;

	// The refresh is a session a client SYN just made, which found no
	// entry.
	struct nat64state_value syn = session_value(200, 0, 0);
	syn.reopening = true;
	syn.last_ttl = 7;
	fwmap_update_value_nat64state(&entry, &syn, false, sizeof(entry));
	TEST_ASSERT(
		!entry.lan_closed,
		"a SYN made on finding no entry must not keep the lan close of "
		"the session the client closed"
	);
	TEST_ASSERT(
		!entry.wan_closed,
		"a SYN made on finding no entry must not keep the wan close of "
		"the session the client closed"
	);
	TEST_ASSERT(
		!entry.tcp_established,
		"a SYN made on finding no entry must not keep the "
		"establishment "
		"of the session the client closed"
	);
	TEST_ASSERT(
		!entry.reset,
		"a SYN made on finding no entry must not keep a parked reset"
	);
	TEST_ASSERT(
		entry.reopening,
		"a SYN made on finding no entry marks the entry"
	);
	TEST_ASSERT(
		entry.created_at == 200,
		"a SYN made on finding no entry must date the new connection "
		"from its own time"
	);
	TEST_ASSERT(
		entry.updated_at == 200,
		"a refresh made on finding no entry must bring its own time"
	);
	TEST_ASSERT(
		entry.last_ttl == 7,
		"a refresh made on finding no entry must bring its own TTL"
	);

	// A session the client has not closed and no reset parked keeps its
	// establishment and its creation time: the SYN is its own packet.
	struct nat64state_value live = session_value(100, 0x01020304, 40000);
	live.tcp_established = true;
	fwmap_update_value_nat64state(&live, &syn, false, sizeof(live));
	TEST_ASSERT(
		live.tcp_established,
		"a SYN made on finding no entry must not unestablish a live "
		"session"
	);
	TEST_ASSERT(
		live.created_at == 100,
		"a refresh made on finding no entry must keep the creation "
		"time "
		"of a live session"
	);

	// One a reset parked starts over here as well.
	struct nat64state_value parked = session_value(100, 0x01020304, 40000);
	parked.tcp_established = true;
	parked.reset = true;
	fwmap_update_value_nat64state(&parked, &syn, false, sizeof(parked));
	TEST_ASSERT(
		!parked.tcp_established,
		"a SYN made on finding no entry must not keep the "
		"establishment of a session a reset parked"
	);
	TEST_ASSERT(
		parked.created_at == 200,
		"a SYN made on finding no entry must date from its own "
		"time a session a reset parked"
	);

	// The remote's answer missed the entry and lands after a later
	// packet of the session.
	//
	// It is the older packet: the session takes the establishment it
	// brings and keeps the time of its newest packet, with the TTL the
	// answer asked for, the established timeout it leaves the session
	// aging on.
	struct nat64state_value first = session_value(100, 0x01020304, 40000);
	struct nat64state_value data = refresh_of(&first, 130);
	fwmap_update_value_nat64state(&first, &data, false, sizeof(first));

	const uint64_t established_ttl = 7440ull * 1000000000ull;
	struct nat64state_value answer = session_value(120, 0, 0);
	answer.tcp_established = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &first, &answer, 120, established_ttl
		) == established_ttl,
		"the remote's answer, the older packet, must ask for the "
		"whole timeout"
	);
	answer.last_ttl = established_ttl;
	fwmap_update_value_nat64state(&first, &answer, false, sizeof(first));
	TEST_ASSERT(
		first.tcp_established,
		"an answer that missed the entry must still establish the "
		"session"
	);
	TEST_ASSERT(
		first.created_at == 100,
		"an older refresh made on finding no entry must keep the "
		"creation "
		"time"
	);
	TEST_ASSERT(
		first.updated_at == 130,
		"an answer that missed the entry must not move the time back"
	);
	TEST_ASSERT(
		first.last_ttl == established_ttl,
		"an answer that missed the entry must bring the TTL it asked "
		"for"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &first, &answer, 120, established_ttl
		) == established_ttl + 10,
		"the read-back of an answer that missed the entry must ask for "
		"the established timeout from the entry's time"
	);

	// An older packet that carries the establishment it read brings no
	// TTL.
	struct nat64state_value latched = refresh_of(&first, 110);
	latched.tcp_established = true;
	latched.last_ttl = 7;
	fwmap_update_value_nat64state(&first, &latched, false, sizeof(first));
	TEST_ASSERT(
		first.last_ttl == established_ttl,
		"an older packet that carries the establishment it read must "
		"not "
		"move the TTL"
	);

	// The other order: the answer's refresh is stored, and a later
	// packet of the session that missed it lands on it.
	struct nat64state_value established = session_value(120, 0, 0);
	established.tcp_established = true;
	struct nat64state_value late = session_value(130, 0, 0);
	fwmap_update_value_nat64state(
		&established, &late, false, sizeof(established)
	);
	TEST_ASSERT(
		established.tcp_established,
		"a later packet that missed the entry must not unestablish the "
		"session"
	);
	TEST_ASSERT(
		established.created_at == 120,
		"a later packet that missed the entry must keep the creation "
		"time"
	);
	TEST_ASSERT(
		established.updated_at == 130,
		"a later packet that missed the entry must bring its time"
	);

	// The same from a stale layer, whose identity still wins.
	struct nat64state_value stale = session_value(100, 0x01020304, 40000);
	stale.tcp_established = true;
	stale.lan_closed = true;
	stale.wan_closed = true;
	stale.reset = true;
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &syn, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.created_at == 200,
		"a SYN made on finding no entry must date the new connection "
		"from "
		"its own time in a stale layer"
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a SYN made on finding no entry must not keep the "
		"establishment "
		"of the stale session the client closed"
	);
	TEST_ASSERT(
		!promoted.lan_closed,
		"a SYN made on finding no entry must not keep the lan close of "
		"the stale session the client closed"
	);
	TEST_ASSERT(
		!promoted.wan_closed,
		"a SYN made on finding no entry must not keep the wan close of "
		"the stale session the client closed"
	);
	TEST_ASSERT(
		!promoted.reset,
		"a SYN made on finding no entry must not keep a parked reset "
		"of a "
		"stale session"
	);
	TEST_ASSERT(
		promoted.reopening,
		"a SYN made on finding no entry marks a promoted entry"
	);
	TEST_ASSERT(
		promoted.port == 40000,
		"a refresh made on finding no entry must still take the stale "
		"layer's identity"
	);

	// A stale layer's session that the client has not closed and no reset
	// parked keeps its establishment too.
	struct nat64state_value live_stale =
		session_value(100, 0x01020304, 40000);
	live_stale.tcp_established = true;
	fwmap_promote_value_nat64state(
		&promoted, &syn, &live_stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a SYN made on finding no entry must not unestablish a stale "
		"session"
	);
	TEST_ASSERT(
		promoted.created_at == 100,
		"a refresh made on finding no entry must keep the creation "
		"time "
		"of a stale session"
	);
	TEST_ASSERT(
		promoted.reopening,
		"a SYN made on finding no entry marks a promoted live entry"
	);

	// The answer that missed the entry and the later packet, against a
	// stale layer.
	struct nat64state_value refreshed =
		session_value(100, 0x01020304, 40000);
	refreshed.updated_at = 130;
	fwmap_promote_value_nat64state(
		&promoted, &answer, &refreshed, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"an answer that missed the stale layer must still establish "
		"the "
		"session"
	);
	TEST_ASSERT(
		promoted.created_at == 100,
		"an older refresh made on finding no entry must keep the "
		"creation "
		"time of the stale layer"
	);
	TEST_ASSERT(
		promoted.updated_at == 130,
		"an answer that missed the stale layer must not move its time "
		"back"
	);
	TEST_ASSERT(
		promoted.last_ttl == established_ttl,
		"an answer that missed the stale layer must bring the TTL it "
		"asked for"
	);

	struct nat64state_value answered = session_value(120, 0, 0);
	answered.tcp_established = true;
	fwmap_promote_value_nat64state(
		&promoted, &late, &answered, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a later packet that missed the stale layer must not "
		"unestablish it"
	);
	TEST_ASSERT(
		promoted.created_at == 120,
		"a later packet that missed the stale layer must keep its "
		"creation "
		"time"
	);
	TEST_ASSERT(
		promoted.updated_at == 130,
		"a later packet that missed the stale layer must bring its time"
	);
	return TEST_SUCCESS;
}

// Verifies that the remote's answer, landing as the older packet, brings
// its TTL only where the merge leaves the session aging as established.
//
// A newer packet that parked the session with a reset, or closed it,
// leaves the deadline it set: the answer establishes the session and keeps
// the stored TTL. A half the client closed before a reset parked a session
// the remote had not answered ages as established once the answer lands,
// and there the answer brings its TTL. An older packet that carries the
// establishment it read is no answer. An update and a promotion both
// behave so.
static int
run_older_answer_brings_ttl_to_an_established_session_test(void) {
	const uint64_t sec = 1000000000ull;
	const uint64_t established_ttl = 7440 * sec;
	// The remote's answer at 120, landing behind a newer packet: it asked
	// for the timeout of an established session.
	struct nat64state_value answer = session_value(120, 0, 0);
	answer.tcp_established = true;
	answer.last_ttl = established_ttl;

	// A reset at 130 parked a session the remote had not answered.
	struct nat64state_value parked = session_value(100, 0x01020304, 40000);
	parked.reset = true;
	parked.updated_at = 130;
	parked.last_ttl = 7 * sec;
	fwmap_update_value_nat64state(&parked, &answer, false, sizeof(parked));
	TEST_ASSERT(
		parked.tcp_established,
		"the remote's answer, the older packet, must still establish "
		"a session a reset parked"
	);
	TEST_ASSERT(
		parked.reset,
		"the remote's answer, the older packet, must keep the reset "
		"a session is parked on"
	);
	TEST_ASSERT(
		parked.updated_at == 130,
		"the remote's answer, the older packet, must not move the "
		"time of a session a reset parked"
	);
	TEST_ASSERT(
		parked.last_ttl == 7 * sec,
		"the remote's answer, the older packet, must bring no TTL "
		"onto a session a reset parked"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked, &answer, 130, established_ttl
		) == 7 * sec,
		"the read-back of the remote's answer must ask for the time "
		"left to the deadline a reset left"
	);

	// The same from a stale layer.
	struct nat64state_value stale_parked =
		session_value(100, 0x01020304, 40000);
	stale_parked.reset = true;
	stale_parked.updated_at = 130;
	stale_parked.last_ttl = 7 * sec;
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &answer, &stale_parked, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"the remote's answer, the older packet, must still establish "
		"a session a reset parked in a stale layer"
	);
	TEST_ASSERT(
		promoted.reset,
		"the remote's answer, the older packet, must keep the reset "
		"a stale layer's session is parked on"
	);
	TEST_ASSERT(
		promoted.updated_at == 130,
		"the remote's answer, the older packet, must not move the "
		"time of a session a reset parked in a stale layer"
	);
	TEST_ASSERT(
		promoted.last_ttl == 7 * sec,
		"the remote's answer, the older packet, must bring no TTL "
		"onto a session a reset parked in a stale layer"
	);

	// Both ends closed a session the remote had not answered.
	struct nat64state_value shut = session_value(100, 0x01020304, 40000);
	shut.lan_closed = true;
	shut.wan_closed = true;
	shut.updated_at = 130;
	shut.last_ttl = 5 * sec;
	fwmap_update_value_nat64state(&shut, &answer, false, sizeof(shut));
	TEST_ASSERT(
		shut.tcp_established,
		"the remote's answer, the older packet, must still establish "
		"a session both ends closed"
	);
	TEST_ASSERT(
		shut.lan_closed && shut.wan_closed,
		"the remote's answer, the older packet, must keep both closes"
	);
	TEST_ASSERT(
		shut.updated_at == 130,
		"the remote's answer, the older packet, must not move the "
		"time of a session both ends closed"
	);
	TEST_ASSERT(
		shut.last_ttl == 5 * sec,
		"the remote's answer, the older packet, must bring no TTL "
		"onto a session both ends closed"
	);

	// The same from a stale layer.
	struct nat64state_value stale_shut =
		session_value(100, 0x01020304, 40000);
	stale_shut.lan_closed = true;
	stale_shut.wan_closed = true;
	stale_shut.updated_at = 130;
	stale_shut.last_ttl = 5 * sec;
	fwmap_promote_value_nat64state(
		&promoted, &answer, &stale_shut, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"the remote's answer, the older packet, must still establish "
		"a session both ends closed in a stale layer"
	);
	TEST_ASSERT(
		promoted.lan_closed && promoted.wan_closed,
		"the remote's answer, the older packet, must keep both closes "
		"of a stale layer's session"
	);
	TEST_ASSERT(
		promoted.last_ttl == 5 * sec,
		"the remote's answer, the older packet, must bring no TTL "
		"onto a session both ends closed in a stale layer"
	);

	// The client closed its half of a session the remote had not
	// answered before a reset parked it: the answer brings its TTL.
	//
	// Once the answer establishes the session, that reset is one of its
	// packets and parks nothing.
	struct nat64state_value half = session_value(100, 0x01020304, 40000);
	half.lan_closed = true;
	half.reset = true;
	half.updated_at = 130;
	half.last_ttl = 7 * sec;
	fwmap_update_value_nat64state(&half, &answer, false, sizeof(half));
	TEST_ASSERT(
		half.tcp_established,
		"the remote's answer, the older packet, must establish a "
		"half-closed session a reset parked"
	);
	TEST_ASSERT(
		half.lan_closed && !half.wan_closed,
		"the remote's answer, the older packet, must keep the half "
		"the client closed"
	);
	TEST_ASSERT(
		half.reset,
		"the remote's answer, the older packet, must keep the reset "
		"of a half-closed session"
	);
	TEST_ASSERT(
		half.updated_at == 130,
		"the remote's answer, the older packet, must not move the "
		"time of a half-closed session"
	);
	TEST_ASSERT(
		half.last_ttl == established_ttl,
		"the remote's answer, the older packet, must bring its TTL "
		"onto a session half the client closed"
	);

	// The same from a stale layer.
	struct nat64state_value stale_half =
		session_value(100, 0x01020304, 40000);
	stale_half.lan_closed = true;
	stale_half.reset = true;
	stale_half.updated_at = 130;
	stale_half.last_ttl = 7 * sec;
	fwmap_promote_value_nat64state(
		&promoted, &answer, &stale_half, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"the remote's answer, the older packet, must establish a "
		"half-closed session a reset parked in a stale layer"
	);
	TEST_ASSERT(
		promoted.lan_closed && !promoted.wan_closed,
		"the remote's answer, the older packet, must keep the half "
		"the client closed in a stale layer"
	);
	TEST_ASSERT(
		promoted.reset,
		"the remote's answer, the older packet, must keep the reset "
		"of a half-closed session in a stale layer"
	);
	TEST_ASSERT(
		promoted.last_ttl == established_ttl,
		"the remote's answer, the older packet, must bring its TTL "
		"onto a half-closed session of a stale layer"
	);

	// An older packet that carries the establishment it read is no
	// answer: it brings no TTL into a stale layer either.
	struct nat64state_value established =
		session_value(100, 0x01020304, 40000);
	established.tcp_established = true;
	established.updated_at = 130;
	established.last_ttl = 7 * sec;
	fwmap_promote_value_nat64state(
		&promoted, &answer, &established, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.last_ttl == 7 * sec,
		"an older packet that carries the establishment it read must "
		"not move the TTL of a stale layer"
	);
	return TEST_SUCCESS;
}

// Verifies that a refresh built before a reopening leaves every latch
// of the connection stored alone, whichever packet is the newer.
//
// The creation time is the mark: the refresh speaks for the connection
// that ended, so the entry loses none of its own latches and keeps its
// time and TTL. An update and a promotion both behave so.
static int
run_pre_reopening_refresh_leaves_the_stored_latches_test(void) {
	// A reset of the connection that ended lands as the newer one,
	// stamped after the last packet of the connection stored.
	//
	// It parks nothing, and moves neither time nor TTL.
	struct nat64state_value late = session_value(160, 0, 0);
	late.created_at = 100;
	late.last_ttl = 9;
	late.reset = true;

	struct nat64state_value entry = closed_session();
	fwmap_update_value_nat64state(&entry, &late, false, sizeof(entry));
	TEST_ASSERT(
		entry.created_at == 110,
		"a refresh of another connection must not move the creation "
		"time"
	);
	TEST_ASSERT(
		entry.tcp_established,
		"a refresh of another connection must not unestablish the "
		"connection stored"
	);
	TEST_ASSERT(
		entry.lan_closed,
		"a refresh of another connection must leave the lan half "
		"of the connection stored closed"
	);
	TEST_ASSERT(
		entry.wan_closed,
		"a refresh of another connection must leave the wan half "
		"of the connection stored closed"
	);
	TEST_ASSERT(
		!entry.reset,
		"a newer packet of another connection must leave the reset of "
		"the connection stored alone"
	);
	TEST_ASSERT(
		entry.updated_at == 150,
		"a newer packet of another connection must leave the time of "
		"the connection stored alone"
	);
	TEST_ASSERT(
		entry.last_ttl == 42,
		"a newer packet of another connection must leave the TTL "
		"of the connection stored alone"
	);

	struct nat64state_value promoted;
	struct nat64state_value stale = closed_session();
	fwmap_promote_value_nat64state(
		&promoted, &late, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.created_at == 110,
		"a refresh of another connection must not move the creation "
		"time of the stale layer"
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a refresh of another connection must not unestablish the "
		"stale "
		"layer"
	);
	TEST_ASSERT(
		promoted.lan_closed,
		"a refresh of another connection must leave the lan half "
		"of the stale layer closed"
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"a refresh of another connection must leave the wan half "
		"of the stale layer closed"
	);
	TEST_ASSERT(
		!promoted.reset,
		"a newer packet of another connection must leave the reset of "
		"the stale layer alone"
	);
	TEST_ASSERT(
		promoted.updated_at == 150,
		"a newer packet of another connection must leave the time of "
		"the stale layer alone"
	);
	TEST_ASSERT(
		promoted.last_ttl == 42,
		"a newer packet of another connection must leave the TTL of "
		"the stale layer alone"
	);

	// A data packet of that connection landing as the older one leaves
	// the times, and the reset, as they are.
	struct nat64state_value early = session_value(140, 0, 0);
	early.created_at = 100;
	early.last_ttl = 9;

	struct nat64state_value stored = closed_session();
	fwmap_update_value_nat64state(&stored, &early, false, sizeof(stored));
	TEST_ASSERT(
		stored.created_at == 110,
		"an older packet of another connection must not move the "
		"creation time"
	);
	TEST_ASSERT(
		stored.tcp_established,
		"an older packet of another connection must not unestablish "
		"the "
		"connection stored"
	);
	TEST_ASSERT(
		stored.lan_closed,
		"an older packet of another connection must leave the lan half "
		"of the connection stored closed"
	);
	TEST_ASSERT(
		stored.wan_closed,
		"an older packet of another connection must leave the wan half "
		"of the connection stored closed"
	);
	TEST_ASSERT(
		!stored.reset,
		"an older packet of another connection must leave the reset of "
		"the connection stored alone"
	);
	TEST_ASSERT(
		stored.updated_at == 150,
		"an older packet of another connection must not move the time "
		"back"
	);
	TEST_ASSERT(
		stored.last_ttl == 42,
		"an older packet of another connection must not move the TTL "
		"back"
	);

	stale = closed_session();
	fwmap_promote_value_nat64state(
		&promoted, &early, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.created_at == 110,
		"an older packet of another connection must not move the "
		"creation time of the stale layer"
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"an older packet of another connection must not unestablish "
		"the "
		"stale layer"
	);
	TEST_ASSERT(
		promoted.lan_closed,
		"an older packet of another connection must leave the lan half "
		"of the stale layer closed"
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"an older packet of another connection must leave the wan half "
		"of the stale layer closed"
	);
	TEST_ASSERT(
		!promoted.reset,
		"an older packet of another connection must leave the reset of "
		"a stale layer alone"
	);
	TEST_ASSERT(
		promoted.updated_at == 150,
		"an older packet of another connection must not move the time "
		"of "
		"a stale entry back"
	);
	TEST_ASSERT(
		promoted.last_ttl == 42,
		"an older packet of another connection must not move the TTL "
		"of a "
		"stale entry back"
	);
	return TEST_SUCCESS;
}

// Verifies that a packet no timer is reset on asks for the time left.
//
// Such are the first FIN of an answered session, where it leaves a half
// open and no reset parked it (even if the FIN's packet carries a reset),
// and a packet of an unanswered session that is no SYN or answer: RFC
// 6146 3.5.2.2 resets no timer for them, while every packet of a
// half-closed answered session and of a session that is no TCP session
// does. The entry's deadline stands, on the first ask and on read-back.
static int
run_packet_resetting_no_timer_asks_time_left_test(void) {
	const uint64_t transitory = 240ull * 1000000000ull;
	const uint64_t established = 7440ull * 1000000000ull;
	// An answered session, created and last refreshed at 100.
	struct nat64state_value live = session_value(100, 0x01020304, 40000);
	live.tcp_established = true;
	live.last_ttl = established;
	// The client's FIN, and the remote's.
	struct nat64state_value lan_fin = refresh_of(&live, 110);
	lan_fin.lan_closed = true;
	struct nat64state_value wan_fin = refresh_of(&live, 110);
	wan_fin.wan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &lan_fin, 110, established
		) == established - 10,
		"a FIN that leaves a half of an answered session open must ask "
		"only for the time left"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &wan_fin, 110, established
		) == established - 10,
		"the remote's FIN that leaves a half of an answered session "
		"open must ask only for the time left"
	);
	// The entry takes the FIN's time and the TTL it asked for, and the
	// first-FIN mark keeps its read-back from resetting the timer.
	lan_fin.first_fin = true;
	lan_fin.last_ttl = established - 10;
	fwmap_update_value_nat64state(&live, &lan_fin, false, sizeof(live));
	TEST_ASSERT(
		live.updated_at == 110 && live.last_ttl == established - 10,
		"the entry must take the FIN's time and the TTL it asked for"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &lan_fin, 110, established
		) == established - 10,
		"the read-back of a first FIN must keep asking for the time "
		"left after its insert latched the half"
	);

	// A packet of the half-closed session refreshes it, one carrying
	// the half it read closed alike.
	struct nat64state_value data = refresh_of(&live, 120);
	struct nat64state_value carrying = data;
	carrying.lan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &data, 120, established
		) == established,
		"a packet of a half-closed session must ask for the whole "
		"timeout"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &carrying, 120, established
		) == established,
		"a packet that carries the half it read closed must ask for "
		"the whole timeout"
	);

	// A FIN that closes the session asks for the timeout of the lifetime
	// its merge leaves, the transitory one, on the first ask and read-back.
	struct nat64state_value last_fin = refresh_of(&live, 120);
	last_fin.wan_closed = true;
	last_fin.first_fin = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &last_fin, 120, transitory
		) == transitory,
		"a FIN that closes the session must ask for the transitory "
		"timeout"
	);
	struct nat64state_value shut_live = live;
	last_fin.last_ttl = transitory;
	fwmap_update_value_nat64state(
		&shut_live, &last_fin, false, sizeof(shut_live)
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &shut_live, &last_fin, 120, transitory
		) == transitory,
		"the read-back of a closing FIN must keep the transitory "
		"timeout"
	);

	// A FIN closing the session asks for the transitory timeout with a
	// reset in its packet alike.
	struct nat64state_value rst_fin = refresh_of(&live, 130);
	rst_fin.reset = true;
	rst_fin.wan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &rst_fin, 130, transitory
		) == transitory,
		"a FIN closing the session must ask for the transitory timeout "
		"with a reset in its packet"
	);

	// A reset in the FIN's own packet is no exception: the first
	// transition is the FIN's, and it resets no timer, on read-back alike.
	struct nat64state_value open = session_value(100, 0x01020304, 40000);
	open.tcp_established = true;
	open.last_ttl = established;
	struct nat64state_value rst_half = refresh_of(&open, 110);
	rst_half.reset = true;
	rst_half.lan_closed = true;
	rst_half.first_fin = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &open, &rst_half, 110, established
		) == established - 10,
		"a FIN in a packet carrying a reset must leave the timer of an "
		"answered session it leaves half open alone"
	);
	rst_half.last_ttl = established - 10;
	fwmap_update_value_nat64state(&open, &rst_half, false, sizeof(open));
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &open, &rst_half, 110, established
		) == established - 10,
		"the read-back of a first FIN carrying a reset must leave the "
		"timer alone after its insert latched the half"
	);

	// A FIN the client sends on a session the remote has closed
	// closes it as well.
	struct nat64state_value remote_closed =
		session_value(100, 0x01020304, 40000);
	remote_closed.tcp_established = true;
	remote_closed.wan_closed = true;
	struct nat64state_value closing_fin = refresh_of(&remote_closed, 110);
	closing_fin.lan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP,
			&remote_closed,
			&closing_fin,
			110,
			transitory
		) == transitory,
		"a FIN that closes a session the remote has closed must ask "
		"for the transitory timeout"
	);

	// A FIN on a parked session ends parking; with a reset, it keeps the
	// parked deadline on the first ask and on read-back alike.
	struct nat64state_value parked = session_value(100, 0x01020304, 40000);
	parked.tcp_established = true;
	parked.reset = true;
	parked.last_ttl = transitory;
	struct nat64state_value fin_on_parked = refresh_of(&parked, 110);
	fin_on_parked.lan_closed = true;
	fin_on_parked.first_fin = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked, &fin_on_parked, 110, established
		) == established,
		"a FIN that ends the parking of an answered session must ask "
		"for the whole timeout"
	);
	struct nat64state_value unparked = parked;
	fin_on_parked.last_ttl = established;
	fwmap_update_value_nat64state(
		&unparked, &fin_on_parked, false, sizeof(unparked)
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &unparked, &fin_on_parked, 110, established
		) == established,
		"the read-back of a FIN that ended parking must keep the whole "
		"timeout"
	);
	struct nat64state_value rst_fin_parked = refresh_of(&parked, 110);
	rst_fin_parked.lan_closed = true;
	rst_fin_parked.reset = true;
	rst_fin_parked.first_fin = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked, &rst_fin_parked, 110, established
		) == transitory - 10,
		"a FIN carrying a reset on a parked session must keep the "
		"parked deadline"
	);
	struct nat64state_value kept_parked = parked;
	rst_fin_parked.last_ttl = transitory - 10;
	fwmap_update_value_nat64state(
		&kept_parked, &rst_fin_parked, false, sizeof(kept_parked)
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP,
			&kept_parked,
			&rst_fin_parked,
			110,
			established
		) == transitory - 10,
		"the read-back of a FIN carrying a reset on a parked session "
		"must keep the parked deadline"
	);

	// A session the remote has not answered: no packet resets its
	// timer but the client's SYN and the remote's answer.
	struct nat64state_value unanswered =
		session_value(100, 0x01020304, 40000);
	unanswered.last_ttl = transitory;
	struct nat64state_value ack = refresh_of(&unanswered, 110);
	struct nat64state_value rst = ack;
	rst.reset = true;
	struct nat64state_value fin = ack;
	fin.lan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &unanswered, &ack, 110, transitory
		) == transitory - 10,
		"a packet that is neither a SYN nor a reset must ask only for "
		"the time left while the remote has not answered"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &unanswered, &rst, 110, transitory
		) == transitory - 10,
		"a reset must ask only for the time left while the remote has "
		"not answered"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &unanswered, &fin, 110, transitory
		) == transitory - 10,
		"a FIN must ask only for the time left while the remote has "
		"not answered"
	);
	// A FIN that read an unanswered session leaves the first-FIN mark
	// clear: read-back keeps the deadline, or resets the timer if answered.
	struct nat64state_value still_unanswered = unanswered;
	fin.last_ttl = transitory - 10;
	fwmap_update_value_nat64state(
		&still_unanswered, &fin, false, sizeof(still_unanswered)
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &still_unanswered, &fin, 110, transitory
		) == transitory - 10,
		"a FIN without the first-FIN mark must still keep the deadline "
		"on read-back while the session remains unanswered"
	);
	struct nat64state_value raced_answer = unanswered;
	struct nat64state_value early_synack = refresh_of(&unanswered, 105);
	early_synack.tcp_established = true;
	early_synack.last_ttl = established;
	fwmap_update_value_nat64state(
		&raced_answer, &early_synack, false, sizeof(raced_answer)
	);
	fwmap_update_value_nat64state(
		&raced_answer, &fin, false, sizeof(raced_answer)
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &raced_answer, &fin, 110, established
		) == established,
		"a FIN that read an unanswered session must restore the "
		"established timeout on read-back when a remote answer raced in"
	);
	struct nat64state_value syn = ack;
	syn.reopening = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &unanswered, &syn, 110, transitory
		) == transitory,
		"the client's SYN must ask for the whole timeout while the "
		"remote has not answered"
	);
	struct nat64state_value answer = ack;
	answer.tcp_established = true;
	struct nat64state_value answer_fin = answer;
	answer_fin.wan_closed = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &unanswered, &answer, 110, established
		) == established,
		"the remote's answer must ask for the whole timeout"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &unanswered, &answer_fin, 110, established
		) == established,
		"the remote's answer must ask for the whole timeout, a FIN in "
		"its packet aside"
	);

	// An older answer on a session the client has half closed asks for
	// the whole timeout as well: a half of it stays open.
	struct nat64state_value half_closed =
		session_value(100, 0x01020304, 40000);
	half_closed.lan_closed = true;
	half_closed.updated_at = 130;
	half_closed.last_ttl = transitory;
	struct nat64state_value half_answer = refresh_of(&half_closed, 120);
	half_answer.tcp_established = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP,
			&half_closed,
			&half_answer,
			120,
			established
		) == established,
		"an older answer on a session the client has half closed must "
		"ask for the whole timeout"
	);

	// An answer on a session a reset parked ends the parking, and
	// resets the timer.
	struct nat64state_value parked_open =
		session_value(100, 0x01020304, 40000);
	parked_open.reset = true;
	struct nat64state_value unparking = refresh_of(&parked_open, 110);
	unparking.tcp_established = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &parked_open, &unparking, 110, established
		) == established,
		"an answer on a session a reset parked must ask for the whole "
		"timeout"
	);

	// An answer landing on a session both ends closed before it asks
	// for the time left.
	struct nat64state_value shut_unanswered = session_value(100, 0, 0);
	shut_unanswered.lan_closed = true;
	shut_unanswered.wan_closed = true;
	struct nat64state_value late_answer = refresh_of(&shut_unanswered, 110);
	late_answer.tcp_established = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP,
			&shut_unanswered,
			&late_answer,
			110,
			transitory
		) == 42 - 10,
		"an answer on a session both ends closed must ask only for the "
		"time left"
	);

	// An older answer on a session a reset parked asks for the time left.
	struct nat64state_value parked_unanswered = session_value(100, 0, 0);
	parked_unanswered.updated_at = 130;
	parked_unanswered.last_ttl = transitory;
	parked_unanswered.reset = true;
	struct nat64state_value older_answer =
		refresh_of(&parked_unanswered, 110);
	older_answer.tcp_established = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP,
			&parked_unanswered,
			&older_answer,
			110,
			established
		) == transitory + 20,
		"an older answer on a session a reset parked must ask only for "
		"the time left"
	);

	// A session that is no TCP session is refreshed by every packet.
	const uint64_t udp_timeout = 300ull * 1000000000ull;
	struct nat64state_value udp = session_value(100, 0x01020304, 40000);
	struct nat64state_value udp_packet = refresh_of(&udp, 110);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_UDP, &udp, &udp_packet, 110, udp_timeout
		) == udp_timeout,
		"a packet of a session that is no TCP session must ask for the "
		"whole timeout"
	);
	return TEST_SUCCESS;
}

// Verifies that a refresh of the same stamp as the entry's last refresh
// is not the older packet, in an update as in a promotion.
//
// Two packets of one burst share a stamp, and the one read later still
// comes second: a client SYN restarts a session the client closed in
// the same burst, a reset parks the session, and a client SYN that found
// no entry restarts such a session as well.
static int
run_same_stamp_refresh_test(void) {
	// The client closed its half and opened again within one burst.
	struct nat64state_value entry = session_value(100, 0x01020304, 40000);
	entry.tcp_established = true;
	struct nat64state_value fin = refresh_of(&entry, 120);
	fin.lan_closed = true;
	fwmap_update_value_nat64state(&entry, &fin, false, sizeof(entry));
	struct nat64state_value closed = entry;

	struct nat64state_value syn = refresh_of(&entry, 120);
	syn.reopening = true;
	fwmap_update_value_nat64state(&entry, &syn, false, sizeof(entry));
	TEST_ASSERT(
		!entry.lan_closed,
		"a SYN of the FIN's own stamp must restart the session the "
		"client closed"
	);
	TEST_ASSERT(
		entry.created_at == 120,
		"a SYN of the FIN's own stamp must restamp the session"
	);

	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &syn, &closed, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.lan_closed,
		"a SYN of the FIN's own stamp must restart the stale session"
	);
	TEST_ASSERT(
		promoted.created_at == 120,
		"a SYN of the FIN's own stamp must restamp the stale session"
	);

	// A reset read after a data packet of the same stamp parks the
	// session.
	struct nat64state_value live = session_value(100, 0x01020304, 40000);
	live.tcp_established = true;
	struct nat64state_value data = refresh_of(&live, 120);
	fwmap_update_value_nat64state(&live, &data, false, sizeof(live));
	struct nat64state_value answered = live;

	struct nat64state_value rst = refresh_of(&live, 120);
	rst.reset = true;
	fwmap_update_value_nat64state(&live, &rst, false, sizeof(live));
	TEST_ASSERT(
		live.reset,
		"a reset of a data packet's own stamp must park the session"
	);

	fwmap_promote_value_nat64state(
		&promoted, &rst, &answered, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.reset,
		"a reset of a data packet's own stamp must park a stale session"
	);

	// A client SYN that found no entry in the same burst as the last
	// packet of a session the client closed restarts it too.
	struct nat64state_value stored = session_value(100, 0x01020304, 40000);
	stored.tcp_established = true;
	stored.lan_closed = true;
	stored.updated_at = 120;
	struct nat64state_value stale = stored;

	struct nat64state_value fresh = session_value(120, 0, 0);
	fresh.reopening = true;
	fwmap_update_value_nat64state(&stored, &fresh, false, sizeof(stored));
	TEST_ASSERT(
		stored.created_at == 120,
		"a SYN of the last packet's own stamp must date the new "
		"connection from its own time"
	);
	TEST_ASSERT(
		!stored.tcp_established,
		"a SYN of the last packet's own stamp must not keep the "
		"establishment of the session the client closed"
	);
	TEST_ASSERT(
		!stored.lan_closed,
		"a SYN of the last packet's own stamp must not keep the lan "
		"close of the session the client closed"
	);

	fwmap_promote_value_nat64state(
		&promoted, &fresh, &stale, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.created_at == 120,
		"a SYN of the stale layer's last packet's own stamp must date "
		"the new connection from its own time"
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a SYN of the stale layer's last packet's own stamp must not "
		"keep the establishment of the session the client closed"
	);
	TEST_ASSERT(
		!promoted.lan_closed,
		"a SYN of the stale layer's last packet's own stamp must not "
		"keep the lan close of the session the client closed"
	);
	return TEST_SUCCESS;
}

// Verifies that a connection a client SYN starts is dated after the one
// before it, where the two share a stamp, in an update as in a promotion.
//
// A connection made and reset within one burst can be opened again in
// the same stamp, and a refresh of the connection that ended, built
// from a read before the SYN, lands after it with that stamp as well.
// It is to find another connection.
static int
run_restart_is_dated_after_the_connection_before_test(void) {
	struct nat64state_value first = session_value(100, 0x01020304, 40000);
	first.tcp_established = true;
	first.reset = true;
	// A refresh of the connection that ended, carrying every latch.
	struct nat64state_value late = refresh_of(&first, 100);
	late.tcp_established = true;
	late.lan_closed = true;
	late.wan_closed = true;
	struct nat64state_value syn = refresh_of(&first, 100);
	syn.reopening = true;

	struct nat64state_value entry = first;
	fwmap_update_value_nat64state(&entry, &syn, false, sizeof(entry));
	TEST_ASSERT(
		entry.created_at == 101,
		"a connection begun in the stamp of the one before must be "
		"dated a tick past it"
	);
	fwmap_update_value_nat64state(&entry, &late, false, sizeof(entry));
	TEST_ASSERT(
		!entry.tcp_established,
		"a refresh of the connection that ended must not establish the "
		"new one"
	);
	TEST_ASSERT(
		!entry.lan_closed && !entry.wan_closed,
		"a refresh of the connection that ended must close no half of "
		"the new one"
	);
	TEST_ASSERT(
		entry.created_at == 101,
		"a refresh of the connection that ended must leave the "
		"creation "
		"time alone"
	);

	// A refresh built from the new connection is its own.
	struct nat64state_value answer = refresh_of(&entry, 105);
	answer.tcp_established = true;
	fwmap_update_value_nat64state(&entry, &answer, false, sizeof(entry));
	TEST_ASSERT(
		entry.tcp_established,
		"the new connection's own refresh must establish it"
	);

	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &syn, &first, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.created_at == 101,
		"a connection begun in the stamp of the one before must be "
		"dated a tick past it in a stale layer"
	);
	fwmap_update_value_nat64state(
		&promoted, &late, false, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a refresh of the connection that ended must not establish the "
		"promoted connection"
	);
	TEST_ASSERT(
		promoted.created_at == 101,
		"a refresh of the connection that ended must leave the "
		"creation time of the promoted entry alone"
	);
	return TEST_SUCCESS;
}

// Verifies which client SYNs restart a session a client SYN carrying a
// reset made: none carrying a reset at its own stamp, every other one.
//
// Such a session carries the SYN's reset and its reopening, on the stamp
// of its packet. The SYN's own read-back, or a twin of its burst, finds
// it started over already. A client SYN of another stamp, or a plain one,
// restarts it as it does any session a reset parked, and dates the new
// connection as every restart does.
static int
run_client_syn_with_reset_restarts_once_test(void) {
	struct nat64state_value live = session_value(100, 0x01020304, 40000);
	live.tcp_established = true;
	// A session a reset parked.
	struct nat64state_value parked = live;
	parked.reset = true;
	// A session a client SYN left as it was.
	struct nat64state_value kept = live;
	kept.reopening = true;
	// A session a client SYN carrying a reset made in the stamp.
	struct nat64state_value made = session_value(100, 0x01020304, 40000);
	made.reopening = true;
	made.reset = true;

	// Its read-back, or a twin of its burst, leaves the session it made.
	struct nat64state_value twin = refresh_of(&made, 100);
	twin.reopening = true;
	twin.reset = true;
	struct nat64state_value left = made;
	fwmap_update_value_nat64state(&left, &twin, false, sizeof(left));
	TEST_ASSERT(
		memcmp(&left, &made, sizeof(left)) == 0,
		"a client SYN carrying a reset at the session's own stamp must "
		"leave the session it made as it is"
	);
	struct nat64state_value promoted_left;
	fwmap_promote_value_nat64state(
		&promoted_left, &twin, &made, sizeof(promoted_left)
	);
	TEST_ASSERT(
		memcmp(&promoted_left, &made, sizeof(promoted_left)) == 0,
		"a client SYN carrying a reset at the session's own stamp must "
		"leave the session it made in a stale layer as it is"
	);

	struct nat64state_value rst_syn = refresh_of(&live, 100);
	rst_syn.reopening = true;
	rst_syn.reset = true;
	struct nat64state_value syn = refresh_of(&made, 100);
	syn.reopening = true;
	struct nat64state_value late_rst_syn = refresh_of(&made, 160);
	late_rst_syn.reopening = true;
	late_rst_syn.reset = true;

	const struct {
		const char *syn;
		const char *session;
		struct nat64state_value refresh;
		struct nat64state_value stored;
		uint64_t created_at;
	} cases[] = {
		{"a client SYN carrying a reset",
		 "a session a reset parked",
		 rst_syn,
		 parked,
		 101},
		{"a client SYN carrying a reset",
		 "a session a client SYN left as it was",
		 rst_syn,
		 kept,
		 101},
		{"a plain client SYN of the session's stamp",
		 "a session a client SYN carrying a reset made",
		 syn,
		 made,
		 101},
		{"a client SYN of a later stamp",
		 "a session a client SYN carrying a reset made",
		 late_rst_syn,
		 made,
		 160},
	};
	for (size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
		struct nat64state_value slot = cases[i].stored;
		fwmap_update_value_nat64state(
			&slot, &cases[i].refresh, false, sizeof(slot)
		);
		TEST_ASSERT(
			!slot.tcp_established,
			"%s must restart %s",
			cases[i].syn,
			cases[i].session
		);
		TEST_ASSERT_EQUAL(
			slot.created_at,
			cases[i].created_at,
			"%s must date the new connection of %s as every "
			"restart "
			"does",
			cases[i].syn,
			cases[i].session
		);

		struct nat64state_value promoted;
		fwmap_promote_value_nat64state(
			&promoted,
			&cases[i].refresh,
			&cases[i].stored,
			sizeof(promoted)
		);
		TEST_ASSERT(
			!promoted.tcp_established,
			"%s must restart %s in a stale layer",
			cases[i].syn,
			cases[i].session
		);
		TEST_ASSERT_EQUAL(
			promoted.created_at,
			cases[i].created_at,
			"%s must date the new connection of %s in a stale "
			"layer as "
			"every restart does",
			cases[i].syn,
			cases[i].session
		);
	}
	return TEST_SUCCESS;
}

// Verifies that a client SYN that found the session over starts it over
// where a packet read from the same session commits first.
//
// The entry as it stands cannot tell a half the client closed before the
// SYN from one the later packet closed, so the SYN carries what it found.
// It starts the connection at its packet's stamp (or a tick past the
// creation stamp it carries), on the later packet's time and with the
// TTL it asked for, in an update and in a promotion alike. Other older
// refreshes start nothing over.
static int
run_late_client_syn_restarts_test(void) {
	const uint64_t timeout = 240ull * 1000000000ull;
	const uint64_t established = 7440ull * 1000000000ull;
	// A closed session at 100; a plain packet at 120 reads it and commits
	// first.
	struct nat64state_value shut = session_value(100, 0x01020304, 40000);
	shut.tcp_established = true;
	shut.lan_closed = true;
	shut.wan_closed = true;
	struct nat64state_value plain = refresh_of(&shut, 120);
	plain.last_ttl = 50;
	struct nat64state_value later = shut;
	fwmap_update_value_nat64state(&later, &plain, false, sizeof(later));

	// The client SYN at 110 found the session over: asking against the
	// newer entry still gives the full timeout, not the dying deadline.
	struct nat64state_value syn = refresh_of(&shut, 110);
	syn.reopening = true;
	syn.found_over = true;
	syn.tcp_established = true;
	syn.lan_closed = true;
	syn.wan_closed = true;
	uint64_t syn_ttl =
		nat64state_refresh_ttl(IPPROTO_TCP, &later, &syn, 110, timeout);
	TEST_ASSERT(
		syn_ttl == timeout,
		"a late client SYN that found a dying session over must ask "
		"for the full transitory timeout"
	);
	struct nat64state_value half_later = later;
	half_later.wan_closed = false;
	half_later.last_ttl = established;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &half_later, &syn, 110, timeout
		) == timeout,
		"a late client SYN that found a half-closed session over must "
		"ask for the transitory timeout, not the established one"
	);
	syn.last_ttl = syn_ttl;
	struct nat64state_value merged = later;
	fwmap_update_value_nat64state(&merged, &syn, false, sizeof(merged));
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &syn, &later, sizeof(promoted)
	);
	TEST_ASSERT(
		!merged.tcp_established && !merged.lan_closed &&
			!merged.wan_closed && !promoted.tcp_established &&
			!promoted.lan_closed && !promoted.wan_closed,
		"a client SYN that found the session over must clear the "
		"latches its refresh carries where it lands late, in an update "
		"and in a promotion"
	);
	TEST_ASSERT(
		merged.reopening && !merged.reset && promoted.reopening &&
			!promoted.reset,
		"a client SYN that found the session over must carry its own "
		"flags where it lands late, in an update and in a promotion"
	);
	TEST_ASSERT(
		merged.created_at == 110 && promoted.created_at == 110,
		"a client SYN that found the session over must date the "
		"connection at its stamp where it lands late, in an update and "
		"in a promotion"
	);
	TEST_ASSERT(
		merged.updated_at == 120 && promoted.updated_at == 120,
		"a client SYN that found the session over must keep the later "
		"packet's time, in an update and in a promotion"
	);
	TEST_ASSERT(
		merged.last_ttl == timeout && promoted.last_ttl == timeout,
		"a client SYN that found the session over must take the TTL it "
		"asked for, in an update and in a promotion"
	);

	// Its read-back asks for the time left to that deadline, and its
	// second insert changes nothing.
	struct nat64state_value second = syn;
	second.last_ttl = 120 + timeout - 110;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &merged, &second, 110, timeout
		) == 120 + timeout - 110,
		"the read-back of a client SYN that landed late must ask for "
		"the time left to the later deadline"
	);
	struct nat64state_value again = merged;
	fwmap_update_value_nat64state(&again, &second, false, sizeof(again));
	fwmap_promote_value_nat64state(
		&promoted, &second, &merged, sizeof(promoted)
	);
	TEST_ASSERT(
		memcmp(&again, &merged, sizeof(again)) == 0,
		"the second insert of a client SYN that landed late must "
		"change nothing, in an update"
	);
	TEST_ASSERT(
		memcmp(&promoted, &merged, sizeof(promoted)) == 0,
		"the second insert of a client SYN that landed late must "
		"change nothing, in a promotion"
	);

	// The same at the connection's own stamp: the restarted session is
	// dated a tick past the old one.
	struct nat64state_value same_tick = syn;
	same_tick.updated_at = 100;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &later, &same_tick, 100, timeout
		) == timeout,
		"a late client SYN at the old connection's stamp must ask for "
		"the full timeout before its restart commits"
	);
	merged = later;
	fwmap_update_value_nat64state(
		&merged, &same_tick, false, sizeof(merged)
	);
	fwmap_promote_value_nat64state(
		&promoted, &same_tick, &later, sizeof(promoted)
	);
	TEST_ASSERT(
		merged.created_at == 101 && merged.updated_at == 120 &&
			merged.last_ttl == timeout && !merged.tcp_established &&
			!merged.lan_closed && !merged.wan_closed &&
			promoted.created_at == 101 &&
			promoted.updated_at == 120 &&
			promoted.last_ttl == timeout &&
			!promoted.tcp_established && !promoted.lan_closed &&
			!promoted.wan_closed,
		"a late client SYN at the old connection's stamp must date the "
		"restarted session a tick past it, in an update and in a "
		"promotion"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &merged, &same_tick, 100, timeout
		) == 120 + timeout - 100,
		"the read-back of a late client SYN at the old stamp must ask "
		"for the time left once its restart advanced the entry"
	);

	// A late client SYN carrying a newer stamp onto an older entry dates
	// past that carried stamp so its read-back stays idempotent.
	struct nat64state_value older_layer = later;
	older_layer.created_at = 50;
	merged = older_layer;
	fwmap_update_value_nat64state(
		&merged, &same_tick, false, sizeof(merged)
	);
	fwmap_promote_value_nat64state(
		&promoted, &same_tick, &older_layer, sizeof(promoted)
	);
	TEST_ASSERT(
		merged.created_at == 101 && promoted.created_at == 101,
		"a late client SYN carrying a newer creation stamp must date "
		"past that carried stamp, in an update and in a promotion"
	);
	again = merged;
	fwmap_update_value_nat64state(&again, &same_tick, false, sizeof(again));
	struct nat64state_value promoted_again;
	fwmap_promote_value_nat64state(
		&promoted_again, &same_tick, &promoted, sizeof(promoted_again)
	);
	TEST_ASSERT(
		memcmp(&again, &merged, sizeof(again)) == 0 &&
			memcmp(&promoted_again, &promoted, sizeof(promoted)) ==
				0,
		"the second merge after dating past the carried stamp must "
		"change nothing, in an update and in a promotion"
	);

	// The same dating rule holds on the non-older path and on a first
	// write: a racing answer before read-back must not be wiped.
	struct nat64state_value stale_closed = older_layer;
	stale_closed.updated_at = 90;
	merged = stale_closed;
	fwmap_update_value_nat64state(
		&merged, &same_tick, false, sizeof(merged)
	);
	fwmap_promote_value_nat64state(
		&promoted, &same_tick, &stale_closed, sizeof(promoted)
	);
	TEST_ASSERT(
		merged.created_at == 101 && promoted.created_at == 101,
		"a non-older client SYN with the found mark must date past its "
		"carried creation stamp, in an update and in a promotion"
	);
	struct nat64state_value synack = refresh_of(&merged, 120);
	synack.tcp_established = true;
	synack.last_ttl = established;
	struct nat64state_value answered = merged;
	fwmap_update_value_nat64state(
		&answered, &synack, false, sizeof(answered)
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &answered, &same_tick, 100, timeout
		) == 120 + established - 100,
		"read-back after a racing answer must ask only for the time "
		"left once the non-older restart dated past the carried stamp"
	);
	again = answered;
	fwmap_update_value_nat64state(&again, &same_tick, false, sizeof(again));
	fwmap_promote_value_nat64state(
		&promoted_again, &same_tick, &answered, sizeof(promoted_again)
	);
	TEST_ASSERT(
		memcmp(&again, &answered, sizeof(again)) == 0 &&
			memcmp(&promoted_again, &answered, sizeof(answered)) ==
				0,
		"read-back after a racing answer must leave the answered "
		"session untouched, in an update and in a promotion"
	);

	struct nat64state_value fresh_slot;
	fwmap_update_value_nat64state(
		&fresh_slot, &same_tick, true, sizeof(fresh_slot)
	);
	TEST_ASSERT(
		fresh_slot.created_at == 101 && fresh_slot.updated_at == 100 &&
			!fresh_slot.tcp_established && !fresh_slot.lan_closed &&
			!fresh_slot.wan_closed,
		"a first write of a client SYN carrying the found mark must "
		"date past its carried stamp when stamped no later"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &fresh_slot, &same_tick, 100, timeout
		) == timeout,
		"immediate read-back after a first write with the found mark "
		"must keep the full timeout"
	);
	again = fresh_slot;
	fwmap_update_value_nat64state(&again, &same_tick, false, sizeof(again));
	TEST_ASSERT(
		memcmp(&again, &fresh_slot, sizeof(again)) == 0,
		"a second insert after a first write with the found mark must "
		"change nothing"
	);
	answered = fresh_slot;
	fwmap_update_value_nat64state(
		&answered, &synack, false, sizeof(answered)
	);
	again = answered;
	fwmap_update_value_nat64state(&again, &same_tick, false, sizeof(again));
	TEST_ASSERT(
		memcmp(&again, &answered, sizeof(again)) == 0,
		"read-back after a racing answer on a first-written found-over "
		"SYN must leave the answered session untouched"
	);
	struct nat64state_value later_slot;
	fwmap_update_value_nat64state(
		&later_slot, &syn, true, sizeof(later_slot)
	);
	TEST_ASSERT(
		later_slot.created_at == 110,
		"a first write of a client SYN stamped past its carried stamp "
		"must date at its packet's stamp"
	);
	struct nat64state_value plain_first = same_tick;
	plain_first.found_over = false;
	fwmap_update_value_nat64state(
		&later_slot, &plain_first, true, sizeof(later_slot)
	);
	TEST_ASSERT(
		later_slot.created_at == 100,
		"a first write of a client SYN without the found mark must "
		"date at its packet's stamp"
	);

	// A newer client SYN that found a parked session over still restarts
	// it even if an earlier packet unparked the entry before it committed.
	struct nat64state_value parked_race =
		session_value(100, 0x01020304, 40000);
	parked_race.tcp_established = true;
	parked_race.reset = true;
	parked_race.last_ttl = timeout;
	struct nat64state_value unpark_pkt = refresh_of(&parked_race, 110);
	unpark_pkt.last_ttl = established;
	struct nat64state_value unparked_entry = parked_race;
	fwmap_update_value_nat64state(
		&unparked_entry, &unpark_pkt, false, sizeof(unparked_entry)
	);
	struct nat64state_value newer_syn = refresh_of(&parked_race, 120);
	newer_syn.reopening = true;
	newer_syn.found_over = true;
	newer_syn.last_ttl = timeout;
	merged = unparked_entry;
	fwmap_update_value_nat64state(
		&merged, &newer_syn, false, sizeof(merged)
	);
	fwmap_promote_value_nat64state(
		&promoted, &newer_syn, &unparked_entry, sizeof(promoted)
	);
	TEST_ASSERT(
		!merged.tcp_established && !merged.lan_closed &&
			!merged.wan_closed && merged.reopening &&
			!merged.reset && merged.created_at == 120 &&
			merged.updated_at == 120 &&
			merged.last_ttl == timeout &&
			!promoted.tcp_established && !promoted.lan_closed &&
			!promoted.wan_closed && promoted.reopening &&
			!promoted.reset && promoted.created_at == 120 &&
			promoted.updated_at == 120 &&
			promoted.last_ttl == timeout,
		"a newer client SYN carrying the found mark must restart a "
		"session unparked after its read, in an update and in a "
		"promotion"
	);
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &merged, &newer_syn, 120, timeout
		) == timeout,
		"read-back of a newer found-over client SYN must keep the "
		"transitory timeout"
	);
	again = merged;
	fwmap_update_value_nat64state(&again, &newer_syn, false, sizeof(again));
	TEST_ASSERT(
		memcmp(&again, &merged, sizeof(again)) == 0,
		"second insert of a newer found-over client SYN must change "
		"nothing"
	);

	// A client SYN carrying a reset that found an open session to start
	// over: the new connection holds the reset, not the establishment.
	struct nat64state_value open = session_value(100, 0x01020304, 40000);
	open.tcp_established = true;
	struct nat64state_value live = open;
	struct nat64state_value est_plain = plain;
	est_plain.last_ttl = established;
	fwmap_update_value_nat64state(&live, &est_plain, false, sizeof(live));
	struct nat64state_value own = refresh_of(&open, 110);
	own.reopening = true;
	own.found_over = true;
	own.reset = true;
	uint64_t own_ttl =
		nat64state_refresh_ttl(IPPROTO_TCP, &live, &own, 110, timeout);
	TEST_ASSERT(
		own_ttl == timeout,
		"a late client SYN carrying a reset must ask for the "
		"transitory timeout, not the established one"
	);
	own.last_ttl = own_ttl;
	merged = live;
	fwmap_update_value_nat64state(&merged, &own, false, sizeof(merged));
	fwmap_promote_value_nat64state(
		&promoted, &own, &live, sizeof(promoted)
	);
	TEST_ASSERT(
		merged.reset && !merged.tcp_established && merged.reopening &&
			promoted.reset && !promoted.tcp_established &&
			promoted.reopening,
		"a client SYN carrying a reset that found a session to start "
		"over must restart it with its reset where it lands late, in "
		"an update and in a promotion"
	);
	TEST_ASSERT(
		merged.created_at == 110 && merged.updated_at == 120 &&
			merged.last_ttl == timeout &&
			promoted.created_at == 110 &&
			promoted.updated_at == 120 &&
			promoted.last_ttl == timeout,
		"a client SYN carrying a reset must be dated, timed and given "
		"its TTL where it lands late, in an update and in a promotion"
	);

	// A client SYN carrying a reset that made the session on finding no
	// entry: its read-back after a later packet must not restart it.
	struct nat64state_value made_rst =
		session_value(100, 0x01020304, 40000);
	made_rst.reopening = true;
	made_rst.reset = true;
	made_rst.last_ttl = timeout;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &live, &made_rst, 100, timeout
		) == 120 + established - 100,
		"an older client SYN without the found mark must ask only for "
		"the time left"
	);
	merged = live;
	fwmap_update_value_nat64state(
		&merged, &made_rst, false, sizeof(merged)
	);
	fwmap_promote_value_nat64state(
		&promoted, &made_rst, &live, sizeof(promoted)
	);
	TEST_ASSERT(
		memcmp(&merged, &live, sizeof(merged)) == 0 &&
			memcmp(&promoted, &live, sizeof(promoted)) == 0,
		"the read-back of a client SYN carrying a reset that made the "
		"session must leave it untouched after a later packet, in an "
		"update and in a promotion"
	);

	// A plain client SYN that found a parked session over, which a later
	// packet resets again: the new connection holds no reset.
	struct nat64state_value parked = open;
	parked.reset = true;
	struct nat64state_value again_rst = refresh_of(&parked, 120);
	again_rst.reset = true;
	struct nat64state_value parked_later = parked;
	fwmap_update_value_nat64state(
		&parked_later, &again_rst, false, sizeof(parked_later)
	);
	struct nat64state_value found = refresh_of(&parked, 110);
	found.reopening = true;
	found.found_over = true;
	found.tcp_established = true;
	found.last_ttl = nat64state_refresh_ttl(
		IPPROTO_TCP, &parked_later, &found, 110, timeout
	);
	TEST_ASSERT(
		found.last_ttl == timeout,
		"a late client SYN that found a parked session over must ask "
		"for the full transitory timeout"
	);
	merged = parked_later;
	fwmap_update_value_nat64state(&merged, &found, false, sizeof(merged));
	fwmap_promote_value_nat64state(
		&promoted, &found, &parked_later, sizeof(promoted)
	);
	TEST_ASSERT(
		!merged.reset && !merged.tcp_established && merged.reopening &&
			!promoted.reset && !promoted.tcp_established &&
			promoted.reopening,
		"a client SYN that found a parked session over must start it "
		"over without the stored reset where it lands late, in an "
		"update and in a promotion"
	);
	TEST_ASSERT(
		merged.created_at == 110 && merged.updated_at == 120 &&
			merged.last_ttl == timeout &&
			promoted.created_at == 110 &&
			promoted.updated_at == 120 &&
			promoted.last_ttl == timeout,
		"a client SYN that found a parked session over must be dated, "
		"timed and given its TTL where it lands late, in an update and "
		"in a promotion"
	);

	// Older refreshes that must leave every bit of the entry untouched:
	// a non-SYN with marks, another connection's SYN, and a plain reset.
	struct nat64state_value not_syn = refresh_of(&shut, 110);
	not_syn.found_over = true;
	not_syn.first_fin = true;
	not_syn.last_ttl = timeout;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &later, &not_syn, 110, timeout
		) == 120 + 50 - 110,
		"an older non-SYN carrying the found mark must ask only for "
		"the time left"
	);
	merged = later;
	fwmap_update_value_nat64state(&merged, &not_syn, false, sizeof(merged));
	fwmap_promote_value_nat64state(
		&promoted, &not_syn, &later, sizeof(promoted)
	);
	TEST_ASSERT(
		memcmp(&merged, &later, sizeof(merged)) == 0 &&
			memcmp(&promoted, &later, sizeof(promoted)) == 0,
		"an older refresh that is no client SYN must leave the entry "
		"untouched even carrying per-packet marks, in an update and in "
		"a promotion"
	);

	struct nat64state_value other_conn = syn;
	other_conn.created_at = 50;
	other_conn.first_fin = true;
	TEST_ASSERT(
		nat64state_refresh_ttl(
			IPPROTO_TCP, &later, &other_conn, 110, timeout
		) == 120 + 50 - 110,
		"an older client SYN of another connection carrying the found "
		"mark must ask only for the time left"
	);
	merged = later;
	fwmap_update_value_nat64state(
		&merged, &other_conn, false, sizeof(merged)
	);
	fwmap_promote_value_nat64state(
		&promoted, &other_conn, &later, sizeof(promoted)
	);
	TEST_ASSERT(
		memcmp(&merged, &later, sizeof(merged)) == 0 &&
			memcmp(&promoted, &later, sizeof(promoted)) == 0,
		"an older client SYN of another connection must leave the "
		"entry untouched even carrying marks, in an update and in a "
		"promotion"
	);

	struct nat64state_value old_rst = refresh_of(&open, 110);
	old_rst.reset = true;
	old_rst.last_ttl = timeout;
	merged = live;
	fwmap_update_value_nat64state(&merged, &old_rst, false, sizeof(merged));
	fwmap_promote_value_nat64state(
		&promoted, &old_rst, &live, sizeof(promoted)
	);
	TEST_ASSERT(
		memcmp(&merged, &live, sizeof(merged)) == 0 &&
			memcmp(&promoted, &live, sizeof(promoted)) == 0,
		"an older reset that is no client SYN must leave the entry "
		"untouched, in an update and in a promotion"
	);
	return TEST_SUCCESS;
}

// Verifies that a refresh older than the entry's last refresh undoes
// nothing a later packet decided, in an update as in a promotion.
//
// A worker can commit it after a newer packet of the session. Its
// latches still count, the session having closed its half or been
// answered by then, but a client SYN brings none of its own. A reset,
// a reopening and the times are the newer packet's alone, a client SYN
// that found the session over aside: the test before has it.
static int
run_older_refresh_undoes_nothing_test(void) {
	// A data packet was read before a reset and lands after it: the
	// parking stays.
	struct nat64state_value entry = session_value(100, 0x01020304, 40000);
	entry.tcp_established = true;
	struct nat64state_value rst = refresh_of(&entry, 120);
	rst.reset = true;
	rst.last_ttl = 9;
	fwmap_update_value_nat64state(&entry, &rst, false, sizeof(entry));
	struct nat64state_value parked = entry;

	struct nat64state_value data = refresh_of(&entry, 110);
	data.last_ttl = 77;
	fwmap_update_value_nat64state(&entry, &data, false, sizeof(entry));
	TEST_ASSERT(
		entry.reset,
		"a refresh older than the reset must not end parking"
	);
	TEST_ASSERT(
		entry.tcp_established,
		"the establishment of a session an older refresh saw must stay"
	);
	TEST_ASSERT(
		entry.updated_at == 120,
		"an older refresh must not move the time back"
	);
	TEST_ASSERT(
		entry.last_ttl == 9,
		"an older refresh must not move the TTL back"
	);

	// A client SYN was read before a FIN and lands after it: the
	// session stays half closed.
	struct nat64state_value half = session_value(100, 0x01020304, 40000);
	half.tcp_established = true;
	struct nat64state_value fin = refresh_of(&half, 120);
	fin.lan_closed = true;
	fwmap_update_value_nat64state(&half, &fin, false, sizeof(half));
	struct nat64state_value half_before = half;

	struct nat64state_value syn = refresh_of(&half, 110);
	syn.reopening = true;
	fwmap_update_value_nat64state(&half, &syn, false, sizeof(half));
	TEST_ASSERT(
		half.lan_closed,
		"a SYN older than a FIN must not reopen a session"
	);
	TEST_ASSERT(
		half.tcp_established,
		"a SYN older than a FIN must not unestablish a session"
	);
	TEST_ASSERT(!half.reopening, "an older SYN must not mark the entry");
	TEST_ASSERT(
		half.created_at == 100,
		"an older SYN must not restamp the entry"
	);

	// The remote's answer was read before a data packet and lands after
	// it: the establishment it brings still latches.
	struct nat64state_value unanswered =
		session_value(100, 0x01020304, 40000);
	struct nat64state_value plain = refresh_of(&unanswered, 120);
	fwmap_update_value_nat64state(
		&unanswered, &plain, false, sizeof(unanswered)
	);

	struct nat64state_value answer = refresh_of(&unanswered, 110);
	answer.tcp_established = true;
	fwmap_update_value_nat64state(
		&unanswered, &answer, false, sizeof(unanswered)
	);
	TEST_ASSERT(
		unanswered.tcp_established,
		"an establishment an older refresh saw must still latch"
	);

	// A FIN was read before a data packet and lands after it: the close
	// it saw still latches, and the time is the data packet's.
	struct nat64state_value live = session_value(100, 0x01020304, 40000);
	live.tcp_established = true;
	fwmap_update_value_nat64state(&live, &plain, false, sizeof(live));

	struct nat64state_value late_fin = refresh_of(&live, 110);
	late_fin.lan_closed = true;
	fwmap_update_value_nat64state(&live, &late_fin, false, sizeof(live));
	TEST_ASSERT(
		live.lan_closed, "a close an older refresh saw must still latch"
	);
	TEST_ASSERT(
		!live.wan_closed,
		"a half the older refresh did not see closed must stay open"
	);
	TEST_ASSERT(
		live.updated_at == 120,
		"a refresh bringing a latch must still not move the time back"
	);

	// The remote's FIN was read before a data packet and lands after it:
	// its half latches the same way, beside the client's the entry held.
	struct nat64state_value peer = session_value(100, 0x01020304, 40000);
	peer.tcp_established = true;
	peer.lan_closed = true;
	fwmap_update_value_nat64state(&peer, &plain, false, sizeof(peer));
	struct nat64state_value peer_before = peer;

	struct nat64state_value late_peer_fin = refresh_of(&peer, 110);
	late_peer_fin.wan_closed = true;
	fwmap_update_value_nat64state(
		&peer, &late_peer_fin, false, sizeof(peer)
	);
	TEST_ASSERT(
		peer.wan_closed,
		"a wan close an older refresh saw must still latch"
	);
	TEST_ASSERT(
		peer.lan_closed,
		"a lan close the older refresh did not see must stay"
	);

	// A data packet that saw neither close lands after both: each half
	// stays.
	struct nat64state_value peer_after = peer;
	struct nat64state_value older_data = refresh_of(&peer, 100);
	fwmap_update_value_nat64state(&peer, &older_data, false, sizeof(peer));
	TEST_ASSERT(
		peer.wan_closed,
		"a wan close the older refresh did not see must stay"
	);
	TEST_ASSERT(
		peer.lan_closed,
		"a lan close the older refresh did not see must stay"
	);

	// A client SYN carrying latches of its own was read before a data
	// packet and lands after it.
	//
	// None of them latches, on the older path as on the newest.
	struct nat64state_value carried = session_value(100, 0x01020304, 40000);
	fwmap_update_value_nat64state(&carried, &plain, false, sizeof(carried));
	struct nat64state_value carried_before = carried;
	struct nat64state_value old_syn = refresh_of(&carried, 110);
	old_syn.reopening = true;
	old_syn.tcp_established = true;
	old_syn.lan_closed = true;
	old_syn.wan_closed = true;
	fwmap_update_value_nat64state(
		&carried, &old_syn, false, sizeof(carried)
	);
	TEST_ASSERT(
		!carried.tcp_established,
		"an older client SYN must bring no establishment of its own"
	);
	TEST_ASSERT(
		!carried.lan_closed,
		"an older client SYN must bring no lan close of its own"
	);
	TEST_ASSERT(
		!carried.wan_closed,
		"an older client SYN must bring no wan close of its own"
	);
	TEST_ASSERT(!carried.reopening, "an older SYN must not mark the entry");
	TEST_ASSERT(
		carried.updated_at == 120,
		"a SYN older than the newest packet must not move the time"
	);

	// The same SYN lands after the newest packet of a session that holds
	// all three latches.
	//
	// None of them is lost: the SYN adds none of its own and leaves the
	// ones stored alone.
	struct nat64state_value held = session_value(100, 0x01020304, 40000);
	held.tcp_established = true;
	held.lan_closed = true;
	held.wan_closed = true;
	fwmap_update_value_nat64state(&held, &plain, false, sizeof(held));
	struct nat64state_value held_before = held;

	struct nat64state_value held_syn = refresh_of(&held, 110);
	held_syn.reopening = true;
	held_syn.tcp_established = true;
	held_syn.lan_closed = true;
	held_syn.wan_closed = true;
	fwmap_update_value_nat64state(&held, &held_syn, false, sizeof(held));
	TEST_ASSERT(
		held.tcp_established,
		"an establishment the session held must survive an older SYN"
	);
	TEST_ASSERT(
		held.lan_closed,
		"a lan close the session held must survive an older SYN"
	);
	TEST_ASSERT(
		held.wan_closed,
		"a wan close the session held must survive an older SYN"
	);

	// The same from a stale layer.
	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &data, &parked, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.reset,
		"a stale reset must survive a refresh older than it"
	);
	TEST_ASSERT(
		promoted.updated_at == 120,
		"the time of a stale entry's newest packet must stay"
	);
	TEST_ASSERT(
		promoted.last_ttl == 9,
		"the TTL of a stale entry's newest packet must stay"
	);

	fwmap_promote_value_nat64state(
		&promoted, &syn, &half_before, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.lan_closed,
		"a stale close must survive a SYN older than it"
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a SYN older than a stale close must not unestablish a session"
	);
	TEST_ASSERT(
		!promoted.reopening,
		"an older SYN must not mark a stale session"
	);

	struct nat64state_value open = session_value(100, 0x01020304, 40000);
	open.tcp_established = true;
	open.updated_at = 120;
	fwmap_promote_value_nat64state(
		&promoted, &late_fin, &open, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.lan_closed,
		"a close an older refresh saw must latch into a stale session"
	);
	TEST_ASSERT(
		!promoted.wan_closed,
		"a half the older refresh did not see closed must stay open"
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a stale establishment must survive an older refresh"
	);
	TEST_ASSERT(
		promoted.updated_at == 120,
		"a latch brought by an older refresh must not move the time "
		"back"
	);

	fwmap_promote_value_nat64state(
		&promoted, &late_peer_fin, &peer_before, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"a wan close an older refresh saw must latch into a stale "
		"session"
	);
	TEST_ASSERT(
		promoted.lan_closed,
		"a lan close the older refresh did not see must stay in a "
		"stale "
		"session"
	);

	fwmap_promote_value_nat64state(
		&promoted, &older_data, &peer_after, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"a wan close the older refresh did not see must stay in a "
		"stale "
		"session"
	);
	TEST_ASSERT(
		promoted.lan_closed,
		"a lan close the older refresh did not see must stay in a "
		"stale "
		"session"
	);

	fwmap_promote_value_nat64state(
		&promoted, &old_syn, &carried_before, sizeof(promoted)
	);
	TEST_ASSERT(
		!promoted.tcp_established,
		"a stale layer must take no establishment from an older SYN"
	);
	TEST_ASSERT(
		!promoted.lan_closed,
		"a stale layer must take no lan close from an older SYN"
	);
	TEST_ASSERT(
		!promoted.wan_closed,
		"a stale layer must take no wan close from an older SYN"
	);
	TEST_ASSERT(
		!promoted.reopening,
		"an older SYN must not mark a stale session"
	);

	fwmap_promote_value_nat64state(
		&promoted, &held_syn, &held_before, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"a stale establishment must survive an older client SYN"
	);
	TEST_ASSERT(
		promoted.lan_closed,
		"a stale lan close must survive an older client SYN"
	);
	TEST_ASSERT(
		promoted.wan_closed,
		"a stale wan close must survive an older client SYN"
	);

	struct nat64state_value silent = session_value(100, 0x01020304, 40000);
	silent.updated_at = 120;
	fwmap_promote_value_nat64state(
		&promoted, &answer, &silent, sizeof(promoted)
	);
	TEST_ASSERT(
		promoted.tcp_established,
		"an establishment an older refresh saw must latch into a stale "
		"session"
	);
	return TEST_SUCCESS;
}

static int
run_refresh_keeps_identity_test(void) {
	struct nat64state_value first = session_value(100, 0x01020304, 40000);
	first.cli_port = 50000;

	// The refresh carries an identity of its own: the stored one wins.
	struct nat64state_value refresh = refresh_of(&first, 200);
	refresh.tcp_established = true;
	refresh.ip4 = 0x05060708;
	refresh.port = 40001;
	refresh.cli_port = 49999;

	fwmap_update_value_nat64state(&first, &refresh, false, sizeof(first));

	TEST_ASSERT(first.created_at == 100, "refresh must keep created_at");
	TEST_ASSERT(first.updated_at == 200, "refresh must take updated_at");
	TEST_ASSERT(
		first.ip4 == 0x01020304, "refresh must keep the allocation ip4"
	);
	TEST_ASSERT(
		first.port == 40000, "refresh must keep the allocation port"
	);
	TEST_ASSERT(
		first.cli_port == 50000,
		"refresh must keep the client port of the session"
	);
	// A stored identity survives refreshes whatever its bytes: even a
	// client address whose first, second and last bytes are zero but
	// whose middle is not.
	struct nat64state_value sparse_first =
		session_value(100, 0x01020304, 40000);
	memset(sparse_first.src6, 0, sizeof(sparse_first.src6));
	sparse_first.src6[2] = 1; // 0:100:: with zeros at 0, 1 and 15
	struct nat64state_value sparse_refresh = refresh_of(&sparse_first, 200);
	memset(sparse_refresh.src6, 0, sizeof(sparse_refresh.src6));
	sparse_refresh.src6[15] = 9;
	fwmap_update_value_nat64state(
		&sparse_first, &sparse_refresh, false, sizeof(sparse_first)
	);
	TEST_ASSERT(
		sparse_first.src6[2] == 1 && sparse_first.src6[15] == 0,
		"a sparse stored identity must be preserved, not replaced"
	);

	// The stored NAT64 prefix is session identity too: a refresh
	// carrying another prefix must not move the session under it.
	struct nat64state_value prefix_first = session_value(100, 1, 2);
	memset(prefix_first.prefix, 0x64, sizeof(prefix_first.prefix));
	struct nat64state_value prefix_refresh = refresh_of(&prefix_first, 200);
	memset(prefix_refresh.prefix, 0x00, sizeof(prefix_refresh.prefix));
	prefix_refresh.prefix[0] = 0x20;
	fwmap_update_value_nat64state(
		&prefix_first, &prefix_refresh, false, sizeof(prefix_first)
	);
	TEST_ASSERT(
		prefix_first.prefix[0] == 0x64 &&
			prefix_first.prefix[1] == 0x64,
		"the stored prefix must win over the refresh's"
	);
	return TEST_SUCCESS;
}

// Verifies that a first write stores a refresh as it is, a session a
// client SYN makes aside.
//
// Such a session starts with none of the latches the SYN carries and on
// its packet's time (a tick past a carried stamp when found over and not
// later is tested above): the entry the SYN was built from is gone, and
// a refresh of that connection is to find another one.
static int
run_first_write_copies_test(void) {
	struct nat64state_value slot;
	struct nat64state_value fresh = session_value(10, 0x0a000001, 1024);
	fresh.src6[15] = 1;
	fresh.cli_port = 50000;
	fresh.lan_closed = true;
	fresh.reset = true;
	fresh.lan_flags = TCP_SYN | TCP_ECE;
	fresh.wan_flags = TCP_SYN | TCP_ACK;

	fwmap_update_value_nat64state(&slot, &fresh, true, sizeof(slot));

	TEST_ASSERT(slot.created_at == 10, "first write must copy the value");
	TEST_ASSERT(
		slot.updated_at == 10, "first write must copy the refresh time"
	);
	TEST_ASSERT(slot.last_ttl == 42, "first write must copy the TTL");
	TEST_ASSERT(slot.port == 1024, "first write must copy the allocation");
	TEST_ASSERT(slot.src6[15] == 1, "first write must copy src6");
	TEST_ASSERT(
		slot.cli_port == 50000, "first write must copy the client port"
	);
	TEST_ASSERT(slot.lan_closed, "first write must copy the lan close");
	TEST_ASSERT(slot.reset, "first write must copy the reset");
	TEST_ASSERT(
		slot.lan_flags == (TCP_SYN | TCP_ECE) &&
			slot.wan_flags == (TCP_SYN | TCP_ACK),
		"first write must copy the flags of both directions"
	);
	TEST_ASSERT(
		!slot.wan_closed,
		"first write must copy the wan close left clear"
	);
	TEST_ASSERT(
		!slot.tcp_established,
		"first write must copy the establishment left clear"
	);

	// A client SYN brings no latch of its own to a first write either.
	// Its flag is not a latch, and a reset is not one either.
	struct nat64state_value syn = fresh;
	syn.reopening = true;
	syn.tcp_established = true;
	syn.wan_closed = true;
	// Its flags are its packet's alone: the client's byte, and nothing
	// of the remote.
	syn.lan_flags = TCP_SYN | TCP_ECE;
	syn.wan_flags = 0;
	fwmap_update_value_nat64state(&slot, &syn, true, sizeof(slot));
	TEST_ASSERT(slot.reopening, "first write must copy the reopening");
	TEST_ASSERT(
		slot.reset, "first write must copy the reset a SYN carries"
	);
	TEST_ASSERT(
		slot.lan_flags == (TCP_SYN | TCP_ECE) && slot.wan_flags == 0,
		"a first write must keep the flags a client SYN carries"
	);
	TEST_ASSERT(
		!slot.lan_closed,
		"a first write must drop the lan close a client SYN brings"
	);
	TEST_ASSERT(
		!slot.wan_closed,
		"a first write must drop the wan close a client SYN brings"
	);
	TEST_ASSERT(
		!slot.tcp_established,
		"a first write must drop the establishment a client SYN brings"
	);

	// A SYN without a reset opens almost any session: its flags are its
	// packet's alone as well.
	struct nat64state_value plain_syn = refresh_of(&fresh, 20);
	plain_syn.reopening = true;
	plain_syn.lan_flags = TCP_SYN;
	fwmap_update_value_nat64state(&slot, &plain_syn, true, sizeof(slot));
	TEST_ASSERT(
		!slot.reset && slot.lan_flags == TCP_SYN && slot.wan_flags == 0,
		"a first write must keep the flags of a client SYN carrying no "
		"reset"
	);

	// A refresh built from a read of a closing session lands after the
	// entry is gone: the entry it makes is dated from the read.
	struct nat64state_value closing = session_value(100, 0x01020304, 40000);
	closing.tcp_established = true;
	closing.lan_closed = true;
	closing.wan_closed = true;
	struct nat64state_value last_packet = refresh_of(&closing, 140);
	fwmap_update_value_nat64state(&slot, &last_packet, true, sizeof(slot));
	TEST_ASSERT(
		slot.created_at == 100,
		"a first write must keep the creation time a refresh carries"
	);
	TEST_ASSERT(
		slot.updated_at == 140,
		"a first write must copy the refresh time"
	);

	// A client SYN built from a read of that session lands after the
	// entry is gone as well.
	//
	// The session it makes is stamped with the SYN's own time, so that a
	// refresh of the connection that ended finds another one.
	struct nat64state_value reopening = refresh_of(&closing, 130);
	reopening.reopening = true;
	fwmap_update_value_nat64state(&slot, &reopening, true, sizeof(slot));
	TEST_ASSERT(
		slot.created_at == 130,
		"a session a client SYN makes must start on the SYN's own time"
	);
	TEST_ASSERT(slot.updated_at == 130, "a first write must copy the time");

	struct nat64state_value late = refresh_of(&closing, 120);
	late.tcp_established = true;
	late.lan_closed = true;
	late.wan_closed = true;
	fwmap_update_value_nat64state(&slot, &late, false, sizeof(slot));
	TEST_ASSERT(
		!slot.tcp_established,
		"a refresh of the connection that ended must not latch into "
		"the one a client SYN made"
	);
	TEST_ASSERT(
		!slot.lan_closed && !slot.wan_closed,
		"a refresh of the connection that ended must close no half "
		"of the one a client SYN made"
	);
	return TEST_SUCCESS;
}

static int
run_promotion_keeps_identity_test(void) {
	struct nat64state_value stale = session_value(100, 0x01020304, 40000);
	stale.src6[0] = 0x20;
	stale.cli_port = 50000;
	stale.prefix[0] = 0x64;

	// The refresh carries an identity of its own: the stale layer's
	// wins.
	struct nat64state_value fresh = refresh_of(&stale, 300);
	fresh.ip4 = 0x05060708;
	fresh.port = 40001;
	fresh.cli_port = 49999;

	struct nat64state_value promoted;
	fwmap_promote_value_nat64state(
		&promoted, &fresh, &stale, sizeof(promoted)
	);

	TEST_ASSERT(
		promoted.created_at == 100, "promotion must keep created_at"
	);
	TEST_ASSERT(
		promoted.updated_at == 300, "promotion must take updated_at"
	);
	TEST_ASSERT(
		promoted.ip4 == 0x01020304, "promotion must keep the allocation"
	);
	TEST_ASSERT(
		promoted.port == 40000,
		"promotion must keep the allocation port"
	);
	TEST_ASSERT(promoted.src6[0] == 0x20, "promotion must keep src6");
	TEST_ASSERT(
		promoted.cli_port == 50000,
		"promotion must keep the client port of the session"
	);
	TEST_ASSERT(
		promoted.prefix[0] == 0x64, "promotion must keep the prefix"
	);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	struct dataplane_ut *ut =
		dataplane_ut_new(&(struct dataplane_ut_config){
			.cp_memory = 1u << 24,
			.dp_memory = 1u << 20,
			.worker_count = 1,
		});
	if (ut == NULL) {
		return 1;
	}

	int res = TEST_SUCCESS;
	if (res == TEST_SUCCESS) {
		res = run_entry_ttl_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_closed_or_parked_refresh_asks_time_left_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_stray_client_syn_leaves_the_time_and_ttl_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_full_width_ttl_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_segment_flags_accumulate_per_direction_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_restarting_syn_starts_the_flags_over_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_every_restart_starts_the_flags_over_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_live_syn_and_other_connection_add_no_flags_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_refresh_keeps_identity_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_refresh_latches_closing_halves_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_first_write_copies_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_promotion_keeps_identity_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_promotion_latches_closing_halves_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_refresh_decides_reset_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_promotion_decides_reset_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_reopening_restarts_a_closing_session_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_live_session_survives_a_syn_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_second_merge_changes_nothing_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_pre_reopening_refresh_leaves_the_restart_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_pre_reopening_refresh_leaves_the_stored_latches_test(
		);
	}
	if (res == TEST_SUCCESS) {
		res = run_no_entry_refresh_merges_as_its_session_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_older_answer_brings_ttl_to_an_established_session_test(
		);
	}
	if (res == TEST_SUCCESS) {
		res = run_older_refresh_undoes_nothing_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_late_client_syn_restarts_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_resetting_no_timer_asks_time_left_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_same_stamp_refresh_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_restart_is_dated_after_the_connection_before_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_client_syn_with_reset_restarts_once_test();
	}

	dataplane_ut_free(ut);
	return res == TEST_SUCCESS ? 0 : 1;
}
