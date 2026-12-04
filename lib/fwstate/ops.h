#pragma once

#include <assert.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "nat64state.h"
#include "types.h"

// Install fwstate's fwmap callbacks into the statemap registry; idempotent,
// and run by the registry's constructor at startup (see registry.c).
void
fwstate_fwmap_registry_ensure(void);

/*
 * NOTE: the `size` argument of every callback below is currently ignored
 * (the hard-cast makes it redundant). A temporary assert is kept as a
 * correctness net until Phase 2 removes the `size` parameter entirely.
 * See https://github.com/yanet-platform/yanet2/issues/1534.
 */

// === Custom copy functions for fwmap keys and values.

static inline void
fwmap_copy_key_fw4(void *dst, const void *src, size_t size) {
	assert(size == sizeof(struct fw4_state_key));
	const struct fw4_state_key *s = (const struct fw4_state_key *)src;
	struct fw4_state_key *d = (struct fw4_state_key *)dst;

	*d = *s;
}

static inline void
fwmap_copy_key_fw6(void *dst, const void *src, size_t size) {
	assert(size == sizeof(struct fw6_state_key));
	const struct fw6_state_key *s = (const struct fw6_state_key *)src;
	struct fw6_state_key *d = (struct fw6_state_key *)dst;

	*d = *s;
}

// In-layer update for an fwstate entry.
//
// When `dst_empty` is true this is a fresh insert and we simply copy *src.
// Otherwise *dst already holds the previous value of the same key in the same
// active layer, and we must accumulate state across the update so that no
// information is lost between consecutive sync frames.
static inline void
fwmap_update_value_fwstate(
	void *dst, const void *src, bool dst_empty, size_t size
) {
	assert(size == sizeof(struct fw_state_value));
	const struct fw_state_value *s = (const struct fw_state_value *)src;
	struct fw_state_value *d = (struct fw_state_value *)dst;

	if (dst_empty) {
		*d = *s;
		return;
	}

	// Snapshot the previous value before we overwrite *dst with *src.
	struct fw_state_value old = *d;
	*d = *s;

	// Update: take ownership/timestamp/last_ttl from the incoming frame,
	// but keep the original creation timestamp so the connection age is
	// preserved.
	d->created_at = old.created_at;
	// (external, updated_at, and last_ttl are inherited from *s by *d =
	// *s.)

	// Merge: TCP flags accumulate across frames (FIN/SYN/RST/ACK once seen,
	// stays seen), and per-direction packet counters are summed.
	d->flags.raw |= old.flags.raw;
	d->packets_forward += old.packets_forward;
	d->packets_backward += old.packets_backward;
}

// Cross-layer promotion of an fwstate entry from a stale (lower) layer into
// a freshly allocated slot in the active layer.
//
// *dst points to the new empty slot. *new_value is the incoming value being
// inserted into the active layer. *old_value is the existing value located in
// a stale layer below. We combine both:
//   - created_at is taken from the oldest copy (the stale one);
//   - external and updated_at are taken from the incoming value;
//   - TCP flags are OR-merged;
//   - per-direction packet counters are summed.
static inline void
fwmap_promote_value_fwstate(
	void *dst, const void *new_value, const void *old_value, size_t size
) {
	assert(size == sizeof(struct fw_state_value));

	struct fw_state_value *d = (struct fw_state_value *)dst;
	const struct fw_state_value *new_v =
		(const struct fw_state_value *)new_value;
	const struct fw_state_value *old_v =
		(const struct fw_state_value *)old_value;

	// Update: ownership, last-seen timestamp, and last_ttl come from the
	// incoming frame; the creation timestamp comes from the older copy in
	// the stale layer so the connection age is preserved across promotion.
	d->external = new_v->external;
	d->updated_at = new_v->updated_at;
	d->created_at = old_v->created_at;
	d->last_ttl = new_v->last_ttl;

	// Merge: TCP flags are OR-combined and per-direction packet counters
	// are summed across the two layers.
	d->flags.raw = new_v->flags.raw | old_v->flags.raw;
	d->packets_backward = new_v->packets_backward + old_v->packets_backward;
	d->packets_forward = new_v->packets_forward + old_v->packets_forward;
}

// == Custom key comparison functions for fwstate keys.

static inline bool
fwmap_fw4_key_equal(const void *a, const void *b, size_t size) {
	assert(size == sizeof(struct fw4_state_key));
	const struct fw4_state_key *k1 = (const struct fw4_state_key *)a;
	const struct fw4_state_key *k2 = (const struct fw4_state_key *)b;

	return k1->hdr.proto == k2->hdr.proto &&
	       k1->hdr.src_port == k2->hdr.src_port &&
	       k1->hdr.dst_port == k2->hdr.dst_port &&
	       k1->src_addr == k2->src_addr && k1->dst_addr == k2->dst_addr;
}

static inline bool
fwmap_fw6_key_equal(const void *a, const void *b, size_t size) {
	assert(size == sizeof(struct fw6_state_key));
	const struct fw6_state_key *k1 = (const struct fw6_state_key *)a;
	const struct fw6_state_key *k2 = (const struct fw6_state_key *)b;

	return k1->hdr.proto == k2->hdr.proto &&
	       k1->hdr.src_port == k2->hdr.src_port &&
	       k1->hdr.dst_port == k2->hdr.dst_port &&
	       memcmp(k1->src_addr, k2->src_addr, sizeof(k1->src_addr)) == 0 &&
	       memcmp(k1->dst_addr, k2->dst_addr, sizeof(k1->dst_addr)) == 0;
}

// == Semantic hash and equality for the nat64state keys.
//
// The key structs carry padding (the header's alignment word and the wan
// key's inner gap) that bytewise hashing and equality would fold into
// the key's identity: a caller that assigns every documented field of a
// non-zero-initialized key would miss a session inserted from an
// equal-valued key with different padding bytes. These callbacks read
// only the documented fields.

static inline uint64_t
fwmap_hash_nat64state_lan(const void *key, size_t key_size, uint32_t seed) {
	(void)key_size;
	const struct nat64state_lan_key *k = key;
	uint64_t hash = 14695981039346656037ULL ^ (uint64_t)seed;
	const uint64_t fnv_prime = 1099511628211ULL;
	const uint16_t fields[3] = {
		k->hdr.proto, k->hdr.src_port, k->hdr.dst_port
	};
	for (size_t i = 0; i < 3; ++i) {
		for (size_t b = 0; b < sizeof(uint16_t); ++b) {
			hash ^= ((const uint8_t *)&fields[i])[b];
			hash *= fnv_prime;
		}
	}
	for (size_t i = 0; i < 16; ++i) {
		hash ^= k->src_addr[i];
		hash *= fnv_prime;
		hash ^= k->dst_addr[i];
		hash *= fnv_prime;
	}
	return hash;
}

static inline uint64_t
fwmap_hash_nat64state_wan(const void *key, size_t key_size, uint32_t seed) {
	(void)key_size;
	const struct nat64state_wan_key *k = key;
	uint64_t hash = 14695981039346656037ULL ^ (uint64_t)seed;
	const uint64_t fnv_prime = 1099511628211ULL;
	const uint16_t fields[3] = {
		k->hdr.proto, k->hdr.src_port, k->hdr.dst_port
	};
	for (size_t i = 0; i < 3; ++i) {
		for (size_t b = 0; b < sizeof(uint16_t); ++b) {
			hash ^= ((const uint8_t *)&fields[i])[b];
			hash *= fnv_prime;
		}
	}
	for (size_t i = 0; i < 4; ++i) {
		hash ^= ((const uint8_t *)&k->local_addr)[i];
		hash *= fnv_prime;
		hash ^= ((const uint8_t *)&k->remote_addr)[i];
		hash *= fnv_prime;
	}
	return hash;
}

static inline bool
fwmap_key_equal_nat64state_lan(const void *a, const void *b, size_t size) {
	(void)size;
	const struct nat64state_lan_key *x = a;
	const struct nat64state_lan_key *y = b;
	return x->hdr.proto == y->hdr.proto &&
	       x->hdr.src_port == y->hdr.src_port &&
	       x->hdr.dst_port == y->hdr.dst_port &&
	       memcmp(x->src_addr, y->src_addr, 16) == 0 &&
	       memcmp(x->dst_addr, y->dst_addr, 16) == 0;
}

static inline bool
fwmap_key_equal_nat64state_wan(const void *a, const void *b, size_t size) {
	(void)size;
	const struct nat64state_wan_key *x = a;
	const struct nat64state_wan_key *y = b;
	return x->hdr.proto == y->hdr.proto &&
	       x->hdr.src_port == y->hdr.src_port &&
	       x->hdr.dst_port == y->hdr.dst_port &&
	       x->local_addr == y->local_addr &&
	       x->remote_addr == y->remote_addr;
}

// == Value merge for the stateful NAT64 session tables.
//
// A session's identity (the pool allocation on the lan side, the original
// IPv6 source and client port on the wan side, and the NAT64 prefix the
// session left with) is chosen once at flow creation and must survive
// every later refresh: a refresh carries the mapping it read from the
// table, but a racing first packet on another worker may have installed
// a different one — the older copy in the slot wins.

// In-layer update for a nat64state session entry.
//
// A merge leaves the entry the time and TTL of the connection's newest packet,
// while the table sets the slot's deadline from the insert of the refresh,
// whatever packet it is of. The deadline is wrong for the entry when a merge
// moves the session to another lifetime, as a client SYN's when its refresh did
// not know the session established, a closing FIN's when its lookup found the
// session established, or an older refresh's when it lands after a newer one. A
// caller that needs the deadline to follow reads the entry back under the lock
// of its insert, releases the lock, and inserts again on the lifetime produced.
static inline void
fwmap_update_value_nat64state(
	void *dst, const void *src, bool dst_empty, size_t size
) {
	assert(size == sizeof(struct nat64state_value));
	const struct nat64state_value *s = (const struct nat64state_value *)src;
	struct nat64state_value *d = (struct nat64state_value *)dst;

	if (dst_empty) {
		*d = *s;
		// A first write stores the refresh as it is, a session a client
		// SYN makes aside.
		//
		// It starts with none of the latches the SYN carries and on the
		// time of its packet: the entry the SYN was built from is gone,
		// and a refresh of that connection is to find another one.
		if (s->reopening) {
			d->tcp_established = false;
			d->lan_closed = false;
			d->wan_closed = false;
			d->created_at = d->updated_at;
		}
		return;
	}

	struct nat64state_value old = *d;
	*d = *s;
	// The session identity never changes after creation: its allocation,
	// client port, client address and prefix win over a refresh.
	//
	// They win whatever their bytes, none of them read as empty.
	d->ip4 = old.ip4;
	d->port = old.port;
	d->cli_port = old.cli_port;
	memcpy(d->src6, old.src6, sizeof(d->src6));
	memcpy(d->prefix, old.prefix, sizeof(d->prefix));
	// The creation time tells a refresh built before a restart from one
	// of the connection stored: the former's latches are left out.
	//
	// A refresh carries the creation time of the entry it was built from,
	// and a client SYN that restarts a session stamps the entry with the
	// time of its packet, or one tick past the old connection where the two
	// share a stamp. A refresh carrying one before that speaks for the
	// connection that ended: one built before the SYN, and one a packet
	// made on finding no entry in a stamp the tick moved past. One carrying
	// the time stored or a later one is the session's own, and merges as
	// its refresh, keeping the establishment its own answer brings.
	d->created_at = old.created_at;
	// Of the connection stored, a refresh speaks for the entry as it
	// stands unless a newer packet refreshed it first.
	//
	// The establishment and the closing halves latch then, and a client
	// SYN makes a session the client has closed, or one a reset ended,
	// start over: nothing of the connection before survives it. The new
	// connection is dated from the SYN, or a tick past the old one where
	// both share a stamp: a refresh of the connection that ended then
	// finds another. A reset does not latch: a refresh that carries one
	// parks a session neither end has closed on the transitory lifetime,
	// and the next one ends the parking unless it carries one too.
	bool same = s->created_at >= old.created_at;
	bool older = s->updated_at < old.updated_at;
	if (same && !older) {
		// A client SYN brings no latch of its own.
		//
		// The remote's answer establishes a session, and a FIN apart
		// from a SYN closes a half. The second merge of the read-back
		// above finds the connection the SYN made, and has to leave it
		// as the first merge did.
		bool syn = d->reopening;
		// A session the client has closed, or one a reset ended: the
		// reset stored or the one in the SYN's own packet.
		bool over = old.lan_closed || old.reset || d->reset;
		// The session a client SYN carrying a reset made at this
		// refresh's own stamp is started over already.
		//
		// It is the read-back of the SYN, or a twin of its burst. The
		// session holds nothing of a connection before it, so the SYN
		// leaves its time alone, as the second merge of the read-back
		// has to.
		bool syn_parked = old.reopening && old.reset && d->reset &&
				  old.updated_at == d->updated_at;
		bool restarts = syn && over && !syn_parked;
		d->tcp_established = (!syn && d->tcp_established) ||
				     (!restarts && old.tcp_established);
		d->lan_closed = (!syn && d->lan_closed) ||
				(!restarts && old.lan_closed);
		d->wan_closed = (!syn && d->wan_closed) ||
				(!restarts && old.wan_closed);
		if (restarts) {
			d->created_at = d->updated_at > old.created_at
						? d->updated_at
						: old.created_at + 1;
		}
		return;
	}
	// A refresh of another connection leaves the connection stored
	// alone; one older than the last refresh merges its latches only.
	//
	// A packet sent before cannot end what a later one began: an older
	// refresh undoes no reset and no reopening. Its latches still count,
	// what it saw having happened before the newer packet, but those a
	// client SYN carries are none of the connection, as on the newest
	// packet.
	if (same) {
		// An older client SYN brings no latch of its own here as well.
		d->tcp_established = (!d->reopening && d->tcp_established) ||
				     old.tcp_established;
		d->lan_closed =
			(!d->reopening && d->lan_closed) || old.lan_closed;
		d->wan_closed =
			(!d->reopening && d->wan_closed) || old.wan_closed;
	} else {
		d->tcp_established = old.tcp_established;
		d->lan_closed = old.lan_closed;
		d->wan_closed = old.wan_closed;
	}
	d->reset = old.reset;
	d->reopening = old.reopening;
	// The entry keeps the time and the TTL of the newest packet of
	// the connection stored.
	//
	// An older refresh does not move them back, and one of another
	// connection does not move them at all. The client SYN that made the
	// connection stored is of it: its read-back brings the time and the TTL
	// it asked for.
	if ((!same && !nat64state_refresh_made_connection(&old, s)) || older) {
		d->updated_at = old.updated_at;
		d->last_ttl = old.last_ttl;
	}
}

// Cross-layer promotion of a nat64state entry into a fresh slot of the
// active layer, merged as the update above, the slot's deadline aside.
//
// A stale layer holds the session as it was when the layer stopped being
// the head, deadline included. A lifetime the newer layers cut since, as
// a reset, a reopening or a close does, belongs to the entry that cut it:
// once that entry is gone, a lookup and the promotion search of an insert
// both reach the copy, and the promotion merges the longer lifetime back.
// So a session's lifetime holds only for a table in which an expired
// entry shadows the copies behind it for as long as they live, wherever
// it sits.
static inline void
fwmap_promote_value_nat64state(
	void *dst, const void *new_value, const void *old_value, size_t size
) {
	assert(size == sizeof(struct nat64state_value));

	struct nat64state_value *d = (struct nat64state_value *)dst;
	const struct nat64state_value *new_v =
		(const struct nat64state_value *)new_value;
	const struct nat64state_value *old_v =
		(const struct nat64state_value *)old_value;

	*d = *new_v;
	d->ip4 = old_v->ip4;
	d->port = old_v->port;
	d->cli_port = old_v->cli_port;
	memcpy(d->src6, old_v->src6, sizeof(d->src6));
	memcpy(d->prefix, old_v->prefix, sizeof(d->prefix));
	// The refresh and the stale layer may come from two connections of
	// the tuple, or from two packets of one. Both orders are the update's.
	//
	// A refresh of the connection in the stale layer, or one made on
	// finding no entry, merges as in an update: its newest packet merges
	// the latches, and a client SYN makes a session the client has
	// closed, or one a reset ended, start over; an older one adds its
	// latches alone, but those a client SYN carries are none of the
	// connection. A refresh built before a restart leaves the stale
	// layer's connection alone, its time and TTL included, the client
	// SYN that made it aside.
	d->created_at = old_v->created_at;
	bool same = new_v->created_at >= old_v->created_at;
	bool older = new_v->updated_at < old_v->updated_at;
	if (same && !older) {
		// A client SYN brings no latch of its own here as well.
		bool syn = new_v->reopening;
		// A session the client has closed, or one a reset ended: the
		// reset stored or the one in the SYN's own packet.
		bool over = old_v->lan_closed || old_v->reset || new_v->reset;
		// The session a client SYN carrying a reset made at this
		// refresh's own stamp is started over already.
		//
		// It is the read-back of the SYN, or a twin of its burst. The
		// session holds nothing of a connection before it, so the SYN
		// leaves its time alone, as the second merge of the read-back
		// has to.
		bool syn_parked = old_v->reopening && old_v->reset &&
				  new_v->reset &&
				  old_v->updated_at == new_v->updated_at;
		bool restarts = syn && over && !syn_parked;
		d->tcp_established = (!syn && new_v->tcp_established) ||
				     (!restarts && old_v->tcp_established);
		d->lan_closed = (!syn && new_v->lan_closed) ||
				(!restarts && old_v->lan_closed);
		d->wan_closed = (!syn && new_v->wan_closed) ||
				(!restarts && old_v->wan_closed);
		if (restarts) {
			d->created_at = new_v->updated_at > old_v->created_at
						? new_v->updated_at
						: old_v->created_at + 1;
		}
		return;
	}
	if (same) {
		// An older client SYN brings no latch of its own here as well.
		d->tcp_established =
			(!new_v->reopening && new_v->tcp_established) ||
			old_v->tcp_established;
		d->lan_closed = (!new_v->reopening && new_v->lan_closed) ||
				old_v->lan_closed;
		d->wan_closed = (!new_v->reopening && new_v->wan_closed) ||
				old_v->wan_closed;
	} else {
		d->tcp_established = old_v->tcp_established;
		d->lan_closed = old_v->lan_closed;
		d->wan_closed = old_v->wan_closed;
	}
	d->reset = old_v->reset;
	d->reopening = old_v->reopening;
	if ((!same && !nat64state_refresh_made_connection(old_v, new_v)) ||
	    older) {
		d->updated_at = old_v->updated_at;
		d->last_ttl = old_v->last_ttl;
	}
}
