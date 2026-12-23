#include <netinet/in.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include <rte_byteorder.h>
#include <rte_ether.h>
#include <rte_gre.h>
#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_udp.h>

#include "common/network.h"
#include "common/test_assert.h"

#include "lib/dataplane/packet/decap.h"
#include "lib/dataplane/packet/encap.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/logging/log.h"
#include "lib/utils/packet.h"

#define DEFAULT_HEADROOM 128
#define DEFAULT_TAILROOM 256

// Room for a UDP header plus a few bytes, so the frame parses through the
// transport layer instead of failing on a truncated header.
#define PAYLOAD_LEN (sizeof(struct rte_udp_hdr) + 8)

#define TTL 64

// Bytes that packet_decap strips off a GRE-in-IPv4 frame, namely the outer
// IPv4 header and a GRE header carrying none of the optional fields.
#define TUNNEL_HDRS_LEN                                                        \
	(sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_gre_hdr))

static const uint8_t src4[NET4_LEN] = {192, 168, 1, 1};
static const uint8_t dst4[NET4_LEN] = {192, 168, 1, 2};

static const uint8_t outer_src4[NET4_LEN] = {10, 0, 0, 1};
static const uint8_t outer_dst4[NET4_LEN] = {10, 0, 0, 2};

static const uint8_t src6[NET6_LEN] = {
	0xfe, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1
};
static const uint8_t dst6[NET6_LEN] = {
	0xfe, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2
};

// Builds eth + IPv4 carrying the given raw fragment field and a payload of
// the given size, then parses the frame.
static int
build_ip4_payload(
	struct packet *p, uint16_t fragment_offset_host, uint16_t payload_len
) {
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv4_hdr) + payload_len;
	memset(p, 0, sizeof(*p));
	p->mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, DEFAULT_TAILROOM);
	if (p->mbuf == NULL) {
		return -1;
	}

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p->mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *ip4 = (struct rte_ipv4_hdr *)(eth + 1);
	ip4->version_ihl = 0x45;
	ip4->total_length = rte_cpu_to_be_16(sizeof(*ip4) + payload_len);
	ip4->fragment_offset = rte_cpu_to_be_16(fragment_offset_host);
	ip4->time_to_live = TTL;
	ip4->next_proto_id = IPPROTO_UDP;
	memcpy(&ip4->src_addr, src4, NET4_LEN);
	memcpy(&ip4->dst_addr, dst4, NET4_LEN);
	ip4->hdr_checksum = 0;
	ip4->hdr_checksum = rte_ipv4_cksum(ip4);

	return parse_packet(p);
}

// Builds eth + IPv4 with a UDP-sized payload carrying the given raw fragment
// field, then parses the frame.
static int
build_ip4(struct packet *p, uint16_t fragment_offset_host) {
	return build_ip4_payload(p, fragment_offset_host, PAYLOAD_LEN);
}

// Builds eth + IPv6 with an optional fragment extension and a payload of the
// given size, then parses the frame.
static int
build_ip6_payload(
	struct packet *p,
	bool with_fragment,
	uint16_t offset_flag_host,
	uint16_t payload_len
) {
	uint16_t ext_len =
		with_fragment ? sizeof(struct yanet_ipv6_ext_fragment) : 0;
	uint16_t total_payload = ext_len + payload_len;
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv6_hdr) + total_payload;
	memset(p, 0, sizeof(*p));
	p->mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, DEFAULT_TAILROOM);
	if (p->mbuf == NULL) {
		return -1;
	}

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p->mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ip6 = (struct rte_ipv6_hdr *)(eth + 1);
	ip6->vtc_flow = rte_cpu_to_be_32(0x6u << 28);
	ip6->payload_len = rte_cpu_to_be_16(total_payload);
	ip6->proto = with_fragment ? IPPROTO_FRAGMENT : IPPROTO_UDP;
	ip6->hop_limits = TTL;
	memcpy(ip6->src_addr.a, src6, NET6_LEN);
	memcpy(ip6->dst_addr.a, dst6, NET6_LEN);

	if (with_fragment) {
		struct yanet_ipv6_ext_fragment *ext =
			(struct yanet_ipv6_ext_fragment *)(ip6 + 1);
		ext->next_header = IPPROTO_UDP;
		ext->reserved = 0;
		ext->offset_flag = rte_cpu_to_be_16(offset_flag_host);
		ext->identification = rte_cpu_to_be_32(0xdeadbeef);
	}

	return parse_packet(p);
}

// Builds eth + IPv6 with an optional fragment extension and a UDP-sized
// payload, then parses the frame.
static int
build_ip6(struct packet *p, bool with_fragment, uint16_t offset_flag_host) {
	return build_ip6_payload(
		p, with_fragment, offset_flag_host, PAYLOAD_LEN
	);
}

// Builds a GRE-in-IPv4 packet carrying an IPv4 or an IPv6 inner packet, parsed
// down to its outer headers.
//
// Prepending the tunnel leaves transport_header describing the inner UDP
// header, so the frame is parsed again to make transport_header name the outer
// GRE header, which is what packet_decap and pkt_gre read.
static int
build_gre_encapped(struct packet *p, bool inner_v6) {
	int rc = inner_v6 ? build_ip6(p, false, 0) : build_ip4(p, 0);
	if (rc != 0) {
		return -1;
	}
	if (packet_ip4_encap_gre(p, outer_dst4, outer_src4) != 0) {
		return -1;
	}
	return parse_packet(p);
}

static struct rte_gre_hdr *
pkt_gre(struct packet *p) {
	return rte_pktmbuf_mtod_offset(
		p->mbuf, struct rte_gre_hdr *, p->transport_header.offset
	);
}

static int
assert_fragment_state(
	const struct packet *p, int expect_fragmented, uint16_t expect_offset
) {
	TEST_ASSERT_EQUAL(
		(p->flags >> PACKET_FLAG_FRAGMENTED) & 1,
		expect_fragmented,
		"PACKET_FLAG_FRAGMENTED"
	);
	TEST_ASSERT_EQUAL(p->fragment_offset, expect_offset, "fragment_offset");
	return TEST_SUCCESS;
}

static int
run_ip4_case(
	uint16_t fragment_offset_host,
	int expect_fragmented,
	uint16_t expect_offset,
	uint16_t expect_transport
) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_ip4(&p, fragment_offset_host), "build");
	TEST_ASSERT_SUCCESS(
		assert_fragment_state(&p, expect_fragmented, expect_offset),
		"fragment state"
	);
	TEST_ASSERT_EQUAL(
		p.transport_header.type, expect_transport, "transport type"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

static int
run_ip6_case(
	bool with_fragment,
	uint16_t offset_flag_host,
	int expect_fragmented,
	uint16_t expect_offset,
	uint16_t expect_transport
) {
	struct packet p;
	TEST_ASSERT_SUCCESS(
		build_ip6(&p, with_fragment, offset_flag_host), "build"
	);
	TEST_ASSERT_SUCCESS(
		assert_fragment_state(&p, expect_fragmented, expect_offset),
		"fragment state"
	);
	TEST_ASSERT_EQUAL(
		p.transport_header.type, expect_transport, "transport type"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

static int
assert_decap_failure_preserves_recirc(struct packet *packet) {
	packet->flow_label = 0x12345;
	packet->recirc_remaining = 57;
	packet->recirc_initialized = 1;
	int rc = packet_decap(packet);
	TEST_ASSERT_EQUAL(rc, -1, "rc");
	TEST_ASSERT_EQUAL(packet->flow_label, 0x12345, "failed decap label");
	TEST_ASSERT_EQUAL(
		packet->recirc_remaining,
		57,
		"failed decap preserves remaining recirculation budget"
	);
	TEST_ASSERT_EQUAL(
		packet->recirc_initialized,
		1,
		"failed decap preserves recirculation initialization state"
	);
	return TEST_SUCCESS;
}

// Writes an unfragmented inner IPv4 header carrying a UDP-sized payload and
// returns the position after it, so the encapsulated frame parses as a
// complete inner datagram when the fragmentation guard lets decap proceed.
static uint8_t *
write_inner_ip4(uint8_t *at) {
	struct rte_ipv4_hdr *inner = (struct rte_ipv4_hdr *)at;
	inner->version_ihl = 0x45;
	inner->total_length = rte_cpu_to_be_16(sizeof(*inner) + PAYLOAD_LEN);
	inner->fragment_offset = 0;
	inner->time_to_live = TTL;
	inner->next_proto_id = IPPROTO_UDP;
	memcpy(&inner->src_addr, src4, NET4_LEN);
	memcpy(&inner->dst_addr, dst4, NET4_LEN);
	inner->hdr_checksum = 0;
	inner->hdr_checksum = rte_ipv4_cksum(inner);
	return (uint8_t *)(inner + 1);
}

// Builds eth + IPv4 with the given next-protocol and raw fragment field,
// followed by a minimal GRE header when the protocol is GRE and a complete
// unfragmented IPv4 datagram, so decap would fully succeed on a well-formed
// frame whenever a guard does not stop it first.
static int
build_ip4_tunnel_fragment(
	struct packet *p, uint8_t outer_proto, uint16_t fragment_field_raw
) {
	uint16_t gre_len =
		outer_proto == IPPROTO_GRE ? sizeof(struct rte_gre_hdr) : 0;
	uint16_t inner_len = sizeof(struct rte_ipv4_hdr) + PAYLOAD_LEN;
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv4_hdr) + gre_len + inner_len;
	memset(p, 0, sizeof(*p));
	// No tailroom: any read past the declared frame length must not be
	// silently absorbed by spare buffer space.
	p->mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, 0);
	if (p->mbuf == NULL) {
		return -1;
	}

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p->mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *outer = (struct rte_ipv4_hdr *)(eth + 1);
	outer->version_ihl = 0x45;
	outer->total_length =
		rte_cpu_to_be_16(sizeof(*outer) + gre_len + inner_len);
	outer->fragment_offset = rte_cpu_to_be_16(fragment_field_raw);
	outer->time_to_live = TTL;
	outer->next_proto_id = outer_proto;
	memcpy(&outer->src_addr, outer_src4, NET4_LEN);
	memcpy(&outer->dst_addr, outer_dst4, NET4_LEN);
	outer->hdr_checksum = 0;
	outer->hdr_checksum = rte_ipv4_cksum(outer);

	uint8_t *inner = (uint8_t *)(outer + 1);
	if (gre_len != 0) {
		struct rte_gre_hdr *gre = (struct rte_gre_hdr *)inner;
		gre->proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
		inner += sizeof(*gre);
	}
	write_inner_ip4(inner);

	return parse_packet(p);
}

// Verifies that an initial outer fragment, More Fragments set with offset
// zero, declaring a GRE tunnel is refused: the tunnel header lives in the
// fragment payload and the inner datagram it begins is incomplete.
static int
test_ip4_fragmented_outer_gre_refused(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(
		build_ip4_tunnel_fragment(
			&p, IPPROTO_GRE, RTE_IPV4_HDR_MF_FLAG
		),
		"build"
	);
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"decap on fragmented outer"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that an initial outer fragment declaring IPv4-in-IPv4 directly is
// refused for the same reason as a GRE tunnel, without passing through the
// GRE helper first.
static int
test_ip4_fragmented_outer_ipip_refused(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(
		build_ip4_tunnel_fragment(
			&p, IPPROTO_IPIP, RTE_IPV4_HDR_MF_FLAG
		),
		"build"
	);
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"decap on fragmented outer"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that a non-initial fragment declaring a supported GRE tunnel is
// refused and keeps its declared protocol under the unavailable-header tag,
// so refusal is not confused with the unknown-tunnel branch.
static int
test_ip4_noninitial_gre_outer_refused(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(
		build_ip4_tunnel_fragment(&p, IPPROTO_GRE, 185), "build"
	);
	TEST_ASSERT_EQUAL(
		p.transport_header.type,
		IPPROTO_GRE | PACKET_TRANSPORT_HEADER_UNAVAILABLE,
		"transport type"
	);
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"decap on non-initial fragment"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Builds eth + IPv6 with Hop-by-Hop and Fragment extensions, the latter
// marking an initial fragment, followed by a minimal GRE header and a
// complete unfragmented IPv4 datagram.
//
// An initial fragment keeps extension traversal running past the Fragment
// header, so the parser names GRE as the transport and only a
// fragmented-outer guard can stop decap.
static int
build_ip6_fragmented_gre_outer(struct packet *p) {
	uint16_t hbh_len = 8;
	uint16_t frag_len = sizeof(struct yanet_ipv6_ext_fragment);
	uint16_t gre_len = sizeof(struct rte_gre_hdr);
	uint16_t inner_len = sizeof(struct rte_ipv4_hdr) + PAYLOAD_LEN;
	uint16_t total_payload = hbh_len + frag_len + gre_len + inner_len;
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv6_hdr) + total_payload;
	memset(p, 0, sizeof(*p));
	p->mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, 0);
	if (p->mbuf == NULL) {
		return -1;
	}

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p->mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ip6 = (struct rte_ipv6_hdr *)(eth + 1);
	ip6->vtc_flow = rte_cpu_to_be_32(0x6u << 28);
	ip6->payload_len = rte_cpu_to_be_16(total_payload);
	ip6->proto = IPPROTO_HOPOPTS;
	ip6->hop_limits = TTL;
	memcpy(ip6->src_addr.a, src6, NET6_LEN);
	memcpy(ip6->dst_addr.a, dst6, NET6_LEN);

	uint8_t *hbh = (uint8_t *)(ip6 + 1);
	memset(hbh, 0, hbh_len);
	hbh[0] = IPPROTO_FRAGMENT;

	struct yanet_ipv6_ext_fragment *frag =
		(struct yanet_ipv6_ext_fragment *)(hbh + hbh_len);
	frag->next_header = IPPROTO_GRE;
	frag->reserved = 0;
	frag->offset_flag = rte_cpu_to_be_16(RTE_IPV6_EHDR_MF_MASK);
	frag->identification = rte_cpu_to_be_32(0xdeadbeef);

	struct rte_gre_hdr *gre = (struct rte_gre_hdr *)(frag + 1);
	gre->proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	write_inner_ip4((uint8_t *)(gre + 1));

	return parse_packet(p);
}

// Verifies that an initial fragment behind Hop-by-Hop and Fragment extensions
// declaring GRE is refused like a direct one: the fragmented-outer guard must
// apply wherever the Fragment extension sits in the chain.
static int
test_ip6_fragmented_outer_gre_refused(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_ip6_fragmented_gre_outer(&p), "build");
	TEST_ASSERT_EQUAL(
		p.transport_header.type, IPPROTO_GRE, "transport type"
	);
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"decap on fragmented outer"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that an IPv4 packet with an empty fragment field is not fragmented.
static int
test_ip4_plain(void) {
	return run_ip4_case(0x0000, 0, 0, IPPROTO_UDP);
}

// Verifies that the IPv4 Don't Fragment bit alone does not mark a packet as
// fragmented, which is the ordinary case for most traffic.
static int
test_ip4_df_only(void) {
	return run_ip4_case(RTE_IPV4_HDR_DF_FLAG, 0, 0, IPPROTO_UDP);
}

// Verifies that the IPv4 More Fragments bit alone marks a packet as fragmented
// at offset zero and keeps its usable transport header.
static int
test_ip4_mf_only(void) {
	return run_ip4_case(RTE_IPV4_HDR_MF_FLAG, 1, 0, IPPROTO_UDP);
}

// Verifies that a nonzero IPv4 fragment offset marks a packet as fragmented,
// is reported in the header's own eight-byte units, and keeps its declared
// protocol under the unavailable-header tag instead of exposing a transport
// header readers could consume payload through.
static int
test_ip4_offset_only(void) {
	return run_ip4_case(
		185, 1, 185, IPPROTO_UDP | PACKET_TRANSPORT_HEADER_UNAVAILABLE
	);
}

// Verifies that the IPv4 Don't Fragment bit is excluded from the reported
// fragment offset.
static int
test_ip4_df_and_offset(void) {
	return run_ip4_case(
		RTE_IPV4_HDR_DF_FLAG | 185,
		1,
		185,
		IPPROTO_UDP | PACKET_TRANSPORT_HEADER_UNAVAILABLE
	);
}

// Verifies that a non-initial IPv4 fragment too short to hold its transport
// header parses successfully instead of failing, so module policy can apply
// to it.
static int
test_ip4_short_noninitial_parses(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_ip4_payload(&p, 185, 4), "build");
	TEST_ASSERT_SUCCESS(
		assert_fragment_state(&p, 1, 185), "fragment state"
	);
	TEST_ASSERT_EQUAL(
		p.transport_header.type,
		IPPROTO_UDP | PACKET_TRANSPORT_HEADER_UNAVAILABLE,
		"transport type"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that the packet hash of a non-initial fragment is the address-only
// flow hash: it stays nonzero, ignores payload bytes so every non-initial
// fragment of one datagram hashes identically, and follows the addresses.
static int
test_ip4_noninitial_hash_payload_independent(void) {
	struct packet first;
	struct packet second;
	struct packet third;
	TEST_ASSERT_SUCCESS(build_ip4(&first, 185), "build");
	TEST_ASSERT_SUCCESS(build_ip4(&second, 185), "build");

	uint8_t *second_data = rte_pktmbuf_mtod(second.mbuf, uint8_t *);
	second_data
		[sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv4_hdr)] ^=
		0xFF;
	TEST_ASSERT_SUCCESS(parse_packet(&second), "re-parse");

	TEST_ASSERT(first.hash != 0, "fragment hash nonzero");
	TEST_ASSERT_EQUAL(first.hash, second.hash, "fragment hash");

	TEST_ASSERT_SUCCESS(build_ip4(&third, 185), "build");
	uint8_t *third_data = rte_pktmbuf_mtod(third.mbuf, uint8_t *);
	third_data
		[sizeof(struct rte_ether_hdr) +
		 offsetof(struct rte_ipv4_hdr, src_addr)] ^= 0x01;
	TEST_ASSERT_SUCCESS(parse_packet(&third), "re-parse");

	TEST_ASSERT(first.hash != third.hash, "addressed hash");
	free_packet(&first);
	free_packet(&second);
	free_packet(&third);
	return TEST_SUCCESS;
}

// Verifies that an IPv6 packet without a fragment extension is not fragmented.
static int
test_ip6_no_extension(void) {
	return run_ip6_case(false, 0x0000, 0, 0, IPPROTO_UDP);
}

// Verifies that the IPv6 More Fragments bit alone marks a packet as fragmented
// at offset zero and keeps its usable transport header.
static int
test_ip6_mf_only(void) {
	return run_ip6_case(true, RTE_IPV6_EHDR_MF_MASK, 1, 0, IPPROTO_UDP);
}

// Verifies that a nonzero IPv6 fragment offset marks a packet as fragmented,
// is reported shifted in place as a byte offset, and stops extension
// traversal while keeping the Fragment header's declared protocol under the
// unavailable-header tag.
static int
test_ip6_offset_only(void) {
	return run_ip6_case(
		true,
		0x0BD0,
		1,
		0x0BD0,
		IPPROTO_UDP | PACKET_TRANSPORT_HEADER_UNAVAILABLE
	);
}

// Verifies that an IPv6 fragment extension with cleared offset and More
// Fragments bits is an atomic fragment: processed like an unfragmented
// packet, with its transport header intact.
static int
test_ip6_atomic(void) {
	return run_ip6_case(true, 0x0000, 0, 0, IPPROTO_UDP);
}

// Verifies that the IPv6 fragment extension reserved bits are masked out, so a
// packet carrying only those is not fragmented.
static int
test_ip6_reserved_only(void) {
	return run_ip6_case(true, 0x0006, 0, 0, IPPROTO_UDP);
}

// Verifies that a non-initial IPv6 fragment too short to hold its transport
// header parses successfully instead of failing, keeping its declared
// protocol under the unavailable-header tag.
static int
test_ip6_short_noninitial_parses(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_ip6_payload(&p, true, 0x0BD0, 4), "build");
	TEST_ASSERT_SUCCESS(
		assert_fragment_state(&p, 1, 0x0BD0), "fragment state"
	);
	TEST_ASSERT_EQUAL(
		p.transport_header.type,
		IPPROTO_UDP | PACKET_TRANSPORT_HEADER_UNAVAILABLE,
		"transport type"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that a non-initial fragment declaring Destination Options keeps
// the declared protocol without reading the fragment payload as the options
// header.
static int
test_ip6_fragment_dstopts_noninitial(void) {
	struct packet p;
	uint16_t opts_len = 8;
	uint16_t frag_len = sizeof(struct yanet_ipv6_ext_fragment);
	uint16_t total_payload = frag_len + opts_len + 4;
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv6_hdr) + total_payload;
	memset(&p, 0, sizeof(p));
	p.mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, DEFAULT_TAILROOM);
	TEST_ASSERT_NOT_NULL(p.mbuf, "mbuf");

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p.mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ip6 = (struct rte_ipv6_hdr *)(eth + 1);
	ip6->vtc_flow = rte_cpu_to_be_32(0x6u << 28);
	ip6->payload_len = rte_cpu_to_be_16(total_payload);
	ip6->proto = IPPROTO_FRAGMENT;
	ip6->hop_limits = TTL;
	memcpy(ip6->src_addr.a, src6, NET6_LEN);
	memcpy(ip6->dst_addr.a, dst6, NET6_LEN);

	struct yanet_ipv6_ext_fragment *frag =
		(struct yanet_ipv6_ext_fragment *)(ip6 + 1);
	frag->next_header = IPPROTO_DSTOPTS;
	frag->reserved = 0;
	frag->offset_flag = rte_cpu_to_be_16(0x0BD0);
	frag->identification = rte_cpu_to_be_32(0xdeadbeef);

	uint8_t *opts = (uint8_t *)(frag + 1);
	memset(opts, 0, opts_len);
	opts[0] = IPPROTO_UDP;

	TEST_ASSERT_SUCCESS(parse_packet(&p), "parse");
	TEST_ASSERT_SUCCESS(
		assert_fragment_state(&p, 1, 0x0BD0), "fragment state"
	);
	TEST_ASSERT_EQUAL(
		p.transport_header.type,
		IPPROTO_DSTOPTS | PACKET_TRANSPORT_HEADER_UNAVAILABLE,
		"transport type"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that an initial fragment declaring Destination Options continues
// extension traversal into the options header.
static int
test_ip6_fragment_dstopts_initial(void) {
	struct packet p;
	uint16_t opts_len = 8;
	uint16_t frag_len = sizeof(struct yanet_ipv6_ext_fragment);
	uint16_t total_payload = frag_len + opts_len + 8;
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv6_hdr) + total_payload;
	memset(&p, 0, sizeof(p));
	p.mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, DEFAULT_TAILROOM);
	TEST_ASSERT_NOT_NULL(p.mbuf, "mbuf");

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p.mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ip6 = (struct rte_ipv6_hdr *)(eth + 1);
	ip6->vtc_flow = rte_cpu_to_be_32(0x6u << 28);
	ip6->payload_len = rte_cpu_to_be_16(total_payload);
	ip6->proto = IPPROTO_FRAGMENT;
	ip6->hop_limits = TTL;
	memcpy(ip6->src_addr.a, src6, NET6_LEN);
	memcpy(ip6->dst_addr.a, dst6, NET6_LEN);

	struct yanet_ipv6_ext_fragment *frag =
		(struct yanet_ipv6_ext_fragment *)(ip6 + 1);
	frag->next_header = IPPROTO_DSTOPTS;
	frag->reserved = 0;
	frag->offset_flag = rte_cpu_to_be_16(RTE_IPV6_EHDR_MF_MASK);
	frag->identification = rte_cpu_to_be_32(0xdeadbeef);

	uint8_t *opts = (uint8_t *)(frag + 1);
	memset(opts, 0, opts_len);
	opts[0] = IPPROTO_UDP;

	TEST_ASSERT_SUCCESS(parse_packet(&p), "parse");
	TEST_ASSERT_SUCCESS(assert_fragment_state(&p, 1, 0), "fragment state");
	TEST_ASSERT_EQUAL(
		p.transport_header.type, IPPROTO_UDP, "transport type"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that a non-initial fragment preceded by a Hop-by-Hop extension
// also ends traversal: the fragment guard applies wherever the Fragment
// extension sits in the chain, not only as the first extension.
static int
test_ip6_hbh_then_noninitial_parses(void) {
	struct packet p;
	uint16_t hbh_len = 8;
	uint16_t frag_len = sizeof(struct yanet_ipv6_ext_fragment);
	uint16_t total_payload = hbh_len + frag_len + 4;
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv6_hdr) + total_payload;
	memset(&p, 0, sizeof(p));
	p.mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, DEFAULT_TAILROOM);
	TEST_ASSERT_NOT_NULL(p.mbuf, "mbuf");

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p.mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ip6 = (struct rte_ipv6_hdr *)(eth + 1);
	ip6->vtc_flow = rte_cpu_to_be_32(0x6u << 28);
	ip6->payload_len = rte_cpu_to_be_16(total_payload);
	ip6->proto = IPPROTO_HOPOPTS;
	ip6->hop_limits = TTL;
	memcpy(ip6->src_addr.a, src6, NET6_LEN);
	memcpy(ip6->dst_addr.a, dst6, NET6_LEN);

	uint8_t *hbh = (uint8_t *)(ip6 + 1);
	memset(hbh, 0, hbh_len);
	hbh[0] = IPPROTO_FRAGMENT;

	struct yanet_ipv6_ext_fragment *ext =
		(struct yanet_ipv6_ext_fragment *)(hbh + hbh_len);
	ext->next_header = IPPROTO_UDP;
	ext->reserved = 0;
	ext->offset_flag = rte_cpu_to_be_16(0x0BD0);
	ext->identification = rte_cpu_to_be_32(0xdeadbeef);

	TEST_ASSERT_SUCCESS(parse_packet(&p), "parse");
	TEST_ASSERT_SUCCESS(
		assert_fragment_state(&p, 1, 0x0BD0), "fragment state"
	);
	TEST_ASSERT_EQUAL(
		p.transport_header.type,
		IPPROTO_UDP | PACKET_TRANSPORT_HEADER_UNAVAILABLE,
		"transport type"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Decapsulates a GRE-encapsulated frame and checks that the tunnel is gone.
//
// The transport type and the packet length both differ between the outer and
// the inner frame, so either one fails if packet_decap reports success without
// stripping the tunnel. The network type differs only when the inner packet is
// IPv6.
static int
run_gre_accepted_case(bool inner_v6, uint16_t expect_ether_type) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_gre_encapped(&p, inner_v6), "build");
	TEST_ASSERT_EQUAL(
		p.transport_header.type, IPPROTO_GRE, "outer transport is GRE"
	);
	TEST_ASSERT_EQUAL(
		p.network_header.type,
		rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4),
		"outer network type is IPv4"
	);
	uint32_t pkt_len_before = rte_pktmbuf_pkt_len(p.mbuf);
	p.flow_label = 0x12345;
	p.recirc_remaining = 57;
	p.recirc_initialized = 1;

	TEST_ASSERT_EQUAL(packet_decap(&p), 0, "rc");
	TEST_ASSERT_EQUAL(p.flow_label, 0x12345, "IPv4 preserves label");
	TEST_ASSERT_EQUAL(
		p.recirc_remaining,
		57,
		"successful decap preserves remaining recirculation budget"
	);
	TEST_ASSERT_EQUAL(
		p.recirc_initialized,
		1,
		"successful decap preserves recirculation initialization state"
	);
	TEST_ASSERT_EQUAL(
		p.network_header.type,
		expect_ether_type,
		"network type after decap"
	);
	TEST_ASSERT_EQUAL(
		p.transport_header.type,
		IPPROTO_UDP,
		"transport type after decap"
	);
	TEST_ASSERT_EQUAL(
		rte_pktmbuf_pkt_len(p.mbuf),
		pkt_len_before - TUNNEL_HDRS_LEN,
		"pkt_len after decap"
	);

	free_packet(&p);
	return TEST_SUCCESS;
}

// Builds eth + IPv4 carrying a minimal GRE header and an inner IPv4 packet
// declaring the given transport protocol with a header shorter than the
// bytes its length field promises, so only the inner IP header itself is
// fully present.
static int
build_gre_inner_truncated_transport(struct packet *p, uint8_t inner_proto) {
	uint16_t gre_size = sizeof(struct rte_gre_hdr);
	uint16_t inner_transport = 2;
	uint16_t inner_pkt_len = sizeof(struct rte_ipv4_hdr) + inner_transport;
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv4_hdr) + gre_size +
			   inner_pkt_len;
	memset(p, 0, sizeof(*p));
	p->mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, 0);
	if (p->mbuf == NULL) {
		return -1;
	}

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p->mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *outer = (struct rte_ipv4_hdr *)(eth + 1);
	outer->version_ihl = 0x45;
	outer->total_length =
		rte_cpu_to_be_16(sizeof(*outer) + gre_size + inner_pkt_len);
	outer->time_to_live = TTL;
	outer->next_proto_id = IPPROTO_GRE;
	memcpy(&outer->src_addr, outer_src4, NET4_LEN);
	memcpy(&outer->dst_addr, outer_dst4, NET4_LEN);
	outer->hdr_checksum = 0;
	outer->hdr_checksum = rte_ipv4_cksum(outer);

	struct rte_gre_hdr *gre = (struct rte_gre_hdr *)(outer + 1);
	gre->proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *inner = (struct rte_ipv4_hdr *)(gre + 1);
	inner->version_ihl = 0x45;
	inner->total_length = rte_cpu_to_be_16(inner_pkt_len);
	inner->time_to_live = TTL;
	inner->next_proto_id = inner_proto;
	memcpy(&inner->src_addr, src4, NET4_LEN);
	memcpy(&inner->dst_addr, dst4, NET4_LEN);
	inner->hdr_checksum = 0;
	inner->hdr_checksum = rte_ipv4_cksum(inner);

	return parse_packet(p);
}

// Verifies that a GRE header carrying the key-present bit is rejected: the
// optional fields inflate the header size the mask computes, so decap would
// parse an inner packet starting four bytes past the real one, over bytes
// that belong to the inner Ethernet and IPv4 headers.
static int
test_gre_reject_optional_fields(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_gre_encapped(&p, false), "build");
	pkt_gre(&p)->k = 1;
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"decap on key-present GRE header"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that a decapsulation whose inner packet declares a TCP or UDP
// header shorter than the bytes present is refused: the direct parse path
// validates transport length, and port or flag readers below decap would
// read past the packet.
static int
test_gre_inner_truncated_transport_refused(void) {
	const uint8_t inner_protos[2] = {IPPROTO_TCP, IPPROTO_UDP};
	for (size_t i = 0; i < 2; i++) {
		struct packet p;
		TEST_ASSERT_SUCCESS(
			build_gre_inner_truncated_transport(
				&p, inner_protos[i]
			),
			"build"
		);
		TEST_ASSERT_SUCCESS(
			assert_decap_failure_preserves_recirc(&p),
			"decap on truncated inner transport"
		);
		free_packet(&p);
	}
	return TEST_SUCCESS;
}

// Builds eth + IPv4 declaring GRE with a transport region shorter than the
// four-byte GRE header, unfragmented, so only the length guard stands
// between decap and a read past the frame.
static int
build_gre_outer_truncated(struct packet *p, uint16_t transport_bytes) {
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv4_hdr) + transport_bytes;
	memset(p, 0, sizeof(*p));
	p->mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, 0);
	if (p->mbuf == NULL) {
		return -1;
	}

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p->mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *outer = (struct rte_ipv4_hdr *)(eth + 1);
	outer->version_ihl = 0x45;
	outer->total_length =
		rte_cpu_to_be_16(sizeof(*outer) + transport_bytes);
	outer->time_to_live = TTL;
	outer->next_proto_id = IPPROTO_GRE;
	memcpy(&outer->src_addr, outer_src4, NET4_LEN);
	memcpy(&outer->dst_addr, outer_dst4, NET4_LEN);
	outer->hdr_checksum = 0;
	outer->hdr_checksum = rte_ipv4_cksum(outer);

	return parse_packet(p);
}

// Verifies that an unfragmented frame declaring GRE with a truncated GRE
// header is refused instead of reading the header from beyond the frame.
static int
test_gre_outer_truncated_refused(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_gre_outer_truncated(&p, 2), "build");
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"decap on truncated GRE header"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that a GRE header with cleared reserved bits and version is
// accepted, and that the encapsulated IPv4 packet is unwrapped.
static int
test_gre_accepted(void) {
	return run_gre_accepted_case(
		false, rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)
	);
}

// Verifies that an encapsulated IPv6 packet is unwrapped and that its network
// header type replaces the outer IPv4 one.
static int
test_gre_accepted_inner_v6(void) {
	return run_gre_accepted_case(
		true, rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)
	);
}

// Verifies that a non-initial IPv4 fragment inside a GRE tunnel is
// normalized like a directly received one: decapsulation publishes the inner
// packet without transport metadata, so protocol readers cannot match its
// payload through a tunnel.
static int
test_gre_inner_noninitial_fragment(void) {
	struct packet p;
	uint16_t inner_pkt_len = sizeof(struct rte_ipv4_hdr) + PAYLOAD_LEN;
	uint16_t gre_size = sizeof(struct rte_gre_hdr);
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv4_hdr) + gre_size +
			   inner_pkt_len;
	memset(&p, 0, sizeof(p));
	p.mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, DEFAULT_TAILROOM);
	TEST_ASSERT_NOT_NULL(p.mbuf, "mbuf");

	struct rte_ether_hdr *eth =
		rte_pktmbuf_mtod(p.mbuf, struct rte_ether_hdr *);
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *outer = (struct rte_ipv4_hdr *)(eth + 1);
	outer->version_ihl = 0x45;
	outer->total_length =
		rte_cpu_to_be_16(sizeof(*outer) + gre_size + inner_pkt_len);
	outer->time_to_live = TTL;
	outer->next_proto_id = IPPROTO_GRE;
	memcpy(&outer->src_addr, outer_src4, NET4_LEN);
	memcpy(&outer->dst_addr, outer_dst4, NET4_LEN);
	outer->hdr_checksum = 0;
	outer->hdr_checksum = rte_ipv4_cksum(outer);

	struct rte_gre_hdr *gre = (struct rte_gre_hdr *)(outer + 1);
	gre->proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *inner = (struct rte_ipv4_hdr *)(gre + 1);
	inner->version_ihl = 0x45;
	inner->total_length = rte_cpu_to_be_16(inner_pkt_len);
	inner->fragment_offset = rte_cpu_to_be_16(RTE_IPV4_HDR_MF_FLAG | 185);
	inner->time_to_live = TTL;
	inner->next_proto_id = IPPROTO_UDP;
	memcpy(&inner->src_addr, src4, NET4_LEN);
	memcpy(&inner->dst_addr, dst4, NET4_LEN);
	inner->hdr_checksum = 0;
	inner->hdr_checksum = rte_ipv4_cksum(inner);

	TEST_ASSERT_SUCCESS(parse_packet(&p), "parse");
	TEST_ASSERT_EQUAL(
		p.transport_header.type, IPPROTO_GRE, "outer transport is GRE"
	);
	TEST_ASSERT_SUCCESS(packet_decap(&p), "decap");
	TEST_ASSERT_SUCCESS(assert_fragment_state(&p, 1, 185), "inner state");
	TEST_ASSERT_EQUAL(
		p.transport_header.type,
		IPPROTO_UDP | PACKET_TRANSPORT_HEADER_UNAVAILABLE,
		"inner transport tagged"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that a GRE header carrying a nonzero version is rejected.
static int
test_gre_reject_ver(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_gre_encapped(&p, false), "build");
	pkt_gre(&p)->ver = 1;
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"failed decap changed recirculation state"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that a GRE header carrying a nonzero res1 reserved bit is rejected.
static int
test_gre_reject_res1(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_gre_encapped(&p, false), "build");
	pkt_gre(&p)->res1 = 1;
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"failed decap changed recirculation state"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that a GRE header carrying nonzero res2 reserved bits is rejected.
static int
test_gre_reject_res2(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_gre_encapped(&p, false), "build");
	pkt_gre(&p)->res2 = 1;
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"failed decap changed recirculation state"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Verifies that a GRE header carrying nonzero res3 reserved bits is rejected.
static int
test_gre_reject_res3(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_gre_encapped(&p, false), "build");
	pkt_gre(&p)->res3 = 1;
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p),
		"failed decap changed recirculation state"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

// Only successful removal replaces the previous tunnel's label.
static int
test_ip6_decap_label(void) {
	struct packet p;
	TEST_ASSERT_SUCCESS(build_ip4(&p, 0), "build");
	TEST_ASSERT_SUCCESS(packet_ip6_encap_gre(&p, dst6, src6), "encap");
	struct rte_ipv6_hdr *outer = rte_pktmbuf_mtod_offset(
		p.mbuf, struct rte_ipv6_hdr *, p.network_header.offset
	);
	outer->vtc_flow = rte_cpu_to_be_32(0x6B9ABCDE);
	TEST_ASSERT_SUCCESS(parse_packet(&p), "parse");
	struct rte_gre_hdr *gre = pkt_gre(&p);
	gre->proto = 0;
	TEST_ASSERT_SUCCESS(
		assert_decap_failure_preserves_recirc(&p), "bad GRE"
	);
	gre->proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	TEST_ASSERT_SUCCESS(packet_decap(&p), "decap");
	TEST_ASSERT_EQUAL(p.flow_label, 0xABCDE, "removed IPv6 label");
	free_packet(&p);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("info");

	LOG(INFO, "=== Starting fragment and GRE mask test suite ===");

	struct {
		const char *name;
		int (*fn)(void);
	} tests[] = {
		{"ip4_plain", test_ip4_plain},
		{"ip4_df_only", test_ip4_df_only},
		{"ip4_mf_only", test_ip4_mf_only},
		{"ip4_offset_only", test_ip4_offset_only},
		{"ip4_df_and_offset", test_ip4_df_and_offset},
		{"ip4_short_noninitial", test_ip4_short_noninitial_parses},
		{"ip4_noninitial_hash",
		 test_ip4_noninitial_hash_payload_independent},
		{"ip4_fragmented_outer_gre",
		 test_ip4_fragmented_outer_gre_refused},
		{"ip4_fragmented_outer_ipip",
		 test_ip4_fragmented_outer_ipip_refused},
		{"ip4_noninitial_gre_outer",
		 test_ip4_noninitial_gre_outer_refused},
		{"ip6_fragmented_outer_gre",
		 test_ip6_fragmented_outer_gre_refused},
		{"ip6_no_extension", test_ip6_no_extension},
		{"ip6_decap_label", test_ip6_decap_label},
		{"ip6_mf_only", test_ip6_mf_only},
		{"ip6_offset_only", test_ip6_offset_only},
		{"ip6_atomic", test_ip6_atomic},
		{"ip6_reserved_only", test_ip6_reserved_only},
		{"ip6_short_noninitial", test_ip6_short_noninitial_parses},
		{"ip6_fragment_dstopts_noninitial",
		 test_ip6_fragment_dstopts_noninitial},
		{"ip6_fragment_dstopts_initial",
		 test_ip6_fragment_dstopts_initial},
		{"ip6_hbh_then_noninitial", test_ip6_hbh_then_noninitial_parses
		},
		{"gre_accepted", test_gre_accepted},
		{"gre_accepted_inner_v6", test_gre_accepted_inner_v6},
		{"gre_reject_ver", test_gre_reject_ver},
		{"gre_reject_res1", test_gre_reject_res1},
		{"gre_reject_res2", test_gre_reject_res2},
		{"gre_reject_res3", test_gre_reject_res3},
		{"gre_reject_optional_fields", test_gre_reject_optional_fields},
		{"gre_outer_truncated", test_gre_outer_truncated_refused},
		{"gre_inner_noninitial_fragment",
		 test_gre_inner_noninitial_fragment},
		{"gre_inner_truncated_transport",
		 test_gre_inner_truncated_transport_refused},
	};

	size_t total = sizeof(tests) / sizeof(tests[0]);
	size_t failed = 0;

	for (size_t i = 0; i < total; i++) {
		LOG(INFO, "[%zu/%zu] running %s...", i + 1, total, tests[i].name
		);
		if (tests[i].fn() != TEST_SUCCESS) {
			LOG(ERROR, "%s FAILED", tests[i].name);
			failed++;
		} else {
			LOG(INFO, "%s passed", tests[i].name);
		}
	}

	if (failed == 0) {
		LOG(INFO,
		    "=== All %zu fragment and GRE tests passed! ===",
		    total);
	} else {
		LOG(ERROR,
		    "=== %zu/%zu fragment and GRE tests failed ===",
		    failed,
		    total);
	}

	return failed == 0 ? TEST_SUCCESS : TEST_FAILED;
}
