#pragma once

#include "config.h"

#include <string.h>
#include <time.h>

#include <netinet/ip_icmp.h>

#include <rte_ether.h>
#include <rte_icmp.h>
#include <rte_mbuf.h>

#include <rte_ip.h>
#include <rte_tcp.h>
#include <rte_udp.h>

#include "lib/controlplane/agent/agent.h"
#include "lib/dataplane/worker/worker.h"

#include "lib/l3state/lookup.h"

#include "session_table.h"
#include "virtual_service.h"

#include "common/crc32.h"
#include "common/network.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/dscp.h"
#include "lib/dataplane/packet/encap.h"
#include "lib/dataplane/packet/icmp.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

#include "counters.h"
#include "filter_lookup.h"

#define L3B_IPV6_EXTENSION_LIMIT 8

static inline const uint8_t *
l3b_mbuf_read_head(struct rte_mbuf *mbuf, uint32_t offset, uint32_t length) {
	uint32_t head_len = rte_pktmbuf_data_len(mbuf);
	if (offset > head_len || length > head_len - offset) {
		return NULL;
	}
	return rte_pktmbuf_mtod_offset(mbuf, const uint8_t *, offset);
}

static inline bool
l3b_transport_fits(
	const struct packet *packet,
	uint8_t proto,
	uint32_t offset,
	uint32_t end
) {
	if (offset > end || packet->transport_header.offset != offset ||
	    packet->transport_header.type != proto) {
		return false;
	}
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (proto == IPPROTO_TCP &&
	    end - offset >= sizeof(struct rte_tcp_hdr)) {
		const struct rte_tcp_hdr *tcp = (const struct rte_tcp_hdr *)
			l3b_mbuf_read_head(mbuf, offset, sizeof(*tcp));
		if (tcp == NULL) {
			return false;
		}
		uint32_t len = (tcp->data_off >> 4) * 4;
		return len >= sizeof(*tcp) && len <= end - offset;
	}
	if (proto == IPPROTO_UDP &&
	    end - offset >= sizeof(struct rte_udp_hdr)) {
		const struct rte_udp_hdr *udp = (const struct rte_udp_hdr *)
			l3b_mbuf_read_head(mbuf, offset, sizeof(*udp));
		if (udp == NULL) {
			return false;
		}
		uint32_t len = rte_be_to_cpu_16(udp->dgram_len);
		return len >= sizeof(*udp) && len <= end - offset;
	}
	return false;
}

static inline uint64_t
l3b_ipv4_rejection(
	const struct module_config *config,
	struct rte_mbuf *mbuf,
	uint32_t ip_offset
) {
	const struct rte_ipv4_hdr *ip = (const struct rte_ipv4_hdr *)
		l3b_mbuf_read_head(mbuf, ip_offset, sizeof(*ip));
	if (ip == NULL || (ip->version_ihl >> 4) != 4) {
		return config->malformed_ip;
	}

	uint32_t header_len = rte_ipv4_hdr_len(ip);
	uint32_t total_len = rte_be_to_cpu_16(ip->total_length);
	if (header_len < sizeof(*ip) || total_len < header_len ||
	    (uint64_t)ip_offset + total_len > rte_pktmbuf_pkt_len(mbuf) ||
	    !l3b_mbuf_read_head(mbuf, ip_offset, header_len)) {
		return config->malformed_ip;
	}
	if (rte_be_to_cpu_16(ip->fragment_offset) & 0x3fff) {
		return config->fragment;
	}

	uint32_t options_len = header_len - sizeof(*ip);
	if (options_len == 0) {
		return COUNTER_INVALID;
	}
	const uint8_t *bytes =
		l3b_mbuf_read_head(mbuf, ip_offset + sizeof(*ip), options_len);
	if (bytes == NULL) {
		return config->malformed_ip;
	}

	for (uint32_t cursor = 0; cursor < options_len;) {
		uint8_t type = bytes[cursor];
		if (type == 0) {
			return COUNTER_INVALID;
		}
		if (type == 1) {
			cursor++;
			continue;
		}
		bool route = type == 131 || type == 137;
		uint32_t option_len =
			options_len - cursor < 2 ? 0 : bytes[cursor + 1];
		if (option_len < 2 || option_len > options_len - cursor) {
			return route ? config->malformed_route
				     : config->malformed_option;
		}
		if (route) {
			if (option_len < 3 ||
			    (option_len - 3) % NET4_LEN != 0) {
				return config->malformed_route;
			}
			uint8_t pointer = bytes[cursor + 2];
			if (pointer < 4) {
				return config->malformed_route;
			}
			if (pointer > option_len) {
				// An exhausted route: RFC 791 defines pointer
				// greater than the option length as exhausted,
				// so the option is opaque.
				cursor += option_len;
				continue;
			}
			if ((pointer - 4) % NET4_LEN != 0 ||
			    (uint32_t)pointer + NET4_LEN - 1 > option_len) {
				return config->malformed_route;
			}
			// A well-formed remaining route must not dispatch.
			return config->remaining_route;
		}
		cursor += option_len;
	}
	return COUNTER_INVALID;
}

static inline uint64_t
l3b_ipv6_option_rejection(
	const struct module_config *config,
	struct rte_mbuf *mbuf,
	uint32_t offset,
	uint32_t options_len
) {
	for (uint32_t cursor = 0; cursor < options_len;) {
		const uint8_t *bytes =
			l3b_mbuf_read_head(mbuf, offset + cursor, 1);
		if (bytes == NULL) {
			return config->malformed_tlv;
		}
		uint8_t type = bytes[0];
		if (type == 0) {
			cursor++;
			continue;
		}
		if (options_len - cursor < 2) {
			return config->malformed_tlv;
		}
		bytes = l3b_mbuf_read_head(mbuf, offset + cursor, 2);
		if (bytes == NULL) {
			return config->malformed_tlv;
		}
		uint32_t option_len = 2 + bytes[1];
		if (option_len > options_len - cursor) {
			return config->malformed_tlv;
		}
		switch (type & 0xc0) {
		case 0x40:
			return config->option_action_01;
		case 0x80:
			return config->option_action_10;
		case 0xc0:
			return config->option_action_11;
		}
		cursor += option_len;
	}
	return COUNTER_INVALID;
}

static inline uint64_t
l3b_transport_rejection(
	const struct module_config *config,
	const struct packet *packet,
	uint8_t proto,
	uint32_t offset,
	uint32_t end
) {
	switch (proto) {
	case IPPROTO_IPIP:
	case IPPROTO_IPV6:
		return COUNTER_INVALID;
	case IPPROTO_TCP:
	case IPPROTO_UDP:
		return l3b_transport_fits(packet, proto, offset, end)
			       ? COUNTER_INVALID
			       : config->malformed_transport;
	case IPPROTO_AH:
		return config->unsupported_ah;
	case IPPROTO_ESP:
		return config->unsupported_esp;
	case IPPROTO_NONE:
		return config->no_next_header;
	default:
		return config->unsupported_protocol;
	}
}

struct l3b_transport {
	uint32_t offset, end;
	uint8_t proto;
};

static inline uint64_t
l3b_ipv6_transport(
	const struct module_config *config,
	const struct packet *packet,
	struct l3b_transport *transport
);

// First failure in wire order, before any VS or session attribution.
static inline uint64_t
l3b_packet_rejection(
	const struct module_config *config, const struct packet *packet
) {
	struct rte_mbuf *mbuf = packet_to_mbuf((struct packet *)packet);
	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		const struct rte_ipv4_hdr *ip4 =
			(const struct rte_ipv4_hdr *)l3b_mbuf_read_head(
				mbuf,
				packet->network_header.offset,
				sizeof(struct rte_ipv4_hdr)
			);
		uint64_t reason = l3b_ipv4_rejection(
			config, mbuf, packet->network_header.offset
		);
		if (reason != COUNTER_INVALID) {
			return reason;
		}
		uint32_t ip_offset = packet->network_header.offset;
		uint32_t offset = ip_offset + rte_ipv4_hdr_len(ip4);
		uint32_t end = ip_offset + rte_be_to_cpu_16(ip4->total_length);
		if (ip4->next_proto_id != IPPROTO_ICMP) {
			reason = l3b_transport_rejection(
				config, packet, ip4->next_proto_id, offset, end
			);
			if (reason != COUNTER_INVALID) {
				return reason;
			}
			return rte_raw_cksum(ip4, offset - ip_offset) ==
					       UINT16_MAX
				       ? COUNTER_INVALID
				       : config->ipv4_checksum;
		}
		if (packet->transport_header.type != IPPROTO_ICMP ||
		    packet->transport_header.offset != offset ||
		    end - offset < sizeof(struct yanet_icmp_hdr)) {
			return config->malformed_icmp;
		}
		uint16_t sum;
		if (rte_raw_cksum(ip4, offset - ip_offset) != UINT16_MAX) {
			return config->icmp_envelope_checksum;
		}
		if (!yanet_icmp_checksum_sum(
			    mbuf, offset, end - offset, &sum
		    ) ||
		    sum != UINT16_MAX) {
			return config->icmp4_checksum;
		}
		const uint8_t *icmp = l3b_mbuf_read_head(mbuf, offset, 1);
		if (!icmp) {
			return config->malformed_icmp;
		}
		return (*icmp == ICMP_ECHO || *icmp == ICMP_DEST_UNREACH ||
			*icmp == ICMP_TIME_EXCEEDED ||
			*icmp == ICMP_PARAMETERPROB)
			       ? COUNTER_INVALID
			       : config->unsupported_icmp;
	}
	if (packet->network_header.type !=
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		return COUNTER_INVALID;
	}

	struct l3b_transport transport;
	uint64_t reason = l3b_ipv6_transport(config, packet, &transport);
	if (reason != COUNTER_INVALID) {
		return reason;
	}
	uint32_t offset = transport.offset, end = transport.end;
	uint8_t proto = transport.proto;
	if (proto != IPPROTO_ICMPV6) {
		return l3b_transport_rejection(
			config, packet, proto, offset, end
		);
	}
	if (packet->transport_header.type != proto ||
	    packet->transport_header.offset != offset ||
	    end - offset < sizeof(struct yanet_icmp6_hdr)) {
		return config->malformed_icmp;
	}
	const struct rte_ipv6_hdr *ip6 = rte_pktmbuf_mtod_offset(
		mbuf, const struct rte_ipv6_hdr *, packet->network_header.offset
	);
	if (!yanet_icmp6_checksum_valid(mbuf, ip6, offset, end)) {
		return config->icmp6_checksum;
	}
	const uint8_t *icmp = l3b_mbuf_read_head(mbuf, offset, 1);
	if (!icmp) {
		return config->malformed_icmp;
	}
	return (*icmp == RTE_ICMP6_ECHO_REQUEST || *icmp == 1 || *icmp == 2 ||
		*icmp == 3 || *icmp == 4)
		       ? COUNTER_INVALID
		       : config->unsupported_icmp;
}

static inline uint64_t
l3b_ipv6_transport(
	const struct module_config *config,
	const struct packet *packet,
	struct l3b_transport *transport
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	const struct rte_ipv6_hdr *ip6 =
		(const struct rte_ipv6_hdr *)l3b_mbuf_read_head(
			mbuf, packet->network_header.offset, sizeof(*ip6)
		);
	if (ip6 == NULL || (rte_be_to_cpu_32(ip6->vtc_flow) >> 28) != 6) {
		return config->malformed_ip;
	}

	uint32_t offset = packet->network_header.offset + sizeof(*ip6);
	uint32_t end = offset + rte_be_to_cpu_16(ip6->payload_len);
	if (end > rte_pktmbuf_pkt_len(mbuf)) {
		return config->malformed_ip;
	}

	uint8_t proto = ip6->proto;
	uint32_t extension_count = 0;
	while (proto == IPPROTO_HOPOPTS || proto == IPPROTO_ROUTING ||
	       proto == IPPROTO_DSTOPTS || proto == IPPROTO_FRAGMENT) {
		if (extension_count == L3B_IPV6_EXTENSION_LIMIT) {
			return config->extension_limit;
		}
		if (end - offset < 8) {
			return config->extension_length;
		}
		const uint8_t *ext = l3b_mbuf_read_head(
			mbuf, offset, RTE_IPV6_FRAG_HDR_SIZE
		);
		if (ext == NULL) {
			return config->extension_length;
		}

		uint32_t extension_len = proto == IPPROTO_FRAGMENT
						 ? RTE_IPV6_FRAG_HDR_SIZE
						 : (1 + (uint32_t)ext[1]) * 8;
		if (extension_len > end - offset) {
			return config->extension_length;
		}
		if (proto == IPPROTO_HOPOPTS || proto == IPPROTO_DSTOPTS) {
			if (proto == IPPROTO_HOPOPTS && extension_count != 0) {
				return ip6->proto == IPPROTO_HOPOPTS
					       ? config->repeated_hbh
					       : config->misplaced_hbh;
			}
			uint64_t reason = l3b_ipv6_option_rejection(
				config, mbuf, offset + 2, extension_len - 2
			);
			if (reason != COUNTER_INVALID) {
				return reason;
			}
		} else if (proto == IPPROTO_ROUTING && ext[3] != 0) {
			return config->segments_left;
		} else if (proto == IPPROTO_FRAGMENT) {
			uint16_t offset_flags =
				((uint16_t)ext[2] << 8) | ext[3];
			if ((offset_flags & RTE_IPV6_FRAG_USED_MASK) != 0) {
				return config->fragment;
			}
		}

		proto = ext[0];
		offset += extension_len;
		extension_count++;
	}

	*transport = (struct l3b_transport
	){.offset = offset, .end = end, .proto = proto};
	return COUNTER_INVALID;
}

// The ICMP type byte of an initial packet, or -1 when the packet carries
// no complete ICMP header.
//
// Lookup needs just the type byte in the head. Reply preparation checks
// the writable header after address and membership checks.
static inline int
l3b_packet_icmp_type(const struct packet *packet) {
	if (packet->fragment_offset != 0) {
		return -1;
	}

	struct rte_mbuf *mbuf = packet_to_mbuf((struct packet *)packet);

	uint32_t offset = packet->transport_header.offset;
	uint8_t protocol = packet->transport_header.type;
	if (protocol != IPPROTO_ICMP && protocol != IPPROTO_ICMPV6) {
		return -1;
	}
	uint32_t length = protocol == IPPROTO_ICMP
				  ? sizeof(struct yanet_icmp_hdr)
				  : sizeof(struct yanet_icmp6_hdr);
	if (rte_pktmbuf_pkt_len(mbuf) < offset + length) {
		return -1;
	}
	const uint8_t *type = l3b_mbuf_read_head(mbuf, offset, 1);
	return type ? *type : -1;
}

// Classifier keys and Echo rewrites require fixed/base headers in the head.
//
// This checks base IP and fixed TCP/UDP headers, not TCP options. ICMP and
// ICMPv6 require only the type byte for non-Echo messages, all eight header
// bytes for Echo. Admission has already required a complete ICMP message.
static inline bool
l3b_packet_headers_are_head_resident(const struct packet *packet) {
	struct rte_mbuf *mbuf = packet_to_mbuf((struct packet *)packet);
	uint32_t data_len = rte_pktmbuf_data_len(mbuf);
	uint32_t transport_len;
	switch (packet->transport_header.type) {
	case IPPROTO_TCP:
		transport_len = sizeof(struct rte_tcp_hdr);
		break;
	case IPPROTO_UDP:
		transport_len = sizeof(struct rte_udp_hdr);
		break;
	case IPPROTO_ICMP:
		transport_len = sizeof(struct yanet_icmp_hdr);
		break;
	case IPPROTO_ICMPV6:
		transport_len = sizeof(struct yanet_icmp6_hdr);
		break;
	default:
		return true;
	}
	if ((packet->transport_header.type == IPPROTO_ICMP ||
	     packet->transport_header.type == IPPROTO_ICMPV6) &&
	    rte_pktmbuf_pkt_len(mbuf) <
		    packet->transport_header.offset + transport_len) {
		return true;
	}

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		if (data_len < packet->network_header.offset +
				       sizeof(struct rte_ipv4_hdr)) {
			return false;
		}
	} else if (packet->network_header.type ==
		   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		if (data_len < packet->network_header.offset +
				       sizeof(struct rte_ipv6_hdr)) {
			return false;
		}
	} else {
		return true;
	}

	if (packet->transport_header.type == IPPROTO_ICMP ||
	    packet->transport_header.type == IPPROTO_ICMPV6) {
		if (data_len <= packet->transport_header.offset) {
			return false;
		}
		uint8_t icmp_type = *rte_pktmbuf_mtod_offset(
			mbuf, const uint8_t *, packet->transport_header.offset
		);
		bool is_echo =
			packet->network_header.type ==
					rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)
				? icmp_type == ICMP_ECHO
				: icmp_type == RTE_ICMP6_ECHO_REQUEST;
		if (!is_echo) {
			return true;
		}
	}

	return data_len >= packet->transport_header.offset + transport_len;
}

// Whether the packet is an ICMP echo request towards a service address: the
// balancer answers it on the service's behalf instead of dispatching it to a
// real server.
static inline bool
l3b_packet_is_icmp_echo(const struct packet *packet) {
	int icmp_type = l3b_packet_icmp_type(packet);
	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		return icmp_type == ICMP_ECHO;
	}
	return icmp_type == RTE_ICMP6_ECHO_REQUEST;
}

// Add a 16-bit value to a one's-complement checksum accumulator.
static inline uint16_t
l3b_csum_add(uint16_t sum, uint16_t value) {
	uint32_t acc = (uint32_t)sum + value;
	acc = (acc & 0xFFFF) + (acc >> 16);
	return (uint16_t)acc;
}

/*
 * Answer an admitted Echo request in place with initial TTL/Hop Limit 65.
 *
 * Swapping the pseudo-header addresses preserves their sum. The checksum
 * covers both type and code; all other message bytes stay unchanged.
 */
static inline int
l3b_icmp_echo_reply(struct packet *packet) {
	if (!l3b_packet_headers_are_head_resident(packet)) {
		return -1;
	}
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		struct rte_ipv4_hdr *ip = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_ipv4_hdr *,
			packet->network_header.offset
		);
		struct yanet_icmp_hdr *icmp = rte_pktmbuf_mtod_offset(
			mbuf,
			struct yanet_icmp_hdr *,
			packet->transport_header.offset
		);

		uint16_t before = rte_cpu_to_be_16(
			((uint16_t)icmp->icmp_type << 8) | icmp->icmp_code
		);
		uint16_t sum = l3b_csum_add(~icmp->icmp_cksum, ~before);
		if (sum == UINT16_MAX) {
			// An all-zero reply needs an all-ones checksum.
			uint32_t body = packet->transport_header.offset + 4;
			uint32_t end = packet->network_header.offset +
				       rte_be_to_cpu_16(ip->total_length);
			if (!yanet_icmp_checksum_sum(
				    mbuf, body, end - body, &sum
			    )) {
				return -1;
			}
		}
		icmp->icmp_type = ICMP_ECHOREPLY;
		icmp->icmp_code = 0;
		icmp->icmp_cksum = ~sum;

		uint32_t tmp = ip->src_addr;
		ip->src_addr = ip->dst_addr;
		ip->dst_addr = tmp;
		ip->time_to_live = 65;
		ip->fragment_offset = rte_cpu_to_be_16(
			rte_be_to_cpu_16(ip->fragment_offset) &
			~UINT16_C(0x8000)
		);

		ip->hdr_checksum = 0;
		ip->hdr_checksum = rte_ipv4_cksum(ip);

		return 0;
	}

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		struct rte_ipv6_hdr *ip6 = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_ipv6_hdr *,
			packet->network_header.offset
		);
		struct yanet_icmp6_hdr *icmp6 = rte_pktmbuf_mtod_offset(
			mbuf,
			struct yanet_icmp6_hdr *,
			packet->transport_header.offset
		);

		uint16_t before = rte_cpu_to_be_16(
			((uint16_t)icmp6->icmp6_type << 8) | icmp6->icmp6_code
		);
		icmp6->icmp6_type = RTE_ICMP6_ECHO_REPLY;
		icmp6->icmp6_code = 0;
		uint16_t after =
			rte_cpu_to_be_16((uint16_t)RTE_ICMP6_ECHO_REPLY << 8);

		uint8_t tmp[16];
		memcpy(tmp, ip6->src_addr.a, sizeof(tmp));
		memcpy(ip6->src_addr.a, ip6->dst_addr.a, sizeof(tmp));
		memcpy(ip6->dst_addr.a, tmp, sizeof(tmp));
		ip6->hop_limits = 65;

		uint16_t sum = l3b_csum_add(~icmp6->icmp6_cksum, ~before);
		icmp6->icmp6_cksum = ~l3b_csum_add(sum, after);
		return 0;
	}

	return -1;
}

/*
 * Resolve a module link's per-worker packets counter.
 *
 * Returns the counter value of the linked service object's link packets
 * counter on this worker's link storage, or NULL when the link, its counter
 * storage or the counter id is absent. The value counts every packet the
 * module dispatched to the service through this link on this worker.
 */
static inline uint64_t *
l3b_link_packets_counter(
	struct module_ectx *module_ectx, uint64_t link_idx, uint64_t counter_id
) {
	if (counter_id == COUNTER_INVALID) {
		return NULL;
	}

	struct module_object_link_ectx *link =
		object_link_get_address(module_ectx, link_idx);
	if (link == NULL) {
		return NULL;
	}

	struct counter_storage *counter_storage = link->abs_counter_storage;
	if (counter_storage == NULL) {
		return NULL;
	}

	return counter_get_address(counter_id, counter_storage);
}

/*
 * Resolve a module link's service-object counters.
 *
 * Returns the linked service object's per-worker counter storage, or NULL
 * when the link or the storage is absent.
 */
static inline struct counter_storage *
l3b_module_ectx_service_counters(
	struct module_ectx *module_ectx, uint64_t link_idx
) {
	struct module_object_link_ectx *link =
		object_link_get_address(module_ectx, link_idx);
	if (link == NULL) {
		return NULL;
	}

	struct object_ectx *object_ectx = link->abs_object_ectx;
	if (object_ectx == NULL) {
		return NULL;
	}

	return object_ectx->abs_counter_storage;
}

/*
 * Resolve a module's object link to the virtual service it names.
 *
 * Walks the per-worker object link at link_idx to the linked object's
 * execution context and returns the service embedded in the l3b_virtual_service
 * object and the roots of its context, or NULL when the link is missing or
 * unresolved.
 */
static inline struct virtual_service *
l3b_module_ectx_virtual_service(
	struct module_ectx *module_ectx,
	uint64_t link_idx,
	const struct l3b_virtual_service_prepared **roots
) {
	struct module_object_link_ectx *link =
		object_link_get_address(module_ectx, link_idx);
	if (link == NULL) {
		return NULL;
	}

	struct object_ectx *object_ectx = link->abs_object_ectx;
	if (object_ectx == NULL) {
		return NULL;
	}

	struct cp_object *cp_object = object_ectx->abs_cp_object;
	if (cp_object == NULL) {
		return NULL;
	}

	struct l3b_virtual_service_object *object = container_of(
		cp_object, struct l3b_virtual_service_object, cp_object
	);
	if (roots != NULL) {
		*roots = object_ectx->abs_object_prepared;
	}
	return &object->virtual_service;
}

/*
 * Mark the outer tunnel header's DSCP, after the first-generation policy.
 *
 * Runs after a successful encapsulation, so the network header is the fresh
 * outer one. The mode selects between inheriting the inner DSCP (the encap
 * default), marking only when the inherited DSCP is zero, and marking
 * unconditionally; the ECN bits always survive and the IPv4 header checksum
 * is updated incrementally.
 */
static inline void
l3b_mark_outer_dscp(
	const struct virtual_service *virtual_service, struct packet *packet
) {
	const uint32_t dscp_flags = virtual_service->dscp_flags;
	const uint32_t mode = dscp_flags & 3;
	if (mode == L3B_DSCP_MARK_NEVER) {
		return;
	}
	const uint8_t mark = (uint8_t)(dscp_flags & 0xFC);

	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		struct rte_ipv4_hdr *ip = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_ipv4_hdr *,
			packet->network_header.offset
		);

		if (mode == L3B_DSCP_MARK && (ip->type_of_service & 0xFC)) {
			return;
		}

		uint16_t sum = l3b_csum_add(
			~ip->hdr_checksum,
			~rte_cpu_to_be_16(ip->type_of_service)
		);
		ip->type_of_service =
			(uint8_t)((ip->type_of_service & 0x03) | mark);
		ip->hdr_checksum = ~l3b_csum_add(
			sum, rte_cpu_to_be_16(ip->type_of_service)
		);
		return;
	}

	struct rte_ipv6_hdr *ip6 = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);
	uint32_t traffic_class = (rte_be_to_cpu_32(ip6->vtc_flow) >> 20) & 0xFF;
	if (mode == L3B_DSCP_MARK && (traffic_class & 0xFC)) {
		return;
	}

	traffic_class = (traffic_class & 0x03) | mark;
	const uint32_t flow = rte_be_to_cpu_32(ip6->vtc_flow);
	ip6->vtc_flow =
		rte_cpu_to_be_32((traffic_class << 20) | (flow & 0xFF0FFFFFu));
}

// Only IPv6 sources contain a client contribution. Prefixes round up to
// whole bytes and the contribution ends at the edge of the address.
static inline void
l3b_outer_source6(
	uint8_t source[16],
	const struct real_server *real,
	const struct packet *packet
) {
	memcpy(source, real->source_addr.v6.bytes, 16);
	uint8_t start = real->source_offset;
	uint8_t count = RTE_MIN(4, 16 - start);
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		const struct rte_ipv4_hdr *ip = rte_pktmbuf_mtod_offset(
			mbuf,
			const struct rte_ipv4_hdr *,
			packet->network_header.offset
		);
		memcpy(source + start, &ip->src_addr, count);
	} else {
		const struct rte_ipv6_hdr *ip = rte_pktmbuf_mtod_offset(
			mbuf,
			const struct rte_ipv6_hdr *,
			packet->network_header.offset
		);
		const uint8_t *client = (const uint8_t *)&ip->src_addr;
		for (uint8_t idx = 0; idx < count; ++idx) {
			source[start + idx] =
				client[8 + idx] ^ client[12 + idx];
		}
	}
}

// Matches ForwardingErrors. Only the leading outcomes have a real identity.
enum l3b_outcome {
	L3B_FORWARDED,
	L3B_ENCAP_LENGTH,
	L3B_ENCAP_BUFFER,
	L3B_REAL_DISABLED,
	L3B_INVALID_PIN,
	L3B_DEADLINE,
	L3B_SESSION_INSERT,
	L3B_SESSION_REFRESH,
	L3B_SESSION_COPY,
	L3B_SESSION_REBIND,
	L3B_REVALIDATION,
	L3B_REPREPARATION,
	L3B_REVERSE_EXPIRED,
	L3B_RING_EMPTY,
	L3B_SELECTOR_FAILURE,
	L3B_SESSION_READ,
	L3B_FILTER_REJECTED,
	L3B_VS_FORWARDED,
	L3B_VS_DROP,
	L3B_VS_WIDTH,
	L3B_REAL_INCOMING = L3B_RING_EMPTY,
	L3B_REAL_DROP,
	L3B_REAL_WIDTH,
};

// Encapsulation must succeed before the new session becomes visible.
static inline int
l3b_real_server_process(
	const struct virtual_service *virtual_service,
	struct real_server *real_server,
	struct packet *packet
) {
	// Acquire load pairs with the controlplane's release store of a state
	// change; mixing a plain read with those stores is a data race.
	if (__atomic_load_n(&real_server->state, __ATOMIC_ACQUIRE) ==
	    real_state_disabled) {
		return L3B_REAL_DISABLED;
	}

	bool gre = virtual_service->flags & L3B_FLAG_GRE;
	bool inner4 = packet->network_header.type ==
		      rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	if (!inner4 && packet->network_header.type !=
			       rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		return L3B_REVALIDATION;
	}
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	// Count the declared IP extent, excluding any link padding. S5 gives
	// length priority even when this buffer cannot be written.
	uint16_t offset = packet->network_header.offset;
	uint32_t length;
	if (inner4) {
		const struct rte_ipv4_hdr *ip = rte_pktmbuf_mtod_offset(
			mbuf, const struct rte_ipv4_hdr *, offset
		);
		length = rte_be_to_cpu_16(ip->total_length);
	} else {
		const struct rte_ipv6_hdr *ip = rte_pktmbuf_mtod_offset(
			mbuf, const struct rte_ipv6_hdr *, offset
		);
		length = sizeof(*ip) + rte_be_to_cpu_16(ip->payload_len);
	}
	if (real_server->type == ip_family_ip4) {
		length += sizeof(struct rte_ipv4_hdr);
	}
	if (length + (gre ? 4u : 0u) > UINT16_MAX) {
		return L3B_ENCAP_LENGTH;
	}
	if (!RTE_MBUF_DIRECT(mbuf) || rte_mbuf_refcnt_read(mbuf) != 1) {
		return L3B_ENCAP_BUFFER;
	}
	int result;
	uint16_t size;
	if (real_server->type == ip_family_ip4) {
		const uint8_t *source = real_server->source_addr.v4.bytes;
		const uint8_t *destination =
			real_server->destination_addr.v4.bytes;
		size = sizeof(struct rte_ipv4_hdr);
		result = gre ? packet_ip4_encap_gre(packet, destination, source)
			     : packet_ip4_encap(
				       packet,
				       destination,
				       source,
				       DSCP_MARK_ALWAYS
			       );
	} else if (real_server->type == ip_family_ip6 &&
		   real_server->source_offset <= 16) {
		uint8_t source[16];
		l3b_outer_source6(source, real_server, packet);
		const uint8_t *destination =
			real_server->destination_addr.v6.bytes;
		size = sizeof(struct rte_ipv6_hdr);
		result = gre ? packet_ip6_encap_gre(packet, destination, source)
			     : packet_ip6_encap(
				       packet,
				       destination,
				       source,
				       DSCP_MARK_ALWAYS
			       );
	} else {
		return L3B_REVALIDATION;
	}
	if (result == 0) {
		packet->transport_header.type =
			gre ? IPPROTO_GRE
			    : (inner4 ? IPPROTO_IPIP : IPPROTO_IPV6);
		packet->transport_header.offset =
			packet->network_header.offset + size;
		packet->fragment_offset = 0;
		packet->flags &= ~(1u << PACKET_FLAG_FRAGMENTED);
		l3b_mark_outer_dscp(virtual_service, packet);
	}
	return result == 0 ? L3B_FORWARDED : L3B_ENCAP_BUFFER;
}

/*
 * Map a scheduler value onto a real server array index through the ring.
 *
 * Reads the ring under its seqlock: the selection is retried while the
 * control plane is replacing the entries, so a reader never acts on a mixture
 * of the old and new rings. Only a stable zero count proves emptiness.
 */
static inline int
l3b_real_ring_select(
	struct virtual_service *service, uint64_t value, uint32_t *real_index
) {
	struct real_ring *ring = &service->real_ring;
	for (uint32_t attempt = 0; attempt < 4; ++attempt) {
		uint32_t sequence =
			__atomic_load_n(&ring->sequence, __ATOMIC_ACQUIRE);
		if (sequence & 1) {
			continue;
		}

		uint32_t count =
			__atomic_load_n(&ring->count, __ATOMIC_ACQUIRE);
		uint32_t candidate = 0;
		if (count != 0) {
			uint32_t *server_indexes =
				ADDR_OF(&ring->server_indexes);
			if (!server_indexes || count > ring->capacity) {
				return L3B_SELECTOR_FAILURE;
			}
			// Observing a future entry must also expose its odd
			// version.
			candidate = __atomic_load_n(
				&server_indexes[value % count], __ATOMIC_ACQUIRE
			);
		}

		if (__atomic_load_n(&ring->sequence, __ATOMIC_ACQUIRE) ==
		    sequence) {
			if (count == 0) {
				return L3B_RING_EMPTY;
			}
			if (candidate >= service->real_server_count) {
				return L3B_SELECTOR_FAILURE;
			}
			*real_index = candidate;
			return 0;
		}
	}

	return L3B_SELECTOR_FAILURE;
}

static inline bool
l3b_now_ms(uint64_t *milliseconds) {
	struct timespec now;
	if (clock_gettime(CLOCK_BOOTTIME, &now) != 0 || now.tv_sec < 0 ||
	    (uint64_t)now.tv_sec > (UINT64_MAX - 999) / 1000) {
		return false;
	}
	*milliseconds = (uint64_t)now.tv_sec * 1000 + now.tv_nsec / 1000000;
	return true;
}

static inline bool
l3b_real_is_ready(
	const struct virtual_service *virtual_service,
	uint32_t real_index,
	uint64_t now
) {
	if (real_index >= virtual_service->real_server_count) {
		return false;
	}

	struct real_server *real_servers =
		ADDR_OF(&virtual_service->real_servers);
	// Acquire load pairs with the controlplane's release store of a state
	// change.
	enum real_state state = __atomic_load_n(
		&real_servers[real_index].state, __ATOMIC_ACQUIRE
	);
	if (state != real_state_enabled ||
	    now >= real_servers[real_index].eligible_until_ms) {
		return false;
	}
	// The pinned VS holds its publisher alive. Its session table can
	// belong to a different, much older attachment.
	const struct l3b_virtual_service_object *object = container_of(
		virtual_service,
		struct l3b_virtual_service_object,
		virtual_service
	);
	const struct agent *owner = ADDR_OF(&object->cp_object.entity.agent);
	return owner != NULL &&
	       !__atomic_load_n(&owner->superseded, __ATOMIC_ACQUIRE);
}

/*
 * Resolve the real server a session is pinned to against the service's
 * current list.
 *
 * A removed incarnation is an invalid live pin even if its address and
 * port were immediately reintroduced.
 */
static inline bool
l3b_pin_matches(const struct real_server *real, const struct l3s_value *pin) {
	if (real->port_present != pin->port_present ||
	    real->port != pin->port ||
	    memcmp(real->incarnation, pin->incarnation, sizeof(pin->incarnation)
	    )) {
		return false;
	}
	if (pin->family == 4 && real->type == ip_family_ip4) {
		return !memcmp(
			real->destination_addr.v4.bytes, pin->destination, 4
		);
	}
	return pin->family == 6 && real->type == ip_family_ip6 &&
	       !memcmp(real->destination_addr.v6.bytes, pin->destination, 16);
}

static inline int
l3b_real_by_destination(
	const struct virtual_service *virtual_service,
	const struct l3s_value *pinned
) {
	struct real_server *real_servers =
		ADDR_OF(&virtual_service->real_servers);

	uint32_t count = virtual_service->real_server_count;
	uint32_t low = 0, high = count;
	while (low < high && count > 8) {
		uint32_t mid = low + (high - low) / 2;
		uint32_t idx = real_servers[mid].by_incarnation;
		if (idx >= count) {
			break;
		}
		const struct real_server *real = &real_servers[idx];
		int order =
			memcmp(real->incarnation,
			       pinned->incarnation,
			       sizeof(real->incarnation));
		if (order < 0) {
			low = mid + 1;
		} else if (order > 0) {
			high = mid;
		} else if (l3b_pin_matches(real, pinned)) {
			return (int)idx;
		} else {
			break;
		}
	}
	// A missing or damaged index must not authorize reselection.
	for (uint32_t idx = 0; idx < count; ++idx) {
		if (l3b_pin_matches(&real_servers[idx], pinned)) {
			return (int)idx;
		}
	}

	return -2;
}

/*
 * Record the identity of a chosen real server into a session value.
 */
static inline void
l3b_session_value_of_real(
	const struct real_server *real, struct l3s_value *value
) {
	if (real->type == ip_family_ip4) {
		l3s_value_of(4, real->destination_addr.v4.bytes, value);
	} else {
		l3s_value_of(6, real->destination_addr.v6.bytes, value);
	}
	value->port = real->port;
	value->port_present = real->port_present;
	memcpy(value->incarnation, real->incarnation, sizeof(value->incarnation)
	);
}

// The TCP flags of the packet, 0 when it carries no TCP header.
static inline uint8_t
l3b_packet_tcp_flags(const struct packet *packet) {
	if (packet->transport_header.type != IPPROTO_TCP ||
	    packet->fragment_offset != 0) {
		return 0;
	}

	const struct rte_tcp_hdr *tcp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf((struct packet *)packet),
		const struct rte_tcp_hdr *,
		packet->transport_header.offset
	);
	return tcp->tcp_flags;
}

/*
 * The timeout class is independent of permission to replace a pin.
 */
static inline uint64_t
l3b_session_ttl(
	const struct virtual_service *virtual_service,
	const struct packet *packet
) {
	const struct l3b_session_timeouts *timeouts =
		&virtual_service->session_timeouts;

	if (packet->transport_header.type == IPPROTO_TCP) {
		const uint8_t flags = l3b_packet_tcp_flags(packet);
		if (flags & RTE_TCP_SYN_FLAG) {
			return timeouts->tcp_syn;
		}
		if (flags & (RTE_TCP_FIN_FLAG | RTE_TCP_RST_FLAG)) {
			return timeouts->tcp_fin;
		}
		return timeouts->tcp;
	}

	if (packet->transport_header.type == IPPROTO_UDP) {
		return timeouts->udp;
	}
	return timeouts->other;
}

/*
 * Whether a flow may be rescheduled to a different real after its pinned
 * backend went away or was disabled, after the first-generation policy: UDP
 * flows and TCP connection setups may, an established TCP flow may not —
 * moving it mid-connection breaks the stream, so the packet is dropped
 * instead.
 */
static inline bool
l3b_packet_may_reschedule(const struct packet *packet) {
	if (packet->transport_header.type == IPPROTO_UDP) {
		return true;
	}
	if (packet->transport_header.type == IPPROTO_TCP) {
		const uint8_t flags = l3b_packet_tcp_flags(packet);
		return (flags & (RTE_TCP_SYN_FLAG | RTE_TCP_RST_FLAG)) ==
		       RTE_TCP_SYN_FLAG;
	}
	return true;
}

// Match YANET1's base protocol byte even when IPv6 extensions precede L4.
static inline uint32_t
l3b_flow_hash(const struct packet *packet, const struct l3s_key *key) {
	uint8_t protocol = key->transport;
	size_t width = 4;
	if (key->family == 6) {
		const struct rte_ipv6_hdr *ip = rte_pktmbuf_mtod_offset(
			packet->mbuf,
			const struct rte_ipv6_hdr *,
			packet->network_header.offset
		);
		protocol = ip->proto;
		width = 16;
	}
	uint32_t hash = crc32_u8(protocol, 0);
	hash = crc32(key->src_addr, width, hash);
	hash = crc32(key->dst_addr, width, hash);
	if (key->ports_present) {
		const uint8_t *ports = rte_pktmbuf_mtod_offset(
			packet->mbuf,
			const uint8_t *,
			packet->transport_header.offset
		);
		hash = crc32(ports, 4, hash);
	}
	// The intrinsic consumes the low byte first, including the zero label.
	return crc32_u32(packet->flow_label, hash);
}

// A coherent selection spends one WRR position even if delivery fails.
static inline int
l3b_schedule(
	struct virtual_service *virtual_service,
	const struct packet *packet,
	const struct l3s_key *key,
	uint64_t worker,
	uint32_t *real_index
) {
	if (virtual_service->scheduler_flags & L3B_SCHEDULER_COUNTER) {
		struct l3b_session_table_object *table =
			ADDR_OF(&virtual_service->session_table);
		if (!table || worker >= table->worker_count) {
			return L3B_SELECTOR_FAILURE;
		}
		uint64_t *cursors = ADDR_OF(&table->worker_cursors);
		if (!cursors) {
			return L3B_SELECTOR_FAILURE;
		}
		uint64_t next = cursors[worker] + 1;
		int result =
			l3b_real_ring_select(virtual_service, next, real_index);
		if (result != 0) {
			return result;
		}
		cursors[worker] = next;
		return 0;
	}

	uint32_t hash = l3b_flow_hash(packet, key);
	uint32_t value = hash & virtual_service->scheduler_hash_mask &
			 virtual_service->scheduler_index_mask;
	return l3b_real_ring_select(virtual_service, value, real_index);
}

// Only report a real after resolving its full key and incarnation.
static inline enum l3b_outcome
l3b_virtual_service_process(
	struct dp_worker *dp_worker,
	struct virtual_service *virtual_service,
	const struct l3b_virtual_service_prepared *roots,
	struct packet *packet,
	uint32_t *selected,
	const struct l3s_key *reverse
) {
	if (!reverse &&
	    !l3b_source_filter_matches(virtual_service, roots, packet)) {
		return L3B_FILTER_REJECTED;
	}

	struct real_server *real_servers =
		ADDR_OF(&virtual_service->real_servers);
	uint32_t real_index = UINT32_MAX;
	struct l3s_key key;
	if (reverse) {
		key = *reverse;
	} else {
		l3s_key_of_packet(
			packet,
			!(virtual_service->flags & L3B_FLAG_PURE_L3),
			&key
		);
	}
	bool stateless = key.transport == IPPROTO_UDP &&
			 (virtual_service->flags & L3B_FLAG_UDP_OPS);
	bool initial = (l3b_packet_tcp_flags(packet) &
			(RTE_TCP_SYN_FLAG | RTE_TCP_ACK_FLAG | RTE_TCP_RST_FLAG)
		       ) == RTE_TCP_SYN_FLAG;
	struct l3s_write write __attribute__((cleanup(l3s_release))) = {0};
	if (!stateless || reverse) {
		struct l3b_session_table_object *table =
			ADDR_OF(&virtual_service->session_table);
		if (!table || !l3s_begin(&table->table, &key, &write)) {
			return L3B_SESSION_READ;
		}
	}
	uint64_t now;
	if (!l3b_now_ms(&now)) {
		return L3B_DEADLINE;
	}
	const struct l3s_value *pinned =
		stateless && !reverse ? NULL : l3s_discover(&write, now);
	if (reverse && !pinned) {
		return L3B_REVERSE_EXPIRED;
	}
	bool hit = false;
	if (!initial && pinned) {
		int pinned_index =
			l3b_real_by_destination(virtual_service, pinned);
		if (pinned_index >= 0 &&
		    l3b_real_is_ready(virtual_service, pinned_index, now)) {
			real_index = (uint32_t)pinned_index;
			hit = true;
		} else {
			// An established TCP flow must not move between reals:
			// drop it instead of breaking the stream. UDP flows and
			// TCP setups fall through to the scheduler and re-pin.
			if (reverse || !l3b_packet_may_reschedule(packet)) {
				if (pinned_index >= 0) {
					*selected = (uint32_t)pinned_index;
				}
				return L3B_INVALID_PIN;
			}
		}
	}

	// Retain the inner descriptor for one bounded retry if a hit expires.
	struct packet inner = *packet;
	uint64_t ttl = l3b_session_ttl(virtual_service, packet);
	for (unsigned attempt = 0; attempt < 2; attempt++) {
		if (real_index == UINT32_MAX) {
			int result = l3b_schedule(
				virtual_service,
				packet,
				&key,
				dp_worker->idx,
				&real_index
			);
			if (result) {
				return result;
			}
		}
		*selected = real_index;
		if (!l3b_real_is_ready(virtual_service, real_index, now)) {
			return L3B_REAL_DISABLED;
		}
		int result = l3b_real_server_process(
			virtual_service, &real_servers[real_index], packet
		);
		if (result) {
			return result;
		}
		if (!l3b_now_ms(&now)) {
			return L3B_DEADLINE;
		}
		if (!hit || pinned->expires_at > now) {
			break;
		}
		if (reverse) {
			return L3B_REVERSE_EXPIRED;
		}
		// Encapsulation moved L2 into the prepend area and left inner
		// IP intact.
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		uint16_t size = packet->data_len - inner.data_len;
		uint8_t *start = rte_pktmbuf_mtod(mbuf, uint8_t *);
		if (!rte_pktmbuf_adj(mbuf, size)) {
			return L3B_REPREPARATION;
		}
		memmove(start + size, start, inner.network_header.offset);
		memcpy(start + size + inner.network_header.offset - 2,
		       &inner.network_header.type,
		       2);
		*packet = inner;
		*selected = real_index = UINT32_MAX;
		hit = false;
		pinned = NULL;
	}
	if (!l3b_real_is_ready(virtual_service, real_index, now)) {
		return L3B_REVALIDATION;
	}
	bool copy_only = stateless && reverse && pinned == write.older;
	if (!stateless || copy_only) {
		if (copy_only) {
			// Quoted UDP under OPS keeps the original deadline.
			ttl = pinned->expires_at - now;
		}
		if (ttl > UINT64_MAX - now || now + ttl == 0) {
			return L3B_DEADLINE;
		}
		struct l3s_value next;
		l3b_session_value_of_real(&real_servers[real_index], &next);
		if (!l3s_commit(&write, dp_worker->idx, now, ttl, &next)) {
			if (initial || !pinned || pinned->expires_at <= now) {
				return L3B_SESSION_INSERT;
			}
			if (!hit) {
				return L3B_SESSION_REBIND;
			}
			return pinned == write.older ? L3B_SESSION_COPY
						     : L3B_SESSION_REFRESH;
		}
	}
	return L3B_FORWARDED;
}
