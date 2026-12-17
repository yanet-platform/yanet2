/**
 * @file nat64_translate.c
 * @brief Shared RFC7915 translation core for the NAT64 dataplane modules.
 *
 * Extracted from the stateless NAT64 module; the address lookup policy
 * lives in the owning module, everything else lives here.
 */
/* System headers */
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include <sys/types.h>

/* DPDK headers */
#include <rte_common.h>
#include <rte_config.h>
#include <rte_errno.h>
#include <rte_log.h>
#include <rte_mbuf.h>
#include <rte_memcpy.h>
#include <rte_timer.h>

/* Protocol headers */
#include <netinet/icmp6.h>
#include <netinet/ip_icmp.h>

/* DPDK protocol headers */
#include <rte_ether.h>
#include <rte_icmp.h>
#include <rte_ip.h>
#include <rte_tcp.h>
#include <rte_udp.h>

#include "yanet_build_config.h"

/* Project headers */
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/icmp.h"
#include "lib/dataplane/packet/nat64/nat64.h"
#include "lib/dataplane/packet/nat64/nat64_log.h"
#include "lib/dataplane/packet/packet.h"

/**
 * @def RTE_LOGTYPE_NAT64
 * @brief Log type of the shared NAT64 translation core.
 */
#ifdef DEBUG_NAT64
RTE_LOG_REGISTER_DEFAULT(nat64_logtype, DEBUG);
#else
RTE_LOG_REGISTER_DEFAULT(nat64_logtype, INFO);
#endif

/**
 * @brief Bytes of the transport header an ICMP error quotes at least
 *
 * An error message carries the IP header and 64 bits of the datagram that
 * triggered it (RFC791, RFC4443), so a quote never legitimately ends inside
 * these bytes. A longer transport header may still be cut short.
 */
#define NAT64_QUOTED_TRANSPORT_MIN 8

/**
 * @brief Offset just past the checksum field of a quoted TCP header
 *
 * The field closes at the eighteenth byte of the header. A quote holding
 * its two bytes carries the sender's checksum over; one ending before them
 * has nothing to carry.
 */
#define NAT64_QUOTED_TCP_CKSUM_END                                             \
	(offsetof(struct rte_tcp_hdr, cksum) +                                 \
	 sizeof(((struct rte_tcp_hdr *)0)->cksum))

enum fragment_total_len_check {
	FRAGMENT_TOTAL_LEN_SKIP = 0,
	FRAGMENT_TOTAL_LEN_CHECK = 1,
};

static int
validate_fragment_params(
	uint16_t frag_offset,
	uint16_t frag_size,
	uint16_t total_len,
	bool more_fragments,
	bool is_icmp,
	enum fragment_total_len_check total_len_check
) {
	// RFC7915 1.2: Fragmented ICMP/ICMPv6 packets will not be translated
	if (is_icmp) {
		LOG_DBG(NAT64, "Dropping fragmented ICMP packet\n");
		return -1;
	}

	// Fragment offset must be multiple of 8 bytes
	if (frag_offset % 8 != 0) {
		LOG_DBG(NAT64,
			"Invalid fragment offset (not multiple of 8): %u\n",
			frag_offset);
		return -1;
	}

	// Non-last fragments must be multiple of 8 bytes
	if (more_fragments && (frag_size % 8 != 0)) {
		LOG_DBG(NAT64,
			"Non-last fragment size not multiple of 8: %u\n",
			frag_size);
		return -1;
	}

	// A non-first final fragment may carry just one to seven bytes.
	if (frag_size == 0 || (frag_offset == 0 && frag_size < 8)) {
		LOG_DBG(NAT64, "Fragment too small: %u bytes\n", frag_size);
		return -1;
	}

	// Check for fragment overlap
	if (total_len_check == FRAGMENT_TOTAL_LEN_CHECK &&
	    frag_offset + frag_size > total_len) {
		LOG_DBG(NAT64,
			"Fragment extends beyond packet end:\n"
			"  - Offset: %u\n"
			"  - Size: %u\n"
			"  - Total length: %u\n",
			frag_offset,
			frag_size,
			total_len);
		return -1;
	}

	return 0;
}

/**
 * @brief One's-complement sum of the IPv4 pseudo-header words that have no
 * counterpart of equal value in the IPv6 pseudo-header
 *
 * The IPv4 pseudo-header (RFC 793, RFC 768) and the IPv6 one (RFC 8200
 * section 8.1) both hold the length of the whole transport message. That
 * length cancels out of an incremental update and is left out here: the
 * addresses and the protocol number are what change.
 *
 * @param ipv4_header IPv4 header of the datagram
 * @return Unreduced partial sum
 */
static uint32_t
nat64_v4_pseudo_words(const struct rte_ipv4_hdr *ipv4_header) {
	uint8_t protocol_pad[2] = {0, ipv4_header->next_proto_id};

	return __rte_raw_cksum(
		protocol_pad,
		sizeof(protocol_pad),
		__rte_raw_cksum(&ipv4_header->src_addr, 8, 0)
	);
}

/**
 * @brief One's-complement sum of the IPv6 pseudo-header words that have no
 * counterpart of equal value in the IPv4 pseudo-header
 *
 * The Next Header closes the pseudo-header (RFC 8200 section 8.1): three
 * zero bytes come before it, as a zero byte comes before the protocol of
 * the IPv4 one.
 *
 * @param ipv6_header IPv6 header of the datagram
 * @param next_header Protocol of the transport header, which the Fragment
 * Header names when there is one
 * @return Unreduced partial sum
 */
static uint32_t
nat64_v6_pseudo_words(
	const struct rte_ipv6_hdr *ipv6_header, uint8_t next_header
) {
	uint8_t next_header_pad[4] = {0, 0, 0, next_header};

	return __rte_raw_cksum(
		next_header_pad,
		sizeof(next_header_pad),
		__rte_raw_cksum(&ipv6_header->src_addr, 32, 0)
	);
}

/**
 * @brief Carries a transport checksum over to the other IP version
 *
 * The incremental update of RFC 1624 over the words that changed: the
 * pseudo-header, and for an ICMP message its type word and length as well.
 * The transport data takes no part, which is what makes the update right
 * for a first fragment: its checksum covers a datagram the translator does
 * not hold, and neither would a sum over the fragment.
 *
 * @param cksum Checksum the sender stored in the transport header
 * @param old_words Sum of the words dropped from the checksum
 * @param new_words Sum of the words added in their place
 * @return Checksum to store in the transport header
 */
static uint16_t
nat64_carry_pseudo_cksum(
	rte_be16_t cksum, uint32_t old_words, uint32_t new_words
) {
	uint32_t sum = (~(uint32_t)cksum & 0xffff) +
		       (~__rte_raw_cksum_reduce(old_words) & 0xffff) +
		       __rte_raw_cksum_reduce(new_words);

	return (uint16_t)~__rte_raw_cksum_reduce(sum);
}

/**
 * @brief The identification an unfragmented translation takes
 *
 * A counter the module provides: identifications need to differ among the
 * datagrams of one source, destination and protocol while a router may
 * still be fragmenting them, and a counter differs from every earlier one
 * until it wraps. Without a counter the identification is zero.
 *
 * @param ctx Translation context carrying the counter
 * @return Identification in host byte order
 */
static uint16_t
nat64_next_identification(const struct nat64_ctx *ctx) {
	if (ctx->identification == NULL) {
		return 0;
	}
	return (*ctx->identification)++;
}

/**
 * @brief Fragmentation field of an unfragmented translation
 *
 * RFC7915 section 5.1: the Don't Fragment flag is set above 1260 bytes, the
 * size an IPv6 packet of the minimum MTU translates to, so that a router
 * unable to forward the packet has the sender learn the path MTU instead of
 * fragmenting it; at that size and below the flag is clear.
 *
 * @param total_length Length of the translated IPv4 packet
 * @return Fragmentation field in network byte order
 */
static rte_be16_t
nat64_unfragmented_flags(uint16_t total_length) {
	return total_length > 1260 ? rte_cpu_to_be_16(RTE_IPV4_HDR_DF_FLAG) : 0;
}

/**
 * @brief Types a translated packet by the transport protocol it carries
 *
 * The stages after the translator read the transport type off the packet,
 * not off its header. An echo or an error changes its number between the two
 * families, TCP and UDP keep theirs, and a fragment other than the first
 * keeps the tag that marks its transport header unavailable.
 *
 * @param packet Packet just translated
 * @param next_header Transport protocol of the packet as translated: the
 * protocol of the new IPv4 header, or over IPv6 the Next Header that a
 * Fragment Header holds when there is one and the IPv6 header holds
 * otherwise
 */
static void
nat64_retype_transport(struct packet *packet, uint8_t next_header) {
	packet->transport_header.type =
		(packet->transport_header.type & UINT16_C(0xff00)) |
		next_header;
}

/**
 * @brief Translates ICMPv6 messages to ICMPv4 according to RFC7915 section 5.2
 *
 * This function implements the stateless translation of ICMPv6 messages to
 * ICMPv4 as specified in RFC7915. It handles various ICMPv6 message types
 * including:
 * - Echo Request/Reply (section 5.2.1)
 * - Destination Unreachable (section 5.2.2)
 * - Packet Too Big (section 5.2.3)
 * - Time Exceeded (section 5.2.4)
 * - Parameter Problem (section 5.2.5)
 *
 *
 * For error messages, the function also translates the embedded original packet
 * headers according to section 5.3. This includes adjusting MTU values,
 * translating IP headers, and recalculating checksums.
 *
 * @param ctx Translation context
 * @param packet Pointer to the packet structure containing the ICMPv6 header
 * @param new_ipv4_header Pointer to the new IPv4 header being constructed
 * @param prefix NAT64 prefix used for address translation
 * @param ip4 Pointer to IPv4 address for translation
 *
 * @return 0 on successful translation, -1 on failure (unsupported message type,
 *         invalid format, or other error conditions)
 *
 * @note RFC7915, section 5.2 - ICMPv6-to-ICMPv4 Translation
 */
static inline int
icmp_v6_to_v4(
	const struct nat64_ctx *ctx,
	struct packet *packet,
	struct rte_ipv4_hdr *new_ipv4_header,
	uint8_t *ip4
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (!mbuf) {
		RTE_LOG(ERR, NAT64, "Failed to get mbuf from packet\n");
		return -1;
	}

	struct yanet_icmp6_hdr *icmp_header = rte_pktmbuf_mtod_offset(
		mbuf, struct yanet_icmp6_hdr *, packet->transport_header.offset
	);

	if (!icmp_header) {
		RTE_LOG(ERR, NAT64, "Failed to get ICMPv6 header from mbuf\n");
		return -1;
	}

	uint8_t type = icmp_header->icmp6_type;
	uint8_t code = icmp_header->icmp6_code;

	LOG_DBG(NAT64,
		"start translate ICMPv6 type: %d, code: %d \n",
		type,
		code);
	switch (type) {
	case ICMP6_ECHO_REQUEST:
		type = ICMP_ECHO;
		code = 0;
		break;

	case ICMP6_ECHO_REPLY:
		type = ICMP_ECHOREPLY;
		code = 0;
		break;

	case ICMP6_DST_UNREACH:
		type = ICMP_DEST_UNREACH;

		switch (code) {
		case ICMP6_DST_UNREACH_NOROUTE:
		case ICMP6_DST_UNREACH_BEYONDSCOPE:
		case ICMP6_DST_UNREACH_ADDR:
			code = ICMP_HOST_UNREACH;
			break;

		case ICMP6_DST_UNREACH_ADMIN:
			code = ICMP_HOST_ANO;
			break;

		case ICMP6_DST_UNREACH_NOPORT:
			code = ICMP_PORT_UNREACH;
			break;

		default:
			return -1;
		}
		break;

	case ICMP6_PACKET_TOO_BIG:
		type = ICMP_DEST_UNREACH;
		code = ICMP_FRAG_NEEDED;

		// MTU adjustment according to RFC7915 section 5.2
		uint32_t mtu = rte_be_to_cpu_32(icmp_header->yanet_icmp6_mtu);
		LOG_DBG(NAT64, "Original ICMPv6 MTU: %u\n", mtu);

		// RFC7915 Section 5.2: Handle MTU adjustment for Packet Too Big
		// messages Translate to an ICMPv4 Destination Unreachable (Type
		// 3) with Code 4, and adjust the ICMPv4 checksum both to take
		// the type change into account and to exclude the ICMPv6
		// pseudo-header.  The MTU field MUST be adjusted for the
		// difference between the IPv4 and IPv6 header sizes, taking
		// into account whether or not the packet in error includes a
		// Fragment Header, i.e., minimum((MTU value in the Packet Too
		// Big Message)-20, MTU_of_IPv4_nexthop,
		// (MTU_of_IPv6_nexthop)-20).
		if (mtu == 0) {
			// Router doesn't implement RFC1191, use cfg. Prefer
			// the configured IPv4 MTU, falling back to the IPv6
			// MTU when the IPv4 one is unset.
			mtu = ctx->mtu_ipv4;
			if (mtu == 0) {
				mtu = ctx->mtu_ipv6;
			}
		}

		// Calculate header size difference
		uint16_t delta = sizeof(struct rte_ipv6_hdr) -
				 sizeof(struct rte_ipv4_hdr);

		// RFC7915: Adjust MTU for header size difference. Use a
		// saturating subtraction so a wire MTU at or below delta
		// cannot wrap around in an unsigned type.
		uint32_t adjusted_mtu = (mtu > delta) ? (mtu - delta) : 0;

		if (ctx->mtu_ipv6 > 0) {
			// Saturate to 0 rather than wrapping when the
			// configured IPv6 next-hop MTU is nonzero but at or
			// below delta; the floor below then raises it to 68.
			uint32_t ipv6_limit =
				(ctx->mtu_ipv6 > delta)
					? (uint32_t)ctx->mtu_ipv6 - delta
					: 0;
			adjusted_mtu = RTE_MIN(adjusted_mtu, ipv6_limit);
		}

		if (ctx->mtu_ipv4 > 0) {
			// Account for IPv4->IPv6 translation overhead
			adjusted_mtu =
				RTE_MIN(adjusted_mtu, (uint32_t)ctx->mtu_ipv4);
		}

		// RFC7915/RFC1191: an underflowed or sub-minimum MTU here
		// would black-hole PMTUD, so floor at the IPv4 minimum MTU
		// and cap at what the 16-bit ICMPv4 next-hop MTU field can
		// hold.
		adjusted_mtu = RTE_MAX(adjusted_mtu, 68U);
		adjusted_mtu = RTE_MIN(adjusted_mtu, (uint32_t)UINT16_MAX);

		LOG_DBG(NAT64,
			"MTU adjustment:\n"
			"  - Original MTU: %u\n"
			"  - Config IPv6 MTU: %u\n"
			"  - Config IPv4 MTU: %u\n"
			"  - Adjusted MTU: %u\n",
			mtu,
			ctx->mtu_ipv6,
			ctx->mtu_ipv4,
			adjusted_mtu);

		mtu = adjusted_mtu;

		LOG_DBG(NAT64, "Adjusted ICMPv4 MTU: %u\n", mtu);

		// Store the adjusted MTU in the ICMPv4 header. The ICMPv4
		// next-hop-MTU layout reuses only the low 16 bits, so the
		// RFC792 unused high half must be cleared, otherwise it
		// would retain the top bits of the 32-bit ICMPv6 MTU.
		struct yanet_icmp_hdr *icmp_hdr =
			(struct yanet_icmp_hdr *)icmp_header;
		icmp_hdr->icmp_hun.ih_pmtu.ipm_void = 0;
		icmp_hdr->yanet_icmp_nextmtu = rte_cpu_to_be_16(mtu);
		break;

	case ICMP6_TIME_EXCEEDED:
		type = ICMP_TIME_EXCEEDED;
		// Code is unchanged
		break;

	case ICMP6_PARAM_PROB:
		switch (code) {
		case ICMP6_PARAMPROB_HEADER:
			type = ICMP_PARAMPROB;
			code = 0; // RFC7915: Set Code to 0 (Erroneous header
				  // field encountered)

			// RFC7915 Figure 6: Pointer translation from IPv6 to
			// IPv4
			uint32_t ptr =
				rte_be_to_cpu_32(icmp_header->yanet_icmp6_pptr);

			LOG_DBG(NAT64,
				"Translating ICMPv6 Parameter Problem pointer: "
				"%u\n",
				ptr);

			switch (ptr) {
			case 0: // Version/Traffic Class
				LOG_DBG(NAT64,
					"IPv6 Version/Traffic Class -> IPv4 "
					"Version/IHL\n");
				ptr = 0;
				break;
			case 1: // Traffic Class/Flow Label
				LOG_DBG(NAT64,
					"IPv6 Traffic Class/Flow Label -> IPv4 "
					"Type Of Service\n");
				ptr = 1;
				break;
			case 4: // Payload Length
			case 5:
				LOG_DBG(NAT64,
					"IPv6 Payload Length -> IPv4 Total "
					"Length\n");
				ptr = 2;
				break;
			case 6: // Next Header
				LOG_DBG(NAT64,
					"IPv6 Next Header -> IPv4 Protocol\n");
				ptr = 9;
				break;
			case 7: // Hop Limit
				LOG_DBG(NAT64,
					"IPv6 Hop Limit -> IPv4 Time to Live\n"
				);
				ptr = 8;
				break;
			case 8: // Source Address (first byte)
			case 9:
			case 10:
			case 11:
			case 12:
			case 13:
			case 14:
			case 15:
			case 16:
			case 17:
			case 18:
			case 19:
			case 20:
			case 21:
			case 22:
			case 23:
				LOG_DBG(NAT64,
					"IPv6 Source Address -> IPv4 Source "
					"Address\n");
				ptr = 12;
				break;
			case 24: // Destination Address (first byte)
			case 25:
			case 26:
			case 27:
			case 28:
			case 29:
			case 30:
			case 31:
			case 32:
			case 33:
			case 34:
			case 35:
			case 36:
			case 37:
			case 38:
			case 39:
				LOG_DBG(NAT64,
					"IPv6 Destination Address -> IPv4 "
					"Destination Address\n");
				ptr = 16;
				break;
			case 2: // Flow Label
			case 3:
				LOG_DBG(NAT64,
					"IPv6 Flow Label has no IPv4 "
					"equivalent, dropping packet\n");
				return -1;
			case 40: // Extension Headers
			default:
				LOG_DBG(NAT64,
					"Parameter Problem pointer not "
					"translatable: %u\n",
					ptr);
				return -1;
			}

			LOG_DBG(NAT64,
				"Translated Parameter Problem pointer to IPv4 "
				"offset: %u\n",
				ptr);
			icmp_header->yanet_icmp6_pptr = rte_cpu_to_be_32(
				ptr << 24
			); // set first byte to ptr and zeroed other bytes
			   // (reserved 6-8). TODO: support RFC4884.
			break;

		case ICMP6_PARAMPROB_NEXTHEADER:
			// RFC7915: Translate to Protocol Unreachable
			//
			// The pointer has no counterpart in the ICMPv4 message;
			// its bytes are unused there and are cleared.
			type = ICMP_DEST_UNREACH;
			code = ICMP_PROT_UNREACH;
			((struct yanet_icmp_hdr *)icmp_header)
				->icmp_hun.ih_void = 0;
			LOG_DBG(NAT64,
				"Next Header Problem -> Protocol Unreachable\n"
			);
			break;

		case ICMP6_PARAMPROB_OPTION:
			// RFC7915: Silently drop packets with unrecognized IPv6
			// options
			LOG_DBG(NAT64,
				"Dropping packet with unrecognized IPv6 "
				"option\n");
			return -1;

		default:
			LOG_DBG(NAT64,
				"Unknown Parameter Problem code: %u\n",
				code);
			return -1;
		}
		break;

	// Handle other ICMPv6 message types
	case MLD_LISTENER_QUERY:
	case MLD_LISTENER_REPORT:
	case MLD_LISTENER_REDUCTION:
	case ND_ROUTER_SOLICIT:
	case ND_ROUTER_ADVERT:
	case ND_NEIGHBOR_SOLICIT:
	case ND_NEIGHBOR_ADVERT:
	case ND_REDIRECT:
		// Single-hop message, silently drop
		LOG_DBG(NAT64,
			"Single-hop ICMPv6 message (type %d), dropping\n",
			type);
		return -1;

	// RFC7915 Section 4.2: Information Request/Reply (Type 15 and Type 16):
	// Obsoleted in ICMPv6. Silently drop.
	case ICMP6_ROUTER_RENUMBERING:
		LOG_DBG(NAT64,
			"Router Renumbering message (type %d), dropping\n",
			type);
		return -1;

		// RFC7915 Section 4.2: Timestamp and Timestamp Reply (Type 13
		// and Type 14): Obsoleted in ICMPv6. Silently drop. RFC7915
		// Section 4.2: Address Mask Request/Reply (Type 17 and Type
		// 18): Obsoleted in ICMPv6. Silently drop. RFC7915 Section 4.2:
		// Information Request/Reply (Type 15 and Type 16): Obsoleted in
		// ICMPv6. Silently drop.

	default:
		LOG_DBG(NAT64,
			"Unknown ICMPv6 message type: %d, dropping\n",
			type);
		return -1;
	}

	LOG_DBG(NAT64, "translate ICMP type: %d, code: %d \n", type, code);

	// Update the ICMP header with the translated type and code
	icmp_header->icmp6_type = type;
	icmp_header->icmp6_code = code;

	// RFC7915 Section 4.3: Handle ICMP error message translation
	bool is_error =
		(type == ICMP_DEST_UNREACH || type == ICMP_TIME_EXCEEDED ||
		 type == ICMP_PARAMPROB);

	if (is_error) {
		LOG_DBG(NAT64,
			"Translating ICMP error message with embedded packet\n"
		);

		// Get offset to embedded packet
		uint16_t embedded_offset = packet->transport_header.offset +
					   sizeof(struct yanet_icmp6_hdr);

		// RFC7915: Validate minimum length requirements
		if (embedded_offset > rte_pktmbuf_data_len(mbuf)) {
			LOG_DBG(NAT64,
				"Embedded offset (%u) exceeds mbuf "
				"data_len (%u)\n",
				embedded_offset,
				rte_pktmbuf_data_len(mbuf));
			nat64_stats_malformed(ctx);
			return -1;
		}
		uint16_t remaining_len =
			rte_pktmbuf_data_len(mbuf) - embedded_offset;
		if (remaining_len < sizeof(struct rte_ipv6_hdr)) {
			LOG_DBG(NAT64,
				"ICMP error message too short (len=%u, "
				"min=%zu)\n",
				remaining_len,
				sizeof(struct rte_ipv6_hdr));
			return -1;
		}

		// Extract the embedded IPv6 header
		struct rte_ipv6_hdr *ipv6_payload_header =
			rte_pktmbuf_mtod_offset(
				mbuf, struct rte_ipv6_hdr *, embedded_offset
			);

		if (!ipv6_payload_header) {
			RTE_LOG(ERR,
				NAT64,
				"Failed to get embedded IPv6 header\n");
			return -1;
		}

		// RFC7915 5.3: the quoted packet is translated like any other
		//
		// A router quotes the start of the offending datagram, so the
		// declared payload length is usually larger than the bytes
		// present. The declared length describes the original datagram
		// and is kept, and so is the transport checksum, which covers
		// that whole datagram.

		// RFC7915: Validate embedded packet length
		uint16_t embedded_total_len =
			rte_be_to_cpu_16(new_ipv4_header->total_length) -
			rte_ipv4_hdr_len(new_ipv4_header) -
			sizeof(struct yanet_icmp6_hdr);

		// The error message is rewritten in place within the first
		// segment
		//
		// A message that ends within the first segment is translated
		// whatever follows in later segments; one that reaches into a
		// later segment cannot be rewritten where it lies.
		if (remaining_len < embedded_total_len) {
			LOG_DBG(NAT64,
				"Quoted packet of %u bytes exceeds the %u "
				"bytes "
				"present in the first segment\n",
				embedded_total_len,
				remaining_len);
			nat64_stats_malformed(ctx);
			return -1;
		}
		// Nothing behind the message belongs to the quotation: the
		// bytes present are counted up to its end.
		remaining_len = embedded_total_len;

		// The quotation is read no further than the message declares.

		// Whatever the segment holds behind it, the padding of a short
		// frame or bytes a sender appended, is not quoted: a quotation
		// shorter than the header it starts with is not translated.
		if (remaining_len < sizeof(struct rte_ipv6_hdr)) {
			LOG_DBG(NAT64,
				"Quoted packet of %u bytes is shorter than "
				"its %u-byte header\n",
				remaining_len,
				(unsigned int)sizeof(struct rte_ipv6_hdr));
			nat64_stats_malformed(ctx);
			return -1;
		}
		uint16_t quoted_end = embedded_offset + remaining_len;

		// RFC7915: Check for nested ICMP errors (not allowed)
		if (ipv6_payload_header->proto == IPPROTO_ICMPV6) {
			if (embedded_offset + sizeof(struct rte_ipv6_hdr) +
				    sizeof(struct yanet_icmp6_hdr) >
			    quoted_end) {
				LOG_DBG(NAT64,
					"Embedded ICMPv6 header at %u is cut "
					"inside the quotation ending at %u\n",
					(uint16_t)(embedded_offset +
						   sizeof(struct rte_ipv6_hdr)),
					quoted_end);
				nat64_stats_malformed(ctx);
				return -1;
			}

			struct yanet_icmp6_hdr *embedded_icmp =
				rte_pktmbuf_mtod_offset(
					mbuf,
					struct yanet_icmp6_hdr *,
					embedded_offset +
						sizeof(struct rte_ipv6_hdr)
				);

			if (!embedded_icmp) {
				RTE_LOG(ERR,
					NAT64,
					"Failed to get embedded ICMPv6 header\n"
				);
				return -1;
			}

			if (embedded_icmp->icmp6_type < 128) { // Error message
				LOG_DBG(NAT64,
					"Nested ICMP error messages not "
					"allowed\n");
				return -1;
			}
		}

		LOG_DBG(NAT64,
			"Embedded IPv6 packet validation:\n"
			"  - Total length: %u\n"
			"  - Payload length: %u\n"
			"  - Protocol: %u\n"
			"  - Remaining space: %u\n",
			embedded_total_len,
			rte_be_to_cpu_16(ipv6_payload_header->payload_len),
			ipv6_payload_header->proto,
			remaining_len);

		// Check if the embedded packet is fragmented
		uint8_t is_fragmented = 0;
		uint8_t next_header = ipv6_payload_header->proto;
		uint8_t count_header = 0;
		uint16_t offset = sizeof(struct rte_ipv6_hdr);
		uint16_t embedded_fragment_id = 0;
		uint16_t embedded_fragment_offset = 0;
		uint16_t embedded_fragment_flags = 0;

		// Skip extension headers
		while (next_header == IPPROTO_HOPOPTS ||
		       next_header == IPPROTO_ROUTING ||
		       next_header == IPPROTO_DSTOPTS) {
			if (offset + sizeof(struct yanet_ipv6_ext_2byte) >
			    remaining_len) {
				RTE_LOG(ERR,
					NAT64,
					"Reached end of packet while "
					"validating embedded packet\n");
				nat64_stats_malformed(ctx);
				return -1;
			}
			count_header++;
			/* RFC8200 Section 4.1: Hop-by-Hop Options header must
			 * appear immediately after the IPv6 header if present
			 */
			if (count_header > 1 &&
			    next_header == IPPROTO_HOPOPTS) {
				RTE_LOG(ERR,
					NAT64,
					"Malformed packet: Hop-by-Hop Options "
					"header must be first (found at "
					"position %d)\n",
					count_header);
				return -1;
			}

			/* RFC8200 Section 4.4: Each extension header should
			 * occur at most once, except for Destination Options
			 * which may occur twice:
			 * - Once before Routing header
			 * - Once before upper-layer header */
			if (count_header > 4) {
				RTE_LOG(ERR,
					NAT64,
					"Malformed packet: Too many extension "
					"headers (%d > %d)\n",
					count_header,
					4);
				return -1;
			}
			// Skip this extension header
			struct yanet_ipv6_ext_2byte *ext_hdr =
				rte_pktmbuf_mtod_offset(
					mbuf,
					struct yanet_ipv6_ext_2byte *,
					packet->transport_header.offset +
						sizeof(struct yanet_icmp6_hdr) +
						offset
				);

			if (!ext_hdr) {
				RTE_LOG(ERR,
					NAT64,
					"Failed to get IPv6 extension header\n"
				);
				return -1;
			}

			next_header = ext_hdr->next_header;
			uint16_t new_offset =
				offset + (ext_hdr->extension_length + 1) * 8;
			if (new_offset >= remaining_len) {
				RTE_LOG(ERR,
					NAT64,
					"Reached end of packet while "
					"validating embedded packet\n");
				return -1;
			}
			offset = new_offset;
		}

		if (next_header == IPPROTO_FRAGMENT) {
			is_fragmented = 1;
			if (offset + sizeof(struct yanet_ipv6_ext_fragment) >
			    remaining_len) {
				LOG_DBG(NAT64,
					"ICMP error embedded packet fragment "
					"header truncated (offset=%u, "
					"remaining=%u)\n",
					offset,
					remaining_len);
				nat64_stats_malformed(ctx);
				return -1;
			}
			// Skip the fragment header
			struct yanet_ipv6_ext_fragment *frag_hdr =
				rte_pktmbuf_mtod_offset(
					mbuf,
					struct yanet_ipv6_ext_fragment *,
					packet->transport_header.offset +
						sizeof(struct yanet_icmp6_hdr) +
						offset
				);

			if (!frag_hdr) {
				RTE_LOG(ERR,
					NAT64,
					"Failed to get IPv6 fragment header\n");
				return -1;
			}

			// RFC7915 5.1.1: the IPv4 identification takes the
			// low-order 16 bits of the IPv6 one
			embedded_fragment_id = (uint16_t
			)rte_be_to_cpu_32(frag_hdr->identification);
			uint16_t frag_data =
				rte_be_to_cpu_16(frag_hdr->offset_flag);
			embedded_fragment_offset =
				(frag_data & RTE_IPV6_EHDR_FO_MASK) >>
				RTE_IPV6_EHDR_FO_SHIFT;
			embedded_fragment_flags =
				frag_data & RTE_IPV6_EHDR_MF_MASK;
			next_header = frag_hdr->next_header;
			offset += sizeof(struct yanet_ipv6_ext_fragment);
		}
		// RFC7915 5.1: the extension headers skipped above are no part
		// of the IPv4 packet
		//
		// The quoted header reports the length of the whole datagram,
		// so the declared payload length is used even when the quote
		// holds fewer bytes.
		uint16_t payload_length =
			rte_be_to_cpu_16(ipv6_payload_header->payload_len);
		uint16_t skipped_len = offset - sizeof(struct rte_ipv6_hdr);
		if (payload_length < skipped_len) {
			LOG_DBG(NAT64,
				"Quoted payload length (%u) is shorter than "
				"its extension headers (%u)\n",
				payload_length,
				skipped_len);
			nat64_stats_malformed(ctx);
			return -1;
		}
		uint16_t transport_length = payload_length - skipped_len;

		// Calculate the delta for header size difference
		int16_t delta = offset - sizeof(struct rte_ipv4_hdr);

		if (delta < 0) {
			// IPv4 header is larger than IPv6 header, strange -
			// drop
			LOG_DBG(NAT64,
				"ICMPv6 payload IPv4 header is larger than "
				"IPv6 headers\n");
			return -1;
		}

		// Create the IPv4 header in place of the IPv6 header
		struct rte_ipv4_hdr *new_ipv4_payload_header =
			rte_pktmbuf_mtod_offset(
				mbuf,
				struct rte_ipv4_hdr *,
				packet->transport_header.offset +
					sizeof(struct yanet_icmp6_hdr) + delta
			);

		if (!new_ipv4_payload_header) {
			RTE_LOG(ERR,
				NAT64,
				"Failed to get space for embedded IPv4 header\n"
			);
			return -1;
		}
		uint32_t src_addr;
		// TODO: check prefix?
		rte_memcpy(&src_addr, &ipv6_payload_header->src_addr.a[12], 4);

		// A quote is translated like the packet it comes from
		// (RFC7915 5.3), checksum included
		//
		// It holds part of a datagram, and the checksum in its
		// transport header stands for the whole of it: carried over
		// to the IPv4 pseudo-header, never summed over the quoted
		// bytes. The words of the sender's pseudo-header are read
		// before the quoted header gives way.
		uint32_t embedded_old_words =
			nat64_v6_pseudo_words(ipv6_payload_header, next_header);

		// Translate the embedded IPv6 header to IPv4
		new_ipv4_payload_header->version_ihl = RTE_IPV4_VHL_DEF;
		new_ipv4_payload_header->type_of_service =
			(rte_be_to_cpu_32(ipv6_payload_header->vtc_flow) >> 20
			) &
			0xFF;

		// Set the total length
		new_ipv4_payload_header->total_length = rte_cpu_to_be_16(
			transport_length + sizeof(struct rte_ipv4_hdr)
		);

		// A quote is translated like the packet it comes from
		//
		// A fragment keeps the identification and the flags of its
		// Fragment Header. An unfragmented datagram takes its
		// identification from the counter the module provides and the
		// Don't Fragment flag from the length it declares.
		if (is_fragmented) {
			// RFC7915 5.1.1: both offsets count 8-octet units
			new_ipv4_payload_header->packet_id =
				rte_cpu_to_be_16(embedded_fragment_id);

			new_ipv4_payload_header->fragment_offset =
				rte_cpu_to_be_16(
					embedded_fragment_offset |
					(embedded_fragment_flags
						 ? RTE_IPV4_HDR_MF_FLAG
						 : 0)
				);
		} else {
			new_ipv4_payload_header->packet_id =
				rte_cpu_to_be_16(nat64_next_identification(ctx)
				);
			new_ipv4_payload_header->fragment_offset =
				nat64_unfragmented_flags(
					transport_length +
					sizeof(struct rte_ipv4_hdr)
				);
		}

		// Set TTL, protocol, and addresses
		new_ipv4_payload_header->time_to_live =
			ipv6_payload_header->hop_limits;
		new_ipv4_payload_header->next_proto_id = next_header;

		rte_memcpy(
			&new_ipv4_payload_header->dst_addr,
			ip4,
			sizeof(uint32_t)
		);
		new_ipv4_payload_header->src_addr = src_addr;

		// Calculate the IPv4 header checksum
		new_ipv4_payload_header->hdr_checksum = 0;

		// If the embedded packet contains a transport layer header,
		// translate it too
		if (!is_fragmented ||
		    (is_fragmented &&
		     (new_ipv4_payload_header->fragment_offset &
		      RTE_BE16(RTE_IPV4_HDR_OFFSET_MASK)) == 0)) {
			uint16_t transport_offset =
				packet->transport_header.offset +
				sizeof(struct yanet_icmp6_hdr) +
				sizeof(struct rte_ipv4_hdr) + delta;

			switch (new_ipv4_payload_header->next_proto_id) {
			case IPPROTO_ICMPV6: {
				if (transport_offset +
					    sizeof(struct yanet_icmp6_hdr) >
				    quoted_end) {
					LOG_DBG(NAT64,
						"Embedded ICMPv6 header at %u "
						"is cut "
						"inside the quotation ending "
						"at %u\n",
						transport_offset,
						quoted_end);
					nat64_stats_malformed(ctx);
					return -1;
				}

				// Embedded ICMPv6 header needs to be translated
				// to ICMPv4
				struct yanet_icmp6_hdr *embedded_icmp6 =
					rte_pktmbuf_mtod_offset(
						mbuf,
						struct yanet_icmp6_hdr *,
						transport_offset
					);

				if (!embedded_icmp6) {
					RTE_LOG(ERR,
						NAT64,
						"Failed to get embedded ICMPv6 "
						"header\n");
					return -1;
				}

				// Comprehensive translation of embedded ICMPv6
				// to ICMPv4. The sender's checksum and the type
				// word are read first: the checksum is carried
				// over, off the IPv6 pseudo-header and across
				// the change of type.
				// The words join sums taken over the bytes as
				// they lie, as the checksum does: none is
				// turned to the host order.
				rte_be16_t quoted_cksum =
					embedded_icmp6->icmp6_cksum;
				uint16_t quoted_type_word =
					*(const rte_be16_t *)embedded_icmp6;
				switch (embedded_icmp6->icmp6_type) {
				case ICMP6_ECHO_REQUEST:
					embedded_icmp6->icmp6_type = ICMP_ECHO;
					break;

				case ICMP6_ECHO_REPLY:
					embedded_icmp6->icmp6_type =
						ICMP_ECHOREPLY;
					break;

				default:
					// Other ICMPv6 types not translatable
					LOG_DBG(NAT64,
						"Embedded ICMPv6 type not "
						"translatable: %d\n",
						embedded_icmp6->icmp6_type);
					return -1;
					break;
				}
				embedded_icmp6->icmp6_code = 0;

				// Update the protocol field in the IPv4 header
				new_ipv4_payload_header->next_proto_id =
					IPPROTO_ICMP;

				// Carry the ICMP checksum over
				//
				// Off the IPv6 pseudo-header, which ICMPv4 has
				// none of, and across the change of type. An
				// ICMPv6 pseudo-header counts the length of its
				// message, where the one of UDP or TCP holds a
				// length that stays and cancels out. A computed
				// zero is transmitted as all ones.
				struct yanet_icmp_hdr *embedded_icmp4 =
					(struct yanet_icmp_hdr *)embedded_icmp6;

				embedded_icmp4
					->icmp_cksum = nat64_carry_pseudo_cksum(
					quoted_cksum,
					embedded_old_words + quoted_type_word +
						rte_cpu_to_be_16(
							transport_length
						),
					*(const rte_be16_t *)embedded_icmp4
				);
				if (embedded_icmp4->icmp_cksum == 0) {
					embedded_icmp4->icmp_cksum = 0xffff;
				}
				break;
			}
			case IPPROTO_UDP: {
				if (transport_offset +
					    sizeof(struct rte_udp_hdr) >
				    quoted_end) {
					LOG_DBG(NAT64,
						"Embedded UDP header at %u is "
						"cut "
						"inside the quotation ending "
						"at %u\n",
						transport_offset,
						quoted_end);
					nat64_stats_malformed(ctx);
					return -1;
				}

				struct rte_udp_hdr *udp_hdr =
					rte_pktmbuf_mtod_offset(
						mbuf,
						struct rte_udp_hdr *,
						transport_offset
					);

				if (!udp_hdr) {
					RTE_LOG(ERR,
						NAT64,
						"Failed to get embedded UDP "
						"header\n");
					return -1;
				}

				// The sender's checksum is carried over
				//
				// It covers the whole datagram, which a quote
				// never holds whole and whose first fragment
				// declares another length than its UDP header
				// does. Nothing is read by that length, so the
				// two are left as they are.
				if (udp_hdr->dgram_cksum != 0) {
					udp_hdr->dgram_cksum =
						nat64_carry_pseudo_cksum(
							udp_hdr->dgram_cksum,
							embedded_old_words,
							nat64_v4_pseudo_words(
								new_ipv4_payload_header
							)
						);
					// RFC768: a computed zero is
					// transmitted as all ones
					if (udp_hdr->dgram_cksum == 0) {
						udp_hdr->dgram_cksum = 0xffff;
					}
				}
				break;
			}
			case IPPROTO_TCP: {
				if (transport_offset +
					    NAT64_QUOTED_TRANSPORT_MIN >
				    quoted_end) {
					LOG_DBG(NAT64,
						"Quoted TCP header at %u holds "
						"less "
						"than %u bytes inside a "
						"quotation "
						"ending at %u\n",
						transport_offset,
						NAT64_QUOTED_TRANSPORT_MIN,
						quoted_end);
					nat64_stats_malformed(ctx);
					return -1;
				}

				struct rte_tcp_hdr *tcp_hdr =
					rte_pktmbuf_mtod_offset(
						mbuf,
						struct rte_tcp_hdr *,
						transport_offset
					);

				if (!tcp_hdr) {
					RTE_LOG(ERR,
						NAT64,
						"Failed to get embedded TCP "
						"header\n");
					return -1;
				}

				// RFC7915 5.3: a quote may end inside the
				// header
				//
				// The partial header is carried over as quoted.
				// Its checksum covers the whole segment, which
				// the quote never holds whole: the checksum is
				// carried over once the quote holds both its
				// bytes, and left alone when it ends inside
				// them.
				uint16_t available_payload_len =
					quoted_end - transport_offset;
				if (available_payload_len <
				    NAT64_QUOTED_TCP_CKSUM_END) {
					break;
				}

				// The sender's checksum is carried over to the
				// IPv4 pseudo-header
				tcp_hdr->cksum = nat64_carry_pseudo_cksum(
					tcp_hdr->cksum,
					embedded_old_words,
					nat64_v4_pseudo_words(
						new_ipv4_payload_header
					)
				);
				break;
			}
			}
		}
		new_ipv4_payload_header->hdr_checksum =
			rte_ipv4_cksum(new_ipv4_payload_header);

		// IPv4 header is smaller than IPv6 header, need to move data
		char *src = rte_pktmbuf_mtod_offset(
			mbuf,
			char *,
			packet->transport_header.offset +
				sizeof(struct yanet_icmp6_hdr) + delta
		);

		char *dst = rte_pktmbuf_mtod_offset(
			mbuf,
			char *,
			packet->transport_header.offset +
				sizeof(struct yanet_icmp6_hdr)
		);

		ssize_t len = rte_pktmbuf_data_len(mbuf) -
			      (packet->transport_header.offset +
			       sizeof(struct yanet_icmp6_hdr) + delta);

		if (len < 0) {
			RTE_LOG(ERR,
				NAT64,
				"Failed to calculate payload len (negative "
				"value %ld)\n",
				len);
			return -1;
		}
		memmove(dst, src, len);

		// The packet shrank behind its first segment, where the message
		// was shortened
		if (delta > rte_pktmbuf_data_len(mbuf)) {
			RTE_LOG(ERR, NAT64, "Failed to trim mbuf\n");
			return -1;
		}
		mbuf->data_len = (uint16_t)(mbuf->data_len - delta);
		mbuf->pkt_len -= delta;
		packet_refresh_data_len(packet);
		new_ipv4_header->total_length = rte_cpu_to_be_16(
			rte_be_to_cpu_16(new_ipv4_header->total_length) - delta
		);
	}
	// RFC7915: Calculate ICMPv4 checksum
	struct yanet_icmp_hdr *icmp_hdr = (struct yanet_icmp_hdr *)icmp_header;
	icmp_hdr->icmp_cksum = 0;

	// Get the ICMP message length from IPv4 header
	uint16_t ipv4_total_len =
		rte_be_to_cpu_16(new_ipv4_header->total_length);
	uint16_t ipv4_hdr_len = rte_ipv4_hdr_len(new_ipv4_header);
	uint16_t icmp_len = ipv4_total_len - ipv4_hdr_len;

	// Validate ICMP length doesn't exceed available data
	if (packet->transport_header.offset > rte_pktmbuf_data_len(mbuf)) {
		LOG_DBG(NAT64,
			"Transport offset (%u) exceeds mbuf "
			"data_len (%u)\n",
			packet->transport_header.offset,
			rte_pktmbuf_data_len(mbuf));
		nat64_stats_malformed(ctx);
		return -1;
	}
	uint16_t available_len =
		rte_pktmbuf_data_len(mbuf) - packet->transport_header.offset;

	if (icmp_len > available_len) {
		LOG_DBG(NAT64,
			"ICMP length (%u) exceeds available data (%u)\n",
			icmp_len,
			available_len);
		return -1;
	}

	// Ensure minimum ICMP header length (8 bytes)
	if (icmp_len < sizeof(struct rte_icmp_hdr)) {
		RTE_LOG(ERR,
			NAT64,
			"ICMP message too short: %u bytes (min %zu)\n",
			icmp_len,
			sizeof(struct rte_icmp_hdr));
		return -1;
	}

	LOG_DBG(NAT64,
		"Calculating ICMPv4 checksum:\n"
		"  - IPv4 total length: %u\n"
		"  - IPv4 header length: %u\n"
		"  - ICMP length: %u\n",
		ipv4_total_len,
		ipv4_hdr_len,
		icmp_len);

	// Calculate checksum over the entire ICMP message
	uint32_t cksum = rte_raw_cksum(icmp_hdr, icmp_len);

	// Reduce to 16 bits and complement
	cksum = ~__rte_raw_cksum_reduce(cksum);

	// RFC1624: Handle all-zeros case
	if (cksum == 0) {
		cksum = 0xffff;
	}

	icmp_hdr->icmp_cksum = (uint16_t)cksum;

	LOG_DBG(NAT64,
		"ICMPv4 checksum calculation complete:\n"
		"  - Final checksum: 0x%04X\n"
		"  - Message type: %u\n"
		"  - Message code: %u\n",
		rte_be_to_cpu_16(icmp_hdr->icmp_cksum),
		icmp_hdr->icmp_type,
		icmp_hdr->icmp_code);

	return 0;
}

/* Maximum number of IPv6 extension headers allowed (RFC 8200) */
#define MAX_IPV6_EXT_HEADERS 8
/* Maximum number of Destination Options headers allowed */
#define MAX_DSTOPTS_HEADERS 2

/* Bit flags to track seen extension headers */
#define SEEN_HOPOPTS 0x01
#define SEEN_ROUTING 0x02
#define SEEN_FRAGMENT 0x04
#define SEEN_DSTOPTS 0x08
#define SEEN_AH 0x10
#define SEEN_ESP 0x20

/**
 * @brief Rejects an extension-header chain that does not fit its packet
 *
 * Counts the packet as malformed, as every guard of the extension-header
 * walk that stops on the packet bounds does.
 *
 * @param ctx Translation context (malformed-packet counter)
 *
 * @return -1, the walk's failure code, for the caller to return
 */
static int
reject_malformed_extension_headers(const struct nat64_ctx *ctx) {
	nat64_stats_malformed(ctx);
	return -1;
}

/**
 * @brief Processes IPv6 extension headers according to RFC7915
 *
 * This function processes IPv6 extension headers in order as specified by
 * RFC7915 section 5.1 and RFC8200 section 4.1. It handles:
 * - Hop-by-Hop Options Header (must be first if present)
 * - Routing Header (dropping deprecated Type 0)
 * - Fragment Header (extracting fragmentation info)
 * - Destination Options Header
 * - Authentication Header (dropping)
 * - Encapsulating Security Payload Header (dropping)
 *
 * The function updates packet offsets and extracts fragmentation information
 * needed for NAT64 translation.
 *
 * The walk never leaves the declared payload. On success the accumulated
 * extension headers length never exceeds the payload length and may be
 * subtracted from it: it is smaller, unless the last header announces No
 * Next Header and the headers end with the payload. A chain that is cut
 * short, or that reaches the end of the payload with an upper-layer header
 * still expected, is counted as malformed.
 *
 * @param ctx Translation context (malformed-packet counter)
 * @param packet Pointer to packet structure containing header offsets.
 *               Will be updated with new transport header offset.
 * @param next_header [out] Pointer to store final next header type after
 *                    processing all extension headers.
 * @param is_fragmented [out] Pointer to store fragmentation status.
 *                     Set to 1 if packet has Fragment Header.
 * @param frag_offset [out] Pointer to store fragment offset in bytes.
 *                   Valid only if is_fragmented is 1.
 * @param frag_flags [out] Pointer to store fragment flags (M bit).
 *                  Valid only if is_fragmented is 1.
 * @param frag_id [out] Pointer to store fragment ID in host byte order.
 *               Valid only if is_fragmented is 1.
 * @param ext_hdrs_len [out] Pointer to store total length of all extension
 *                    headers in bytes.
 *
 * @return 0 on successful processing,
 *         -1 on failure with the following possible reasons:
 *         - Failed to get mbuf or headers
 *         - Invalid extension header length
 *         - Type 0 Routing Header (deprecated)
 *         - IPsec headers (not translated)
 *         - Malformed extension headers
 *
 * @note Extension headers must be processed in order specified by RFC8200:
 *       1. Hop-by-Hop Options
 *       2. Destination Options (before Routing)
 *       3. Routing
 *       4. Fragment
 *       5. Authentication
 *       6. Encapsulating Security Payload
 *       7. Destination Options (before upper layer)
 *
 * @see RFC7915 Section 5.1 - Extension Header Processing
 * @see RFC8200 Section 4.1 - Extension Header Order
 */
static int
process_ipv6_extension_headers(
	const struct nat64_ctx *ctx,
	struct packet *packet,
	uint8_t *next_header,
	uint8_t *is_fragmented,
	uint16_t *frag_offset,
	uint16_t *frag_flags,
	uint32_t *frag_id,
	uint16_t *ext_hdrs_len
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (!mbuf) {
		RTE_LOG(ERR, NAT64, "Failed to get mbuf from packet\n");
		return -1;
	}

	struct rte_ipv6_hdr *ipv6_hdr = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);

	if (!ipv6_hdr) {
		RTE_LOG(ERR, NAT64, "Failed to get IPv6 header from mbuf\n");
		return -1;
	}

	// Initialize values
	*next_header = ipv6_hdr->proto;
	*is_fragmented = 0;
	*frag_offset = 0;
	*frag_flags = 0;
	*frag_id = 0;
	*ext_hdrs_len = 0;

	// Start offset for extension headers
	uint16_t current_offset =
		packet->network_header.offset + sizeof(struct rte_ipv6_hdr);

	// The walk stops at the end of the declared payload, or of the frame
	// when that is shorter: no header of this packet crosses that limit.
	uint32_t walk_end = (uint32_t)current_offset +
			    rte_be_to_cpu_16(ipv6_hdr->payload_len);
	uint32_t data_len = rte_pktmbuf_data_len(mbuf);
	if (walk_end > data_len) {
		walk_end = data_len;
	}

	uint8_t seen_headers = 0;  // Bitmap of seen header types
	uint8_t dstopts_count = 0; // Count of Destination Options headers
	uint8_t count_header = 0;

	// RFC7915 Section 5.1: Process extension headers in order
	while (current_offset < walk_end) {
		// Check if we've reached a non-extension header
		if (*next_header != IPPROTO_HOPOPTS &&
		    *next_header != IPPROTO_ROUTING &&
		    *next_header != IPPROTO_FRAGMENT &&
		    *next_header != IPPROTO_DSTOPTS &&
		    *next_header != IPPROTO_AH && // Authentication Header
		    *next_header !=
			    IPPROTO_ESP) { // Encapsulating Security Payload
			break;
		}
		count_header++;
		// Check if we've reached maximum headers
		if (count_header >= MAX_IPV6_EXT_HEADERS) {
			RTE_LOG(ERR,
				NAT64,
				"Malformed packet: Too many extension headers "
				"(%d > %d)\n",
				count_header,
				MAX_IPV6_EXT_HEADERS);
			return -1;
		}

		// RFC8200 Section 4.1: Hop-by-Hop must be first if present
		if (count_header > 1 && *next_header == IPPROTO_HOPOPTS) {
			RTE_LOG(ERR,
				NAT64,
				"Malformed packet: Hop-by-Hop Options header "
				"must be first (found at position %d)\n",
				count_header);
			return -1;
		}

		// Check for duplicate headers (except Destination Options)
		if (*next_header == IPPROTO_HOPOPTS &&
		    (seen_headers & SEEN_HOPOPTS)) {
			RTE_LOG(ERR,
				NAT64,
				"Malformed packet: Duplicate Hop-by-Hop "
				"Options header\n");
			return -1;
		} else if (*next_header == IPPROTO_ROUTING &&
			   (seen_headers & SEEN_ROUTING)) {
			RTE_LOG(ERR,
				NAT64,
				"Malformed packet: Duplicate Routing header\n");
			return -1;
		} else if (*next_header == IPPROTO_FRAGMENT &&
			   (seen_headers & SEEN_FRAGMENT)) {
			RTE_LOG(ERR,
				NAT64,
				"Malformed packet: Duplicate Fragment header\n"
			);
			return -1;
		} else if (*next_header == IPPROTO_DSTOPTS) {
			if (dstopts_count >= MAX_DSTOPTS_HEADERS) {
				RTE_LOG(ERR,
					NAT64,
					"Malformed packet: Too many "
					"Destination Options headers (%d)\n",
					dstopts_count + 1);
				return -1;
			}
			dstopts_count++;
		} else if (*next_header == IPPROTO_AH &&
			   (seen_headers & SEEN_AH)) {
			RTE_LOG(ERR,
				NAT64,
				"Malformed packet: Duplicate Authentication "
				"header\n");
			return -1;
		} else if (*next_header == IPPROTO_ESP &&
			   (seen_headers & SEEN_ESP)) {
			RTE_LOG(ERR,
				NAT64,
				"Malformed packet: Duplicate ESP header\n");
			return -1;
		}

		// Update seen headers bitmap
		switch (*next_header) {
		case IPPROTO_HOPOPTS:
			seen_headers |= SEEN_HOPOPTS;
			break;
		case IPPROTO_ROUTING:
			seen_headers |= SEEN_ROUTING;
			break;
		case IPPROTO_FRAGMENT:
			seen_headers |= SEEN_FRAGMENT;
			break;
		case IPPROTO_DSTOPTS:
			seen_headers |= SEEN_DSTOPTS;
			break;
		case IPPROTO_AH:
			seen_headers |= SEEN_AH;
			break;
		case IPPROTO_ESP:
			seen_headers |= SEEN_ESP;
			break;
		default:
			break;
		}

		// Get the extension header
		void *ext_hdr =
			rte_pktmbuf_mtod_offset(mbuf, void *, current_offset);
		if (!ext_hdr) {
			RTE_LOG(ERR,
				NAT64,
				"Failed to get IPv6 extension header at offset "
				"%u\n",
				current_offset);
			return -1;
		}

		LOG_DBG(NAT64,
			"Processing IPv6 extension header:\n"
			"  - Type: %u\n"
			"  - Offset: %u\n"
			"  - Current total length: %u\n",
			*next_header,
			current_offset,
			*ext_hdrs_len);

		// Process based on extension header type
		switch (*next_header) {
		case IPPROTO_HOPOPTS:
		case IPPROTO_DSTOPTS: {
			// RFC7915: Process Hop-by-Hop and Destination Options
			struct yanet_ipv6_ext_2byte *hdr =
				(struct yanet_ipv6_ext_2byte *)ext_hdr;

			// Validate the fixed part before reading its length
			if (current_offset + sizeof(*hdr) > walk_end) {
				LOG_DBG(NAT64,
					"Extension header fixed part exceeds "
					"packet bounds\n");
				return reject_malformed_extension_headers(ctx);
			}

			uint8_t hdr_len = (hdr->extension_length + 1) * 8;

			// Validate header length
			if (current_offset + hdr_len > walk_end) {
				LOG_DBG(NAT64,
					"Extension header exceeds packet "
					"bounds\n");
				return reject_malformed_extension_headers(ctx);
			}

			*next_header = hdr->next_header;
			current_offset += hdr_len;
			*ext_hdrs_len += hdr_len;

			LOG_DBG(NAT64,
				"Processed Options header:\n"
				"  - Length: %u bytes\n"
				"  - Next header: %u\n",
				hdr_len,
				hdr->next_header);
			break;
		}

		case IPPROTO_ROUTING: {
			// RFC7915: Handle Routing Header
			struct yanet_ipv6_ext_2byte *hdr =
				(struct yanet_ipv6_ext_2byte *)ext_hdr;

			// Validate the fixed part before reading it: the
			// routing type is its third byte
			if (current_offset +
				    sizeof(struct rte_ipv6_routing_ext) >
			    walk_end) {
				LOG_DBG(NAT64,
					"Routing header fixed part exceeds "
					"packet bounds\n");
				return reject_malformed_extension_headers(ctx);
			}

			// Check for Type 0 Routing Header (deprecated)
			if (((uint8_t *)hdr)[2] == 0) {
				LOG_DBG(NAT64,
					"Dropping packet with Type 0 Routing "
					"Header\n");
				return -1;
			}

			uint8_t hdr_len = (hdr->extension_length + 1) * 8;

			// Validate header length
			if (current_offset + hdr_len > walk_end) {
				LOG_DBG(NAT64,
					"Routing header exceeds packet bounds\n"
				);
				return reject_malformed_extension_headers(ctx);
			}

			*next_header = hdr->next_header;
			current_offset += hdr_len;
			*ext_hdrs_len += hdr_len;

			LOG_DBG(NAT64,
				"Processed Routing header:\n"
				"  - Type: %u\n"
				"  - Length: %u bytes\n"
				"  - Next header: %u\n",
				((uint8_t *)hdr)[2],
				hdr_len,
				hdr->next_header);
			break;
		}

		case IPPROTO_FRAGMENT: {
			// RFC7915: Process Fragment Header
			struct yanet_ipv6_ext_fragment *frag_hdr =
				(struct yanet_ipv6_ext_fragment *)ext_hdr;

			// Validate fragment header before reading it
			if (current_offset + sizeof(*frag_hdr) > walk_end) {
				LOG_DBG(NAT64,
					"Fragment header exceeds packet "
					"bounds\n");
				return reject_malformed_extension_headers(ctx);
			}

			*is_fragmented = 1;
			*next_header = frag_hdr->next_header;

			// Extract fragment data using DPDK macros
			uint16_t frag_data =
				rte_be_to_cpu_16(frag_hdr->offset_flag);
			*frag_offset = RTE_IPV6_GET_FO(frag_data);
			*frag_flags = RTE_IPV6_GET_MF(frag_data);
			*frag_id = rte_be_to_cpu_32(frag_hdr->identification);

			// RFC7915: Drop fragmented ICMP
			if (frag_hdr->next_header == IPPROTO_ICMPV6) {
				LOG_DBG(NAT64,
					"Dropping fragmented ICMPv6 packet\n");
				return -1;
			}

			current_offset += sizeof(*frag_hdr);
			*ext_hdrs_len += sizeof(*frag_hdr);

			LOG_DBG(NAT64,
				"Processed Fragment header:\n"
				"  - Offset: %u\n"
				"  - More Fragments: %u\n"
				"  - ID: 0x%x\n"
				"  - Next header: %u\n",
				*frag_offset,
				*frag_flags,
				*frag_id,
				*next_header);
			break;
		}

		case IPPROTO_AH:
		case IPPROTO_ESP: {
			// RFC7915: IPsec headers are not translated
			LOG_DBG(NAT64,
				"Dropping packet with IPsec header (type %u)\n",
				*next_header);
			return -1;
		}

		default:
			RTE_LOG(ERR,
				NAT64,
				"Unexpected extension header type: %u\n",
				*next_header);
			return -1;
		}
	}

	// No Next Header ends a packet with nothing after the extension
	// headers, so a chain that spends the whole declared payload is
	// complete when it ends there. Any other chain reaching its end
	// leaves no upper-layer header.
	bool ends_without_upper_layer =
		*next_header == IPPROTO_NONE && current_offset == walk_end &&
		*ext_hdrs_len == rte_be_to_cpu_16(ipv6_hdr->payload_len);

	if (current_offset >= walk_end && !ends_without_upper_layer) {
		LOG_DBG(NAT64,
			"Extension headers leave no room for an upper-layer "
			"header\n");
		return reject_malformed_extension_headers(ctx);
	}

	// Update transport header offset to account for all extension headers
	packet->transport_header.offset = packet->network_header.offset +
					  sizeof(struct rte_ipv6_hdr) +
					  *ext_hdrs_len;

	LOG_DBG(NAT64,
		"Finished processing IPv6 extension headers: next_header=%u, "
		"is_fragmented=%u, ext_hdrs_len=%u\n",
		*next_header,
		*is_fragmented,
		*ext_hdrs_len);

	return 0;
}

/**
 * @brief Removes bytes that follow the link header in the first segment
 *
 * Everything after the removed range moves toward the link header and the
 * segment shrinks by the number of bytes removed. Later segments are not
 * touched.
 *
 * @param mbuf First segment of the packet
 * @param from Offset of the first byte removed
 * @param to Offset the following bytes move to
 * @return 0 on success, -1 when the first segment ends before @p from
 */
static int
nat64_shrink_head(struct rte_mbuf *mbuf, uint16_t from, uint16_t to) {
	uint16_t tail_len;

	if (rte_pktmbuf_data_len(mbuf) < from) {
		return -1;
	}
	tail_len = (uint16_t)(rte_pktmbuf_data_len(mbuf) - from);
	memmove(rte_pktmbuf_mtod_offset(mbuf, char *, to),
		rte_pktmbuf_mtod_offset(mbuf, char *, from),
		tail_len);
	mbuf->data_len = (uint16_t)(mbuf->data_len - (from - to));
	mbuf->pkt_len -= from - to;
	return 0;
}

/**
 * @brief Fills the IPv6 header, and the Fragment Header, of a translated IPv4
 * packet
 *
 * RFC7915 section 4.1. The payload length leaves out the IPv4 header with
 * its options, which are not translated, and counts the Fragment Header.
 *
 * Every IPv4 field is read before anything is written: the two headers
 * overlap, and coincide when the IPv4 header is 40 bytes long.
 *
 * @param ipv4_header IPv4 header of the packet
 * @param new_ipv6_header IPv6 header written over it
 * @param frag_hdr Fragment Header written after the IPv6 header, or NULL when
 * the packet is not a fragment
 * @param prefix 12-byte prefix of the IPv4-mapped address
 * @param ip6 Counterpart IPv6 address, 16 bytes
 * @param swap_addr The packet comes from the mapping: ip6 is its source
 * and its destination is mapped from the IPv4 one. Otherwise the packet
 * goes to the mapping.
 * @return 0 on success, -1 when the IPv4 total length is shorter than the
 * header
 */
static int
copy_ipv4_to_ipv6_hdr(
	const struct rte_ipv4_hdr *ipv4_header,
	struct rte_ipv6_hdr *new_ipv6_header,
	struct rte_ipv6_fragment_ext *frag_hdr,
	uint8_t *prefix,
	const uint8_t *ip6,
	bool swap_addr
) {
	uint16_t header_len = rte_ipv4_hdr_len(ipv4_header);
	uint16_t total_length = rte_be_to_cpu_16(ipv4_header->total_length);
	uint16_t packet_id = rte_be_to_cpu_16(ipv4_header->packet_id);
	uint16_t frag_data = rte_be_to_cpu_16(ipv4_header->fragment_offset);
	uint8_t type_of_service = ipv4_header->type_of_service;
	uint8_t time_to_live = ipv4_header->time_to_live;
	uint8_t next_proto_id = ipv4_header->next_proto_id;
	uint32_t src_addr = ipv4_header->src_addr;
	uint32_t dst_addr = ipv4_header->dst_addr;

	if (total_length < header_len) {
		LOG_DBG(NAT64,
			"IPv4 total length (%u) is shorter than its header "
			"(%u)\n",
			total_length,
			header_len);
		return -1;
	}

	new_ipv6_header->vtc_flow = rte_cpu_to_be_32(
		(6 << 28) | (type_of_service << RTE_IPV6_HDR_TC_SHIFT)
	);
	new_ipv6_header->payload_len = rte_cpu_to_be_16(
		(uint16_t)(total_length - header_len +
			   (frag_hdr ? RTE_IPV6_FRAG_HDR_SIZE : 0))
	);
	new_ipv6_header->hop_limits = time_to_live;
	new_ipv6_header->proto = next_proto_id;

	if (frag_hdr) {
		// RFC7915 4.1: both offsets count 8-octet units
		uint16_t offset_value = (frag_data & RTE_IPV4_HDR_OFFSET_MASK)
					<< 3;
		uint16_t more_fragments = !!(frag_data & RTE_IPV4_HDR_MF_FLAG);

		LOG_DBG(NAT64,
			"IPv4 fragment: offset=%u, more_fragments=%u, "
			"id=0x%x\n",
			offset_value,
			more_fragments,
			packet_id);

		// Set IPv6 header next protocol to Fragment
		new_ipv6_header->proto = IPPROTO_FRAGMENT;

		// Set fragment header fields
		frag_hdr->next_header = next_proto_id == IPPROTO_ICMP
						? IPPROTO_ICMPV6
						: next_proto_id;
		frag_hdr->reserved = 0;

		// Set fragment offset and M flag using DPDK macros
		//
		// The macro takes the offset in bytes: it clears the three
		// flag bits itself.
		frag_hdr->frag_data = rte_cpu_to_be_16(
			RTE_IPV6_SET_FRAG_DATA(offset_value, more_fragments)
		);

		// Copy IPv4 ID to IPv6 fragment ID and ensure proper byte order
		frag_hdr->id = rte_cpu_to_be_32(packet_id);

		LOG_DBG(NAT64,
			"Created IPv6 fragment header: next_header=%u, "
			"offset=%u, M=%u, id=0x%x\n",
			frag_hdr->next_header,
			offset_value,
			more_fragments,
			packet_id);
	}

	if (swap_addr) {
		SET_IPV4_MAPPED_IPV6(
			&new_ipv6_header->dst_addr.a, prefix, &dst_addr
		);
		rte_memcpy(
			&new_ipv6_header->src_addr, ip6, 16 * sizeof(uint8_t)
		);
	} else {
		// bellow we write in original ip4 header memory add
		SET_IPV4_MAPPED_IPV6(
			&new_ipv6_header->src_addr.a, prefix, &src_addr
		);
		rte_memcpy(
			&new_ipv6_header->dst_addr, ip6, 16 * sizeof(uint8_t)
		);
	}

	return 0;
}

/**
 * @brief MTU to report when a router omits it from a Fragmentation Needed
 * error
 *
 * RFC7915 section 4.2 refers to the plateau values of RFC1191: the greatest
 * one below the total length of the datagram that could not be forwarded,
 * and at least 1280, reported as it is: the twenty bytes the IPv6 header
 * grows by are not added to a plateau, unlike the MTU a router reports.
 * When no plateau qualifies, zero: the minimum IPv6 MTU is the floor the
 * caller applies.
 *
 * @param total_length Total length of the quoted datagram
 * @return MTU in bytes, zero when no plateau qualifies
 */
static uint32_t
nat64_derived_mtu(uint16_t total_length) {
	// Table 7-1 of RFC1191, the values of at least 1280 bytes, largest
	// first
	static const uint32_t plateaus[] = {
		65535, 32000, 17914, 8166, 4352, 2002, 1492
	};

	for (size_t i = 0; i < RTE_DIM(plateaus); i++) {
		if (plateaus[i] < total_length) {
			return plateaus[i];
		}
	}
	return 0;
}

/**
 * @brief Translates ICMPv4 to ICMPv6
 *
 * https://datatracker.ietf.org/doc/html/rfc7915#section-4.2
 *
 * @param ctx Translation context
 * @param packet Pointer to the packet being translated.
 * @param new_ipv6_header Pointer to the new IPv6 header.
 * @param prefix Pointer to the NAT64 IPv6 prefix.
 * @param ip6 Pointer to the translated IPv6 address.
 * @return 0 on successful translation, -1 on failure.
 */
static inline int
icmp_v4_to_v6(
	const struct nat64_ctx *ctx,
	struct packet *packet,
	struct rte_ipv6_hdr *new_ipv6_header,
	uint8_t *prefix,
	uint8_t *ip6
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	// The message header must be inside the packet before it is read
	if (packet->transport_header.offset + sizeof(struct yanet_icmp_hdr) >
	    rte_pktmbuf_data_len(mbuf)) {
		LOG_DBG(NAT64,
			"ICMP message header does not fit the %u bytes "
			"present\n",
			rte_pktmbuf_data_len(mbuf) -
				packet->transport_header.offset);
		nat64_stats_malformed(ctx);
		return -1;
	}

	struct yanet_icmp_hdr *icmp_header = rte_pktmbuf_mtod_offset(
		mbuf, struct yanet_icmp_hdr *, packet->transport_header.offset
	);

	uint8_t type = icmp_header->icmp_type;
	uint8_t code = icmp_header->icmp_code;

	LOG_DBG(NAT64,
		"start translation ICMPv4 type: %d, "
		"code: %d\n",
		type,
		code);

	switch (type) {
	case ICMP_UNREACH:
		/*
		 * ICMPv4 error messages:
		 *
		 * Destination Unreachable (Type 3): Translate the Code as
		 * described below, set the Type to 1, and adjust the ICMP
		 * checksum both to take the type/code change into account and
		 * to include the ICMPv6 pseudo-header.
		 *
		 * Translate the Code as follows:
		 *
		 * Code 0, 1 (Net Unreachable, Host Unreachable): Set the Code
		 * to 0 (No route to destination).
		 *
		 * Code 2 (Protocol Unreachable): Translate to an ICMPv6
		 * Parameter Problem (Type 4, Code 1) and make the Pointer point
		 * to the IPv6 Next Header field.
		 *
		 * Code 3 (Port Unreachable): Set the Code to 4 (Port
		 * unreachable).
		 *
		 * Code 4 (Fragmentation Needed and DF was Set): Translate to an
		 * ICMPv6 Packet Too Big message (Type 2) with Code set to 0.
		 * The MTU field MUST be adjusted for the difference between the
		 * IPv4 and IPv6 header sizes, but MUST NOT be set to a value
		 * smaller than the minimum IPv6 MTU (1280 bytes). That is, it
		 * should be set to
		 *
		 * maximum(1280, minimum((MTU value in the Packet Too Big
		 * Message) + 20, MTU_of_IPv6_nexthop, (MTU_of_IPv4_nexthop) +
		 * 20)).
		 *
		 * Note that if the IPv4 router set the MTU field to zero, i.e.,
		 * the router does not implement [RFC1191], then the translator
		 * MUST use the plateau values specified in [RFC1191] to
		 * determine a likely path MTU and include that path MTU in the
		 * ICMPv6 packet. (Use the greatest plateau value that is less
		 * than the returned Total Length field, but that is larger than
		 * or equal to 1280.)
		 *
		 * See also the requirements in Section 7.
		 *
		 * Code 5 (Source Route Failed): Set the Code to 0 (No route to
		 * destination). Note that this error is unlikely since source
		 * routes are not translated.
		 *
		 * Code 6, 7, 8: Set the Code to 0 (No route to destination).
		 *
		 * Code 9, 10 (Communication with Destination Host
		 * Administratively Prohibited): Set the Code to 1
		 * (Communication with destination administratively prohibited).
		 *
		 * Code 11, 12: Set the Code to 0 (No route to destination).
		 *
		 * Code 13 (Communication Administratively Prohibited): Set the
		 * Code to 1 (Communication with destination administratively
		 * prohibited).
		 *
		 * Code 14 (Host Precedence Violation): Silently drop.
		 *
		 * Code 15 (Precedence cutoff in effect): Set the Code to 1
		 * (Communication with destination administratively prohibited).
		 *
		 * Other Code values: Silently drop.
		 */

		type = ICMP6_DST_UNREACH;

		switch (code) {
		case ICMP_HOST_UNREACH:
		case ICMP_NET_UNREACH:
		case ICMP_SR_FAILED:
		case ICMP_NET_UNKNOWN:
		case ICMP_HOST_UNKNOWN:
		case ICMP_HOST_ISOLATED:
		case ICMP_NET_UNR_TOS:
		case ICMP_HOST_UNR_TOS:
			code = ICMP6_DST_UNREACH_NOROUTE;
			break;

		case ICMP_NET_ANO:
		case ICMP_HOST_ANO:
		case ICMP_PKT_FILTERED:
		case ICMP_PREC_CUTOFF:
			code = ICMP6_DST_UNREACH_ADMIN;
			break;

		case ICMP_PROT_UNREACH:
			type = ICMP6_PARAM_PROB;
			code = ICMP6_PARAMPROB_NEXTHEADER;

			((struct yanet_icmp6_hdr *)icmp_header)
				->yanet_icmp6_pptr = rte_be_to_cpu_32(6);
			break;

		case ICMP_PORT_UNREACH:
			code = ICMP6_DST_UNREACH_NOPORT;
			break;

		case ICMP_FRAG_NEEDED:
			type = ICMP6_PACKET_TOO_BIG;
			code = 0;

			// Get MTU from ICMP header
			uint32_t mtu =
				rte_be_to_cpu_16(icmp_header->yanet_icmp_nextmtu
				);

			// RFC7915 4.2: a router that does not implement
			// RFC1191 leaves the MTU zero
			//
			// A likely path MTU is derived from the total length
			// of the quoted datagram, whose header must be present
			// in full inside the message, as the message declares
			// it: the bytes the segment holds behind the message
			// are not quoted.
			if (mtu == 0) {
				uint16_t quoted_offset =
					packet->transport_header.offset +
					sizeof(struct rte_icmp_hdr);
				uint32_t message_end =
					(uint32_t
					)packet->transport_header.offset +
					rte_be_to_cpu_16(
						new_ipv6_header->payload_len
					);

				if (quoted_offset + sizeof(struct rte_ipv4_hdr
						    ) >
					    rte_pktmbuf_data_len(mbuf) ||
				    quoted_offset + sizeof(struct rte_ipv4_hdr
						    ) >
					    message_end) {
					LOG_DBG(NAT64,
						"Quoted IPv4 header at %u does "
						"not fit the message of %u "
						"bytes\n",
						quoted_offset,
						rte_be_to_cpu_16(
							new_ipv6_header
								->payload_len
						));
					nat64_stats_malformed(ctx);
					return -1;
				}
				const struct rte_ipv4_hdr *quoted_header =
					rte_pktmbuf_mtod_offset(
						mbuf,
						const struct rte_ipv4_hdr *,
						quoted_offset
					);

				mtu = nat64_derived_mtu(rte_be_to_cpu_16(
					quoted_header->total_length
				));
			} else {
				// RFC7915 4.2: the MTU a router reports
				// grows by the twenty bytes the IPv6 header
				// is longer; a plateau value is reported
				// as it is
				mtu += 20;
			}

			// Apply configured MTU limits if set
			if (ctx->mtu_ipv6 > 0) {
				mtu = RTE_MIN(mtu, ctx->mtu_ipv6);
			}
			if (ctx->mtu_ipv4 > 0) {
				mtu =
					RTE_MIN(mtu,
						(uint32_t)ctx->mtu_ipv4 + 20U);
			}
			// RFC7915: MTU must not be less than IPv6 minimum
			// (1280)
			mtu = RTE_MAX(1280U, mtu);

			LOG_DBG(NAT64,
				"MTU translation:\n"
				"  - Original MTU: %u\n"
				"  - Adjusted MTU: %u\n"
				"  - Config IPv6 MTU: %u\n",
				rte_be_to_cpu_16(icmp_header->yanet_icmp_nextmtu
				),
				mtu,
				ctx->mtu_ipv6);

			((struct yanet_icmp6_hdr *)icmp_header)
				->yanet_icmp6_mtu = rte_cpu_to_be_32(mtu);
			break;

		default:
			return -1; // other - drop
			break;
		}

		break;

	case ICMP_ECHO:
		type = ICMP6_ECHO_REQUEST;
		code = 0;
		break;

	case ICMP_ECHOREPLY:
		type = ICMP6_ECHO_REPLY;
		code = 0;
		break;

	case ICMP_TIME_EXCEEDED:
		type = ICMP6_TIME_EXCEEDED;
		break;

	case ICMP_PARAMPROB:
		/*
		 * Translate the Code as follows:
		 *
		 * Code 0 (Pointer indicates the error): Set the Code to 0
		 *     (Erroneous header field encountered) and update the
		 *     pointer as defined in Figure 3. (If the Original IPv4
		 *     Pointer Value is not listed or the Translated IPv6
		 *     Pointer Value is listed as "n/a", silently drop the
		 *     packet.)
		 *
		 * Code 1 (Missing a required option): Silently drop.
		 *
		 * Code 2 (Bad length): Set the Code to 0 (Erroneous header
		 *     field encountered) and update the pointer as defined in
		 *     Figure 3. (If the Original IPv4 Pointer Value is not
		 *     listed or the Translated IPv6 Pointer Value is listed as
		 *     "n/a", silently drop the packet.)
		 *
		 * Other Code values: Silently drop.
		 */
		if (code != 0 && code != 2) {
			return -1; // drop for all other code values
		}
		type = ICMP6_PARAM_PROB;
		code = ICMP6_PARAMPROB_HEADER;

		/*
		 // clang-format off
		 * +--------------------------------+--------------------------------+
		 * |   Original IPv4 Pointer Value  | Translated IPv6 Pointer
		 Value  |
		 * +--------------------------------+--------------------------------+
		 * |  0  | Version/IHL              |  0  | Version/Traffic
		 Class    |
		 * |  1  | Type Of Service          |  1  | Traffic Class/Flow
		 Label |
		 * | 2,3 | Total Length             |  4  | Payload Length |
		 * | 4,5 | Identification           | n/a | |
		 * |  6  | Flags/Fragment Offset    | n/a | |
		 * |  7  | Fragment Offset          | n/a | |
		 * |  8  | Time to Live             |  7  | Hop Limit |
		 * |  9  | Protocol                 |  6  | Next Header |
		 * |10,11| Header Checksum          | n/a | |
		 * |12-15| Source Address           |  8  | Source Address |
		 * |16-19| Destination Address      | 24  | Destination Address
		 |
		 * +--------------------------------+--------------------------------+
		 // clang-format on
		 * Figure 3: Pointer Value for Translating from IPv4 to IPv6
		 */

		uint8_t ptr = icmp_header->yanet_icmp_pptr;
		switch (ptr) {
		case 0:
		case 1:
			// clang-format off
			// |  0  | Version/IHL              |  0  | Version/Traffic Class    |
			// |  1  | Type Of Service          |  1  | Traffic Class/Flow Label |
			// clang-format on
			break;
		case 2:
		case 3:
			// clang-format off
			// | 2,3 | Total Length             |  4  | Payload Length           |
			// clang-format on
			ptr = 4;
			break;
		case 8:
			// clang-format off
			// |  8  | Time to Live             |  7  | Hop Limit                |
			// clang-format on
			ptr = 7;
			break;
		case 9:
			// clang-format off
			// |  9  | Protocol                 |  6  | Next Header              |
			// clang-format on
			ptr = 6;
			break;
		case 12:
		case 13:
		case 14:
		case 15:
			// clang-format off
			// |12-15| Source Address           |  8  | Source Address           |
			// clang-format on
			ptr = 8;
			break;
		case 16:
		case 17:
		case 18:
		case 19:
			// clang-format off
			// |16-19| Destination Address      | 24  | Destination Address      |
			// clang-format on
			ptr = 24;
			break;

		default:
			// drop for all other pointer values as they are not
			// listed in Figure 3
			return -1;
			break;
		}

		((struct yanet_icmp6_hdr *)icmp_header)->yanet_icmp6_pptr =
			rte_be_to_cpu_32(ptr);
		break;

	default:
		LOG_DBG(NAT64,
			"not translatable ICMPv4 type: %d, code: %d \n",
			type,
			code);
		return -1;
		break;
	}

	LOG_DBG(NAT64, "translated ICMP type: %d, code: %d \n", type, code);

	icmp_header->icmp_type = type;
	icmp_header->icmp_code = code;

	// translate rest if error type
	if (type < 128) {
		uint16_t embedded_offset = packet->transport_header.offset +
					   sizeof(struct rte_icmp_hdr);

		// The error message is rewritten in place within the first
		// segment
		//
		// A message that ends within the first segment is translated
		// whatever follows in later segments; one that reaches into a
		// later segment cannot be rewritten where it lies.
		uint16_t payload_len =
			rte_be_to_cpu_16(new_ipv6_header->payload_len);
		if (packet->transport_header.offset + payload_len >
		    rte_pktmbuf_data_len(mbuf)) {
			LOG_DBG(NAT64,
				"ICMP error message of %u bytes reaches beyond "
				"the %u bytes present in its first segment\n",
				payload_len,
				rte_pktmbuf_data_len(mbuf) -
					packet->transport_header.offset);
			nat64_stats_malformed(ctx);
			return -1;
		}

		// The message is read no further than it declares.

		// Whatever the segment holds behind it, the padding of a short
		// frame or bytes a sender appended, takes no part in the
		// translation.
		uint16_t quoted_end =
			packet->transport_header.offset + payload_len;

		// The quoted IPv4 header is read whole; a quote that ends
		// inside it would be completed from bytes beyond the message
		if (embedded_offset + sizeof(struct rte_ipv4_hdr) >
		    quoted_end) {
			LOG_DBG(NAT64,
				"Quoted IPv4 header at %u is cut inside "
				"the quotation ending at %u\n",
				embedded_offset,
				quoted_end);
			nat64_stats_malformed(ctx);
			return -1;
		}

		struct rte_ipv4_hdr *ipv4_payload_header =
			rte_pktmbuf_mtod_offset(
				mbuf, struct rte_ipv4_hdr *, embedded_offset
			);
		uint16_t quoted_hdr_len = rte_ipv4_hdr_len(ipv4_payload_header);

		// The options of the quoted header are dropped, but the header
		// is read whole
		if (embedded_offset + quoted_hdr_len > quoted_end) {
			LOG_DBG(NAT64,
				"Quoted IPv4 header of %u bytes at %u is "
				"cut inside the quotation ending at %u\n",
				quoted_hdr_len,
				embedded_offset,
				quoted_end);
			nat64_stats_malformed(ctx);
			return -1;
		}

		// RFC7915 4.1: the more-fragments flag or a nonzero offset make
		// a fragment
		//
		// A fragment other than the first carries payload where the
		// transport header would be, so its header is not translated.
		uint16_t frag_data =
			rte_be_to_cpu_16(ipv4_payload_header->fragment_offset);
		bool is_fragmented =
			(frag_data & (RTE_IPV4_HDR_MF_FLAG |
				      RTE_IPV4_HDR_OFFSET_MASK)) != 0;
		bool skip_translate =
			(frag_data & RTE_IPV4_HDR_OFFSET_MASK) != 0;
		uint16_t new_hdr_len =
			sizeof(struct rte_ipv6_hdr) +
			(is_fragmented ? RTE_IPV6_FRAG_HDR_SIZE : 0);

		// RFC7915 4.1: the options are not translated, so the quotation
		// grows or shrinks by the difference between the two headers
		int32_t delta = (int32_t)new_hdr_len - quoted_hdr_len;
		// Bytes present after the quoted header
		uint16_t after_header = rte_pktmbuf_data_len(mbuf) -
					embedded_offset - quoted_hdr_len;

		uint32_t new_payload_len = payload_len + delta;

		// The error is cut to the MTU of the IPv6 side so that it is
		// not dropped there; the cut comes off the quotation
		//
		// The MTU limit is compared with the whole frame, link header
		// included. An unset limit, zero, leaves the error whole.
		int32_t mtu_overflow = 0;
		if (ctx->mtu_ipv6 > 0) {
			mtu_overflow =
				(int32_t)ctx->mtu_ipv6 -
				((int32_t)packet->transport_header.offset +
				 (int32_t)new_payload_len);
		}
		// Bytes the cut removes from the quotation
		uint32_t cut = mtu_overflow < 0 ? (uint32_t)-mtu_overflow : 0;
		new_payload_len -= cut;

		// The quotation must keep room for its translated header, and
		// the cut cannot take more bytes than are present
		if (new_payload_len <
			    sizeof(struct rte_icmp_hdr) + new_hdr_len ||
		    cut > after_header) {
			LOG_DBG(NAT64,
				"ICMPv6 message of %u bytes cannot hold its "
				"quoted header, or the MTU cut of %u bytes "
				"exceeds the %u quoted bytes present\n",
				new_payload_len,
				cut,
				(unsigned int)after_header);
			nat64_stats_malformed(ctx);
			return -1;
		}
		// adjust payload length
		new_ipv6_header->payload_len =
			rte_cpu_to_be_16(new_payload_len);

		// Bytes the packet grows or shrinks by
		int32_t buff_delta = delta - (int32_t)cut;

		// Room for growth is taken behind the first segment before the
		// quotation moves into it
		if (buff_delta > 0) {
			if ((uint32_t)buff_delta > rte_pktmbuf_tailroom(mbuf)) {
				LOG_DBG(NAT64,
					"No room to grow a quotation by %d "
					"bytes\n",
					buff_delta);
				nat64_stats_malformed(ctx);
				return -1;
			}
			mbuf->data_len =
				(uint16_t)(mbuf->data_len + buff_delta);
			mbuf->pkt_len += buff_delta;
		}

		// The quoted header gives way to the translated one: what
		// follows it moves by the difference between the two lengths,
		// less what the cut takes off its end
		//
		// Only bytes present in the first segment are moved, so nothing
		// is read past the packet; the move ends where the packet ends
		// once it has shrunk, so nothing is written past it either.
		memmove(rte_pktmbuf_mtod_offset(
				mbuf, void *, embedded_offset + new_hdr_len
			),
			rte_pktmbuf_mtod_offset(
				mbuf, void *, embedded_offset + quoted_hdr_len
			),
			(uint16_t)(after_header - cut));

		// The shrink is taken behind the first segment, once the
		// quotation no longer lies in the bytes removed
		if (buff_delta < 0) {
			mbuf->data_len =
				(uint16_t)(mbuf->data_len + buff_delta);
			mbuf->pkt_len += buff_delta;
		}
		packet_refresh_data_len(packet);
		// The quotation now ends where the translated message declares
		quoted_end = packet->transport_header.offset + new_payload_len;
		// A quote is translated like the packet it comes from
		// (RFC7915 4.3), checksum included
		//
		// It holds part of a datagram, and the checksum in its
		// transport header stands for the whole of it: carried over
		// to the IPv6 pseudo-header, never summed over the quoted
		// bytes. The words of the sender's pseudo-header are read
		// before the quoted header gives way.
		uint32_t quoted_old_words =
			nat64_v4_pseudo_words(ipv4_payload_header);
		// The length of the quoted message as its sender declared it,
		// read off the quoted header while it still stands: an ICMPv6
		// pseudo-header counts the length of its message.
		uint16_t quoted_message_len =
			rte_be_to_cpu_16(ipv4_payload_header->total_length) -
			quoted_hdr_len;

		// The translated header is written over the quoted one
		struct rte_ipv6_hdr *new_ipv6_payload_header =
			(struct rte_ipv6_hdr *)ipv4_payload_header;
		struct rte_ipv6_fragment_ext *frag_hdr =
			is_fragmented
				? rte_pktmbuf_mtod_offset(
					  mbuf,
					  struct rte_ipv6_fragment_ext *,
					  embedded_offset +
						  sizeof(struct rte_ipv6_hdr)
				  )
				: NULL;
		if (copy_ipv4_to_ipv6_hdr(
			    ipv4_payload_header,
			    new_ipv6_payload_header,
			    frag_hdr,
			    prefix,
			    ip6,
			    true
		    )) {
			RTE_LOG(ERR,
				NAT64,
				"Failed to copy icmp payload ipv4 to ipv6 "
				"header\n");
			return -1;
		}
		if (!skip_translate) {
			// no frag or first fragment
			uint16_t payload_offset =
				packet->transport_header.offset +
				sizeof(struct rte_icmp_hdr) +
				sizeof(struct rte_ipv6_hdr) +
				(is_fragmented ? RTE_IPV6_FRAG_HDR_SIZE : 0);

			// RFC8200 8.1: behind a Fragment Header the transport
			// header is the one it names
			uint8_t quoted_proto = new_ipv6_payload_header->proto;
			if (frag_hdr) {
				quoted_proto = frag_hdr->next_header;
			}
			// An echo of ICMPv4 becomes one of ICMPv6, which is the
			// Next Header its new pseudo-header names
			uint8_t quoted_pseudo_proto =
				quoted_proto == IPPROTO_ICMP ? IPPROTO_ICMPV6
							     : quoted_proto;
			uint32_t quoted_new_words = nat64_v6_pseudo_words(
				new_ipv6_payload_header, quoted_pseudo_proto
			);
			switch (quoted_proto) {
			case IPPROTO_ICMP:
				if (payload_offset +
					    sizeof(struct rte_icmp_hdr) >
				    quoted_end) {
					LOG_DBG(NAT64,
						"Embedded ICMP header at %u is "
						"cut "
						"inside the quotation ending "
						"at %u\n",
						payload_offset,
						quoted_end);
					nat64_stats_malformed(ctx);
					return -1;
				}

				new_ipv6_payload_header->proto = IPPROTO_ICMPV6;

				struct rte_icmp_hdr *icmp_header_payload =
					rte_pktmbuf_mtod_offset(
						mbuf,
						struct rte_icmp_hdr *,
						payload_offset
					);
				// The sender's checksum and the type word are
				// read first: the checksum is carried over,
				// onto the IPv6 pseudo-header and across the
				// change of type.
				// The words join sums taken over the bytes as
				// they lie, as the checksum does: none is
				// turned to the host order.
				rte_be16_t quoted_cksum =
					icmp_header_payload->icmp_cksum;
				uint16_t quoted_type_word =
					*(const rte_be16_t *)
						icmp_header_payload;
				if (icmp_header_payload->icmp_type ==
				    ICMP_ECHO) {
					icmp_header_payload->icmp_type =
						ICMP6_ECHO_REQUEST;
				} else if (icmp_header_payload->icmp_type ==
					   ICMP_ECHOREPLY) {
					icmp_header_payload->icmp_type =
						ICMP6_ECHO_REPLY;
				} else {
					RTE_LOG(ERR,
						NAT64,
						"Unknown icmp type %d in icmp "
						"payload\n",
						icmp_header_payload->icmp_type);
					return -1;
				}

				// Carry the ICMP checksum over
				//
				// Onto the IPv6 pseudo-header and across the
				// change of type. ICMPv4 has no pseudo-header
				// to drop, and the ICMPv6 one counts the length
				// of its message where the pseudo-header of UDP
				// or TCP holds a length that stays and cancels
				// out.
				icmp_header_payload
					->icmp_cksum = nat64_carry_pseudo_cksum(
					quoted_cksum,
					quoted_type_word,
					quoted_new_words +
						rte_cpu_to_be_16(
							quoted_message_len
						) +
						*(const rte_be16_t *)
							icmp_header_payload
				);
				break;

			case IPPROTO_UDP: {
				if (payload_offset +
					    sizeof(struct rte_udp_hdr) >
				    quoted_end) {
					LOG_DBG(NAT64,
						"Embedded UDP header at %u is "
						"cut "
						"inside the quotation ending "
						"at %u\n",
						payload_offset,
						quoted_end);
					nat64_stats_malformed(ctx);
					return -1;
				}

				struct rte_udp_hdr *udp_header =
					rte_pktmbuf_mtod_offset(
						mbuf,
						struct rte_udp_hdr *,
						payload_offset
					);

				if (!udp_header) {
					RTE_LOG(ERR,
						NAT64,
						"Failed to get UDP header from "
						"mbuf\n");
					return -1;
				}

				// The sender's checksum is carried over to the
				// IPv6 pseudo-header: it covers the whole
				// datagram, which a quote never holds whole.
				// One left empty by the sender stays empty.
				if (udp_header->dgram_cksum != 0) {
					udp_header->dgram_cksum =
						nat64_carry_pseudo_cksum(
							udp_header->dgram_cksum,
							quoted_old_words,
							quoted_new_words
						);
					// RFC768: a computed zero is
					// transmitted as all ones
					if (udp_header->dgram_cksum == 0) {
						udp_header->dgram_cksum =
							0xffff;
					}
				}
				break;
			}
			case IPPROTO_TCP: {
				if (payload_offset +
					    NAT64_QUOTED_TRANSPORT_MIN >
				    quoted_end) {
					LOG_DBG(NAT64,
						"Quoted TCP header at %u holds "
						"less "
						"than %u bytes inside a "
						"quotation "
						"ending at %u\n",
						payload_offset,
						NAT64_QUOTED_TRANSPORT_MIN,
						quoted_end);
					nat64_stats_malformed(ctx);
					return -1;
				}

				struct rte_tcp_hdr *tcp_header =
					rte_pktmbuf_mtod_offset(
						mbuf,
						struct rte_tcp_hdr *,
						payload_offset
					);

				if (!tcp_header) {
					RTE_LOG(ERR,
						NAT64,
						"Failed to get TCP header from "
						"mbuf\n");
					return -1;
				}

				// RFC7915 4.3: a quote may end inside the
				// header
				//
				// The partial header is carried over as quoted.
				// Its checksum covers the whole segment, which
				// the quote never holds whole: the checksum is
				// carried over once the quote holds both its
				// bytes, and left alone when it ends inside
				// them.
				if (payload_offset +
					    NAT64_QUOTED_TCP_CKSUM_END >
				    quoted_end) {
					break;
				}

				// The sender's checksum is carried over to the
				// IPv6 pseudo-header
				tcp_header->cksum = nat64_carry_pseudo_cksum(
					tcp_header->cksum,
					quoted_old_words,
					quoted_new_words
				);
				break;
			}

			default:
				RTE_LOG(ERR,
					NAT64,
					"Unknown protocol %d in icmp payload\n",
					new_ipv6_payload_header->proto);
				break;
			}
		}
	}

	icmp_header->icmp_cksum = 0;

	// Get the ICMPv6 message length from IPv6 header
	uint16_t icmp6_len = rte_be_to_cpu_16(new_ipv6_header->payload_len);

	// Validate ICMPv6 length doesn't exceed available data
	if (packet->transport_header.offset > rte_pktmbuf_data_len(mbuf)) {
		LOG_DBG(NAT64,
			"Transport offset (%u) exceeds mbuf "
			"data_len (%u)\n",
			packet->transport_header.offset,
			rte_pktmbuf_data_len(mbuf));
		nat64_stats_malformed(ctx);
		return -1;
	}
	uint16_t available_len =
		rte_pktmbuf_data_len(mbuf) - packet->transport_header.offset;

	if (icmp6_len > available_len) {
		LOG_DBG(NAT64,
			"ICMPv6 length (%u) exceeds available data (%u)\n",
			icmp6_len,
			available_len);
		return -1;
	}

	// Ensure minimum ICMPv6 header length
	if (icmp6_len < sizeof(struct yanet_icmp6_hdr)) {
		RTE_LOG(ERR,
			NAT64,
			"ICMPv6 message too short: %u bytes (min %zu)\n",
			icmp6_len,
			sizeof(struct yanet_icmp6_hdr));
		return -1;
	}

	uint32_t sum = rte_ipv6_phdr_cksum(new_ipv6_header, 0);
	sum = __rte_raw_cksum(icmp_header, icmp6_len, sum);

	icmp_header->icmp_cksum = ~__rte_raw_cksum_reduce(sum);

	return 0;
}

int
nat64_translate_v6_to_v4(
	const struct nat64_ctx *ctx, struct packet *packet, uint32_t src_ip4
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (!mbuf) {
		RTE_LOG(ERR, NAT64, "Failed to get mbuf from packet\n");
		return -1;
	}

	struct rte_ipv6_hdr *ipv6_header = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);
	if (!ipv6_header) {
		RTE_LOG(ERR, NAT64, "Failed to get IPv6 header from mbuf\n");
		return -1;
	}

	// Process IPv6 extension headers and check for fragmentation
	uint8_t is_fragmented = 0;
	uint8_t next_header = ipv6_header->proto;
	uint16_t frag_offset = 0;
	uint16_t frag_flags = 0;
	uint32_t frag_id = 0;
	uint16_t ext_hdrs_len = 0;
	LOG_DBG(NAT64, "Processing IPv6 extension headers\n");
	// Process extension headers using helper function
	int ret = process_ipv6_extension_headers(
		ctx,
		packet,
		&next_header,
		&is_fragmented,
		&frag_offset,
		&frag_flags,
		&frag_id,
		&ext_hdrs_len
	);
	if (ret) {
		return ret;
	}

	// From here on the extension headers are no longer than the declared
	// payload, so subtracting their length from it never wraps.
	uint16_t payload_length = rte_be_to_cpu_16(ipv6_header->payload_len);

	// If packet is fragmented, validate fragment parameters
	if (is_fragmented) {
		uint16_t total_len = rte_be_to_cpu_16(ipv6_header->payload_len);
		uint16_t frag_size = total_len - ext_hdrs_len;
		uint16_t frag_offset_bytes = frag_offset * 8;

		if (validate_fragment_params(
			    frag_offset_bytes,
			    frag_size,
			    total_len,
			    frag_flags,
			    next_header == IPPROTO_ICMPV6,
			    FRAGMENT_TOTAL_LEN_SKIP
		    ) != 0) {
			return -1;
		}
	}

	// Update transport header offset to account for all extension headers
	packet->transport_header.offset = packet->network_header.offset +
					  sizeof(struct rte_ipv6_hdr) +
					  ext_hdrs_len;

	LOG_DBG(NAT64,
		"Finished processing IPv6 extension headers: next_header=%u, "
		"is_fragmented=%u, ext_hdrs_len=%u\n",
		next_header,
		is_fragmented,
		ext_hdrs_len);

	// Calculate size difference between headers
	uint16_t delta = packet->transport_header.offset -
			 packet->network_header.offset -
			 sizeof(struct rte_ipv4_hdr);

	LOG_DBG(NAT64,
		"MTU handling:\n"
		"  - Transport offset: %u\n"
		"  - Network offset: %u\n"
		"  - Header delta: %d\n"
		"  - IPv4 MTU: %u\n",
		packet->transport_header.offset,
		packet->network_header.offset,
		delta,
		(unsigned int)ctx->mtu_ipv4);

	struct rte_ipv4_hdr *new_ipv4_header = rte_pktmbuf_mtod_offset(
		mbuf,
		struct rte_ipv4_hdr *,
		packet->network_header.offset + delta
	);

	if (!new_ipv4_header) {
		RTE_LOG(ERR, NAT64, "Failed to get new IPv4 header from mbuf\n"
		);
		return -1;
	}

	uint16_t translated_payload_length = payload_length - ext_hdrs_len;
	uint32_t dst_addr = 0;
	rte_memcpy(&dst_addr, &ipv6_header->dst_addr.a[12], sizeof(dst_addr));

	// The transport checksum of a first fragment is carried over
	//
	// It covers the whole datagram, which the translator does not hold.
	// The words of the sender's pseudo-header are read before the IPv6
	// header gives way.
	uint32_t old_words =
		(is_fragmented && frag_offset == 0)
			? nat64_v6_pseudo_words(ipv6_header, next_header)
			: 0;

	new_ipv4_header->version_ihl = RTE_IPV4_VHL_DEF;
	new_ipv4_header->type_of_service =
		(rte_be_to_cpu_32(ipv6_header->vtc_flow) >> 20) & 0xFF;
	new_ipv4_header->total_length = rte_cpu_to_be_16(
		translated_payload_length + sizeof(struct rte_ipv4_hdr)
	);

	// RFC7915 5.1 and 5.1.1: a fragment keeps the identification and
	// the flags of its Fragment Header, Don't Fragment left clear for
	// the IPv4 routers to fragment it further
	//
	// An unfragmented packet takes its identification from the counter
	// the module provides and the Don't Fragment flag from its size.
	if (is_fragmented) {
		new_ipv4_header->packet_id =
			rte_cpu_to_be_16((uint16_t)frag_id);
		new_ipv4_header->fragment_offset = rte_cpu_to_be_16(
			frag_offset | (frag_flags ? RTE_IPV4_HDR_MF_FLAG : 0)
		);
	} else {
		new_ipv4_header->packet_id =
			rte_cpu_to_be_16(nat64_next_identification(ctx));
		new_ipv4_header->fragment_offset = nat64_unfragmented_flags(
			translated_payload_length + sizeof(struct rte_ipv4_hdr)
		);
	}
	new_ipv4_header->time_to_live = ipv6_header->hop_limits;
	new_ipv4_header->next_proto_id = next_header;
	new_ipv4_header->hdr_checksum = 0;

	new_ipv4_header->src_addr = src_ip4;
	new_ipv4_header->dst_addr = dst_addr;

	bool has_transport_header = !is_fragmented || frag_offset == 0;

	// handle ICMP, TCP, UDP
	if (has_transport_header && next_header == IPPROTO_ICMPV6) {
		// The ICMPv6 header is rewritten in place: it must lie in the
		// first segment
		if (packet->transport_header.offset +
			    sizeof(struct yanet_icmp6_hdr) >
		    rte_pktmbuf_data_len(mbuf)) {
			LOG_DBG(NAT64,
				"ICMPv6 header does not fit the first mbuf "
				"segment\n");
			nat64_stats_malformed(ctx);
			return -1;
		}
		new_ipv4_header->next_proto_id = IPPROTO_ICMP;

		int result = icmp_v6_to_v4(
			ctx,
			packet,
			new_ipv4_header,
			(uint8_t *)&new_ipv4_header->src_addr
		);
		if (result) {
			LOG_DBG(NAT64,
				"ICMP translation failed, dropping packet\n");
			return -1;
		}
		// The translation of the quote shortens the error, by the
		// extension headers of the quote among others, and the Don't
		// Fragment flag follows the size the error comes out with.
		new_ipv4_header->fragment_offset = nat64_unfragmented_flags(
			rte_be_to_cpu_16(new_ipv4_header->total_length)
		);
	} else if (has_transport_header && next_header == IPPROTO_UDP) {
		// The transport header is rewritten in place: it must lie in
		// the first segment
		if (packet->transport_header.offset +
			    sizeof(struct rte_udp_hdr) >
		    rte_pktmbuf_data_len(mbuf)) {
			LOG_DBG(NAT64,
				"UDP header does not fit the first mbuf "
				"segment\n");
			nat64_stats_malformed(ctx);
			return -1;
		}
		struct rte_udp_hdr *udp_hdr = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_udp_hdr *,
			packet->transport_header.offset
		);

		if (is_fragmented && udp_hdr->dgram_cksum != 0) {
			// The checksum behind a Fragment Header covers the
			// whole datagram, which the translator does not
			// hold; it is carried over from the sender
			udp_hdr->dgram_cksum = nat64_carry_pseudo_cksum(
				udp_hdr->dgram_cksum,
				old_words,
				nat64_v4_pseudo_words(new_ipv4_header)
			);
			// RFC768: a computed zero is transmitted as all ones
			if (udp_hdr->dgram_cksum == 0) {
				udp_hdr->dgram_cksum = 0xffff;
			}
		} else {
			// A first fragment without a UDP checksum is dropped
			//
			// RFC7915 4.5 has it of a first fragment arriving over
			// IPv4: a stateless translator cannot compute the UDP
			// checksum of a datagram it does not hold, and drops
			// the fragment that carries none. The same holds of one
			// arriving over IPv6.
			if (is_fragmented && frag_flags) {
				LOG_DBG(NAT64,
					"First fragment of a UDP datagram "
					"without checksum\n");
				nat64_stats_malformed(ctx);
				return -1;
			}
			// Recalculate UDP checksum for IPv4
			udp_hdr->dgram_cksum = 0;
			udp_hdr->dgram_cksum = rte_ipv4_udptcp_cksum_mbuf(
				mbuf,
				new_ipv4_header,
				packet->transport_header.offset
			);
		}
		LOG_DBG(NAT64,
			"UDP checksum calculated: 0x%04X\n",
			rte_be_to_cpu_16(udp_hdr->dgram_cksum));

	} else if (has_transport_header && next_header == IPPROTO_TCP) {
		// The transport header is rewritten in place: it must lie in
		// the first segment
		if (packet->transport_header.offset +
			    sizeof(struct rte_tcp_hdr) >
		    rte_pktmbuf_data_len(mbuf)) {
			LOG_DBG(NAT64,
				"TCP header does not fit the first mbuf "
				"segment\n");
			nat64_stats_malformed(ctx);
			return -1;
		}
		struct rte_tcp_hdr *tcp_hdr = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_tcp_hdr *,
			packet->transport_header.offset
		);

		if (is_fragmented) {
			// The checksum behind a Fragment Header covers the
			// whole datagram, which the translator does not
			// hold; it is carried over from the sender
			tcp_hdr->cksum = nat64_carry_pseudo_cksum(
				tcp_hdr->cksum,
				old_words,
				nat64_v4_pseudo_words(new_ipv4_header)
			);
		} else {
			// Recalculate TCP checksum for IPv4
			tcp_hdr->cksum = 0;
			tcp_hdr->cksum = rte_ipv4_udptcp_cksum_mbuf(
				mbuf,
				new_ipv4_header,
				packet->transport_header.offset
			);
		}
	}
	// copy l2 header
	rte_memcpy(
		rte_pktmbuf_mtod_offset(mbuf, char *, delta),
		rte_pktmbuf_mtod(mbuf, char *),
		packet->network_header.offset
	);

	// Calculate IPv4 header checksum
	new_ipv4_header->hdr_checksum = rte_ipv4_cksum(new_ipv4_header);

	// reduce packet
	if (rte_pktmbuf_adj(mbuf, delta) == NULL) {
		RTE_LOG(ERR, NAT64, "adjust mbuf failed. Delta: %d\n", delta);
		return -1;
	}
	packet_refresh_data_len(packet);

	// adjust new transport header offset
	packet->transport_header.offset =
		packet->network_header.offset + sizeof(struct rte_ipv4_hdr);

	// set ipv4 header type
	uint16_t *next_header_type = rte_pktmbuf_mtod_offset(
		mbuf, uint16_t *, packet->network_header.offset - 2
	);
	if (!next_header_type) {
		RTE_LOG(ERR, NAT64, "Failed to get next header type from mbuf\n"
		);
		return -1;
	}

	*next_header_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	packet->network_header.type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	nat64_retype_transport(packet, new_ipv4_header->next_proto_id);

	return 0;
}

int
nat64_translate_v4_to_v6(
	const struct nat64_ctx *ctx,
	struct packet *packet,
	uint8_t *prefix,
	uint8_t *ip6
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (!mbuf) {
		RTE_LOG(ERR, NAT64, "Failed to get mbuf from packet\n");
		return -1;
	}

	struct rte_ipv4_hdr *ipv4_header = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, packet->network_header.offset
	);
	if (!ipv4_header) {
		RTE_LOG(ERR, NAT64, "Failed to get IPv4 header from mbuf\n");
		return -1;
	}

	// Check for IPv4 options and handle them according to RFC7915
	uint8_t ihl = (ipv4_header->version_ihl & RTE_IPV4_HDR_IHL_MASK);
	if (ihl > RTE_IPV4_MIN_IHL) {
		uint8_t *options = (uint8_t *)(ipv4_header + 1);
		uint8_t options_len =
			(ihl - RTE_IPV4_MIN_IHL) * RTE_IPV4_IHL_MULTIPLIER;
		uint8_t *options_end = options + options_len;

		LOG_DBG(NAT64,
			"Processing IPv4 options: IHL=%u, options_len=%u\n",
			ihl,
			options_len);

		// Parse options
		while (options < options_end) {
			uint8_t option_type = *options;

			// End of options list
			if (option_type == RTE_IPV4_HDR_OPT_EOL) {
				LOG_DBG(NAT64, "End of IPv4 options list\n");
				break;
			}

			// RFC7915 4.1: a source route option is not translated
			//
			// The packet is dropped as it is. The error message the
			// RFC recommends returning to the sender is not
			// generated.
			if ((option_type == IPOPT_LSRR) ||
			    (option_type == IPOPT_SSRR)) {
				LOG_DBG(NAT64,
					"Dropping packet with source route "
					"option 0x%x\n",
					option_type);
				return -1;
			}

			// Skip to next option
			if (option_type == RTE_IPV4_HDR_OPT_NOP) {
				options++;
				LOG_DBG(NAT64, "Skipping NOP option\n");
			} else {
				if (options + 1 >= options_end) {
					LOG_DBG(NAT64,
						"Malformed IPv4 options: "
						"option extends beyond options "
						"end\n");
					return -1;
				}
				uint8_t option_len = options[1];
				if (option_len < 2 ||
				    options + option_len > options_end) {
					LOG_DBG(NAT64,
						"Invalid IPv4 option length: "
						"%u\n",
						option_len);
					return -1;
				}
				LOG_DBG(NAT64,
					"Skipping option type 0x%x, length "
					"%u\n",
					option_type,
					option_len);
				options += option_len;
			}
		}
	}

	// ipv4 header may be min 20 max 60 bytes
	int16_t delta =
		sizeof(struct rte_ipv6_hdr) - (packet->transport_header.offset -
					       packet->network_header.offset);

	// Extract fragment information
	uint16_t frag_data = rte_be_to_cpu_16(ipv4_header->fragment_offset);
	uint16_t frag_offset = (frag_data & RTE_IPV4_HDR_OFFSET_MASK) << 3;
	bool more_fragments = !!(frag_data & RTE_IPV4_HDR_MF_FLAG);
	bool is_fragmented = (frag_data & (RTE_IPV4_HDR_MF_FLAG |
					   RTE_IPV4_HDR_OFFSET_MASK)) != 0;

	if (is_fragmented) {
		// Calculate fragment size
		uint16_t total_len =
			rte_be_to_cpu_16(ipv4_header->total_length);
		uint16_t header_len =
			(ipv4_header->version_ihl & RTE_IPV4_HDR_IHL_MASK) * 4;
		uint16_t frag_size = total_len - header_len;

		// Validate fragment parameters
		//
		// The offset locates the fragment in its original datagram,
		// not in this packet, so it is not checked against the packet
		// length.
		if (validate_fragment_params(
			    frag_offset,
			    frag_size,
			    total_len,
			    more_fragments,
			    ipv4_header->next_proto_id == IPPROTO_ICMP,
			    FRAGMENT_TOTAL_LEN_SKIP
		    ) != 0) {
			return -1;
		}
		// Add space for fragment extension header
		delta += RTE_IPV6_FRAG_HDR_SIZE;
	}

	// RFC7915 4.1: IPv4 options are not translated
	//
	// The IPv6 header takes their place. When it is shorter than the
	// IPv4 header, the payload moves toward the link header; otherwise
	// the link header moves away to make room.
	if (delta >= 0) {
		if (!packet_headroom_prepend(mbuf, delta)) {
			RTE_LOG(ERR, NAT64, "Failed to resize mbuf\n");
			return -1;
		}
		packet_refresh_data_len(packet);
		rte_memcpy(
			rte_pktmbuf_mtod(mbuf, char *),
			rte_pktmbuf_mtod_offset(mbuf, char *, delta),
			packet->network_header.offset
		);
	} else {
		if (nat64_shrink_head(
			    mbuf,
			    packet->transport_header.offset,
			    (uint16_t)(packet->network_header.offset +
				       sizeof(struct rte_ipv6_hdr) +
				       (is_fragmented ? RTE_IPV6_FRAG_HDR_SIZE
						      : 0))
		    )) {
			LOG_DBG(NAT64,
				"IPv4 header with options does not fit the "
				"first mbuf segment\n");
			nat64_stats_malformed(ctx);
			return -1;
		}
		packet_refresh_data_len(packet);
	}

	struct rte_ipv6_hdr *new_ipv6_header = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);

	if (!new_ipv6_header) {
		RTE_LOG(ERR, NAT64, "Failed to get new IPv6 header from mbuf\n"
		);
		return -1;
	}

	// The transport checksum of a first fragment is carried over
	//
	// It covers the whole datagram, which the translator does not hold.
	// The words of the sender's pseudo-header are read before the IPv4
	// header gives way.
	uint32_t old_words = (is_fragmented && frag_offset == 0)
				     ? nat64_v4_pseudo_words(ipv4_header)
				     : 0;
	struct rte_ipv6_fragment_ext *frag_hdr =
		is_fragmented ? rte_pktmbuf_mtod_offset(
					mbuf,
					struct rte_ipv6_fragment_ext *,
					packet->network_header.offset +
						sizeof(struct rte_ipv6_hdr)
				)
			      : NULL;

	if (copy_ipv4_to_ipv6_hdr(
		    ipv4_header, new_ipv6_header, frag_hdr, prefix, ip6, false
	    )) {
		RTE_LOG(ERR,
			NAT64,
			"Failed to copy IPv4 header to IPv6 header\n");
		nat64_stats_malformed(ctx);
		return -1;
	}

	packet->transport_header.offset += delta;

	// RFC8200 8.1: behind a Fragment Header the transport header is the
	// one it names
	uint8_t transport_proto =
		frag_hdr ? frag_hdr->next_header : new_ipv6_header->proto;
	uint16_t l4_offset = packet->transport_header.offset;

	// RFC7915 4.1: only the first fragment of a datagram carries the
	// transport header; the others carry payload where it would be
	if (!is_fragmented || frag_offset == 0) {
		if (transport_proto == IPPROTO_ICMP) {
			new_ipv6_header->proto = IPPROTO_ICMPV6;
			int result = icmp_v4_to_v6(
				ctx, packet, new_ipv6_header, prefix, ip6
			);
			if (result) {
				LOG_DBG(NAT64,
					"ICMP translation failed, dropping "
					"packet\n");
				return -1;
			}
		} else if (transport_proto == IPPROTO_UDP) {
			// The transport header is rewritten in place: it must
			// lie in the first segment
			if (l4_offset + sizeof(struct rte_udp_hdr) >
			    rte_pktmbuf_data_len(mbuf)) {
				LOG_DBG(NAT64,
					"UDP header does not fit the first "
					"mbuf "
					"segment\n");
				nat64_stats_malformed(ctx);
				return -1;
			}
			struct rte_udp_hdr *udp_header =
				rte_pktmbuf_mtod_offset(
					mbuf, struct rte_udp_hdr *, l4_offset
				);

			if (is_fragmented) {
				// The checksum of a first fragment covers its
				// whole datagram, which the translator does not
				// hold; it is carried over from the sender
				if (udp_header->dgram_cksum == 0) {
					// RFC7915 4.5: a stateless translator
					// cannot give a fragmented datagram a
					// UDP checksum
					LOG_DBG(NAT64,
						"First fragment of a UDP "
						"datagram "
						"without checksum\n");
					nat64_stats_malformed(ctx);
					return -1;
				}
				udp_header->dgram_cksum =
					nat64_carry_pseudo_cksum(
						udp_header->dgram_cksum,
						old_words,
						nat64_v6_pseudo_words(
							new_ipv6_header,
							transport_proto
						)
					);
				// RFC768: a computed zero is transmitted as all
				// ones
				if (udp_header->dgram_cksum == 0) {
					udp_header->dgram_cksum = 0xffff;
				}
			} else {
				// Recalculate UDP checksum for IPv6
				udp_header->dgram_cksum = 0;
				udp_header->dgram_cksum =
					rte_ipv6_udptcp_cksum_mbuf(
						mbuf, new_ipv6_header, l4_offset
					);
			}
			LOG_DBG(NAT64,
				"UDP checksum calculated: 0x%04X\n",
				rte_be_to_cpu_16(udp_header->dgram_cksum));
		} else if (transport_proto == IPPROTO_TCP) {
			// The transport header is rewritten in place: it must
			// lie in the first segment
			if (l4_offset + sizeof(struct rte_tcp_hdr) >
			    rte_pktmbuf_data_len(mbuf)) {
				LOG_DBG(NAT64,
					"TCP header does not fit the first "
					"mbuf "
					"segment\n");
				nat64_stats_malformed(ctx);
				return -1;
			}
			struct rte_tcp_hdr *tcp_header =
				rte_pktmbuf_mtod_offset(
					mbuf, struct rte_tcp_hdr *, l4_offset
				);

			if (is_fragmented) {
				// The checksum of a first fragment covers its
				// whole datagram, which the translator does not
				// hold; it is carried over from the sender
				tcp_header->cksum = nat64_carry_pseudo_cksum(
					tcp_header->cksum,
					old_words,
					nat64_v6_pseudo_words(
						new_ipv6_header, transport_proto
					)
				);
			} else {
				// Recalculate TCP checksum for IPv6
				tcp_header->cksum = 0;
				tcp_header->cksum = rte_ipv6_udptcp_cksum_mbuf(
					mbuf, new_ipv6_header, l4_offset
				);
			}
		}
	}

	uint16_t *next_header_type = rte_pktmbuf_mtod_offset(
		mbuf, uint16_t *, packet->network_header.offset - 2
	);
	if (!next_header_type) {
		RTE_LOG(ERR, NAT64, "Failed to get next header type from mbuf\n"
		);
		return -1;
	}

	*next_header_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	packet->network_header.type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);
	nat64_retype_transport(
		packet,
		frag_hdr ? frag_hdr->next_header : new_ipv6_header->proto
	);

	return 0;
}
