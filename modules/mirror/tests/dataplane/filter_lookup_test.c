// The network address getters of the mirror classifiers read an address of a
// chained packet only while it lies wholly in the head segment.
//
// The worker refuses a chained mbuf before any module sees one, and the
// dataplane harness refuses a chain as the input of a round, so no round
// carries one to the getters: the test chains the mbufs itself. The head
// segment keeps the bytes of the whole frame past its data, so a getter
// reading past the data would return the real address in place of zero.

#include <netinet/in.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include <rte_byteorder.h>
#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_udp.h>

#include "common/test_assert.h"

#include "lib/dataplane/packet/packet.h"
#include "lib/logging/log.h"
#include "lib/utils/packet.h"

#include "modules/mirror/dataplane/filter_lookup.h"

// The bytes of a frame that end at the given offset of its network header.
#define HEAD_AT(offset) ((uint16_t)(sizeof(struct rte_ether_hdr) + (offset)))

// One cut of a frame: the bytes that stay in the head segment, and whether
// each address lies wholly in them.
struct cut {
	const char *name;
	uint16_t head;
	bool src_in_head;
	bool dst_in_head;
};

// A frame of a UDP packet and the getter of its address family.
struct sample {
	const uint8_t *src;
	const uint8_t *dst;
	uint16_t addr_len;
	uint16_t frame_len;
	// Aligned as a packet buffer is: the frame's headers are written
	// through pointers to their types.
	_Alignas(16) uint8_t
		frame[sizeof(struct rte_ether_hdr) +
		      sizeof(struct rte_ipv6_hdr) + sizeof(struct rte_udp_hdr)];
	void (*get)(
		const struct packet **packets,
		uint8_t *src_addrs,
		uint8_t *dst_addrs,
		uint32_t packet_count
	);
};

// Gathers the addresses as the IPv4 classifier does, each one as the four
// bytes of the network header.
static void
get_net4(
	const struct packet **packets,
	uint8_t *src_addrs,
	uint8_t *dst_addrs,
	uint32_t packet_count
) {
	uint32_t src_words[1];
	uint32_t dst_words[1];

	mirror_packet_get_net4_batch(
		packets, src_words, dst_words, packet_count
	);
	memcpy(src_addrs, src_words, NET4_LEN);
	memcpy(dst_addrs, dst_words, NET4_LEN);
}

// Gathers the addresses as the IPv6 classifier does.
static void
get_net6(
	const struct packet **packets,
	uint8_t *src_addrs,
	uint8_t *dst_addrs,
	uint32_t packet_count
) {
	mirror_packet_get_net6_batch(
		packets, src_addrs, dst_addrs, packet_count
	);
}

// Writes the frame of a UDP packet of the family given into the sample and
// notes the addresses the cuts of the frame refer to.
static void
fill_sample(
	struct sample *sample, bool net6, const uint8_t *src, const uint8_t *dst
) {
	uint8_t *frame = sample->frame;

	memset(sample->frame, 0, sizeof(sample->frame));
	sample->src = src;
	sample->dst = dst;
	sample->addr_len = net6 ? NET6_LEN : NET4_LEN;
	sample->get = net6 ? get_net6 : get_net4;

	struct rte_ether_hdr *eth = (struct rte_ether_hdr *)frame;
	eth->ether_type = rte_cpu_to_be_16(
		net6 ? RTE_ETHER_TYPE_IPV6 : RTE_ETHER_TYPE_IPV4
	);

	uint16_t len = sizeof(struct rte_ether_hdr);
	if (net6) {
		struct rte_ipv6_hdr *ip = (struct rte_ipv6_hdr *)(frame + len);
		ip->vtc_flow = rte_cpu_to_be_32(0x60000000);
		ip->payload_len = rte_cpu_to_be_16(sizeof(struct rte_udp_hdr));
		ip->proto = IPPROTO_UDP;
		ip->hop_limits = 64;
		memcpy(&ip->src_addr, src, NET6_LEN);
		memcpy(&ip->dst_addr, dst, NET6_LEN);
		len += sizeof(struct rte_ipv6_hdr);
	} else {
		struct rte_ipv4_hdr *ip = (struct rte_ipv4_hdr *)(frame + len);
		ip->version_ihl = 0x45;
		ip->total_length = rte_cpu_to_be_16(
			sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_udp_hdr)
		);
		ip->time_to_live = 64;
		ip->next_proto_id = IPPROTO_UDP;
		memcpy(&ip->src_addr, src, NET4_LEN);
		memcpy(&ip->dst_addr, dst, NET4_LEN);
		len += sizeof(struct rte_ipv4_hdr);
	}

	struct rte_udp_hdr *udp = (struct rte_udp_hdr *)(frame + len);
	udp->src_port = rte_cpu_to_be_16(12345);
	udp->dst_port = rte_cpu_to_be_16(80);
	udp->dgram_len = rte_cpu_to_be_16(sizeof(*udp));
	sample->frame_len = len + sizeof(*udp);
}

// Parses the frame as a packet of the head segment and, when the cut leaves
// bytes, one more segment.
//
// The head mbuf is allocated for the whole frame and trimmed to the head
// length, so its buffer keeps the rest of the frame past its data. A frame
// that does not parse is released and leaves no mbuf behind.
static int
parse_chained_packet(
	struct packet *packet,
	const uint8_t *frame,
	uint16_t frame_len,
	uint16_t head_len
) {
	struct rte_mbuf *head = alloc_mbuf(0, frame_len, 0);
	if (head == NULL) {
		return -1;
	}

	uint16_t tail_len = (uint16_t)(frame_len - head_len);
	struct rte_mbuf *tail = NULL;
	if (tail_len != 0) {
		tail = alloc_mbuf(0, tail_len, 0);
		if (tail == NULL) {
			free(head);
			return -1;
		}
	}

	memcpy(rte_pktmbuf_mtod(head, uint8_t *), frame, frame_len);
	rte_pktmbuf_trim(head, tail_len);
	if (tail != NULL) {
		memcpy(rte_pktmbuf_mtod(tail, uint8_t *),
		       frame + head_len,
		       tail_len);
		rte_pktmbuf_chain(head, tail);
	}

	memset(packet, 0, sizeof(*packet));
	packet->mbuf = head;
	if (parse_packet(packet) != 0) {
		free_packet(packet);
		packet->mbuf = NULL;
		return -1;
	}
	return 0;
}

// Offers the frame cut at the head length to the getter and compares both
// addresses returned with those of the head segment, zero in place of an
// absent one.
static int
check_cut(const struct sample *sample, const struct cut *cut) {
	struct packet packet;
	TEST_ASSERT_SUCCESS(
		parse_chained_packet(
			&packet, sample->frame, sample->frame_len, cut->head
		),
		"%s: the chained packet parses",
		cut->name
	);

	uint8_t src[NET6_LEN] = {0};
	uint8_t dst[NET6_LEN] = {0};
	const struct packet *packets[] = {&packet};
	sample->get(packets, src, dst, 1);
	free_packet(&packet);

	static const uint8_t absent[NET6_LEN];
	TEST_ASSERT(
		memcmp(src,
		       cut->src_in_head ? sample->src : absent,
		       sample->addr_len) == 0,
		"%s: the source address",
		cut->name
	);
	TEST_ASSERT(
		memcmp(dst,
		       cut->dst_in_head ? sample->dst : absent,
		       sample->addr_len) == 0,
		"%s: the destination address",
		cut->name
	);
	return TEST_SUCCESS;
}

static int
check_cuts(const struct sample *sample, const struct cut *cuts, size_t count) {
	for (size_t idx = 0; idx < count; ++idx) {
		LOG(INFO, "checking %s", cuts[idx].name);
		TEST_ASSERT_SUCCESS(
			check_cut(sample, &cuts[idx]),
			"cut %zu of the frame",
			idx
		);
	}
	return TEST_SUCCESS;
}

// Verifies that an IPv4 address of a chained packet is read only while it
// lies wholly in the head segment, zero standing in for it otherwise.
static int
run_net4_addresses_test(void) {
	static const uint8_t src[NET4_LEN] = {10, 1, 0, 1};
	static const uint8_t dst[NET4_LEN] = {10, 2, 0, 1};
	// The cuts right before each address and after the whole frame.
	const uint16_t before_src =
		HEAD_AT(offsetof(struct rte_ipv4_hdr, src_addr));
	const uint16_t before_dst =
		HEAD_AT(offsetof(struct rte_ipv4_hdr, dst_addr));
	const uint16_t whole =
		HEAD_AT(sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_udp_hdr)
		);
	const struct cut cuts[] = {
		{"whole frame", whole, true, true},
		{"both addresses in the second segment",
		 before_src,
		 false,
		 false},
		{"source cut across the segments",
		 before_src + NET4_LEN - 1,
		 false,
		 false},
		{"destination in the second segment", before_dst, true, false},
		{"destination cut across the segments",
		 before_dst + NET4_LEN - 1,
		 true,
		 false},
		{"transport header cut across the segments",
		 before_dst + NET4_LEN + 4,
		 true,
		 true},
	};
	struct sample sample;

	fill_sample(&sample, false, src, dst);
	return check_cuts(&sample, cuts, sizeof(cuts) / sizeof(cuts[0]));
}

// Verifies that an IPv6 address of a chained packet is read only while it
// lies wholly in the head segment, zero standing in for it otherwise.
static int
run_net6_addresses_test(void) {
	static const uint8_t src[NET6_LEN] = {
		0x20, 0x01, 0x0d, 0xb8, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1
	};
	static const uint8_t dst[NET6_LEN] = {
		0x20, 0x01, 0x0d, 0xb8, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2
	};
	// The cuts right before each address and after the whole frame.
	const uint16_t before_src =
		HEAD_AT(offsetof(struct rte_ipv6_hdr, src_addr));
	const uint16_t before_dst =
		HEAD_AT(offsetof(struct rte_ipv6_hdr, dst_addr));
	const uint16_t whole =
		HEAD_AT(sizeof(struct rte_ipv6_hdr) + sizeof(struct rte_udp_hdr)
		);
	const struct cut cuts[] = {
		{"whole frame", whole, true, true},
		{"both addresses in the second segment",
		 before_src,
		 false,
		 false},
		{"source cut across the segments",
		 before_src + NET6_LEN - 1,
		 false,
		 false},
		{"destination in the second segment", before_dst, true, false},
		{"destination cut across the segments",
		 before_dst + NET6_LEN - 1,
		 true,
		 false},
		{"transport header cut across the segments",
		 before_dst + NET6_LEN + 4,
		 true,
		 true},
	};
	struct sample sample;

	fill_sample(&sample, true, src, dst);
	return check_cuts(&sample, cuts, sizeof(cuts) / sizeof(cuts[0]));
}

int
main(void) {
	log_enable_name("info");

	struct {
		const char *name;
		int (*fn)(void);
	} tests[] = {
		{"net4 address absent from the head segment reads as zero",
		 run_net4_addresses_test},
		{"net6 address absent from the head segment reads as zero",
		 run_net6_addresses_test},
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

	return failed == 0 ? TEST_SUCCESS : TEST_FAILED;
}
