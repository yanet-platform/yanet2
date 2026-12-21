#include "dataplane.h"

#include "config.h"

#include <netinet/icmp6.h>
#include <netinet/ip_icmp.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_tcp.h>
#include <rte_udp.h>

#include "common/container_of.h"
#include "common/crc32.h"
#include "common/memory_address.h"

#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/encap.h"
#include "lib/dataplane/packet/icmp.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/worker/worker.h"

#include "filter_lookup.h"

#define UNRDUP_TUNNEL_TTL 64
#define UNRDUP_IPV6_EXTENSION_LIMIT 8

enum unrdup_header_status {
	UNRDUP_HEADER_VALID,
	UNRDUP_HEADER_MALFORMED,
	UNRDUP_HEADER_FRAGMENT,
	UNRDUP_HEADER_UNSUPPORTED_AH,
};

static int
unrdup_validate_ipv4_options(
	struct rte_mbuf *mbuf, uint32_t offset, uint32_t options_len, int quoted
);
static enum unrdup_header_status
unrdup_skip_ipv6_ext(
	struct rte_mbuf *mbuf,
	uint32_t end,
	uint8_t *proto,
	uint32_t *offset,
	bool *quoted_first_fragment
);

struct unrdup_module {
	struct module module;
};

struct unrdup_fanout {
	struct dp_worker *dp_worker;
	struct unrdup_module_config *config;
	struct packet_front *packet_front;
	struct counter_storage *counter_storage;
};

static inline void
unrdup_count_event(
	struct counter_storage *counter_storage, uint64_t counter_id
) {
	uint64_t *counters = counter_get_address(counter_id, counter_storage);
	counters[0] += 1;
}

static inline void
unrdup_count_packet(
	struct counter_storage *counter_storage,
	uint64_t counter_id,
	uint32_t bytes
) {
	uint64_t *counters = counter_get_address(counter_id, counter_storage);
	counters[0] += 1;
	counters[1] += bytes;
}

struct unrdup_offending_flow {
	struct net_addr vip;
	uint8_t ports[2 * sizeof(uint16_t)];
	enum ip_family family;
	uint8_t proto;
	uint32_t entropy;
};

static enum unrdup_header_status
unrdup_outer_end(struct packet *packet, uint32_t *end) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	uint16_t offset = packet->network_header.offset;
	uint32_t packet_len = rte_pktmbuf_pkt_len(mbuf);
	uint32_t header_len;
	uint32_t declared_len;

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		struct rte_ipv4_hdr storage;
		const struct rte_ipv4_hdr *outer = rte_pktmbuf_read(
			mbuf, offset, sizeof(storage), &storage
		);
		if (outer == NULL) {
			return UNRDUP_HEADER_MALFORMED;
		}
		if ((outer->version_ihl >> 4) != 4 ||
		    (outer->version_ihl & 0x0f) < 5) {
			return UNRDUP_HEADER_MALFORMED;
		}
		header_len = (outer->version_ihl & 0x0f) * 4;
		declared_len = rte_be_to_cpu_16(outer->total_length);
		if (declared_len < header_len || offset > packet_len ||
		    declared_len > packet_len - offset) {
			return UNRDUP_HEADER_MALFORMED;
		}
		if ((rte_be_to_cpu_16(outer->fragment_offset) &
		     (RTE_IPV4_HDR_MF_FLAG | RTE_IPV4_HDR_OFFSET_MASK)) != 0) {
			return UNRDUP_HEADER_FRAGMENT;
		}
		if (unrdup_validate_ipv4_options(
			    mbuf,
			    offset + sizeof(*outer),
			    header_len - sizeof(*outer),
			    0
		    )) {
			return UNRDUP_HEADER_MALFORMED;
		}
		if (outer->next_proto_id == IPPROTO_AH) {
			return UNRDUP_HEADER_UNSUPPORTED_AH;
		}
		if (packet->transport_header.offset != offset + header_len ||
		    packet->transport_header.type != outer->next_proto_id) {
			return UNRDUP_HEADER_MALFORMED;
		}
		*end = offset + declared_len;
	} else if (packet->network_header.type ==
		   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		struct rte_ipv6_hdr storage;
		const struct rte_ipv6_hdr *outer = rte_pktmbuf_read(
			mbuf, offset, sizeof(storage), &storage
		);
		if (outer == NULL) {
			return UNRDUP_HEADER_MALFORMED;
		}
		if ((rte_be_to_cpu_32(outer->vtc_flow) >> 28) != 6) {
			return UNRDUP_HEADER_MALFORMED;
		}
		header_len = sizeof(*outer);
		declared_len =
			header_len + rte_be_to_cpu_16(outer->payload_len);
		if (offset > packet_len || declared_len > packet_len - offset) {
			return UNRDUP_HEADER_MALFORMED;
		}
		*end = offset + declared_len;
		uint8_t proto = outer->proto;
		uint32_t transport = offset + header_len;
		enum unrdup_header_status status = unrdup_skip_ipv6_ext(
			mbuf, *end, &proto, &transport, NULL
		);
		if (status != UNRDUP_HEADER_VALID) {
			return status;
		}
		if (proto == IPPROTO_ESP || proto == IPPROTO_NONE ||
		    packet->transport_header.type != proto ||
		    packet->transport_header.offset != transport) {
			return UNRDUP_HEADER_MALFORMED;
		}
	} else {
		return UNRDUP_HEADER_MALFORMED;
	}
	return UNRDUP_HEADER_VALID;
}

static int
unrdup_is_icmp4_error(uint8_t type) {
	return type == ICMP_DEST_UNREACH || type == ICMP_TIME_EXCEEDED ||
	       type == ICMP_PARAMETERPROB;
}

static int
unrdup_is_icmp6_error(uint8_t type) {
	return type == ICMP6_DST_UNREACH || type == ICMP6_PACKET_TOO_BIG ||
	       type == ICMP6_TIME_EXCEEDED || type == ICMP6_PARAM_PROB;
}

static int
unrdup_icmp4_accepted(uint8_t type) {
	return unrdup_is_icmp4_error(type) || type == ICMP_ECHO ||
	       type == ICMP_ECHOREPLY;
}

static int
unrdup_icmp6_accepted(uint8_t type) {
	return unrdup_is_icmp6_error(type) || type == ICMP6_ECHO_REQUEST ||
	       type == ICMP6_ECHO_REPLY;
}

static int
unrdup_is_ipv6_ext(uint8_t proto) {
	return proto == IPPROTO_HOPOPTS || proto == IPPROTO_ROUTING ||
	       proto == IPPROTO_DSTOPTS || proto == IPPROTO_AH ||
	       proto == IPPROTO_FRAGMENT;
}

static int
unrdup_validate_ipv4_options(
	struct rte_mbuf *mbuf, uint32_t offset, uint32_t options_len, int quoted
) {
	uint8_t options[40];
	if (options_len > sizeof(options)) {
		return -1;
	}
	const uint8_t *bytes =
		rte_pktmbuf_read(mbuf, offset, options_len, options);
	if (options_len != 0 && bytes == NULL) {
		return -1;
	}

	for (uint32_t cursor = 0; cursor < options_len;) {
		uint8_t type = bytes[cursor];
		if (type == 0) {
			return 0;
		}
		if (type == 1) {
			cursor++;
			continue;
		}
		if (options_len - cursor < 2) {
			return -1;
		}

		uint32_t option_len = bytes[cursor + 1];
		if (option_len < 2 || option_len > options_len - cursor) {
			return -1;
		}
		if (type == 131 || type == 137) {
			if (option_len < 3 ||
			    (option_len - 3) % NET4_LEN != 0) {
				return -1;
			}
			uint8_t pointer = bytes[cursor + 2];
			if (pointer < 4) {
				return -1;
			}
			if (pointer > option_len) {
				// An exhausted source route has no next hop.
				cursor += option_len;
				continue;
			}
			if ((pointer - 4) % NET4_LEN != 0 ||
			    (uint32_t)pointer + NET4_LEN - 1 > option_len) {
				return -1;
			}
			if (!quoted) {
				return -1;
			}
		}
		cursor += option_len;
	}
	return 0;
}

static int
unrdup_validate_ipv6_options(
	struct rte_mbuf *mbuf, uint32_t offset, uint32_t options_len, int quoted
) {
	for (uint32_t cursor = 0; cursor < options_len;) {
		uint8_t option[2];
		const uint8_t *bytes =
			rte_pktmbuf_read(mbuf, offset + cursor, 1, option);
		if (bytes == NULL) {
			return -1;
		}
		uint8_t type = bytes[0];
		if (type == 0) {
			cursor++;
			continue;
		}
		if (options_len - cursor < 2) {
			return -1;
		}
		bytes = rte_pktmbuf_read(
			mbuf, offset + cursor, sizeof(option), option
		);
		if (bytes == NULL) {
			return -1;
		}
		uint32_t option_len = 2 + bytes[1];
		if (option_len > options_len - cursor ||
		    (!quoted && (type & 0xc0) != 0)) {
			return -1;
		}
		cursor += option_len;
	}
	return 0;
}

static enum unrdup_header_status
unrdup_skip_ipv6_ext(
	struct rte_mbuf *mbuf,
	uint32_t end,
	uint8_t *proto,
	uint32_t *offset,
	bool *quoted_first_fragment
) {
	bool quoted = quoted_first_fragment != NULL;
	uint32_t extension_count = 0;
	while (unrdup_is_ipv6_ext(*proto)) {
		if (!quoted && *proto == IPPROTO_AH) {
			return UNRDUP_HEADER_UNSUPPORTED_AH;
		}
		if (extension_count == UNRDUP_IPV6_EXTENSION_LIMIT ||
		    *offset > end || end - *offset < 2) {
			return UNRDUP_HEADER_MALFORMED;
		}
		if (*proto == IPPROTO_FRAGMENT && end - *offset < 8) {
			return UNRDUP_HEADER_MALFORMED;
		}

		uint32_t length;
		uint8_t next;
		uint8_t header[8];
		const uint8_t *ext = rte_pktmbuf_read(
			mbuf,
			*offset,
			*proto == IPPROTO_FRAGMENT ? sizeof(header) : 2,
			header
		);
		if (ext == NULL) {
			return UNRDUP_HEADER_MALFORMED;
		}

		if (*proto == IPPROTO_FRAGMENT) {
			uint16_t fragment_offset =
				((uint16_t)ext[2] << 8) | ext[3];
			uint16_t fragment_mask =
				quoted ? RTE_IPV6_EHDR_FO_MASK
				       : RTE_IPV6_FRAG_USED_MASK;
			if ((fragment_offset & fragment_mask) != 0) {
				return UNRDUP_HEADER_FRAGMENT;
			}
			if (quoted &&
			    (fragment_offset & RTE_IPV6_EHDR_MF_MASK)) {
				*quoted_first_fragment = true;
			}

			next = ext[0];
			length = RTE_IPV6_FRAG_HDR_SIZE;
		} else {
			next = ext[0];

			if (*proto == IPPROTO_AH) {
				if (ext[1] < 1) {
					return UNRDUP_HEADER_MALFORMED;
				}

				length = (2 + (uint32_t)ext[1]) * 4;
			} else {
				length = (1 + (uint32_t)ext[1]) * 8;
			}
		}

		if (length > end - *offset) {
			return UNRDUP_HEADER_MALFORMED;
		}
		if (*proto == IPPROTO_HOPOPTS && extension_count != 0) {
			return UNRDUP_HEADER_MALFORMED;
		}
		if (*proto == IPPROTO_HOPOPTS || *proto == IPPROTO_DSTOPTS) {
			if (unrdup_validate_ipv6_options(
				    mbuf, *offset + 2, length - 2, quoted
			    )) {
				return UNRDUP_HEADER_MALFORMED;
			}
		}
		if (*proto == IPPROTO_ROUTING && !quoted) {
			const uint8_t *routing =
				rte_pktmbuf_read(mbuf, *offset, 4, header);
			if (routing == NULL || routing[3] != 0) {
				return UNRDUP_HEADER_MALFORMED;
			}
		}

		*proto = next;
		*offset += length;
		extension_count++;
	}

	return UNRDUP_HEADER_VALID;
}

static int
unrdup_is_tunneled_icmp_error(struct packet *packet, uint32_t outer_end) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	uint32_t offset = packet->transport_header.offset;

	if (packet->transport_header.type == IPPROTO_IPIP) {
		struct rte_ipv4_hdr storage;
		if (offset > outer_end ||
		    sizeof(storage) > outer_end - offset) {
			return 0;
		}
		const struct rte_ipv4_hdr *inner = rte_pktmbuf_read(
			mbuf, offset, sizeof(storage), &storage
		);
		if (inner == NULL) {
			return 0;
		}
		if ((inner->version_ihl >> 4) != 4 ||
		    (inner->version_ihl & 0x0f) < 5 ||
		    inner->next_proto_id != IPPROTO_ICMP) {
			return 0;
		}

		uint32_t header_len = rte_ipv4_hdr_len(inner);
		uint32_t total_len = rte_be_to_cpu_16(inner->total_length);
		if (total_len < header_len || total_len != outer_end - offset ||
		    (rte_be_to_cpu_16(inner->fragment_offset) &
		     (RTE_IPV4_HDR_MF_FLAG | RTE_IPV4_HDR_OFFSET_MASK)) != 0 ||
		    unrdup_validate_ipv4_options(
			    mbuf,
			    offset + sizeof(*inner),
			    header_len - sizeof(*inner),
			    0
		    )) {
			return 0;
		}

		uint32_t icmp_offset = offset + header_len;
		if (!yanet_icmp4_checksum_valid(
			    mbuf, offset, icmp_offset, offset + total_len
		    )) {
			return 0;
		}

		struct yanet_icmp_hdr icmp_storage;
		const struct yanet_icmp_hdr *icmp = rte_pktmbuf_read(
			mbuf, icmp_offset, sizeof(icmp_storage), &icmp_storage
		);
		return icmp != NULL && unrdup_is_icmp4_error(icmp->icmp_type);
	}

	if (packet->transport_header.type == IPPROTO_IPV6) {
		struct rte_ipv6_hdr storage;
		if (offset > outer_end ||
		    sizeof(storage) > outer_end - offset) {
			return 0;
		}
		const struct rte_ipv6_hdr *inner = rte_pktmbuf_read(
			mbuf, offset, sizeof(storage), &storage
		);
		if (inner == NULL) {
			return 0;
		}
		if ((rte_be_to_cpu_32(inner->vtc_flow) >> 28) != 6) {
			return 0;
		}
		uint32_t payload_len = rte_be_to_cpu_16(inner->payload_len);
		if (payload_len != outer_end - offset - sizeof(*inner)) {
			return 0;
		}

		uint8_t proto = inner->proto;
		uint32_t icmp_offset = offset + sizeof(struct rte_ipv6_hdr);
		uint32_t inner_end = icmp_offset + payload_len;

		if (unrdup_skip_ipv6_ext(
			    mbuf, inner_end, &proto, &icmp_offset, NULL
		    )) {
			return 0;
		}

		if (proto != IPPROTO_ICMPV6) {
			return 0;
		}

		if (!yanet_icmp6_checksum_valid(
			    mbuf, inner, icmp_offset, inner_end
		    )) {
			return 0;
		}

		struct yanet_icmp6_hdr icmp_storage;
		const struct yanet_icmp6_hdr *icmp = rte_pktmbuf_read(
			mbuf, icmp_offset, sizeof(icmp_storage), &icmp_storage
		);

		return icmp != NULL && unrdup_is_icmp6_error(icmp->icmp6_type);
	}

	return 0;
}

/*
 * Whether a packet on this module's error path carries an ICMP type the
 * distributor must reject outright (Source Quench and Redirect among them).
 *
 * Non-ICMP traffic bypasses this check; short and corrupt ICMP packets are
 * rejected before quote parsing. Echo travels on untouched for the module
 * that answers it.
 */
static int
unrdup_is_unsupported_icmp_type(struct packet *packet, uint32_t outer_end) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	uint16_t offset = packet->transport_header.offset;

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		if (packet->transport_header.type != IPPROTO_ICMP) {
			return 0;
		}
		if (!yanet_icmp4_checksum_valid(
			    mbuf,
			    packet->network_header.offset,
			    offset,
			    outer_end
		    )) {
			return -1;
		}

		struct yanet_icmp_hdr storage;
		const struct yanet_icmp_hdr *icmp = rte_pktmbuf_read(
			mbuf, offset, sizeof(storage), &storage
		);
		return icmp == NULL ? -1
				    : !unrdup_icmp4_accepted(icmp->icmp_type);
	}

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		if (packet->transport_header.type != IPPROTO_ICMPV6) {
			return 0;
		}
		struct rte_ipv6_hdr ip_storage;
		const struct rte_ipv6_hdr *ip = rte_pktmbuf_read(
			mbuf,
			packet->network_header.offset,
			sizeof(ip_storage),
			&ip_storage
		);
		if (ip == NULL ||
		    !yanet_icmp6_checksum_valid(mbuf, ip, offset, outer_end)) {
			return -1;
		}

		struct yanet_icmp6_hdr storage;
		const struct yanet_icmp6_hdr *icmp = rte_pktmbuf_read(
			mbuf, offset, sizeof(storage), &storage
		);
		return icmp == NULL ? -1
				    : !unrdup_icmp6_accepted(icmp->icmp6_type);
	}

	return 0;
}

static int
unrdup_is_icmp_error(struct packet *packet, uint32_t outer_end) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	uint16_t offset = packet->transport_header.offset;

	if (packet->flags & (1 << PACKET_FLAG_FRAGMENTED)) {
		return 0;
	}

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		if (packet->transport_header.type != IPPROTO_ICMP ||
		    offset > outer_end ||
		    sizeof(struct yanet_icmp_hdr) > outer_end - offset) {
			return 0;
		}

		struct yanet_icmp_hdr storage;
		const struct yanet_icmp_hdr *icmp = rte_pktmbuf_read(
			mbuf, offset, sizeof(storage), &storage
		);

		return icmp != NULL && unrdup_is_icmp4_error(icmp->icmp_type);
	}

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		if (packet->transport_header.type != IPPROTO_ICMPV6 ||
		    offset > outer_end ||
		    sizeof(struct yanet_icmp6_hdr) > outer_end - offset) {
			return 0;
		}

		struct yanet_icmp6_hdr storage;
		const struct yanet_icmp6_hdr *icmp = rte_pktmbuf_read(
			mbuf, offset, sizeof(storage), &storage
		);

		return icmp != NULL && unrdup_is_icmp6_error(icmp->icmp6_type);
	}

	return 0;
}

static int
unrdup_parse_offending_flow(
	struct packet *packet,
	uint32_t outer_end,
	struct unrdup_offending_flow *flow
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	uint32_t transport_offset = 0;

	uint32_t quoted_end = 0;
	uint32_t declared_end = 0;
	bool first_fragment = false;

	memset(flow, 0, sizeof(*flow));

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		uint32_t inner_offset = packet->transport_header.offset +
					sizeof(struct yanet_icmp_hdr);

		if (inner_offset + sizeof(struct rte_ipv4_hdr) > outer_end) {
			return -1;
		}

		struct rte_ipv4_hdr inner_storage;
		const struct rte_ipv4_hdr *inner = rte_pktmbuf_read(
			mbuf,
			inner_offset,
			sizeof(inner_storage),
			&inner_storage
		);
		if (inner == NULL) {
			return -1;
		}

		if ((inner->version_ihl >> 4) != 4) {
			return -1;
		}

		uint8_t header_len = rte_ipv4_hdr_len(inner);
		if (header_len < sizeof(struct rte_ipv4_hdr)) {
			return -1;
		}

		uint16_t total_length = rte_be_to_cpu_16(inner->total_length);
		if (total_length < header_len) {
			return -1;
		}

		declared_end = inner_offset + total_length;

		quoted_end = declared_end;
		if (quoted_end > outer_end) {
			quoted_end = outer_end;
		}
		if (inner_offset + header_len > quoted_end ||
		    unrdup_validate_ipv4_options(
			    mbuf,
			    inner_offset + sizeof(*inner),
			    header_len - sizeof(*inner),
			    1
		    )) {
			return -1;
		}

		uint16_t fragment_offset =
			rte_be_to_cpu_16(inner->fragment_offset);
		if ((fragment_offset & RTE_IPV4_HDR_OFFSET_MASK) != 0) {
			return -1;
		}
		first_fragment = (fragment_offset & RTE_IPV4_HDR_MF_FLAG) != 0;

		flow->family = ip_family_ip4;
		memcpy(flow->vip.v4.bytes, &inner->src_addr, NET4_LEN);
		flow->proto = inner->next_proto_id;
		transport_offset = inner_offset + header_len;

		flow->entropy = crc32(&inner->src_addr, NET4_LEN, 0);
		flow->entropy =
			crc32(&inner->dst_addr, NET4_LEN, flow->entropy);
	} else {
		uint32_t inner_offset = packet->transport_header.offset +
					sizeof(struct yanet_icmp6_hdr);

		if (inner_offset + sizeof(struct rte_ipv6_hdr) > outer_end) {
			return -1;
		}

		struct rte_ipv6_hdr inner_storage;
		const struct rte_ipv6_hdr *inner = rte_pktmbuf_read(
			mbuf,
			inner_offset,
			sizeof(inner_storage),
			&inner_storage
		);
		if (inner == NULL) {
			return -1;
		}

		if ((rte_be_to_cpu_32(inner->vtc_flow) >> 28) != 6) {
			return -1;
		}

		declared_end = inner_offset + sizeof(struct rte_ipv6_hdr) +
			       rte_be_to_cpu_16(inner->payload_len);

		quoted_end = declared_end;
		if (quoted_end > outer_end) {
			quoted_end = outer_end;
		}

		flow->family = ip_family_ip6;
		memcpy(flow->vip.v6.bytes, &inner->src_addr, NET6_LEN);
		flow->proto = inner->proto;
		transport_offset = inner_offset + sizeof(struct rte_ipv6_hdr);

		flow->entropy = crc32(&inner->src_addr, NET6_LEN, 0);
		flow->entropy =
			crc32(&inner->dst_addr, NET6_LEN, flow->entropy);

		if (unrdup_skip_ipv6_ext(
			    mbuf,
			    quoted_end,
			    &flow->proto,
			    &transport_offset,
			    &first_fragment
		    )) {
			return -1;
		}
	}

	if (flow->proto != IPPROTO_TCP && flow->proto != IPPROTO_UDP) {
		return -1;
	}

	uint32_t transport_len = flow->proto == IPPROTO_TCP
					 ? sizeof(struct rte_tcp_hdr)
					 : sizeof(struct rte_udp_hdr);
	// A first fragment may carry only the start of its transport header;
	// the ports are still read inside the declared length of the datagram.
	if (!first_fragment &&
	    transport_offset + transport_len > declared_end) {
		return -1;
	}

	if (transport_offset > quoted_end ||
	    2 * sizeof(uint16_t) > quoted_end - transport_offset) {
		return -1;
	}

	uint64_t ports_len = 2 * sizeof(uint16_t);

	uint8_t ports[2 * sizeof(uint16_t)];
	const uint8_t *port_bytes =
		rte_pktmbuf_read(mbuf, transport_offset, ports_len, ports);
	if (port_bytes == NULL) {
		return -1;
	}
	memcpy(flow->ports, port_bytes, sizeof(flow->ports));
	flow->entropy = crc32(port_bytes, ports_len, flow->entropy);

	flow->entropy ^= flow->entropy >> 16;
	flow->entropy ^= flow->entropy >> 8;

	return 0;
}

static int
unrdup_is_addressed_to_vip(
	struct packet *packet, const struct unrdup_offending_flow *flow
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	uint16_t offset = packet->network_header.offset;

	if (flow->family == ip_family_ip4) {
		if (packet->network_header.type !=
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			return 0;
		}
		struct rte_ipv4_hdr storage;
		const struct rte_ipv4_hdr *outer = rte_pktmbuf_read(
			mbuf, offset, sizeof(storage), &storage
		);
		return outer != NULL &&
		       memcmp(&outer->dst_addr, flow->vip.v4.bytes, NET4_LEN) ==
			       0;
	}

	if (packet->network_header.type !=
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		return 0;
	}
	struct rte_ipv6_hdr storage;
	const struct rte_ipv6_hdr *outer =
		rte_pktmbuf_read(mbuf, offset, sizeof(storage), &storage);
	return outer != NULL &&
	       memcmp(&outer->dst_addr, flow->vip.v6.bytes, NET6_LEN) == 0;
}

// The roots of the classifiers' source trees a worker's lookups walk from and
// the rows of the root joints they read, resolved once per generation into
// the context's private buffer. A family without a classifier keeps no root
// and no rows.
struct unrdup_prepared {
	struct classify_net4_root src4;
	struct classify_net6_roots src6;
	struct value_rows_pair root_joints;
};

// Every worker's context holds one, so it keeps to a 64-byte block.
_Static_assert(
	sizeof(struct unrdup_prepared) <= 64,
	"the unrdup prepared buffer must fit a 64-byte block"
);

static struct unrdup_service *
unrdup_find_service(
	struct unrdup_module_config *config,
	const struct unrdup_prepared *prepared,
	struct packet *packet,
	const struct unrdup_offending_flow *flow
) {
	const void *classifier;
	struct unrdup_endpoint *endpoints;
	uint64_t endpoint_count;
	uint16_t network_type;

	if (flow->family == ip_family_ip4) {
		classifier = ADDR_OF(&config->classifier4);
		endpoints = ADDR_OF(&config->endpoints4);
		endpoint_count = config->endpoint4_count;
		network_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	} else {
		classifier = ADDR_OF(&config->classifier6);
		endpoints = ADDR_OF(&config->endpoints6);
		endpoint_count = config->endpoint6_count;
		network_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);
	}

	if (endpoint_count == 0 || classifier == NULL) {
		return NULL;
	}

	// The filter reads head-relative fields; materialize the validated keys
	// contiguously even when the original quote spans segments.
	struct {
		union {
			struct rte_ipv4_hdr v4;
			struct rte_ipv6_hdr v6;
		} ip;
		uint8_t ports[sizeof(flow->ports)];
	} key = {0};
	if (flow->family == ip_family_ip4) {
		memcpy(&key.ip.v4.src_addr, flow->vip.v4.bytes, NET4_LEN);
	} else {
		memcpy(key.ip.v6.src_addr.a, flow->vip.v6.bytes, NET6_LEN);
	}
	memcpy(key.ports, flow->ports, sizeof(key.ports));
	struct rte_mbuf key_mbuf = {
		.buf_addr = &key,
		.data_len = sizeof(key),
	};
	struct packet quoted = *packet;
	quoted.mbuf = &key_mbuf;
	quoted.network_header.type = network_type;
	quoted.network_header.offset = 0;
	quoted.transport_header.type = flow->proto;
	quoted.transport_header.offset = offsetof(typeof(key), ports);

	uint32_t endpoint_idx;
	if (flow->family == ip_family_ip4) {
		const struct value_rows root_joint =
			value_rows_pair_ip4(&prepared->root_joints);
		endpoint_idx = unrdup_classify_ip4(
			classifier, &prepared->src4, &root_joint, &quoted
		);
	} else {
		const struct value_rows root_joint =
			value_rows_pair_ip6(&prepared->root_joints);
		endpoint_idx = unrdup_classify_ip6(
			classifier, &prepared->src6, &root_joint, &quoted
		);
	}

	if (endpoint_idx == CLASSIFY_RULE_INVALID ||
	    endpoint_idx >= endpoint_count) {
		return NULL;
	}

	const struct unrdup_endpoint *endpoint = endpoints + endpoint_idx;

	uint32_t bit = flow->proto == IPPROTO_TCP ? UNRDUP_PROTO_TCP_BIT
						  : UNRDUP_PROTO_UDP_BIT;
	if ((endpoint->proto_mask & bit) == 0) {
		return NULL;
	}

	if (endpoint->service_idx >= config->service_count) {
		return NULL;
	}

	return ADDR_OF(&config->services) + endpoint->service_idx;
}

static void
unrdup_avoid_reserved_v4(const uint8_t *mask, uint8_t *source) {
	uint32_t host_mask = 0;
	uint32_t value = 0;

	for (uint8_t idx = 0; idx < NET4_LEN; ++idx) {
		host_mask = (host_mask << 8) | (uint8_t)~mask[idx];
		value = (value << 8) | source[idx];
	}

	if (__builtin_popcount(host_mask) < 2) {
		return;
	}

	uint32_t lowest = host_mask & (~host_mask + 1);
	uint32_t host = value & host_mask;

	if (host == 0) {
		value |= lowest;
	} else if (host == host_mask) {
		value &= ~lowest;
	} else {
		return;
	}

	for (uint8_t idx = 0; idx < NET4_LEN; ++idx) {
		source[NET4_LEN - 1 - idx] = (uint8_t)(value >> (idx * 8));
	}
}

static void
unrdup_avoid_reserved_v6(const uint8_t *mask, uint8_t *source) {
	uint32_t free_bits = 0;
	uint8_t lowest_byte = 0;
	uint8_t lowest_bit = 0;
	int host_is_zero = 1;

	for (uint8_t idx = 0; idx < NET6_LEN; ++idx) {
		uint8_t host = (uint8_t)~mask[idx];

		free_bits += (uint32_t)__builtin_popcount(host);
		if (host != 0) {
			lowest_byte = idx;
			lowest_bit = (uint8_t)(host & (uint8_t)(~host + 1));
		}
		if ((source[idx] & host) != 0) {
			host_is_zero = 0;
		}
	}

	if (free_bits < 2 || !host_is_zero) {
		return;
	}

	source[lowest_byte] |= lowest_bit;
}

static void
unrdup_source_addr(
	const uint8_t *addr,
	const uint8_t *mask,
	uint32_t entropy,
	uint8_t addr_len,
	uint8_t *source
) {
	for (uint8_t idx = 0; idx < addr_len; ++idx) {
		source[idx] = addr[idx] & mask[idx];
	}

	for (uint8_t idx = 0; idx < sizeof(entropy) && idx < addr_len; ++idx) {
		uint8_t pos = addr_len - 1 - idx;
		source[pos] |= (uint8_t)(entropy >> (idx * 8)) & ~mask[pos];
	}

	if (addr_len == NET4_LEN) {
		unrdup_avoid_reserved_v4(mask, source);
	} else {
		unrdup_avoid_reserved_v6(mask, source);
	}
}

static int
unrdup_source_is_set(const uint8_t *addr, uint8_t addr_len) {
	for (uint8_t idx = 0; idx < addr_len; ++idx) {
		if (addr[idx] != 0) {
			return 1;
		}
	}

	return 0;
}

static void
unrdup_forward_to_peer(
	const struct unrdup_fanout *fanout,
	struct module_ectx *module_ectx,
	struct packet *packet,
	const struct unrdup_peer *peer,
	uint32_t entropy,
	uint32_t inner_len
) {
	struct unrdup_module_config *config = fanout->config;

	const struct net *source = peer->family == ip_family_ip4
					   ? &config->source4
					   : &config->source6;
	const uint8_t *source_addr = peer->family == ip_family_ip4
					     ? source->v4.addr
					     : source->v6.addr;
	const uint8_t *source_mask = peer->family == ip_family_ip4
					     ? source->v4.mask
					     : source->v6.mask;
	uint8_t addr_len = peer->family == ip_family_ip4 ? NET4_LEN : NET6_LEN;

	if (!unrdup_source_is_set(source_addr, addr_len)) {
		unrdup_count_event(
			fanout->counter_storage,
			config->peer_no_source_counter_id
		);
		return;
	}
	uint32_t frame_len = packet->network_header.offset + inner_len;
	uint16_t recirc_remaining = packet->recirc_remaining;
	uint8_t recirc_initialized = packet->recirc_initialized;
	struct packet *clone = worker_clone_packet_prefix(
		fanout->dp_worker,
		packet,
		module_ectx->packet_recirc_limit,
		frame_len
	);
	if (clone == NULL) {
		unrdup_count_event(
			fanout->counter_storage, config->clone_failed_counter_id
		);
		return;
	}
	uint32_t limit = UINT16_MAX - (peer->family == ip_family_ip4
					       ? sizeof(struct rte_ipv4_hdr)
					       : 0);
	if (inner_len > limit) {
		// A length-rejected copy never joins the redirect lineage.
		packet->recirc_remaining = recirc_remaining;
		packet->recirc_initialized = recirc_initialized;
		worker_packet_free(clone);
		unrdup_count_event(
			fanout->counter_storage, config->encap_failed_counter_id
		);
		return;
	}
	uint8_t outer_source[NET6_LEN];
	unrdup_source_addr(
		source_addr, source_mask, entropy, addr_len, outer_source
	);

	int rc = peer->family == ip_family_ip4 ? packet_ip4_encap(
							 clone,
							 peer->addr.v4.bytes,
							 outer_source,
							 DSCP_MARK_NEVER
						 )
					       : packet_ip6_encap(
							 clone,
							 peer->addr.v6.bytes,
							 outer_source,
							 DSCP_MARK_NEVER
						 );
	if (rc) {
		worker_packet_free(clone);
		unrdup_count_event(
			fanout->counter_storage, config->encap_failed_counter_id
		);
		return;
	}

	clone->transport_header.type =
		packet->network_header.type ==
				rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)
			? IPPROTO_IPIP
			: IPPROTO_IPV6;
	clone->transport_header.offset =
		clone->network_header.offset +
		(peer->family == ip_family_ip4 ? sizeof(struct rte_ipv4_hdr)
					       : sizeof(struct rte_ipv6_hdr));
	clone->hash = entropy;

	if (peer->family == ip_family_ip4) {
		struct rte_ipv4_hdr *outer = rte_pktmbuf_mtod_offset(
			packet_to_mbuf(clone),
			struct rte_ipv4_hdr *,
			clone->network_header.offset
		);

		// The approved clone format fixes every field except the
		// addresses, which the shared helper already derives: TTL 64,
		// traffic class 0, ID 1 and the fragmentation field 0 (DF0).
		outer->time_to_live = UNRDUP_TUNNEL_TTL;
		outer->type_of_service = 0;
		outer->packet_id = rte_cpu_to_be_16(1);
		outer->fragment_offset = 0;
		outer->hdr_checksum = 0;
		outer->hdr_checksum = rte_ipv4_cksum(outer);
	} else {
		struct rte_ipv6_hdr *outer = rte_pktmbuf_mtod_offset(
			packet_to_mbuf(clone),
			struct rte_ipv6_hdr *,
			clone->network_header.offset
		);

		// Hop Limit 64 with traffic class 0 and flow label 0.
		outer->hop_limits = UNRDUP_TUNNEL_TTL;
		outer->vtc_flow = rte_cpu_to_be_32(0x6u << 28);
	}

	unrdup_count_packet(
		fanout->counter_storage,
		config->clones_sent_counter_id,
		rte_pktmbuf_pkt_len(packet_to_mbuf(clone))
	);

	packet_front_output(fanout->packet_front, clone);
}

void
unrdup_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	struct unrdup_module_config *config = container_of(
		module_ectx->abs_cp_module,
		struct unrdup_module_config,
		cp_module
	);

	struct counter_storage *counter_storage =
		module_ectx->abs_counter_storage;
	const struct unrdup_prepared *prepared =
		(const struct unrdup_prepared *)
			module_ectx->abs_module_prepared;

	struct unrdup_fanout fanout = {
		.dp_worker = dp_worker,
		.config = config,
		.packet_front = packet_front,
		.counter_storage = counter_storage,
	};

	struct packet *packet;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		struct unrdup_service *service = NULL;
		struct unrdup_offending_flow flow;
		uint32_t entropy = 0;
		uint32_t outer_end = 0;
		bool malformed_or_misaddressed = false;

		uint8_t protocol = packet_transport_protocol(packet);
		bool ipv4 = packet->network_header.type ==
			    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
		bool ipv6 = packet->network_header.type ==
			    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);
		bool icmp = (ipv4 && protocol == IPPROTO_ICMP) ||
			    (ipv6 && protocol == IPPROTO_ICMPV6);
		bool ipv4_ah = ipv4 && protocol == IPPROTO_AH;
		bool tunnel =
			protocol == IPPROTO_IPIP || protocol == IPPROTO_IPV6;
		// The shared parser can walk past AH before unrdup sees the
		// packet.
		bool ipv6_extensions =
			ipv6 && packet->transport_header.offset >
					packet->network_header.offset +
						sizeof(struct rte_ipv6_hdr);
		if (!icmp && !tunnel && protocol != IPPROTO_AH &&
		    !ipv6_extensions) {
			packet_front_output(packet_front, packet);
			continue;
		}
		enum unrdup_header_status status =
			unrdup_outer_end(packet, &outer_end);
		if (status == UNRDUP_HEADER_UNSUPPORTED_AH) {
			packet_front_drop(packet_front, packet);
			continue;
		}

		if (status != UNRDUP_HEADER_VALID || (!icmp && !tunnel)) {
			if (icmp ||
			    (ipv4_ah && status == UNRDUP_HEADER_MALFORMED)) {
				if (status == UNRDUP_HEADER_MALFORMED) {
					unrdup_count_event(
						counter_storage,
						config->malformed_counter_id
					);
				}
				packet_front_drop(packet_front, packet);
			} else {
				packet_front_output(packet_front, packet);
			}
			continue;
		}

		// Reject invalid ICMP before quote processing or fanout.
		if (unrdup_is_unsupported_icmp_type(packet, outer_end)) {
			unrdup_count_event(
				counter_storage, config->malformed_counter_id
			);
			packet_front_drop(packet_front, packet);
			continue;
		}

		// TODO: query balancer session ownership and drop unowned
		// clones once a read-only ownership interface is available.
		//
		// Run ahead of decap so a clone arrives here still tunnelled.
		if (unrdup_is_tunneled_icmp_error(packet, outer_end)) {
			unrdup_count_packet(
				counter_storage,
				config->tunneled_received_counter_id,
				rte_pktmbuf_pkt_len(packet_to_mbuf(packet))
			);
			packet_front_output(packet_front, packet);
			continue;
		}

		if (unrdup_is_icmp_error(packet, outer_end)) {
			if (unrdup_parse_offending_flow(
				    packet, outer_end, &flow
			    )) {
				unrdup_count_event(
					counter_storage,
					config->malformed_counter_id
				);
				malformed_or_misaddressed = true;
			} else if (!unrdup_is_addressed_to_vip(packet, &flow)) {
				unrdup_count_event(
					counter_storage,
					config->misaddressed_counter_id
				);
				malformed_or_misaddressed = true;
			} else {
				service = unrdup_find_service(
					config, prepared, packet, &flow
				);
				if (service == NULL) {
					unrdup_count_event(
						counter_storage,
						config->unserved_counter_id
					);
				} else {
					entropy = flow.entropy;
				}
			}
		}

		if (malformed_or_misaddressed) {
			packet_front_drop(packet_front, packet);
			continue;
		}

		if (service == NULL) {
			packet_front_output(packet_front, packet);
			continue;
		}

		unrdup_count_packet(
			counter_storage,
			config->redistributed_counter_id,
			rte_pktmbuf_pkt_len(packet_to_mbuf(packet))
		);

		struct unrdup_peer *peers = ADDR_OF(&service->peers);
		for (uint64_t idx = 0; idx < service->peer_count; ++idx) {
			unrdup_forward_to_peer(
				&fanout,
				module_ectx,
				packet,
				peers + idx,
				entropy,
				outer_end - packet->network_header.offset
			);
		}

		packet_front_drop(packet_front, packet);
	}
}

// Resolves the roots of the classifiers' source trees and the rows of their
// root joints into the context's private buffer, or refuses the generation
// with the errno of the first tree or table that does not resolve.
static int
unrdup_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct unrdup_module_config *config =
		container_of(cp_module, struct unrdup_module_config, cp_module);
	struct unrdup_prepared *prepared = module_ectx->abs_module_prepared;
	const struct cp_entity *entity = &cp_module->entity;
	struct value_rows root4_joint = {0};
	struct value_rows root6_joint = {0};
	const struct unrdup_classifier_ip4 *classifier4 =
		ADDR_OF(&config->classifier4);
	if (classifier4 != NULL) {
		int rc = value_rows_resolve(
			entity, &classifier4->root_joint, &root4_joint
		);
		if (rc != 0) {
			return rc;
		}
		rc = classify_net4_resolve(
			entity, &classifier4->src_attr, &prepared->src4
		);
		if (rc != 0) {
			return rc;
		}
	}
	const struct unrdup_classifier_ip6 *classifier6 =
		ADDR_OF(&config->classifier6);
	if (classifier6 != NULL) {
		int rc = value_rows_resolve(
			entity, &classifier6->root_joint, &root6_joint
		);
		if (rc != 0) {
			return rc;
		}
		rc = classify_net6_resolve(
			entity, &classifier6->src_attr, &prepared->src6
		);
		if (rc != 0) {
			return rc;
		}
	}
	prepared->root_joints = value_rows_pair_of(root4_joint, root6_joint);
	return 0;
}

static void
unrdup_module_commit(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;
	(void)cp_module;
}

struct module *
new_module_unrdup() {
	struct unrdup_module *module =
		(struct unrdup_module *)malloc(sizeof(struct unrdup_module));

	if (module == NULL) {
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so
	// heap garbage must not survive in the ones this constructor
	// leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(
		module->module.name, sizeof(module->module.name), "%s", "unrdup"
	);
	module->module.handler = unrdup_handle_packets;
	module->module.commit_handler = unrdup_module_commit;
	module->module.commit_ectx_handler = unrdup_module_commit_ectx;
	module->module.prepared_size = sizeof(struct unrdup_prepared);

	return &module->module;
}
