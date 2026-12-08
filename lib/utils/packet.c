#include "packet.h"
#include "rte_mbuf_core.h"

#include <netinet/in.h>
#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_tcp.h>
#include <rte_udp.h>

#include <assert.h>
#include <errno.h>
#include <stdalign.h>
#include <stdlib.h>

#include <rte_build_config.h>
#include <string.h>

#include "common/asan.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "yanet_build_config.h"

static struct rte_mbuf *
make_mbuf4(
	const uint8_t src_ip[NET4_LEN],
	const uint8_t dst_ip[NET4_LEN],
	uint16_t src_port,
	uint16_t dst_port,
	uint8_t proto,
	uint16_t flags
) {
	size_t total_size =
		sizeof(struct rte_mbuf) + RTE_PKTMBUF_HEADROOM + MBUF_MAX_SIZE;
	struct rte_mbuf *mbuf = aligned_alloc(64, total_size);
	if (!mbuf) {
		return NULL;
	}

	memset(mbuf, 0, sizeof(struct rte_mbuf));
	mbuf->refcnt = 1;

	uint16_t total_len =
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv4_hdr);
	if (proto == IPPROTO_UDP) {
		total_len += sizeof(struct rte_udp_hdr);
	} else {
		total_len += sizeof(struct rte_tcp_hdr);
	}

	mbuf->buf_addr = ((char *)mbuf) + sizeof(struct rte_mbuf);
	mbuf->data_len = MBUF_MAX_SIZE;
	mbuf->data_off = RTE_PKTMBUF_HEADROOM;
	mbuf->buf_len = MBUF_MAX_SIZE + RTE_PKTMBUF_HEADROOM;

	mbuf->pkt_len = total_len;
	mbuf->l2_len = sizeof(struct rte_ether_hdr);
	mbuf->l3_len = sizeof(struct rte_ipv4_hdr);

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *ip = (struct rte_ipv4_hdr *)(eth + 1);

	ip->version_ihl = 0x45;
	ip->type_of_service = 0;
	ip->total_length = rte_cpu_to_be_16(total_len - sizeof(*eth));
	ip->packet_id = 0;
	ip->fragment_offset = 0;
	ip->time_to_live = 64;
	ip->next_proto_id = proto;
	memcpy(&ip->src_addr, src_ip, 4);
	memcpy(&ip->dst_addr, dst_ip, 4);
	ip->hdr_checksum = 0;

	if (proto == IPPROTO_UDP) {
		struct rte_udp_hdr *udp = (struct rte_udp_hdr *)(ip + 1);
		udp->src_port = rte_cpu_to_be_16(src_port);
		udp->dst_port = rte_cpu_to_be_16(dst_port);
		udp->dgram_len = rte_cpu_to_be_16(sizeof(*udp));
		udp->dgram_cksum = 0;
	} else { // tcp
		struct rte_tcp_hdr *tcp = (struct rte_tcp_hdr *)(ip + 1);
		tcp->src_port = rte_cpu_to_be_16(src_port);
		tcp->dst_port = rte_cpu_to_be_16(dst_port);
		tcp->tcp_flags = flags;
	}

	return mbuf;
}

// IPv6 in host byte order
static struct rte_mbuf *
make_mbuf6(
	const uint8_t src_ip[NET6_LEN],
	const uint8_t dst_ip[NET6_LEN],
	uint16_t src_port,
	uint16_t dst_port,
	uint8_t proto,
	uint8_t flags
) {
	size_t total_size =
		sizeof(struct rte_mbuf) + RTE_PKTMBUF_HEADROOM + MBUF_MAX_SIZE;
	struct rte_mbuf *mbuf = aligned_alloc(64, total_size);
	if (!mbuf) {
		return NULL;
	}
	memset(mbuf, 0, sizeof(struct rte_mbuf));
	mbuf->refcnt = 1;

	uint16_t total_len =
		sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv6_hdr) +
		(proto == IPPROTO_UDP ? sizeof(struct rte_udp_hdr)
				      : sizeof(struct rte_tcp_hdr));

	mbuf->buf_addr = ((char *)mbuf) + sizeof(struct rte_mbuf);
	mbuf->data_len = MBUF_MAX_SIZE;
	mbuf->data_off = RTE_PKTMBUF_HEADROOM;
	mbuf->buf_len = MBUF_MAX_SIZE + RTE_PKTMBUF_HEADROOM;

	mbuf->pkt_len = total_len;
	mbuf->l2_len = sizeof(struct rte_ether_hdr);
	mbuf->l3_len = sizeof(struct rte_ipv6_hdr);
	mbuf->l4_len =
		(proto == IPPROTO_UDP ? sizeof(struct rte_udp_hdr)
				      : sizeof(struct rte_tcp_hdr));
	mbuf->packet_type =
		RTE_PTYPE_L2_ETHER | RTE_PTYPE_L3_IPV6 |
		(proto == IPPROTO_UDP ? RTE_PTYPE_L4_UDP : RTE_PTYPE_L4_TCP);

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ip = (struct rte_ipv6_hdr *)(eth + 1);
	ip->proto = proto;
	ip->payload_len = rte_cpu_to_be_16(
		proto == IPPROTO_UDP ? sizeof(struct rte_udp_hdr)
				     : sizeof(struct rte_tcp_hdr)
	);
	memcpy(ip->src_addr, src_ip, 16);
	memcpy(ip->dst_addr, dst_ip, 16);

	if (proto == IPPROTO_UDP) {
		struct rte_udp_hdr *udp = (struct rte_udp_hdr *)(ip + 1);
		udp->src_port = rte_cpu_to_be_16(src_port);
		udp->dst_port = rte_cpu_to_be_16(dst_port);
		udp->dgram_len = rte_cpu_to_be_16(sizeof(*udp));
		udp->dgram_cksum = 0;
	} else { // tcp
		struct rte_tcp_hdr *tcp = (struct rte_tcp_hdr *)(ip + 1);
		tcp->src_port = rte_cpu_to_be_16(src_port);
		tcp->dst_port = rte_cpu_to_be_16(dst_port);
		tcp->tcp_flags = flags;
	}

	return mbuf;
}

int
fill_packet_net4(
	struct packet *packet,
	const uint8_t src_ip[NET4_LEN],
	const uint8_t dst_ip[NET4_LEN],
	uint16_t src_port,
	uint16_t dst_port,
	uint8_t proto,
	uint16_t flags
) {
	struct rte_mbuf *mbuf =
		make_mbuf4(src_ip, dst_ip, src_port, dst_port, proto, flags);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	assert(packet->mbuf != NULL);
	return parse_packet(packet);
}

// IPv6 in host byte order
int
fill_packet_net6(
	struct packet *packet,
	const uint8_t src_ip[NET6_LEN],
	const uint8_t dst_ip[NET6_LEN],
	uint16_t src_port,
	uint16_t dst_port,
	uint8_t proto,
	uint16_t flags
) {
	struct rte_mbuf *mbuf =
		make_mbuf6(src_ip, dst_ip, src_port, dst_port, proto, flags);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	assert(packet->mbuf != NULL);
	return parse_packet(packet);
}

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
) {
	if (network_proto == IPPROTO_IP) {
		return fill_packet_net4(
			packet,
			src_ip,
			dst_ip,
			src_port,
			dst_port,
			transport_proto,
			flags
		);
	} else if (network_proto == IPPROTO_IPV6) {
		return fill_packet_net6(
			packet,
			src_ip,
			dst_ip,
			src_port,
			dst_port,
			transport_proto,
			flags
		);
	} else {
		return -1;
	}
}

void
free_packet(struct packet *packet) {
	struct rte_mbuf *seg = packet->mbuf;
	while (seg != NULL) {
		struct rte_mbuf *next = seg->next;
		free(seg);
		seg = next;
	}
}

struct rte_mbuf *
alloc_mbuf(uint16_t headroom, uint16_t pkt_len, uint16_t tailroom) {
	size_t buf_len = (size_t)headroom + pkt_len;
	size_t mbuf_size = sizeof(struct rte_mbuf) + buf_len + tailroom;
	size_t align = alignof(struct rte_mbuf);
	mbuf_size += (align - mbuf_size % align) % align;
	struct rte_mbuf *mbuf = aligned_alloc(align, mbuf_size);
	if (!mbuf) {
		return NULL;
	}
	memset(mbuf, 0, sizeof(*mbuf));
	mbuf->buf_addr = (char *)mbuf + sizeof(struct rte_mbuf);
	mbuf->buf_len = buf_len;
	mbuf->data_off = headroom;
	mbuf->data_len = pkt_len;
	mbuf->pkt_len = pkt_len;
	mbuf->nb_segs = 1;
	rte_mbuf_refcnt_set(mbuf, 1);
	memset(rte_pktmbuf_mtod(mbuf, void *), 0, pkt_len);
	return mbuf;
}

static void
init_mbuf_header(struct rte_mbuf *m, uint16_t size, uint16_t buf_len) {
	// Fresh and reused descriptor storage may both contain stale flags
	// that the pipeline would interpret as a hardware checksum verdict.
	memset(m, 0, sizeof(*m));
	m->priv_size = 0;
	m->buf_len = buf_len;
	m->buf_addr = m + 1;

	/* keep some headroom between start of buffer and data */
	m->data_off = RTE_MIN(RTE_PKTMBUF_HEADROOM, m->buf_len);

	/* init some constant fields */
	m->pool = NULL;
	m->nb_segs = 1;
	m->port = 1; // fix RTE_MBUF_PORT_INVALID;
	rte_mbuf_refcnt_set(m, 1);
	m->next = NULL;

	// Initialize mbuf data
	m->data_len = size;
	// TODO: multisegment packets
	m->pkt_len = size;
}

void
init_mbuf(struct rte_mbuf *m, struct packet_info *data, uint16_t buf_len) {
	init_mbuf_header(m, data->size, buf_len);
	memcpy(rte_pktmbuf_mtod(m, uint8_t *), data->data, data->size);
}

static int
init_packet_with_mbuf(
	struct packet *packet, struct rte_mbuf *mbuf, struct packet_info *data
) {
	(void)data;
	memset(packet, 0, sizeof(struct packet));
	packet->mbuf = mbuf;
	return parse_packet(packet);
}

uint8_t *
malloc_alloc(void *alloc, size_t align, size_t size) {
	(void)alloc;
	return aligned_alloc(align, size);
}

int
fill_packet_list(
	struct packet_list *packet_list,
	size_t packets_count,
	struct packet_info *packets,
	uint16_t mbuf_size
) {
	return fill_packet_list_custom_alloc(
		packet_list,
		packets_count,
		packets,
		mbuf_size,
		NULL,
		malloc_alloc
	);
}

void
free_packet_list(struct packet_list *packet_list) {
	while (1) {
		struct packet *packet = packet_list_pop(packet_list);
		if (packet == NULL) {
			break;
		}
		free_packet(packet);
	}
}

struct packet_info
packet_info(const struct packet *p) {
	struct rte_mbuf *m = packet_to_mbuf(p);
	// TODO: multisegment packets
	size_t size = m->data_len;
	uint8_t *data = rte_pktmbuf_mtod(m, uint8_t *);
	return (struct packet_info){data, size};
}

static size_t
packet_room_size(uint16_t size) {
	return RTE_ALIGN_CEIL(
		(size_t)RTE_PKTMBUF_HEADROOM + size, alignof(struct rte_mbuf)
	);
}

int
fill_packet_from_data(struct packet *packet, struct packet_info *data) {
	packet->mbuf = NULL;
	size_t buf_len = packet_room_size(data->size);
	if (buf_len > UINT16_MAX) {
		return -1;
	}
	struct rte_mbuf *mbuf = aligned_alloc(
		alignof(struct rte_mbuf), sizeof(struct rte_mbuf) + buf_len
	);
	if (mbuf == NULL) {
		return -1;
	}
	init_mbuf(mbuf, data, buf_len);
	int rc = init_packet_with_mbuf(packet, mbuf, data);
	if (rc != 0) {
		free(mbuf);
		packet->mbuf = NULL;
	}
	return rc;
}

#ifdef HAVE_ASAN
#define PACKET_GUARD alignof(struct rte_mbuf)
#else
#define PACKET_GUARD 0
#endif

struct mapped_packet_slot
mapped_packet_slot(uint16_t length) {
	size_t room = packet_room_size(length);
	if (length == 0 || room > UINT16_MAX) {
		return (struct mapped_packet_slot){0};
	}
	return (struct mapped_packet_slot){
		.size = 2 * PACKET_GUARD + sizeof(struct rte_mbuf) + room,
		.frame_offset = PACKET_GUARD + sizeof(struct rte_mbuf) +
				RTE_PKTMBUF_HEADROOM,
		.room = room,
	};
}

struct packet *
init_mapped_packet(uint8_t *frame, uint16_t length) {
	uint16_t room = mapped_packet_slot(length).room;
	if (room == 0) {
		return NULL;
	}
	struct packet *packet = (void *)(frame - RTE_PKTMBUF_HEADROOM);
	struct rte_mbuf *mbuf = (void *)((uint8_t *)packet - sizeof(*mbuf));
	asan_poison_memory_region((uint8_t *)mbuf - PACKET_GUARD, PACKET_GUARD);
	asan_poison_memory_region((uint8_t *)packet + room, PACKET_GUARD);
	init_mbuf_header(mbuf, length, room);
	return init_packet_with_mbuf(packet, mbuf, NULL) == 0 ? packet : NULL;
}

// Allocate one mbuf segment, copy len bytes from src into its data area.
//
// buf_len is the total buffer length (sizeof rte_mbuf is NOT included).
// data_off is the data offset within the buffer (headroom for seg 0, 0 for the
// rest). With buffer_at_end, the allocation holds the mbuf and the buffer
// alone, and ends where the buffer does: a write past it is outside the
// allocation, seen by AddressSanitizer. Returns the allocated mbuf, or NULL
// on failure.
static struct rte_mbuf *
alloc_seg(
	const uint8_t *src,
	uint16_t len,
	size_t buf_len,
	uint16_t data_off,
	bool buffer_at_end
) {
	size_t align = alignof(struct rte_mbuf);
	size_t alloc_size = sizeof(struct rte_mbuf) + buf_len;
	void *allocation;
	if (buffer_at_end) {
		// The allocation takes the size as it is, so that no alignment
		// padding lies behind the buffer.
		if (posix_memalign(&allocation, align, alloc_size) != 0) {
			return NULL;
		}
	} else {
		if (alloc_size % align != 0) {
			alloc_size += align - alloc_size % align;
		}
		allocation = aligned_alloc(align, alloc_size);
		if (allocation == NULL) {
			return NULL;
		}
	}
	struct rte_mbuf *m = allocation;
	memset(m, 0, sizeof(struct rte_mbuf));
	m->priv_size = 0;
	m->buf_addr = (char *)m + sizeof(struct rte_mbuf);
	m->buf_len = (uint16_t)buf_len;
	m->data_off = data_off;
	m->data_len = len;
	m->pkt_len = len;
	m->nb_segs = 1;
	m->pool = NULL;
	m->port = 1;
	m->next = NULL;
	rte_mbuf_refcnt_set(m, 1);
	memcpy(rte_pktmbuf_mtod(m, uint8_t *), src, len);
	return m;
}

// Fill a chained packet from one contiguous buffer split into seg_count
// segments, the first leaving head_tailroom bytes behind it.
//
// With first_buffer_at_end, the allocation of the first segment ends where
// its buffer does: a write past it is outside the allocation, seen by
// AddressSanitizer. The segments after it keep the alignment padding of
// their allocations behind their buffers.
static int
fill_packet_segments(
	struct packet *packet,
	struct packet_info *data,
	const uint16_t *seg_sizes,
	size_t seg_count,
	uint16_t head_tailroom,
	bool first_buffer_at_end
) {
	packet->mbuf = NULL;
	if (seg_count == 0) {
		errno = EINVAL;
		return -1;
	}

	// Validate that the segment sizes sum to the total packet size.
	uint32_t total = 0;
	for (size_t i = 0; i < seg_count; i++) {
		total += seg_sizes[i];
	}
	if (total != data->size) {
		errno = EINVAL;
		return -1;
	}

	// Allocate all segments, chaining as we go.
	struct rte_mbuf *head = NULL;
	struct rte_mbuf *prev = NULL;
	uint32_t offset = 0;

	for (size_t i = 0; i < seg_count; i++) {
		uint16_t seg_len = seg_sizes[i];
		size_t buf_len;
		uint16_t data_off;

		bool buffer_at_end = false;
		if (i == 0) {
			buf_len =
				RTE_PKTMBUF_HEADROOM + seg_len + head_tailroom;
			// The buffer length is a sixteen-bit field of the mbuf.

			// The first segment is refused when its headroom, bytes
			// and tailroom do not fit it: nothing is allocated yet.
			if (buf_len > UINT16_MAX) {
				errno = EINVAL;
				return -1;
			}
			data_off =
				RTE_MIN(RTE_PKTMBUF_HEADROOM,
					(uint16_t)buf_len);
			buffer_at_end = first_buffer_at_end;
		} else {
			buf_len = seg_len;
			data_off = 0;
		}

		struct rte_mbuf *seg = alloc_seg(
			data->data + offset,
			seg_len,
			buf_len,
			data_off,
			buffer_at_end
		);
		if (seg == NULL) {
			// Free everything allocated so far.
			struct rte_mbuf *s = head;
			while (s != NULL) {
				struct rte_mbuf *next = s->next;
				free(s);
				s = next;
			}
			errno = ENOMEM;
			return -1;
		}

		if (head == NULL) {
			head = seg;
		}
		if (prev != NULL) {
			prev->next = seg;
		}
		prev = seg;
		offset += seg_len;
	}

	// Fix up the head: nb_segs and pkt_len cover the whole chain.
	head->nb_segs = (uint16_t)seg_count;
	head->pkt_len = data->size;

	return init_packet_with_mbuf(packet, head, data);
}

int
fill_packet_from_segments(
	struct packet *packet,
	struct packet_info *data,
	const uint16_t *seg_sizes,
	size_t seg_count
) {
	return fill_packet_segments(
		packet, data, seg_sizes, seg_count, 0, false
	);
}

int
fill_packet_from_segments_with_tailroom(
	struct packet *packet,
	struct packet_info *data,
	const uint16_t *seg_sizes,
	size_t seg_count,
	uint16_t head_tailroom
) {
	return fill_packet_segments(
		packet, data, seg_sizes, seg_count, head_tailroom, true
	);
}

int
fill_packet_list_custom_alloc(
	struct packet_list *packet_list,
	size_t packets_count,
	struct packet_info *packets,
	uint16_t mbuf_size,
	void *alloc,
	alloc_func alloc_func
) {
	packet_list_init(packet_list);

	for (size_t i = 0; i < packets_count; i++) {
		struct packet_info *data = &packets[i];
		size_t cur_mbuf_size = mbuf_size;
		if (cur_mbuf_size == 0) {
			size_t buf_len = RTE_PKTMBUF_HEADROOM + data->size;
			if (buf_len % alignof(struct rte_mbuf) != 0) {
				size_t a = alignof(struct rte_mbuf);
				buf_len += a - buf_len % a;
			}
			cur_mbuf_size = buf_len + sizeof(struct rte_mbuf);
		}
		struct rte_mbuf *m = (struct rte_mbuf *)alloc_func(
			alloc, alignof(struct rte_mbuf), cur_mbuf_size
		);
		if (m == NULL) {
			return -1;
		}
		init_mbuf(m, data, cur_mbuf_size);
		struct packet *p = mbuf_to_packet(m);
		if (init_packet_with_mbuf(p, m, data) != 0) {
			return -1;
		}

		packet_list_add(packet_list, p);
	}

	return 0;
}

void
free_packet_list_custom_alloc(
	struct packet_list *packet_list,
	size_t mbuf_size,
	void *alloc,
	free_func free_func
) {
	while (1) {
		struct packet *packet = packet_list_pop(packet_list);
		if (packet == NULL) {
			break;
		}
		free_func(
			alloc, packet->mbuf, alignof(struct rte_mbuf), mbuf_size
		);
	}
}
