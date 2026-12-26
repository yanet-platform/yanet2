#pragma once

#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>

#define PACKET_HEADER_TYPE_UNKNOWN 0

// Marks in the transport type that no usable transport header was parsed:
// the packet carries a non-initial fragment, so everything at the transport
// offset is flow payload. The low byte keeps the declared protocol from the
// IP header for protocol-only classification. Equality dispatch on untagged
// protocol constants never matches a tagged value, which is what keeps
// header readers away from fragment payload.
#define PACKET_TRANSPORT_HEADER_UNAVAILABLE 0x100

#define PACKET_RECIRC_LIMIT_DEFAULT UINT16_C(64)
#define PACKET_RECIRC_LIMIT_MIN UINT16_C(4)
#define PACKET_RECIRC_LIMIT_MAX UINT16_C(256)

enum packet_flag {
	PACKET_FLAG_FRAGMENTED,
	// A sync packet emitted by a local fwstate; a downstream fwstate
	// passes it through instead of applying it as external sync.
	PACKET_FLAG_FWSTATE_SYNC_INTERNAL,
	// A locally emitted peer tunnel is not an input for reverse delivery.
	PACKET_FLAG_PEER_TUNNEL,
	PACKET_FLAG_REVERSE_TCP,
	PACKET_FLAG_REVERSE_UDP,
};

#define PACKET_REVERSE_FLAGS                                                   \
	((1u << PACKET_FLAG_REVERSE_TCP) | (1u << PACKET_FLAG_REVERSE_UDP))

struct rte_mbuf;

struct packet_header {
	uint16_t type;
	uint16_t ext_type;
	uint16_t offset;
	uint16_t pad;
};

struct network_header {
	uint16_t type;
	uint16_t offset;
};

struct transport_header {
	uint16_t type;
	uint16_t offset;
};

struct packet {
	struct packet *next;

	struct rte_mbuf *mbuf;

	uint32_t hash;

	uint16_t flags;
	uint16_t vlan;

	uint16_t recirc_remaining;
	uint8_t recirc_initialized;

	uint32_t flow_label; // 12 unused bits + 20 bits of the label

	// Fragment offset in the header's own units: the IPv4 field counts
	// 8-byte blocks, the IPv6 Fragment extension reports a byte offset.
	// Only nonzero-ness is load-bearing for parser decisions.
	uint16_t fragment_offset;

	// Cached first-segment byte length; mirrors the mbuf so packet_front
	// can sum bytes without touching DPDK.
	uint16_t data_len;

	struct network_header network_header;
	struct transport_header transport_header;
};

// Only the original packet on the same chain owns the saved quote.
// Both bits together reject delivery without repeating fanout.
static inline void
packet_invalidate_quote(struct packet *packet) {
	if (packet->flags &
	    (PACKET_REVERSE_FLAGS | (1u << PACKET_FLAG_PEER_TUNNEL))) {
		packet->flags &= ~(1u << PACKET_FLAG_PEER_TUNNEL);
		packet->flags |= PACKET_REVERSE_FLAGS;
	}
}

// Declared transport protocol of a packet: the protocol number from the IP
// header, meaningful even when the transport header itself is unavailable
// inside a non-initial fragment.
static inline uint8_t
packet_transport_protocol(const struct packet *packet) {
	return (uint8_t)(packet->transport_header.type & UINT8_C(0xff));
}

// Reports whether the unavailable transport-header tag is absent.
//
// A true result does not guarantee readable bytes; callers must check lengths.
static inline bool
packet_transport_header_available(const struct packet *packet) {
	return (packet->transport_header.type &
		PACKET_TRANSPORT_HEADER_UNAVAILABLE) == 0;
}

// Initialize a packet lineage's redirect credits once. Lazy because packets
// enter a pipeline before its module execution context supplies the configured
// limit, and the field is treated as "full budget" by every reader until the
// first explicit consumption. Callers must invoke this before the first
// redirect consumption on a freshly allocated packet, including after a
// successful clone.
static inline void
packet_recirc_init(struct packet *packet, uint16_t limit) {
	if (!packet->recirc_initialized) {
		packet->recirc_remaining = limit;
		packet->recirc_initialized = 1;
	}
}

// Consume one redirect from the packet lineage's assigned credits.
static inline bool
packet_recirc_try_redirect(struct packet *packet, uint16_t limit) {
	packet_recirc_init(packet, limit);

	if (packet->recirc_remaining == 0) {
		return false;
	}

	packet_invalidate_quote(packet);
	packet->recirc_remaining -= 1;
	return true;
}

struct packet_list {
	struct packet *first;
	struct packet **last;
};

static inline void
packet_list_init(struct packet_list *list) {
	list->first = NULL;
	list->last = NULL;
}

static inline void
packet_list_add(struct packet_list *list, struct packet *packet) {
	packet->next = NULL;
	if (list->last == NULL) {
		list->last = &list->first;
	}
	*list->last = packet;
	list->last = &packet->next;
}

static inline struct packet *
packet_list_first(struct packet_list *list) {
	return list->first;
}

// Move every packet from src into dst, leaving src empty.
static inline void
packet_list_concat(struct packet_list *dst, struct packet_list *src) {
	// Nothing to do if src is empty
	if (src->first == NULL) {
		return;
	}

	// Replace dst with src if dst is empty
	if (dst->first == NULL) {
		*dst = *src;
		packet_list_init(src);
		return;
	}

	*dst->last = packet_list_first(src);
	dst->last = src->last;

	packet_list_init(src);
}

static inline struct packet *
packet_list_pop(struct packet_list *packets) {
	struct packet *res = packets->first;
	if (res == NULL) {
		return res;
	}

	packets->first = res->next;
	if (packets->first == NULL) {
		packets->last = NULL;
	}

	return res;
}

// Sums the cached byte length of consecutive packets held in an array.
static inline uint64_t
packet_run_bytes(struct packet **packets, uint32_t count) {
	uint64_t bytes = 0;
	for (uint32_t idx = 0; idx < count; ++idx) {
		bytes += packets[idx]->data_len;
	}
	return bytes;
}

/*
 * Appends consecutive packets, held in an array and listed one after
 * another, to the list, and ends the list at the last of them.
 *
 * The packets belong to no list yet and keep their links to one
 * another: the splice hangs the run after the list's last packet by its
 * first packet and moves the list's tail to its last, without walking
 * the packets.
 */
static inline void
packet_list_add_run(
	struct packet_list *list, struct packet **packets, uint32_t count
) {
	if (count == 0) {
		return;
	}
	if (list->last == NULL) {
		list->last = &list->first;
	}
	*list->last = packets[0];
	list->last = &packets[count - 1]->next;
	packets[count - 1]->next = NULL;
}

static inline uint64_t
packet_list_count(struct packet_list *packets) {
	uint64_t count = 0;
	for (struct packet *pkt = packets->first; pkt != NULL;
	     pkt = pkt->next) {
		count += 1;
	}
	return count;
}

static inline uint64_t
packet_list_bytes(struct packet_list *packets) {
	uint64_t bytes = 0;

	for (struct packet *pkt = packets->first; pkt != NULL;
	     pkt = pkt->next) {
		bytes += pkt->data_len;
	}

	return bytes;
}
int
parse_ipv4_header(struct packet *packet, uint16_t *type, uint16_t *offset);

int
parse_ipv6_header(struct packet *packet, uint16_t *type, uint16_t *offset);

int
parse_packet(struct packet *packet);

struct yanet_ipv6_ext_2byte {
	uint8_t next_header;
	uint8_t extension_length;
} __attribute__((__packed__));

struct yanet_ipv6_ext_fragment {
	uint8_t next_header;
	uint8_t reserved;
	uint16_t offset_flag;
	uint32_t identification;
} __attribute__((__packed__));
