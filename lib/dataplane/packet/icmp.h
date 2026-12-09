#pragma once

/**
 * @file icmp.h
 * @brief Packed ICMP header structures for safe mbuf access.
 *
 * This header provides packed ICMPv4 and ICMPv6 header structures that can be
 * safely accessed at arbitrary offsets in DPDK mbuf data. System headers
 * like <netinet/icmp6.h> define structures without __packed attribute,
 * which causes UBSAN warnings and potential crashes on misaligned access.
 *
 * Use these structures when accessing ICMP headers from mbuf data via
 * rte_pktmbuf_mtod_offset() or similar functions.
 *
 * @note All structures use __rte_packed attribute for safe unaligned access.
 */

#include <stdint.h>

#include <rte_byteorder.h>
#include <rte_ip.h>

/* ICMPv6 packed header for safe unaligned mbuf access.
 * Based on system struct icmp6_hdr but with packed attribute.
 * This prevents UBSAN alignment warnings when accessing ICMPv6 headers
 * at arbitrary offsets in mbuf data.
 */
struct yanet_icmp6_hdr {
	uint8_t icmp6_type;
	uint8_t icmp6_code;
	rte_be16_t icmp6_cksum;
	union {
		rte_be32_t icmp6_un_data32[1];
		rte_be16_t icmp6_un_data16[2];
		uint8_t icmp6_un_data8[4];
	} icmp6_dataun;
} __attribute__((__packed__));

/* Convenience macros for accessing ICMPv6 header fields via -> operator */
#define yanet_icmp6_pptr icmp6_dataun.icmp6_un_data32[0]
#define yanet_icmp6_mtu icmp6_dataun.icmp6_un_data32[0]
#define yanet_icmp6_id icmp6_dataun.icmp6_un_data16[0]
#define yanet_icmp6_seq icmp6_dataun.icmp6_un_data16[1]

/* ICMPv4 packed header with full union support.
 * Based on system struct icmp but with packed attribute.
 */
struct yanet_icmp_hdr {
	uint8_t icmp_type;
	uint8_t icmp_code;
	rte_be16_t icmp_cksum;
	union {
		uint8_t ih_pptr;
		struct {
			rte_be16_t ipm_void;
			rte_be16_t ipm_nextmtu;
		} ih_pmtu;
		struct {
			rte_be16_t icd_id;
			rte_be16_t icd_seq;
		} ih_idseq;
		rte_be32_t ih_void;
	} icmp_hun;
} __attribute__((__packed__));

/* Convenience macros for accessing ICMPv4 header fields via -> operator */
#define yanet_icmp_pptr icmp_hun.ih_pptr
#define yanet_icmp_nextmtu icmp_hun.ih_pmtu.ipm_nextmtu
#define yanet_icmp_id icmp_hun.ih_idseq.icd_id
#define yanet_icmp_seq icmp_hun.ih_idseq.icd_seq

static inline int
yanet_icmp_checksum_sum(
	const struct rte_mbuf *mbuf,
	uint32_t offset,
	uint32_t len,
	uint16_t *sum
) {
	uint32_t combined = 0;
	uint32_t done = 0;
	for (; mbuf != NULL && done < len; mbuf = mbuf->next) {
		uint32_t size = rte_pktmbuf_data_len(mbuf);
		if (offset >= size) {
			offset -= size;
			continue;
		}
		uint32_t chunk = RTE_MIN(size - offset, len - done);
		uint16_t part = rte_raw_cksum(
			rte_pktmbuf_mtod_offset(mbuf, const void *, offset),
			chunk
		);
		combined += (done & 1) ? rte_bswap16(part) : part;
		done += chunk;
		offset = 0;
	}
	combined = (combined & UINT16_MAX) + (combined >> 16);
	*sum = (combined & UINT16_MAX) + (combined >> 16);
	return done == len;
}

static inline int
yanet_icmp4_checksum_valid(
	const struct rte_mbuf *mbuf, uint32_t ip, uint32_t icmp, uint32_t end
) {
	uint16_t sum;
	return ip <= icmp && icmp <= end &&
	       end - icmp >= sizeof(struct yanet_icmp_hdr) &&
	       yanet_icmp_checksum_sum(mbuf, ip, icmp - ip, &sum) &&
	       sum == UINT16_MAX &&
	       yanet_icmp_checksum_sum(mbuf, icmp, end - icmp, &sum) &&
	       sum == UINT16_MAX;
}

static inline int
yanet_icmp6_checksum_valid(
	const struct rte_mbuf *mbuf,
	const struct rte_ipv6_hdr *ip,
	uint32_t icmp,
	uint32_t end
) {
	uint16_t sum;
	if (icmp > end || end - icmp < sizeof(struct yanet_icmp6_hdr) ||
	    end - icmp > UINT16_MAX ||
	    !yanet_icmp_checksum_sum(mbuf, icmp, end - icmp, &sum)) {
		return 0;
	}
	struct rte_ipv6_hdr pseudo = *ip;
	pseudo.proto = IPPROTO_ICMPV6;
	pseudo.payload_len = rte_cpu_to_be_16(end - icmp);
	uint32_t combined = (uint32_t)sum + rte_ipv6_phdr_cksum(&pseudo, 0);
	return ((combined & UINT16_MAX) + (combined >> 16)) == UINT16_MAX;
}
