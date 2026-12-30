#include "dataplane.h"

#include "config.h"

#include <netinet/icmp6.h>
#include <netinet/ip_icmp.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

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
#include "lib/dataplane/packet/decap.h"
#include "objects/l3b/dataplane/ownership.h"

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
	struct net_addr client;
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

// Validate the complete message before consulting its type, including in a
// clone.
static uint64_t
unrdup_check_icmp(
	const struct unrdup_module_config *config,
	struct rte_mbuf *mbuf,
	uint32_t network,
	uint32_t offset,
	uint32_t end,
	bool ipv4
) {
	if (network > offset || offset > end ||
	    end - offset < sizeof(struct yanet_icmp_hdr)) {
		return config->malformed_counter_id;
	}
	if (ipv4) {
		uint16_t sum;
		if (!yanet_icmp_checksum_sum(
			    mbuf, network, offset - network, &sum
		    ) ||
		    sum != UINT16_MAX) {
			return config->bad_ipv4_checksum;
		}
		if (!yanet_icmp_checksum_sum(
			    mbuf, offset, end - offset, &sum
		    ) ||
		    sum != UINT16_MAX) {
			return config->bad_icmp4_checksum;
		}
	} else {
		struct rte_ipv6_hdr storage;
		const struct rte_ipv6_hdr *ip = rte_pktmbuf_read(
			mbuf, network, sizeof(storage), &storage
		);
		if (!ip || !yanet_icmp6_checksum_valid(mbuf, ip, offset, end)) {
			return config->bad_icmp6_checksum;
		}
	}
	uint8_t storage;
	const uint8_t *type = rte_pktmbuf_read(mbuf, offset, 1, &storage);
	if (!type) {
		return config->malformed_counter_id;
	}
	bool accepted = ipv4 ? unrdup_icmp4_accepted(*type)
			     : unrdup_icmp6_accepted(*type);
	return accepted ? COUNTER_INVALID : config->unsupported_icmp;
}

static int
unrdup_is_tunneled_icmp_error(
	const struct unrdup_module_config *config,
	struct packet *packet,
	uint32_t outer_end,
	uint64_t *failure
) {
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
		*failure = unrdup_check_icmp(
			config, mbuf, offset, icmp_offset, outer_end, true
		);
		if (*failure != COUNTER_INVALID) {
			return 0;
		}
		*failure = config->malformed_counter_id;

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

		*failure = unrdup_check_icmp(
			config, mbuf, offset, icmp_offset, inner_end, false
		);
		if (*failure != COUNTER_INVALID) {
			return 0;
		}
		*failure = config->malformed_counter_id;

		struct yanet_icmp6_hdr icmp_storage;
		const struct yanet_icmp6_hdr *icmp = rte_pktmbuf_read(
			mbuf, icmp_offset, sizeof(icmp_storage), &icmp_storage
		);

		return icmp != NULL && unrdup_is_icmp6_error(icmp->icmp6_type);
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
	const struct unrdup_module_config *config,
	struct packet *packet,
	uint32_t outer_end,
	struct unrdup_offending_flow *flow,
	uint64_t *failure
) {
	*failure = config->malformed_quote;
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
			*failure = config->quote_fragment;
			return -1;
		}
		first_fragment = (fragment_offset & RTE_IPV4_HDR_MF_FLAG) != 0;

		flow->family = ip_family_ip4;
		memcpy(flow->vip.v4.bytes, &inner->src_addr, NET4_LEN);
		memcpy(flow->client.v4.bytes, &inner->dst_addr, NET4_LEN);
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
		memcpy(flow->client.v6.bytes, &inner->dst_addr, NET6_LEN);
		flow->proto = inner->proto;
		transport_offset = inner_offset + sizeof(struct rte_ipv6_hdr);

		flow->entropy = crc32(&inner->src_addr, NET6_LEN, 0);
		flow->entropy =
			crc32(&inner->dst_addr, NET6_LEN, flow->entropy);

		enum unrdup_header_status status = unrdup_skip_ipv6_ext(
			mbuf,
			quoted_end,
			&flow->proto,
			&transport_offset,
			&first_fragment
		);
		if (status != UNRDUP_HEADER_VALID) {
			if (status == UNRDUP_HEADER_FRAGMENT) {
				*failure = config->quote_fragment;
			}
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
		*failure = config->quote_ports;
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

static struct unrdup_service *
unrdup_find_service(
	struct unrdup_module_config *config,
	struct packet *packet,
	const struct unrdup_offending_flow *flow,
	const uint8_t **incarnation,
	uint64_t *failure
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

	*failure = config->unserved_counter_id;
	if (endpoint_count == 0) {
		if (classifier || endpoints) {
			*failure = config->unprovable;
		}
		return NULL;
	}
	if (!classifier || !endpoints || !ADDR_OF(&config->services)) {
		*failure = config->unprovable;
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
		endpoint_idx = unrdup_classify_ip4(classifier, &quoted);
	} else {
		endpoint_idx = unrdup_classify_ip6(classifier, &quoted);
	}

	if (endpoint_idx == CLASSIFY_RULE_INVALID) {
		return NULL;
	}
	if (endpoint_idx >= endpoint_count) {
		*failure = config->unprovable;
		return NULL;
	}

	const struct unrdup_endpoint *endpoint = endpoints + endpoint_idx;

	uint32_t bit = flow->proto == IPPROTO_TCP ? UNRDUP_PROTO_TCP_BIT
						  : UNRDUP_PROTO_UDP_BIT;
	if ((endpoint->proto_mask & bit) == 0) {
		return NULL;
	}

	if (endpoint->service_idx >= config->service_count) {
		*failure = config->unprovable;
		return NULL;
	}

	*incarnation = flow->proto == IPPROTO_TCP ? endpoint->tcp_incarnation
						  : endpoint->udp_incarnation;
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

// The pipeline already counts the head segment in the module totals.
static inline void
unrdup_count_tail(struct counter_value_handle *counter, uint32_t tail) {
	if (tail) {
		uint64_t *bytes = counter_handle_get_value(counter) + 1;
		__atomic_store_n(
			bytes,
			__atomic_load_n(bytes, __ATOMIC_RELAXED) + tail,
			__ATOMIC_RELAXED
		);
	}
}

static inline void
unrdup_output(
	const struct unrdup_fanout *fanout,
	struct module_ectx *context,
	struct packet *packet
) {
	if (fanout->config->bound) {
		uint32_t length = rte_pktmbuf_pkt_len(packet_to_mbuf(packet));
		unrdup_count_tail(
			context->tx_counter, length - packet->data_len
		);
	}
	packet_front_output(fanout->packet_front, packet);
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
	if (config->bound) {
		memcpy(outer_source, source_addr, addr_len);
	} else {
		unrdup_source_addr(
			source_addr,
			source_mask,
			entropy,
			addr_len,
			outer_source
		);
	}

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
	if (config->bound) {
		clone->flags |= 1u << PACKET_FLAG_PEER_TUNNEL;
	}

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

	unrdup_output(fanout, module_ectx, clone);
}

static enum l3b_distribution
unrdup_distribute(
	struct module_ectx *context,
	struct packet *packet,
	const struct unrdup_offending_flow *flow,
	const struct unrdup_service *service,
	const uint8_t *incarnation,
	uint64_t now_ms
) {
	static const uint8_t zero[32];
	if (!incarnation || !memcmp(incarnation, zero, 32) ||
	    !memcmp(service->module_incarnation, zero, 32) ||
	    !memcmp(service->incarnation, zero, 32)) {
		return L3B_UNPROVABLE;
	}
	bool ipv4 = flow->family == ip_family_ip4;
	rte_be16_t ports[2];
	memcpy(ports, flow->ports, sizeof(ports));
	struct l3b_quote quote = {
		.family = ipv4 ? 4 : 6,
		.protocol = flow->proto,
		.client_port = rte_be_to_cpu_16(ports[1]),
		.service_port = rte_be_to_cpu_16(ports[0]),
		.client = ipv4 ? flow->client.v4.bytes : flow->client.v6.bytes,
		.vip = ipv4 ? flow->vip.v4.bytes : flow->vip.v6.bytes,
		.module_incarnation = service->module_incarnation,
		.vs_incarnation = incarnation,
	};
	return l3b_distribute_error(context, packet, &quote, now_ms);
}

struct unrdup_origin {
	enum ip_family family;
	uint8_t source[16];
	uint8_t destination[16];
};

static bool
unrdup_member(
	const struct unrdup_peer *members,
	uint64_t count,
	enum ip_family family,
	const uint8_t *address
) {
	if (!members) {
		return false;
	}
	for (uint64_t idx = 0; idx < count; idx++) {
		if (members[idx].family != family) {
			continue;
		}
		if (family == ip_family_ip4
			    ? !memcmp(members[idx].addr.v4.bytes,
				      address,
				      NET4_LEN)
			    : !memcmp(members[idx].addr.v6.bytes,
				      address,
				      NET6_LEN)) {
			return true;
		}
	}
	return false;
}

// The placement supplies the trusted device. Check the same service again
// after decoding the quote, before looking up any session.
static bool
unrdup_accepts(
	struct module_ectx *context,
	const struct unrdup_service *service,
	const struct unrdup_origin *origin
) {
	struct module_device_target *device =
		module_ectx_device_target(context, service->ingress);
	if (!device ||
	    device->device_id != module_ectx_global_device_id(context)) {
		return false;
	}
	if (!origin) {
		return true;
	}
	return unrdup_member(
		       ADDR_OF(&service->locals),
		       service->local_count,
		       origin->family,
		       origin->destination
	       ) &&
	       unrdup_member(
		       ADDR_OF(&service->peers),
		       service->peer_count,
		       origin->family,
		       origin->source
	       );
}

static bool
unrdup_origin(
	struct module_ectx *context,
	struct unrdup_module_config *config,
	struct packet *packet,
	struct unrdup_origin *origin
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	uint32_t offset = packet->network_header.offset;
	bool ipv4 = packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	uint32_t width = ipv4 ? NET4_LEN : NET6_LEN;
	uint32_t length = ipv4 ? sizeof(struct rte_ipv4_hdr)
			       : sizeof(struct rte_ipv6_hdr);
	if (offset + length > rte_pktmbuf_data_len(mbuf) ||
	    packet->transport_header.offset != offset + length) {
		return false;
	}
	const uint8_t *header =
		rte_pktmbuf_mtod_offset(mbuf, const uint8_t *, offset);
	if (ipv4 && rte_raw_cksum(header, length) != UINT16_MAX) {
		return false;
	}
	origin->family = ipv4 ? ip_family_ip4 : ip_family_ip6;
	memcpy(origin->source, header + length - 2 * width, width);
	memcpy(origin->destination, header + length - width, width);
	struct unrdup_service *services = ADDR_OF(&config->services);
	for (uint64_t idx = 0; services && idx < config->service_count; idx++) {
		if (unrdup_accepts(context, &services[idx], origin)) {
			return true;
		}
	}
	return false;
}

// Thousandths of a clone retain fractional credit across failed attempts.
static uint64_t
unrdup_reserve(
	struct unrdup_module_config *config, struct unrdup_service *service
) {
	struct unrdup_peer *peers = ADDR_OF(&service->peers);
	if (!service->fanout_rate || !service->fanout_burst ||
	    (service->peer_count && !peers)) {
		return config->not_ready;
	}
	for (uint64_t idx = 0; idx < service->peer_count; idx++) {
		if (peers[idx].family == ip_family_ip4
			    ? !unrdup_source_is_set(
				      config->source4.v4.addr, NET4_LEN
			      )
			    : !unrdup_source_is_set(
				      config->source6.v6.addr, NET6_LEN
			      )) {
			return config->peer_no_source_counter_id;
		}
	}
	if (service->peer_count > service->fanout_burst) {
		return config->above_burst;
	}
	if (!service->peer_count) {
		return COUNTER_INVALID;
	}
	uint64_t result = config->budget_unavailable;
	for (unsigned attempt = 0; attempt < 64; attempt++) {
		uint32_t unlocked = 0;
		if (!__atomic_compare_exchange_n(
			    &service->locked,
			    &unlocked,
			    1,
			    false,
			    __ATOMIC_ACQUIRE,
			    __ATOMIC_RELAXED
		    )) {
			continue;
		}
		struct timespec time;
		uint64_t capacity = (uint64_t)service->fanout_burst * 1000;
		if (service->active == 1 && service->credit <= capacity &&
		    clock_gettime(CLOCK_BOOTTIME, &time) == 0 &&
		    time.tv_sec >= 0 &&
		    (uint64_t)time.tv_sec <= (UINT64_MAX - 999) / 1000) {
			uint64_t now = (uint64_t)time.tv_sec * 1000 +
				       time.tv_nsec / 1000000;
			if (now >= service->last_ms) {
				uint64_t elapsed = now - service->last_ms;
				uint64_t gap = capacity - service->credit;
				uint64_t rate = service->fanout_rate;
				uint64_t cost = service->peer_count * 1000;
				// Saturate before multiplying a potentially
				// long interval.
				service->credit +=
					elapsed >= (gap + rate - 1) / rate
						? gap
						: elapsed * rate;
				service->last_ms = now;
				result = config->exhausted;
				if (service->credit >= cost) {
					service->credit -= cost;
					result = COUNTER_INVALID;
				}
			}
		}
		__atomic_store_n(&service->locked, 0, __ATOMIC_RELEASE);
		break;
	}
	return result;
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

	struct unrdup_fanout fanout = {
		.dp_worker = dp_worker,
		.config = config,
		.packet_front = packet_front,
		.counter_storage = counter_storage,
	};

	struct packet *packet;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		struct unrdup_service *service = NULL;
		const uint8_t *incarnation = NULL;
		bool clone = false;
		struct unrdup_origin origin;
		// Match packet_front_input even if decap or delivery changes
		// the head.
		const uint16_t input_length = packet->data_len;
		const uint32_t input_bytes =
			rte_pktmbuf_pkt_len(packet_to_mbuf(packet));
		const uint32_t tail =
			config->bound ? input_bytes - input_length : 0;
		unrdup_count_tail(module_ectx->rx_counter, tail);
		if (packet->flags &
		    ((1u << PACKET_FLAG_PEER_TUNNEL) | PACKET_REVERSE_FLAGS)) {
			unrdup_output(&fanout, module_ectx, packet);
			continue;
		}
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
			unrdup_output(&fanout, module_ectx, packet);
			continue;
		}
		enum unrdup_header_status status =
			unrdup_outer_end(packet, &outer_end);
		if (status == UNRDUP_HEADER_UNSUPPORTED_AH) {
			goto drop;
		}

		if (status != UNRDUP_HEADER_VALID || (!icmp && !tunnel)) {
			if (icmp || (config->bound && tunnel) ||
			    (ipv4_ah && status == UNRDUP_HEADER_MALFORMED)) {
				if (status == UNRDUP_HEADER_MALFORMED) {
					unrdup_count_event(
						counter_storage,
						config->malformed_counter_id
					);
				}
				goto drop;
			}
			unrdup_output(&fanout, module_ectx, packet);
			continue;
		}

		uint64_t failure = config->malformed_counter_id;
		if (icmp) {
			failure = unrdup_check_icmp(
				config,
				packet_to_mbuf(packet),
				packet->network_header.offset,
				packet->transport_header.offset,
				outer_end,
				ipv4
			);
			if (failure != COUNTER_INVALID) {
				goto rejected_icmp;
			}
		}

		// Keep clone provenance local to this invocation, across
		// decapsulation.
		bool tunneled_error =
			tunnel && unrdup_is_tunneled_icmp_error(
					  config, packet, outer_end, &failure
				  );
		if (config->bound && tunnel && !tunneled_error) {
			goto rejected_icmp;
		}
		if (tunneled_error) {
			if (config->bound &&
			    !unrdup_origin(
				    module_ectx, config, packet, &origin
			    )) {
				unrdup_count_event(
					counter_storage, config->untrusted
				);
				goto drop;
			}
			unrdup_count_packet(
				counter_storage,
				config->tunneled_received_counter_id,
				rte_pktmbuf_pkt_len(packet_to_mbuf(packet))
			);
			if (!config->bound) {
				unrdup_output(&fanout, module_ectx, packet);
				continue;
			}
			clone = true;
			if (packet_decap(packet) ||
			    unrdup_outer_end(packet, &outer_end) !=
				    UNRDUP_HEADER_VALID ||
			    !unrdup_is_icmp_error(packet, outer_end)) {
				unrdup_count_event(
					counter_storage,
					config->malformed_counter_id
				);
				goto drop;
			}
		}

		if (unrdup_is_icmp_error(packet, outer_end)) {
			if (unrdup_parse_offending_flow(
				    config, packet, outer_end, &flow, &failure
			    )) {
				goto rejected_icmp;
			} else if (!unrdup_is_addressed_to_vip(packet, &flow)) {
				unrdup_count_event(
					counter_storage,
					config->misaddressed_counter_id
				);
				malformed_or_misaddressed = true;
			} else {
				service = unrdup_find_service(
					config,
					packet,
					&flow,
					&incarnation,
					&failure
				);
				if (service == NULL) {
					if (config->bound &&
					    config->service_count &&
					    failure ==
						    config->unserved_counter_id &&
					    !l3b_distribution_ready(module_ectx
					    )) {
						failure = config->unprovable;
					}
					unrdup_count_event(
						counter_storage, failure
					);
					malformed_or_misaddressed =
						config->bound;
				} else {
					entropy = flow.entropy;
				}
			}
		}

		if (malformed_or_misaddressed) {
			goto drop;
		}

		if (service == NULL) {
			unrdup_output(&fanout, module_ectx, packet);
			continue;
		}

		if (config->bound) {
			if (!unrdup_accepts(
				    module_ectx, service, clone ? &origin : NULL
			    )) {
				unrdup_count_event(
					counter_storage, config->untrusted
				);
				goto drop;
			}
			enum l3b_distribution verdict = unrdup_distribute(
				module_ectx,
				packet,
				&flow,
				service,
				incarnation,
				dp_worker->current_time / 1000000
			);
			uint64_t reason = config->unprovable;
			switch (verdict) {
			case L3B_ABSENT:
				reason = config->unserved_counter_id;
				break;
			case L3B_STALE:
				reason = config->stale;
				break;
			case L3B_AMBIGUOUS:
				reason = config->ambiguous;
				break;
			case L3B_INDETERMINATE:
				reason = config->indeterminate;
				break;
			case L3B_OWNED:
				unrdup_count_event(
					counter_storage, config->owned
				);
				unrdup_output(&fanout, module_ectx, packet);
				continue;
			case L3B_NOT_OWNED:
				unrdup_count_event(
					counter_storage, config->not_owned
				);
				reason =
					clone ? config->clone_miss
					      : unrdup_reserve(config, service);
				break;
			default:
				break;
			}
			if (reason != COUNTER_INVALID) {
				unrdup_count_event(counter_storage, reason);
				goto drop;
			}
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

		if (config->bound) {
			// Return the consumed original to the chain's
			// reclamation list.
			packet_list_add(&packet_front->drop, packet);
			continue;
		}
		goto drop;
	rejected_icmp:
		if (!config->bound || failure == config->malformed_counter_id) {
			unrdup_count_event(
				counter_storage, config->malformed_counter_id
			);
		} else {
			unrdup_count_packet(
				counter_storage, failure, input_bytes
			);
		}
	drop:
		unrdup_count_tail(module_ectx->drop_counter, tail);
		packet_list_add(&packet_front->drop, packet);
		packet_front->drop_count++;
		packet_front->drop_bytes += input_length;
	}
}

// Refuses the generation when a tree or a table of a source classifier does
// not hold its elements. A family without services has no classifier.
static int
unrdup_module_commit(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;

	struct unrdup_module_config *config =
		container_of(cp_module, struct unrdup_module_config, cp_module);
	const struct unrdup_classifier_ip4 *classifier4 =
		ADDR_OF(&config->classifier4);
	if (classifier4 != NULL) {
		int rc = value_table_check(&classifier4->root_joint);
		if (rc != 0) {
			return rc;
		}
		rc = classify_net4_check(&classifier4->src_attr);
		if (rc != 0) {
			return rc;
		}
	}
	const struct unrdup_classifier_ip6 *classifier6 =
		ADDR_OF(&config->classifier6);
	if (classifier6 != NULL) {
		int rc = value_table_check(&classifier6->root_joint);
		if (rc != 0) {
			return rc;
		}
		return classify_net6_check(&classifier6->src_attr);
	}
	return 0;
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
	module->module.commit_ectx_handler = l3b_prepare_ownership;

	return &module->module;
}
