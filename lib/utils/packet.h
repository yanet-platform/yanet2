#pragma once

#include <stddef.h>

#include <common/memory.h>
#include <common/network.h>

#include <lib/dataplane/module/module.h>
#include <lib/dataplane/packet/packet.h>

int
fill_packet_net4(
	struct packet *packet,
	const uint8_t src_ip[NET4_LEN],
	const uint8_t dst_ip[NET4_LEN],
	uint16_t src_port,
	uint16_t dst_port,
	uint8_t proto,
	uint16_t flags
);

int
fill_packet_net6(
	struct packet *packet,
	const uint8_t src_ip[NET6_LEN],
	const uint8_t dst_ip[NET6_LEN],
	uint16_t src_port,
	uint16_t dst_port,
	uint8_t proto,
	uint16_t flags
);

int
fill_packet(
	struct packet *packet,
	const uint8_t *src_ip,
	const uint8_t *dst_ip,
	uint16_t src_port,
	uint16_t dst_port,
	uint8_t transport_proto,
	uint8_t network_proto,
	uint16_t flags
);

void
free_packet(struct packet *packet);

// A slot includes the native descriptor, room and sanitizer redzones.
struct mapped_packet_slot {
	size_t size;
	uint16_t frame_offset;
	uint16_t room;
};

struct mapped_packet_slot
mapped_packet_slot(uint16_t length);

struct packet *
init_mapped_packet(uint8_t *frame, uint16_t length);

struct packet_info {
	const uint8_t *data;
	uint16_t size;
};

struct packet_info
packet_info(const struct packet *p);

int
fill_packet_list(
	struct packet_list *packet_list,
	size_t packets_count,
	struct packet_info *packets,
	uint16_t mbuf_size
);

typedef uint8_t *(*alloc_func)(void *alloc, size_t align, size_t size);

int
fill_packet_list_custom_alloc(
	struct packet_list *packet_list,
	size_t packets_count,
	struct packet_info *packets,
	uint16_t mbuf_size,
	void *alloc,
	alloc_func alloc_func
);

/// Free packet list in case its `rte_mbuf`s were allocated with malloc.
void
free_packet_list(struct packet_list *packet_list);

typedef uint8_t *(*free_func)(
	void *alloc, void *ptr, size_t align, size_t size
);

void
free_packet_list_custom_alloc(
	struct packet_list *packet_list,
	size_t mbuf_size,
	void *alloc,
	free_func free
);

int
fill_packet_from_data(struct packet *packet, struct packet_info *data);

// Build a multi-segment (chained) packet from one contiguous buffer split
// into seg_count segments of the given byte sizes (sum must equal data->size).
//
// Each segment mbuf holds its own segment alone, in a buffer rounded up to the
// alignment of the mbuf: an over-read past a segment's bytes is detectable by
// AddressSanitizer once past that rounding. The head mbuf carries nb_segs and
// pkt_len (the total size); each segment carries its own data_len and the
// next-pointer chain. Runs parse_packet on the head.
//
// For a constructed chain, return the parser's result. The caller owns the
// chain even when the parser rejects it.
// Construction failure leaves a null mbuf and returns -1 with errno set to
// EINVAL for invalid geometry or ENOMEM for allocation failure.
int
fill_packet_from_segments(
	struct packet *packet,
	struct packet_info *data,
	const uint16_t *seg_sizes,
	size_t seg_count
);

// fill_packet_from_segments leaving head_tailroom bytes behind the first
// segment.
//
// A module that grows a packet takes the room behind its first segment before
// it chains another one. The buffer ends where that room does, none asked for
// as well, so a write past it is detectable by AddressSanitizer. The first
// segment is refused when its headroom, bytes and tailroom do not fit the
// sixteen-bit length of an mbuf buffer.
int
fill_packet_from_segments_with_tailroom(
	struct packet *packet,
	struct packet_info *data,
	const uint16_t *seg_sizes,
	size_t seg_count,
	uint16_t head_tailroom
);

void
init_mbuf(struct rte_mbuf *m, struct packet_info *data, uint16_t buf_len);

/// Allocate an mbuf using the default C allocator (aligned_alloc).
/// The buffer is laid out as `headroom + pkt_len + tailroom`; the data area is
/// zeroed and refcount is initialised to 1. The caller owns the returned mbuf
/// and must release it with free().
/// Returns NULL on allocation failure.
struct rte_mbuf *
alloc_mbuf(uint16_t headroom, uint16_t pkt_len, uint16_t tailroom);
