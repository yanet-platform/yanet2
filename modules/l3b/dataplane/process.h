#pragma once

#include "config.h"

#include <string.h>

#include <netinet/ip_icmp.h>

#include <rte_ether.h>
#include <rte_icmp.h>
#include <rte_mbuf.h>

#include "lib/dataplane/packet/icmp.h"
#include <rte_ip.h>
#include <rte_tcp.h>
#include <rte_udp.h>

#include "lib/dataplane/worker/worker.h"

#include "lib/l3state/lookup.h"

#include "objects/l3b/api/l3b_policy_slot.h"
#include "objects/l3b/api/l3b_session_table_object.h"
#include "objects/l3b/api/l3b_virtual_service_object.h"

#include "modules/l3b/dataplane/policy.h"
#include "modules/l3b/dataplane/policy_match.h"
#include "modules/l3b/internal/authority/policy_reader.h"

#include "common/network.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/dscp.h"
#include "lib/dataplane/packet/encap.h"
#include "lib/dataplane/packet/icmp.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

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

static inline bool
l3b_ipv4_options_are_admissible(struct rte_mbuf *mbuf, uint32_t ip_offset) {
	const struct rte_ipv4_hdr *ip = (const struct rte_ipv4_hdr *)
		l3b_mbuf_read_head(mbuf, ip_offset, sizeof(*ip));
	if (ip == NULL || (ip->version_ihl >> 4) != 4) {
		return false;
	}

	uint32_t header_len = rte_ipv4_hdr_len(ip);
	uint32_t total_len = rte_be_to_cpu_16(ip->total_length);
	if (header_len < sizeof(*ip) || total_len < header_len ||
	    (uint64_t)ip_offset + total_len > rte_pktmbuf_pkt_len(mbuf)) {
		return false;
	}

	uint32_t options_len = header_len - sizeof(*ip);
	if (options_len == 0) {
		return true;
	}
	const uint8_t *bytes =
		l3b_mbuf_read_head(mbuf, ip_offset + sizeof(*ip), options_len);
	if (bytes == NULL) {
		return false;
	}

	for (uint32_t cursor = 0; cursor < options_len;) {
		uint8_t type = bytes[cursor];
		if (type == 0) {
			return true;
		}
		if (type == 1) {
			cursor++;
			continue;
		}
		if (options_len - cursor < 2) {
			return false;
		}

		uint32_t option_len = bytes[cursor + 1];
		if (option_len < 2 || option_len > options_len - cursor) {
			return false;
		}
		if (type == 131 || type == 137) {
			if (option_len < 3 ||
			    (option_len - 3) % NET4_LEN != 0) {
				return false;
			}
			uint8_t pointer = bytes[cursor + 2];
			if (pointer < 4) {
				return false;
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
				return false;
			}
			// A well-formed remaining route must not dispatch.
			return false;
		}
		cursor += option_len;
	}
	return true;
}

static inline bool
l3b_ipv6_options_are_admissible(
	struct rte_mbuf *mbuf, uint32_t offset, uint32_t options_len
) {
	for (uint32_t cursor = 0; cursor < options_len;) {
		const uint8_t *bytes =
			l3b_mbuf_read_head(mbuf, offset + cursor, 1);
		if (bytes == NULL) {
			return false;
		}
		uint8_t type = bytes[0];
		if (type == 0) {
			cursor++;
			continue;
		}
		if (options_len - cursor < 2) {
			return false;
		}
		bytes = l3b_mbuf_read_head(mbuf, offset + cursor, 2);
		if (bytes == NULL) {
			return false;
		}
		uint32_t option_len = 2 + bytes[1];
		if (option_len > options_len - cursor || (type & 0xc0) != 0) {
			return false;
		}
		cursor += option_len;
	}
	return true;
}

static inline bool
l3b_packet_admission_is_valid(const struct packet *packet) {
	struct rte_mbuf *mbuf = packet_to_mbuf((struct packet *)packet);
	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		const struct rte_ipv4_hdr *ip4 =
			(const struct rte_ipv4_hdr *)l3b_mbuf_read_head(
				mbuf,
				packet->network_header.offset,
				sizeof(struct rte_ipv4_hdr)
			);
		if (ip4 == NULL || (ip4->version_ihl >> 4) != 4) {
			return false;
		}
		if (!l3b_ipv4_options_are_admissible(
			    mbuf, packet->network_header.offset
		    )) {
			return false;
		}
		uint32_t ip_offset = packet->network_header.offset;
		uint32_t offset = ip_offset + rte_ipv4_hdr_len(ip4);
		uint32_t end = ip_offset + rte_be_to_cpu_16(ip4->total_length);
		if (ip4->next_proto_id != IPPROTO_ICMP) {
			return l3b_transport_fits(
				packet, ip4->next_proto_id, offset, end
			);
		}
		if (packet->transport_header.type != IPPROTO_ICMP ||
		    packet->transport_header.offset != offset ||
		    !yanet_icmp4_checksum_valid(mbuf, ip_offset, offset, end)) {
			return false;
		}
		const uint8_t *icmp = l3b_mbuf_read_head(mbuf, offset, 1);
		return icmp != NULL &&
		       (*icmp == ICMP_ECHO || *icmp == ICMP_DEST_UNREACH ||
			*icmp == ICMP_TIME_EXCEEDED ||
			*icmp == ICMP_PARAMETERPROB);
	}
	if (packet->network_header.type !=
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		return true;
	}

	const struct rte_ipv6_hdr *ip6 =
		(const struct rte_ipv6_hdr *)l3b_mbuf_read_head(
			mbuf, packet->network_header.offset, sizeof(*ip6)
		);
	if (ip6 == NULL || (rte_be_to_cpu_32(ip6->vtc_flow) >> 28) != 6) {
		return false;
	}

	uint32_t offset = packet->network_header.offset + sizeof(*ip6);
	uint32_t end = offset + rte_be_to_cpu_16(ip6->payload_len);
	if (end > rte_pktmbuf_pkt_len(mbuf)) {
		return false;
	}

	uint8_t proto = ip6->proto;
	uint32_t extension_count = 0;
	while (proto == IPPROTO_HOPOPTS || proto == IPPROTO_ROUTING ||
	       proto == IPPROTO_DSTOPTS || proto == IPPROTO_FRAGMENT) {
		if (extension_count == L3B_IPV6_EXTENSION_LIMIT ||
		    end - offset < 8) {
			return false;
		}
		const uint8_t *ext = l3b_mbuf_read_head(
			mbuf, offset, RTE_IPV6_FRAG_HDR_SIZE
		);
		if (ext == NULL) {
			return false;
		}

		uint32_t extension_len = proto == IPPROTO_FRAGMENT
						 ? RTE_IPV6_FRAG_HDR_SIZE
						 : (1 + (uint32_t)ext[1]) * 8;
		if (extension_len > end - offset) {
			return false;
		}
		if (proto == IPPROTO_HOPOPTS) {
			if (extension_count != 0) {
				return false;
			}
			uint32_t options_len = extension_len - 2;
			if (!l3b_ipv6_options_are_admissible(
				    mbuf, offset + 2, options_len
			    )) {
				return false;
			}
		} else if (proto == IPPROTO_DSTOPTS) {
			uint32_t options_len = extension_len - 2;
			if (!l3b_ipv6_options_are_admissible(
				    mbuf, offset + 2, options_len
			    )) {
				return false;
			}
		} else if (proto == IPPROTO_ROUTING && ext[3] != 0) {
			return false;
		} else if (proto == IPPROTO_FRAGMENT) {
			uint16_t offset_flags =
				((uint16_t)ext[2] << 8) | ext[3];
			if ((offset_flags & RTE_IPV6_FRAG_USED_MASK) != 0) {
				return false;
			}
		}

		proto = ext[0];
		offset += extension_len;
		extension_count++;
	}

	if (proto != IPPROTO_ICMPV6) {
		return l3b_transport_fits(packet, proto, offset, end);
	}
	if (packet->transport_header.type != proto ||
	    packet->transport_header.offset != offset ||
	    !yanet_icmp6_checksum_valid(mbuf, ip6, offset, end)) {
		return false;
	}
	const uint8_t *icmp = l3b_mbuf_read_head(mbuf, offset, 1);
	return icmp != NULL && (*icmp == RTE_ICMP6_ECHO_REQUEST || *icmp == 1 ||
				*icmp == 2 || *icmp == 3 || *icmp == 4);
}

// The ICMP type byte of an initial packet, or -1 when the packet carries
// no complete ICMP header.
//
// The head segment must hold the full header, not just the type byte: an
// echo request classified by this predicate gets answered in place, which
// rewrites the type, code and checksum bytes of the same header, and the
// read below only reaches the head segment of a chained packet.
static inline int
l3b_packet_icmp_type(const struct packet *packet) {
	if (packet->fragment_offset != 0) {
		return -1;
	}

	struct rte_mbuf *mbuf = packet_to_mbuf((struct packet *)packet);

	if (packet->transport_header.type == IPPROTO_ICMP) {
		if (rte_pktmbuf_data_len(mbuf) <
		    (uint32_t)packet->transport_header.offset +
			    sizeof(struct yanet_icmp_hdr)) {
			// The head segment holds no complete header to
			// classify or rewrite.
			return -1;
		}
		const struct yanet_icmp_hdr *icmp = rte_pktmbuf_mtod_offset(
			mbuf,
			const struct yanet_icmp_hdr *,
			packet->transport_header.offset
		);
		return icmp->icmp_type;
	}
	if (packet->transport_header.type == IPPROTO_ICMPV6) {
		if (rte_pktmbuf_data_len(mbuf) <
		    (uint32_t)packet->transport_header.offset +
			    sizeof(struct yanet_icmp6_hdr)) {
			return -1;
		}
		const struct yanet_icmp6_hdr *icmp6 = rte_pktmbuf_mtod_offset(
			mbuf,
			const struct yanet_icmp6_hdr *,
			packet->transport_header.offset
		);
		return icmp6->icmp6_type;
	}
	return -1;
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
 * Swapping the pseudo-header addresses preserves their sum; the checksum
 * delta covers both type and code. All other message bytes stay unchanged.
 * Returns 0 on success, -1 for an unsupported network family before mutation.
 */
static inline int
l3b_icmp_echo_reply(struct packet *packet) {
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
		icmp->icmp_type = ICMP_ECHOREPLY;
		icmp->icmp_code = 0;
		uint16_t after =
			rte_cpu_to_be_16((uint16_t)ICMP_ECHOREPLY << 8);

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

		uint16_t sum = l3b_csum_add(~icmp->icmp_cksum, ~before);
		icmp->icmp_cksum = ~l3b_csum_add(sum, after);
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
		memcpy(tmp, ip6->src_addr, sizeof(tmp));
		memcpy(ip6->src_addr, ip6->dst_addr, sizeof(tmp));
		memcpy(ip6->dst_addr, tmp, sizeof(tmp));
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

	struct counter_storage *counter_storage =
		ADDR_OF(&link->counter_storage);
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

	struct object_ectx *object_ectx = ADDR_OF(&link->object_ectx);
	if (object_ectx == NULL) {
		return NULL;
	}

	return ADDR_OF(&object_ectx->counter_storage);
}

static inline struct l3b_policy_read_slot *
l3b_module_ectx_policy_slot(
	struct module_ectx *module_ectx, uint64_t link_idx
) {
	struct module_object_link_ectx *link =
		object_link_get_address(module_ectx, link_idx);
	if (link == NULL) {
		return NULL;
	}
	struct object_ectx *object_ectx = ADDR_OF(&link->object_ectx);
	return object_ectx == NULL ? NULL : object_ectx->abs_object_prepared;
}

/*
 * Add one packet to a [packets, bytes] service counter.
 */
static inline void
l3b_counter_add(
	struct counter_storage *counters,
	uint64_t counter_id,
	const struct packet *packet
) {
	if (counters == NULL || counter_id == COUNTER_INVALID) {
		return;
	}

	uint64_t *slot = counter_get_address(counter_id, counters);
	slot[0] += 1;
	slot[1] += rte_pktmbuf_pkt_len(packet_to_mbuf((struct packet *)packet));
}

/*
 * Resolve a module's object link to the virtual service it names.
 *
 * Walks the per-worker object link at link_idx to the linked object's
 * execution context and returns the service embedded in the l3b_virtual_service
 * object, or NULL when the link is missing or unresolved.
 */
static inline struct virtual_service *
l3b_module_ectx_virtual_service(
	struct module_ectx *module_ectx, uint64_t link_idx
) {
	struct module_object_link_ectx *link =
		object_link_get_address(module_ectx, link_idx);
	if (link == NULL) {
		return NULL;
	}

	struct object_ectx *object_ectx = ADDR_OF(&link->object_ectx);
	if (object_ectx == NULL) {
		return NULL;
	}

	struct cp_object *cp_object = ADDR_OF(&object_ectx->cp_object);
	if (cp_object == NULL) {
		return NULL;
	}

	struct l3b_virtual_service_object *object = container_of(
		cp_object, struct l3b_virtual_service_object, cp_object
	);
	return &object->virtual_service;
}

/*
 * Clamp the TCP MSS option of a pure SYN packet down to L3B_FIX_MSS_SIZE,
 * updating the checksum incrementally; values at or below the clamp and
 * non-SYN packets are left untouched, mirroring the first-generation
 * balancer.
 */
static inline void
l3b_fix_mss(struct packet *packet) {
	if (packet->transport_header.type != IPPROTO_TCP ||
	    packet->fragment_offset != 0) {
		return;
	}

	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	uint32_t offset = packet->transport_header.offset;
	if (offset + sizeof(struct rte_tcp_hdr) > rte_pktmbuf_data_len(mbuf)) {
		return;
	}
	struct rte_tcp_hdr *tcp =
		rte_pktmbuf_mtod_offset(mbuf, struct rte_tcp_hdr *, offset);

	const uint8_t syn = RTE_TCP_SYN_FLAG | RTE_TCP_RST_FLAG;
	if ((tcp->tcp_flags & syn) != RTE_TCP_SYN_FLAG) {
		return;
	}

	const uint16_t data_offset = (tcp->data_off >> 4) * 4;
	if (data_offset < sizeof(struct rte_tcp_hdr)) {
		return;
	}

	if (offset + data_offset > rte_pktmbuf_data_len(mbuf)) {
		// MSS is rewritten in place only when the options fit in the
		// head.
		return;
	}

	uint16_t option_offset = sizeof(struct rte_tcp_hdr);
	while (option_offset + 4 <= data_offset) {
		const uint8_t *option = rte_pktmbuf_mtod_offset(
			mbuf,
			const uint8_t *,
			packet->transport_header.offset + option_offset
		);

		if (option[0] == 1 /* NOP */ || option[0] == 0 /* EOL */) {
			option_offset += 1;
			continue;
		}
		if (option[0] != 2 /* MSS */) {
			if (option[1] == 0) {
				return;
			}
			option_offset += option[1];
			continue;
		}
		if (option[1] != 4) {
			return;
		}

		rte_be16_t *mss = (rte_be16_t *)(option + 2);
		const uint16_t current = rte_be_to_cpu_16(*mss);
		if (current <= L3B_FIX_MSS_SIZE) {
			return;
		}

		uint16_t sum = l3b_csum_add(~tcp->cksum, ~*mss);
		*mss = rte_cpu_to_be_16(L3B_FIX_MSS_SIZE);
		tcp->cksum = ~l3b_csum_add(sum, *mss);
		return;
	}
}

// Apply the service's behavior flags to a packet about to be dispatched.
static inline void
l3b_service_flags_apply(
	const struct virtual_service *virtual_service, struct packet *packet
) {
	if (virtual_service->flags & L3B_FLAG_FIX_MSS) {
		l3b_fix_mss(packet);
	}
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

/*
 * Encapsulate packet into an IP-in-IP tunnel towards real_server.
 *
 * Returns -1 immediately when the server is disabled or the inner network
 * type is unsupported. The outer destination is the real server address; the
 * outer source is
 *
 *	source_net.addr XOR (inner_source AND ~source_net.mask)
 *
 * evaluated over the width of the real server address family.
 *
 * Returns 0 on success, -1 on failure.
 */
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
		return -1;
	}

	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	uint16_t inner_type = packet->network_header.type;

	const uint8_t *real_addr;
	const uint8_t *real_mask;
	const uint8_t *real_dst;
	size_t width;

	if (real_server->type == ip_family_ip4) {
		real_addr = real_server->source_net.v4.addr;
		real_mask = real_server->source_net.v4.mask;
		real_dst = real_server->destination_addr.v4.bytes;
		width = NET4_LEN;
	} else if (real_server->type == ip_family_ip6) {
		real_addr = real_server->source_net.v6.addr;
		real_mask = real_server->source_net.v6.mask;
		real_dst = real_server->destination_addr.v6.bytes;
		width = NET6_LEN;
	} else {
		return -1;
	}

	uint8_t inner_src[NET6_LEN] = {0};
	if (inner_type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		struct rte_ipv4_hdr *inner_hdr = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_ipv4_hdr *,
			packet->network_header.offset
		);
		memcpy(inner_src, &inner_hdr->src_addr, NET4_LEN);
	} else if (inner_type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		struct rte_ipv6_hdr *inner_hdr = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_ipv6_hdr *,
			packet->network_header.offset
		);
		memcpy(inner_src, &inner_hdr->src_addr, NET6_LEN);
	} else {
		return -1;
	}

	uint8_t outer_src[NET6_LEN];
	for (size_t idx = 0; idx < width; ++idx) {
		outer_src[idx] =
			real_addr[idx] ^ (inner_src[idx] & ~real_mask[idx]);
	}

	int result;
	if (real_server->type == ip_family_ip4) {
		result = packet_ip4_encap(
			packet, real_dst, outer_src, DSCP_MARK_ALWAYS
		);
	} else {
		result = packet_ip6_encap(
			packet, real_dst, outer_src, DSCP_MARK_ALWAYS
		);
	}
	if (result == 0) {
		l3b_mark_outer_dscp(virtual_service, packet);
	}
	return result;
}

/*
 * Map a scheduler value onto a real server array index through the ring.
 *
 * Reads the ring under its seqlock: the selection is retried while the
 * control plane is replacing the entries, so a reader never acts on a mixture
 * of the old and new rings. An empty or permanently unstable ring fails with
 * -1 and the packet is dropped.
 */
static inline int
l3b_real_ring_select(
	struct real_ring *ring, uint32_t value, uint32_t *real_index
) {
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
			// Observing a future entry must also expose its odd
			// version.
			candidate = __atomic_load_n(
				&server_indexes[value % count], __ATOMIC_ACQUIRE
			);
		}

		if (__atomic_load_n(&ring->sequence, __ATOMIC_ACQUIRE) ==
		    sequence) {
			if (count == 0) {
				return -1;
			}
			*real_index = candidate;
			return 0;
		}
	}

	return -1;
}

/*
 * Whether the real server at the index can take traffic.
 */
static inline bool
l3b_real_is_ready(
	const struct virtual_service *virtual_service, uint32_t real_index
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
	return state == real_state_enabled;
}

/*
 * Resolve the real server a session is pinned to against the service's
 * current list.
 *
 * Matching is by destination address, not position: a session recorded
 * before an update keeps its backend as long as that backend is still listed.
 * Returns 0 and stores the index when found and ready; -1 when the pinned
 * backend is listed but disabled; -2 when it left the list.
 */
static inline int
l3b_real_by_destination(
	const struct virtual_service *virtual_service,
	const struct l3s_value *pinned,
	bool *disabled
) {
	struct real_server *real_servers =
		ADDR_OF(&virtual_service->real_servers);

	for (uint32_t real_index = 0;
	     real_index < virtual_service->real_server_count;
	     ++real_index) {
		const struct real_server *real = &real_servers[real_index];

		bool family_matches =
			(pinned->family == 4 && real->type == ip_family_ip4) ||
			(pinned->family == 6 && real->type == ip_family_ip6);
		if (!family_matches) {
			continue;
		}

		const uint8_t *destination =
			pinned->family == 4 ? real->destination_addr.v4.bytes
					    : real->destination_addr.v6.bytes;
		size_t width = pinned->family == 4 ? 4 : 16;
		if (memcmp(destination, pinned->destination, width) != 0) {
			continue;
		}

		if (!l3b_real_is_ready(virtual_service, real_index)) {
			*disabled = true;
			return -1;
		}
		return (int)real_index;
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
 * The session lifetime a packet grants its record, after the
 * first-generation policy: TCP by its flags, SYN before FIN, UDP its own
 * value, everything else the catch-all. The policy is held in milliseconds
 * and returned in nanoseconds.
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
		const uint8_t syn = RTE_TCP_SYN_FLAG | RTE_TCP_RST_FLAG;
		if ((flags & syn) == RTE_TCP_SYN_FLAG) {
			const uint8_t syn_ack =
				RTE_TCP_SYN_FLAG | RTE_TCP_ACK_FLAG;
			if ((flags & syn_ack) == syn_ack) {
				return (uint64_t)timeouts->tcp_syn_ack *
				       1000000ull;
			}
			return (uint64_t)timeouts->tcp_syn * 1000000ull;
		}
		if (flags & RTE_TCP_FIN_FLAG) {
			return (uint64_t)timeouts->tcp_fin * 1000000ull;
		}
		return (uint64_t)timeouts->tcp * 1000000ull;
	}

	if (packet->transport_header.type == IPPROTO_UDP) {
		return (uint64_t)timeouts->udp * 1000000ull;
	}
	return (uint64_t)timeouts->other * 1000000ull;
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

/*
 * Compute the scheduling value for a packet.
 *
 * The per-link packets counter drives it in one-packet scheduling mode
 * (link_packets non-NULL) — the masks disable packet-hash bits and enable
 * counter bits instead — and the packet hash does otherwise.
 */
static inline uint32_t
l3b_schedule_value(
	const struct virtual_service *virtual_service,
	const struct packet *packet,
	const uint64_t *link_packets
) {
	if (link_packets != NULL &&
	    (virtual_service->scheduler_flags & L3B_SCHEDULER_COUNTER)) {
		return (uint32_t)*link_packets &
		       virtual_service->scheduler_index_mask;
	}

	return packet->hash & virtual_service->scheduler_hash_mask &
	       virtual_service->scheduler_index_mask;
}

static inline bool
l3b_policy_allows(struct l3b_policy_read_slot *slot, struct packet *packet) {
	if (slot != NULL && slot->state == L3B_POLICY_SLOT_ABSENT) {
		return true;
	}
	if (slot == NULL || slot->state != L3B_POLICY_SLOT_BOUND ||
	    slot->pool.blocks == NULL) {
		return false;
	}
	const struct l3b_pool_block *vs_block =
		l3b_pool_find_block(slot->pool, slot->vs.location);
	if (vs_block == NULL || l3b_handle_acquire_referenced(
					slot->pool,
					slot->guards[0],
					vs_block - slot->pool.blocks,
					slot->vs,
					L3B_CATALOGUE_VIRTUAL_SERVICE
				) == NULL) {
		return false;
	}
	struct l3b_root_guard *guards[] = {
		slot->guards[1],
		slot->guards[2],
		slot->guards[3],
		slot->guards[4],
		slot->guards[5],
	};
	struct l3b_current_policy_read read = l3b_current_policy_acquire(
		slot->pool, slot->guards[0], slot->vs, guards
	);
	bool allowed = read.policy.state == L3B_POLICY_ABSENT;
	if (read.policy.state == L3B_POLICY_ABSENT) {
		__atomic_store_n(
			slot->adoption_receipt,
			read.vs->candidate_token,
			__ATOMIC_RELEASE
		);
	}
	if (read.policy.state == L3B_POLICY_PRESENT) {
		struct l3b_counter_view view;
		if (l3b_prepared_vs_counter_view(
			    slot->pool,
			    read.vs,
			    guards[4],
			    slot->worker,
			    &view,
			    &read.counter
		    )) {
			read.counter_pin = guards[4];
			__atomic_store_n(
				slot->adoption_receipt,
				read.vs->candidate_token,
				__ATOMIC_RELEASE
			);
			uint32_t hit;
			const struct acl_target *target =
				l3b_acl_policy_match_hit(
					read.policy.record,
					read.policy.extent,
					packet,
					&hit
				);
			if (target == NULL) {
				view.values[0] += 1;
			} else {
				allowed = l3b_policy_apply(
					target,
					hit,
					packet,
					&view,
					read.counter->bindings,
					read.counter->binding_count,
					l3b_native_policy_tags(
						read.policy.record
					),
					read.counter->binding_count
				);
			}
		}
	}
	l3b_current_policy_release(&read);
	l3b_root_guard_release(slot->guards[0]);
	return allowed;
}

/*
 * Service processing preserves backend pins after source admission.
 *
 * Echo replies bypass source filtering and sessions. Other packets require
 * source admission before consulting an existing session. New flows and
 * eligible disabled-real reselections use hash or link-counter scheduling;
 * the chosen real performs encapsulation. Returns 0 on success, -1 on failure.
 */
static inline int
l3b_virtual_service_process(
	struct dp_worker *dp_worker,
	struct virtual_service *virtual_service,
	struct packet *packet,
	const uint64_t *link_packets,
	struct counter_storage *counters
) {
	l3b_counter_add(counters, virtual_service->counter_incoming, packet);

	// Echo replies require configured reals, regardless of eligibility.
	//
	// The balancer bypasses sessions, scheduling, and source filtering.
	if (l3b_packet_is_icmp_echo(packet)) {
		if (virtual_service->real_server_count == 0) {
			return -1;
		}
		if (l3b_icmp_echo_reply(packet) < 0) {
			return -1;
		}
		l3b_counter_add(
			counters, virtual_service->counter_icmp_replied, packet
		);
		return 0;
	}

	if (!l3b_source_filter_matches(virtual_service, packet)) {
		l3b_counter_add(
			counters,
			virtual_service->counter_filter_rejected,
			packet
		);
		return -1;
	}

	struct real_server *real_servers =
		ADDR_OF(&virtual_service->real_servers);
	uint64_t *real_counter_ids =
		ADDR_OF(&virtual_service->real_counter_ids);

	// Live pins survive backend-list reordering because they match by
	// address.
	//
	// A disabled pin counts a state rejection; only UDP and TCP setup
	// traffic may then use the scheduler. Established TCP must not move
	// between reals.
	uint32_t real_index;
	struct l3s_key key;
	l3s_key_of_packet(packet, &key);
	if (virtual_service->flags & L3B_FLAG_PURE_L3) {
		// Pure L3: the client's ports stay out of the session
		// identity, so every flow of the source shares one pin.
		key.src_port = 0;
	}
	struct l3s_value pinned;

	struct l3b_session_table_object *session_table =
		ADDR_OF(&virtual_service->session_table);
	if (l3s_table_lookup(
		    &session_table->table,
		    dp_worker->current_time,
		    &key,
		    &pinned
	    ) == 0) {
		bool disabled = false;
		int pinned_index = l3b_real_by_destination(
			virtual_service, &pinned, &disabled
		);
		if (pinned_index >= 0) {
			// Activity refreshes the record under the current
			// packet's policy, like the first-generation touch.
			l3s_table_insert(
				&session_table->table,
				dp_worker->idx,
				dp_worker->current_time,
				l3b_session_ttl(virtual_service, packet),
				&key,
				&pinned
			);

			l3b_counter_add(
				counters, real_counter_ids[pinned_index], packet
			);
			l3b_service_flags_apply(virtual_service, packet);
			return l3b_real_server_process(
				virtual_service,
				&real_servers[pinned_index],
				packet
			);
		}
		if (disabled) {
			l3b_counter_add(
				counters,
				virtual_service->counter_real_disabled,
				packet
			);
			// An established TCP flow must not move between reals:
			// drop it instead of breaking the stream. UDP flows and
			// TCP setups fall through to the scheduler and re-pin.
			if (!l3b_packet_may_reschedule(packet)) {
				return -1;
			}
		}
	}

	if (l3b_real_ring_select(
		    &virtual_service->real_ring,
		    l3b_schedule_value(virtual_service, packet, link_packets),
		    &real_index
	    ) < 0) {
		l3b_counter_add(
			counters, virtual_service->counter_ring_empty, packet
		);
		return -1;
	}

	if (!l3b_real_is_ready(virtual_service, real_index)) {
		l3b_counter_add(
			counters, virtual_service->counter_real_disabled, packet
		);
		return -1;
	}

	l3b_session_value_of_real(&real_servers[real_index], &pinned);
	l3s_table_insert(
		&session_table->table,
		dp_worker->idx,
		dp_worker->current_time,
		l3b_session_ttl(virtual_service, packet),
		&key,
		&pinned
	);

	l3b_counter_add(counters, real_counter_ids[real_index], packet);
	l3b_service_flags_apply(virtual_service, packet);
	return l3b_real_server_process(
		virtual_service, &real_servers[real_index], packet
	);
}
