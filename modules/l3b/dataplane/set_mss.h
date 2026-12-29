#pragma once

#include "process.h"

enum set_mss_result { MSS_OK, MSS_MALFORMED, MSS_BUFFER };

// Test and standalone handlers link only the inline mbuf API.
static inline const void *
set_mss_read(
	struct rte_mbuf *mbuf, uint32_t offset, uint32_t size, uint8_t *scratch
) {
	const void *head = l3b_mbuf_read_head(mbuf, offset, size);
	if (head) {
		return head;
	}
	uint32_t copied = 0;
	for (uint16_t left = mbuf->nb_segs; mbuf && left;
	     --left, mbuf = mbuf->next) {
		uint32_t len = rte_pktmbuf_data_len(mbuf);
		if (offset >= len) {
			offset -= len;
			continue;
		}
		uint32_t take = RTE_MIN(len - offset, size - copied);
		memcpy(scratch + copied,
		       rte_pktmbuf_mtod_offset(mbuf, const uint8_t *, offset),
		       take);
		copied += take;
		if (copied == size) {
			return scratch;
		}
		offset = 0;
	}
	return NULL;
}

// Validate the full option list before touching either the value or checksum.
static inline enum set_mss_result
set_mss_tcp(
	struct rte_mbuf *mbuf, uint32_t offset, uint32_t length, uint16_t limit
) {
	uint8_t scratch[60];
	if (length < sizeof(struct rte_tcp_hdr)) {
		return MSS_MALFORMED;
	}
	const struct rte_tcp_hdr *tcp =
		set_mss_read(mbuf, offset, sizeof(*tcp), scratch);
	if (!tcp) {
		return MSS_MALFORMED;
	}
	if ((tcp->tcp_flags & (RTE_TCP_SYN_FLAG | RTE_TCP_RST_FLAG)) !=
	    RTE_TCP_SYN_FLAG) {
		return MSS_OK;
	}
	uint32_t size = (tcp->data_off >> 4) * 4;
	if (size < sizeof(*tcp) || size > length) {
		return MSS_MALFORMED;
	}
	const uint8_t *bytes = set_mss_read(mbuf, offset, size, scratch);
	if (!bytes) {
		return MSS_MALFORMED;
	}
	uint32_t value = 0;
	bool authenticated = false;
	for (uint32_t pos = sizeof(*tcp); pos < size;) {
		uint8_t kind = bytes[pos];
		if (kind == 0) {
			break;
		}
		if (kind == 1) {
			pos++;
			continue;
		}
		if (size - pos < 2) {
			return MSS_MALFORMED;
		}
		uint8_t len = bytes[pos + 1];
		if (len < 2 || len > size - pos || (kind == 2 && len != 4) ||
		    (kind == 19 && len != 18) || (kind == 29 && len < 4)) {
			return MSS_MALFORMED;
		}
		authenticated |= kind == 19 || kind == 29;
		if (kind == 2 && !value) {
			value = pos + 2;
		}
		pos += len;
	}
	if (!value || authenticated) {
		return MSS_OK;
	}
	uint16_t old;
	memcpy(&old, bytes + value, sizeof(old));
	if (rte_be_to_cpu_16(old) <= limit) {
		return MSS_OK;
	}
	if (!RTE_MBUF_DIRECT(mbuf) || rte_mbuf_refcnt_read(mbuf) != 1 ||
	    offset + value + 2 > rte_pktmbuf_data_len(mbuf)) {
		return MSS_BUFFER;
	}
	struct rte_tcp_hdr *out =
		rte_pktmbuf_mtod_offset(mbuf, struct rte_tcp_hdr *, offset);
	uint16_t replacement = rte_cpu_to_be_16(limit);
	memcpy((uint8_t *)out + value, &replacement, sizeof(replacement));
	// An odd offset exchanges the two bytes' checksum weights.
	if (value & 1) {
		old = rte_bswap16(old);
		replacement = rte_bswap16(replacement);
	}
	out->cksum =
		~l3b_csum_add(l3b_csum_add(~out->cksum, ~old), replacement);
	return MSS_OK;
}

static inline enum set_mss_result
set_mss_packet(struct packet *packet, uint16_t limit) {
	if (packet->network_header.type !=
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6) ||
	    packet_transport_protocol(packet) != IPPROTO_TCP) {
		return MSS_OK;
	}
	// The shared IPv6 walk returns COUNTER_INVALID on success and a
	// configured reason otherwise. This step groups all parser failures.
	static const struct module_config reasons = {0};
	struct l3b_transport transport;
	if (l3b_ipv6_transport(&reasons, packet, &transport) !=
	    COUNTER_INVALID) {
		return MSS_MALFORMED;
	}
	if (transport.proto != IPPROTO_TCP) {
		return MSS_OK;
	}
	if (packet->transport_header.offset != transport.offset ||
	    packet->transport_header.type != IPPROTO_TCP) {
		return MSS_MALFORMED;
	}
	return set_mss_tcp(
		packet_to_mbuf(packet),
		transport.offset,
		transport.end - transport.offset,
		limit
	);
}
