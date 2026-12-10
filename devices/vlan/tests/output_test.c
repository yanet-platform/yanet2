/*
 * Egress length validation and published VLAN id of the vlan device.
 *
 * The 802.1Q tag sits at offset 14 and spans 4 bytes, so a tagged frame
 * needs 18 bytes in the head segment before its tag may be read or
 * rewritten. Pins both tag paths of the output handler on that boundary:
 * frames below it are dropped as malformed, frames from it up are
 * stripped or retagged, an untagged frame is forwarded unchanged or
 * grown by an injected tag, and a tag crossing an mbuf segment boundary
 * is dropped rather than read past the head segment. A frame the handler
 * rewrites must also leave reporting the VLAN id it now carries, the
 * value the device's output pipelines classify by; those scenarios run
 * the output entry of a published device the way a worker round does.
 */

#include <netinet/in.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_mbuf.h>

#include "api/agent.h"
#include "common/memory_address.h"
#include "common/test_assert.h"

#include "devices/vlan/api/controlplane.h"
#include "devices/vlan/dataplane/config.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/device/device.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/dataplane_ut/stages.h"
#include "lib/errors/errors.h"
#include "lib/logging/log.h"
#include "lib/utils/packet.h"

// The output tag the retag and inject paths write; distinct from the TCI
// the test frames arrive with, so a rewrite is observable.
#define VLAN_TEST_VLAN 100
#define VLAN_TEST_FRAME_TCI 0x0ABC
// The VLAN id of the tag the test frames arrive with, as the parser
// reports it.
#define VLAN_TEST_FRAME_VID (VLAN_TEST_FRAME_TCI & 0x0fff)
// The tag a double-tagged frame keeps when its outer tag is stripped. It
// carries priority bits, and its id differs from the outer one.
#define VLAN_TEST_INNER_TCI 0x5146
#define VLAN_TEST_INNER_VID (VLAN_TEST_INNER_TCI & 0x0fff)
// A configured vlan with a bit above the 12-bit VLAN id, around the id of
// the test output tag.
#define VLAN_TEST_WIDE_VLAN (0x1000 | VLAN_TEST_VLAN)
// Smallest frame carrying a full tag: Ethernet header plus 802.1Q header.
#define VLAN_TEST_TAGGED_MIN_LEN                                               \
	(sizeof(struct rte_ether_hdr) + sizeof(struct rte_vlan_hdr))
// Loop bound covering both sides of the old 28-byte boundary.
#define VLAN_TEST_TAGGED_MAX_LEN 28
// Untagged probe frame long enough to carry payload after the header.
#define VLAN_TEST_UNTAGGED_LEN 20
// Smallest frame the parser accepts as IPv4: an Ethernet header and a
// bare IPv4 header that names no transport header.
#define VLAN_TEST_IPV4_LEN                                                     \
	(sizeof(struct rte_ether_hdr) + sizeof(struct rte_ipv4_hdr))
// The same frame carrying the test tag.
#define VLAN_TEST_TAGGED_IPV4_LEN                                              \
	(VLAN_TEST_IPV4_LEN + sizeof(struct rte_vlan_hdr))
// Smallest double-tagged frame: an Ethernet header and two 802.1Q tags.
#define VLAN_TEST_DOUBLE_TAGGED_LEN                                            \
	(sizeof(struct rte_ether_hdr) + 2 * sizeof(struct rte_vlan_hdr))
// The empty output pipeline of the published devices: the frames their
// handler emits finish the entry untouched.
#define VLAN_TEST_EGRESS_PIPELINE "egress"
// The smallest headroom the inject path accepts: its prepend guard
// reserves room for the injected tag and for the packet descriptor
// sharing the buffer below the data.
#define VLAN_TEST_INJECT_HEADROOM                                              \
	(sizeof(struct packet) + sizeof(struct rte_vlan_hdr))

// The handler from the loaded vlan device type, as a worker resolves it.
static device_handler test_output_handler;
// One device context per output tag, wired the way a published
// generation presents them.
static struct device_ectx untagged_ectx;
static struct device_ectx tagged_ectx;

// The harness, and by index the published devices that the scenarios of
// the published id drive: each runs a device's output entry the way a
// worker round does.
static struct dataplane_ut *harness;
static uint16_t untagged_entry_id;
static uint16_t tagged_entry_id;
static uint16_t wide_entry_id;

// Fills an Ethernet header with position-distinct addresses, so a header
// moved by the wrong distance cannot reproduce the pattern.
static void
fill_ether_hdr(struct rte_ether_hdr *ether_hdr, uint16_t ether_type) {
	for (size_t idx = 0; idx < RTE_ETHER_ADDR_LEN; idx++) {
		ether_hdr->dst_addr.addr_bytes[idx] = (uint8_t)(0xA0 + idx);
		ether_hdr->src_addr.addr_bytes[idx] = (uint8_t)(0xB0 + idx);
	}
	ether_hdr->ether_type = rte_cpu_to_be_16(ether_type);
}

// Fills a frame of the requested length whose ethertype announces an
// 802.1Q tag; lengths below the 18-byte minimum leave the tag truncated,
// exactly as a malformed frame arrives.
static void
fill_tagged_frame(uint8_t *frame, size_t total_len) {
	fill_ether_hdr((struct rte_ether_hdr *)frame, RTE_ETHER_TYPE_VLAN);
	if (total_len >= VLAN_TEST_TAGGED_MIN_LEN) {
		struct rte_vlan_hdr *vlan_hdr =
			(struct rte_vlan_hdr *)(frame +
						sizeof(struct rte_ether_hdr));
		vlan_hdr->vlan_tci = rte_cpu_to_be_16(VLAN_TEST_FRAME_TCI);
		vlan_hdr->eth_proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	}
	for (size_t idx = VLAN_TEST_TAGGED_MIN_LEN; idx < total_len; idx++) {
		frame[idx] = (uint8_t)idx;
	}
}

// Fills an untagged IPv4 frame of the requested length with a position
// pattern as payload.
static void
fill_untagged_frame(uint8_t *frame, size_t total_len) {
	fill_ether_hdr((struct rte_ether_hdr *)frame, RTE_ETHER_TYPE_IPV4);
	for (size_t idx = sizeof(struct rte_ether_hdr); idx < total_len;
	     idx++) {
		frame[idx] = (uint8_t)idx;
	}
}

// Fills the smallest frame the parser accepts as tagged IPv4: the test
// tag ahead of a bare IPv4 header that names no transport header.
static void
fill_tagged_ipv4_frame(uint8_t frame[VLAN_TEST_TAGGED_IPV4_LEN]) {
	fill_tagged_frame(frame, VLAN_TEST_TAGGED_IPV4_LEN);

	struct rte_ipv4_hdr *ipv4_hdr =
		(struct rte_ipv4_hdr *)(frame + VLAN_TEST_TAGGED_MIN_LEN);
	memset(ipv4_hdr, 0, sizeof(*ipv4_hdr));
	ipv4_hdr->version_ihl = 0x45;
	ipv4_hdr->total_length = rte_cpu_to_be_16(sizeof(*ipv4_hdr));
	ipv4_hdr->time_to_live = 64;
	ipv4_hdr->next_proto_id = IPPROTO_ICMP;
}

// Fills the smallest double-tagged frame: the outer tag announces the
// inner one, which announces IPv4.
static void
fill_double_tagged_frame(uint8_t frame[VLAN_TEST_DOUBLE_TAGGED_LEN]) {
	fill_tagged_frame(frame, VLAN_TEST_DOUBLE_TAGGED_LEN);

	struct rte_vlan_hdr *outer_hdr =
		(struct rte_vlan_hdr *)(frame + sizeof(struct rte_ether_hdr));
	outer_hdr->eth_proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_VLAN);

	struct rte_vlan_hdr *inner_hdr = outer_hdr + 1;
	inner_hdr->vlan_tci = rte_cpu_to_be_16(VLAN_TEST_INNER_TCI);
	inner_hdr->eth_proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
}

// Builds one single-segment packet carrying a copy of the frame behind
// the given headroom. Returns 0, or -1 when the mbuf allocation fails.
static int
frame_packet(
	struct packet *packet,
	const uint8_t *frame,
	size_t frame_len,
	uint16_t headroom
) {
	struct rte_mbuf *mbuf = alloc_mbuf(headroom, (uint16_t)frame_len, 0);
	if (mbuf == NULL) {
		return -1;
	}
	memcpy(rte_pktmbuf_mtod(mbuf, uint8_t *), frame, frame_len);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	packet->data_len = packet_data_len(packet);
	return 0;
}

// Builds a single-segment packet carrying the frame with no headroom,
// parsed the way a worker hands it to the handler. Returns 0, or -1 when
// the mbuf allocation fails or the frame does not parse.
static int
parsed_frame_packet(
	struct packet *packet, const uint8_t *frame, size_t frame_len
) {
	if (frame_packet(packet, frame, frame_len, 0)) {
		return -1;
	}
	return parse_packet(packet);
}

// Builds a two-segment packet splitting the frame after the head length:
// the head mbuf ends there and the rest continues in a tight tail
// segment, so an access crossing the split reads past a segment. The
// parser verdict on the split frame is ignored: a header continuing in
// the tail is exactly the shape under test. Returns 0, or -1 when an
// mbuf allocation fails.
static int
split_frame_packet(
	struct packet *packet,
	const uint8_t *frame,
	size_t frame_len,
	size_t head_len
) {
	memset(packet, 0, sizeof(*packet));
	struct packet_info info = {
		.data = frame,
		.size = (uint16_t)frame_len,
	};
	uint16_t seg_sizes[2] = {
		(uint16_t)head_len,
		(uint16_t)(frame_len - head_len),
	};
	fill_packet_from_segments(packet, &info, seg_sizes, 2);
	return packet->mbuf != NULL ? 0 : -1;
}

// Where one egressed frame landed; the packet stays owned by the result
// for the caller to check and free.
struct vlan_egress_result {
	struct packet *packet;
	bool dropped;
};

// Egresses one frame through the vlan output handler of the given device
// context, reporting whether the handler emitted or dropped it.
static struct vlan_egress_result
vlan_egress(struct device_ectx *device_ectx, struct packet *packet) {
	struct packet_front front;
	packet_front_init(&front);
	packet_front_input(&front, packet);

	test_output_handler(NULL, device_ectx, &front);

	struct vlan_egress_result result;
	result.packet = packet_list_pop(&front.output);
	result.dropped = false;
	if (result.packet == NULL) {
		result.packet = packet_list_pop(&front.drop);
		result.dropped = result.packet != NULL;
	}
	return result;
}

// Checks the frame header still matches the fill pattern and carries the
// given ethertype.
static bool
frame_header_matches(struct rte_mbuf *mbuf, uint16_t ether_type) {
	struct rte_ether_hdr *ether_hdr =
		rte_pktmbuf_mtod(mbuf, struct rte_ether_hdr *);
	for (size_t idx = 0; idx < RTE_ETHER_ADDR_LEN; idx++) {
		if (ether_hdr->dst_addr.addr_bytes[idx] !=
			    (uint8_t)(0xA0 + idx) ||
		    ether_hdr->src_addr.addr_bytes[idx] !=
			    (uint8_t)(0xB0 + idx)) {
			return false;
		}
	}
	return ether_hdr->ether_type == rte_cpu_to_be_16(ether_type);
}

// Reads the TCI of a tagged frame; the frame must be at least the 18-byte
// minimum for the read to stay in bounds.
static uint16_t
frame_vlan_tci(struct rte_mbuf *mbuf) {
	struct rte_vlan_hdr *vlan_hdr = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_vlan_hdr *, sizeof(struct rte_ether_hdr)
	);
	return rte_be_to_cpu_16(vlan_hdr->vlan_tci);
}

// The index of a published device in the generation the harness runs, or
// UINT16_MAX when that generation does not carry it.
static uint16_t
published_device_id(const struct cp_device *cp_device) {
	struct config_gen_ectx *context = (struct config_gen_ectx *)
		dataplane_ut_published_ectx(harness, 0);
	if (context == NULL) {
		return UINT16_MAX;
	}

	for (uint64_t idx = 0; idx < context->device_count; idx++) {
		struct device_ectx *device_ectx =
			config_gen_ectx_get_device(context, idx);
		if (device_ectx != NULL &&
		    device_ectx->abs_cp_device == cp_device) {
			return (uint16_t)idx;
		}
	}
	return UINT16_MAX;
}

// Runs one packet through the output entry of the published vlan device at
// the given index the way a worker round does, and hands it back for the
// caller to check and free. Returns NULL when the entry did not run.
//
// A vlan device owns no port, so the frames its entry finishes land on the
// round's drop list beside the ones the handler dropped: the frame tells
// them apart.
static struct packet *
published_egress(uint16_t device_id, struct packet *packet) {
	struct packet_list input;
	packet_list_init(&input);
	packet_list_add(&input, packet);

	if (dataplane_ut_begin_round(harness, 0) != 0) {
		LOG(ERROR, "published_egress: begin_round failed");
		free_packet(packet);
		return NULL;
	}

	struct dataplane_ut_stage stage = {
		.worker_idx = 0,
		.device_id = device_id,
		.output = true,
	};
	struct dataplane_ut_round_result result;
	if (dataplane_ut_run_stage(harness, &stage, &input, &result) != 0) {
		LOG(ERROR, "published_egress: run_stage failed");
		dataplane_ut_round_result_free(&result);
		return NULL;
	}

	struct packet *egressed = packet_list_pop(&result.output);
	if (egressed == NULL) {
		egressed = packet_list_pop(&result.drop);
	}
	dataplane_ut_round_result_free(&result);
	return egressed;
}

static int
run_strip_truncated_tag_test(void) {
	// A frame announcing a tag it does not fully carry is malformed:
	// the strip path drops it instead of reading past the frame end.
	uint8_t frame[VLAN_TEST_TAGGED_MAX_LEN];
	for (size_t total_len = sizeof(struct rte_ether_hdr);
	     total_len < VLAN_TEST_TAGGED_MIN_LEN;
	     total_len++) {
		fill_tagged_frame(frame, total_len);
		struct packet packet;
		TEST_ASSERT_SUCCESS(
			frame_packet(&packet, frame, total_len, 0),
			"tagged frame build failed"
		);

		struct vlan_egress_result result =
			vlan_egress(&untagged_ectx, &packet);
		TEST_ASSERT(
			result.dropped,
			"strip path must drop a %zu-byte tagged frame",
			total_len
		);
		free_packet(result.packet);
	}
	return TEST_SUCCESS;
}

static int
run_strip_tagged_boundary_test(void) {
	// From the 18-byte minimum up, the strip path removes the tag: the
	// frame shrinks by the tag size and carries the ethertype the tag
	// held.
	uint8_t frame[VLAN_TEST_TAGGED_MAX_LEN];
	for (size_t total_len = VLAN_TEST_TAGGED_MIN_LEN;
	     total_len <= VLAN_TEST_TAGGED_MAX_LEN;
	     total_len++) {
		fill_tagged_frame(frame, total_len);
		struct packet packet;
		TEST_ASSERT_SUCCESS(
			frame_packet(&packet, frame, total_len, 0),
			"tagged frame build failed"
		);

		struct vlan_egress_result result =
			vlan_egress(&untagged_ectx, &packet);
		TEST_ASSERT(
			!result.dropped && result.packet != NULL,
			"strip path must emit a %zu-byte tagged frame",
			total_len
		);

		struct rte_mbuf *mbuf = packet_to_mbuf(result.packet);
		TEST_ASSERT_EQUAL(
			rte_pktmbuf_pkt_len(mbuf),
			(uint32_t)(total_len - sizeof(struct rte_vlan_hdr)),
			"strip path must shrink a %zu-byte tagged frame by the "
			"tag",
			total_len
		);
		TEST_ASSERT(
			frame_header_matches(mbuf, RTE_ETHER_TYPE_IPV4),
			"strip path must expose the ethertype the tag held on "
			"a %zu-byte frame",
			total_len
		);
		free_packet(result.packet);
	}
	return TEST_SUCCESS;
}

static int
run_retag_truncated_tag_test(void) {
	// A frame announcing a tag it does not fully carry is malformed:
	// the retag path drops it instead of touching an absent tag.
	uint8_t frame[VLAN_TEST_TAGGED_MAX_LEN];
	for (size_t total_len = sizeof(struct rte_ether_hdr);
	     total_len < VLAN_TEST_TAGGED_MIN_LEN;
	     total_len++) {
		fill_tagged_frame(frame, total_len);
		struct packet packet;
		TEST_ASSERT_SUCCESS(
			frame_packet(&packet, frame, total_len, 0),
			"tagged frame build failed"
		);

		struct vlan_egress_result result =
			vlan_egress(&tagged_ectx, &packet);
		TEST_ASSERT(
			result.dropped,
			"retag path must drop a %zu-byte tagged frame",
			total_len
		);
		free_packet(result.packet);
	}
	return TEST_SUCCESS;
}

static int
run_retag_tagged_boundary_test(void) {
	// From the 18-byte minimum up, the retag path rewrites the TCI and
	// leaves the frame length and ethertype untouched.
	uint8_t frame[VLAN_TEST_TAGGED_MAX_LEN];
	for (size_t total_len = VLAN_TEST_TAGGED_MIN_LEN;
	     total_len <= VLAN_TEST_TAGGED_MAX_LEN;
	     total_len++) {
		fill_tagged_frame(frame, total_len);
		struct packet packet;
		TEST_ASSERT_SUCCESS(
			frame_packet(&packet, frame, total_len, 0),
			"tagged frame build failed"
		);

		struct vlan_egress_result result =
			vlan_egress(&tagged_ectx, &packet);
		TEST_ASSERT(
			!result.dropped && result.packet != NULL,
			"retag path must emit a %zu-byte tagged frame",
			total_len
		);

		struct rte_mbuf *mbuf = packet_to_mbuf(result.packet);
		TEST_ASSERT_EQUAL(
			rte_pktmbuf_pkt_len(mbuf),
			(uint32_t)total_len,
			"retag path must keep the %zu-byte frame length",
			total_len
		);
		TEST_ASSERT(
			frame_header_matches(mbuf, RTE_ETHER_TYPE_VLAN),
			"retag path must keep the tagged ethertype on a "
			"%zu-byte frame",
			total_len
		);
		TEST_ASSERT_EQUAL(
			frame_vlan_tci(mbuf),
			(uint16_t)VLAN_TEST_VLAN,
			"retag path must set the configured TCI on a %zu-byte "
			"frame",
			total_len
		);
		free_packet(result.packet);
	}
	return TEST_SUCCESS;
}

static int
run_untagged_passthrough_test(void) {
	// An untagged frame egressing an untagged device is forwarded
	// byte-for-byte unchanged.
	uint8_t frame[VLAN_TEST_UNTAGGED_LEN];
	fill_untagged_frame(frame, VLAN_TEST_UNTAGGED_LEN);
	struct packet packet;
	TEST_ASSERT_SUCCESS(
		frame_packet(&packet, frame, VLAN_TEST_UNTAGGED_LEN, 0),
		"untagged frame build failed"
	);

	struct vlan_egress_result result = vlan_egress(&untagged_ectx, &packet);
	TEST_ASSERT(
		!result.dropped && result.packet != NULL,
		"untagged device must emit an untagged frame"
	);

	struct rte_mbuf *mbuf = packet_to_mbuf(result.packet);
	TEST_ASSERT_EQUAL(
		rte_pktmbuf_pkt_len(mbuf),
		(uint32_t)VLAN_TEST_UNTAGGED_LEN,
		"untagged device must not change the frame length"
	);
	TEST_ASSERT(
		memcmp(rte_pktmbuf_mtod(mbuf, uint8_t *), frame, sizeof(frame)
		) == 0,
		"untagged device must not change any frame byte"
	);
	free_packet(result.packet);
	return TEST_SUCCESS;
}

static int
run_inject_tag_test(void) {
	// An untagged frame egressing a tagged device gains a tag: the frame
	// grows by the tag size, the tag carries the configured TCI and the
	// ethertype the header held, and the payload shifts with it.
	uint8_t frame[VLAN_TEST_UNTAGGED_LEN];
	fill_untagged_frame(frame, VLAN_TEST_UNTAGGED_LEN);
	struct packet packet;
	TEST_ASSERT_SUCCESS(
		frame_packet(
			&packet,
			frame,
			VLAN_TEST_UNTAGGED_LEN,
			VLAN_TEST_INJECT_HEADROOM
		),
		"untagged frame build failed"
	);

	struct vlan_egress_result result = vlan_egress(&tagged_ectx, &packet);
	TEST_ASSERT(
		!result.dropped && result.packet != NULL,
		"tagged device must emit an injected untagged frame"
	);

	struct rte_mbuf *mbuf = packet_to_mbuf(result.packet);
	TEST_ASSERT_EQUAL(
		rte_pktmbuf_pkt_len(mbuf),
		(uint32_t)(VLAN_TEST_UNTAGGED_LEN + sizeof(struct rte_vlan_hdr)
		),
		"tag injection must grow the frame by the tag size"
	);
	TEST_ASSERT(
		frame_header_matches(mbuf, RTE_ETHER_TYPE_VLAN),
		"tag injection must set the tagged ethertype"
	);
	TEST_ASSERT_EQUAL(
		frame_vlan_tci(mbuf),
		(uint16_t)VLAN_TEST_VLAN,
		"tag injection must set the configured TCI"
	);
	struct rte_vlan_hdr *vlan_hdr = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_vlan_hdr *, sizeof(struct rte_ether_hdr)
	);
	TEST_ASSERT_EQUAL(
		rte_be_to_cpu_16(vlan_hdr->eth_proto),
		(uint16_t)RTE_ETHER_TYPE_IPV4,
		"injected tag must carry the ethertype the header held"
	);
	TEST_ASSERT(
		memcmp(rte_pktmbuf_mtod(mbuf, uint8_t *) +
			       VLAN_TEST_TAGGED_MIN_LEN,
		       frame + sizeof(struct rte_ether_hdr),
		       VLAN_TEST_UNTAGGED_LEN - sizeof(struct rte_ether_hdr)) ==
			0,
		"tag injection must keep the payload after the tag"
	);
	free_packet(result.packet);
	return TEST_SUCCESS;
}

// Egresses tagged frames split so the tag straddles the segment boundary
// at both ends of the accepted length range, asserting every one is
// dropped for the given path.
static int
run_split_drop_cases(struct device_ectx *device_ectx, const char *path) {
	uint8_t frame[VLAN_TEST_TAGGED_MAX_LEN];
	const size_t head_lens[] = {
		sizeof(struct rte_ether_hdr),
		VLAN_TEST_TAGGED_MIN_LEN - 1,
	};
	const size_t total_lens[] = {
		VLAN_TEST_TAGGED_MIN_LEN,
		VLAN_TEST_TAGGED_MAX_LEN,
	};
	for (size_t head_idx = 0;
	     head_idx < sizeof(head_lens) / sizeof(head_lens[0]);
	     head_idx++) {
		for (size_t total_idx = 0;
		     total_idx < sizeof(total_lens) / sizeof(total_lens[0]);
		     total_idx++) {
			size_t total_len = total_lens[total_idx];
			fill_tagged_frame(frame, total_len);
			struct packet packet;
			TEST_ASSERT_SUCCESS(
				split_frame_packet(
					&packet,
					frame,
					total_len,
					head_lens[head_idx]
				),
				"split tagged frame build failed"
			);

			struct vlan_egress_result result =
				vlan_egress(device_ectx, &packet);
			TEST_ASSERT(
				result.dropped,
				"%s must drop a %zu-byte frame split after %zu "
				"bytes",
				path,
				total_len,
				head_lens[head_idx]
			);
			free_packet(result.packet);
		}
	}
	return TEST_SUCCESS;
}

static int
run_strip_split_tag_test(void) {
	// A tag crossing the segment boundary is unreachable: the strip
	// path drops the frame instead of reading past the head segment.
	return run_split_drop_cases(&untagged_ectx, "strip path");
}

static int
run_retag_split_tag_test(void) {
	// A tag crossing the segment boundary is unreachable: the retag
	// path drops the frame instead of writing past the head segment.
	return run_split_drop_cases(&tagged_ectx, "retag path");
}

static int
run_strip_chained_tag_in_head_test(void) {
	// A tag fully inside the head segment is stripped even when the
	// frame continues in another segment.
	uint8_t frame[VLAN_TEST_TAGGED_MAX_LEN];
	size_t total_len = VLAN_TEST_TAGGED_MIN_LEN + 4;
	fill_tagged_frame(frame, total_len);
	struct packet packet;
	TEST_ASSERT_SUCCESS(
		split_frame_packet(
			&packet, frame, total_len, VLAN_TEST_TAGGED_MIN_LEN
		),
		"split tagged frame build failed"
	);

	struct vlan_egress_result result = vlan_egress(&untagged_ectx, &packet);
	TEST_ASSERT(
		!result.dropped && result.packet != NULL,
		"strip path must emit a split frame whose tag sits in the head"
	);

	struct rte_mbuf *mbuf = packet_to_mbuf(result.packet);
	TEST_ASSERT_EQUAL(
		rte_pktmbuf_pkt_len(mbuf),
		(uint32_t)(total_len - sizeof(struct rte_vlan_hdr)),
		"strip path must shrink a split frame by the tag"
	);
	TEST_ASSERT_EQUAL(
		mbuf->nb_segs,
		(uint16_t)2,
		"strip path must keep the segment chain"
	);
	TEST_ASSERT(
		frame_header_matches(mbuf, RTE_ETHER_TYPE_IPV4),
		"strip path must expose the ethertype the tag held in a split "
		"frame"
	);
	free_packet(result.packet);
	return TEST_SUCCESS;
}

static int
run_strip_reports_untagged_test(void) {
	// A frame stripped of its only tag leaves the device reporting no
	// VLAN, the id its output pipelines classify by.
	uint8_t frame[VLAN_TEST_TAGGED_IPV4_LEN];
	fill_tagged_ipv4_frame(frame);
	struct packet packet;
	TEST_ASSERT_SUCCESS(
		parsed_frame_packet(&packet, frame, sizeof(frame)),
		"tagged IPv4 frame build failed"
	);
	TEST_ASSERT_EQUAL(
		packet.vlan,
		(uint16_t)VLAN_TEST_FRAME_VID,
		"a parsed tagged frame must report the id of its tag"
	);

	struct packet *egressed = published_egress(untagged_entry_id, &packet);
	TEST_ASSERT_NOT_NULL(
		egressed, "the untagged device must return a tagged IPv4 frame"
	);
	TEST_ASSERT_EQUAL(
		rte_pktmbuf_pkt_len(packet_to_mbuf(egressed)),
		(uint32_t)VLAN_TEST_IPV4_LEN,
		"the untagged device must strip the tag of a tagged IPv4 "
		"frame"
	);
	TEST_ASSERT_EQUAL(
		egressed->vlan,
		(uint16_t)0,
		"strip path must report a frame stripped of its only tag as "
		"untagged"
	);
	free_packet(egressed);
	return TEST_SUCCESS;
}

static int
run_strip_double_tag_reports_inner_test(void) {
	// A double-tagged frame loses its outer tag only, so the device
	// reports the id of the tag left in its place, without the priority
	// bits that tag carries.
	uint8_t frame[VLAN_TEST_DOUBLE_TAGGED_LEN];
	fill_double_tagged_frame(frame);
	struct packet packet;
	TEST_ASSERT_SUCCESS(
		parsed_frame_packet(&packet, frame, sizeof(frame)),
		"double-tagged frame build failed"
	);
	TEST_ASSERT_EQUAL(
		packet.vlan,
		(uint16_t)VLAN_TEST_FRAME_VID,
		"a parsed double-tagged frame must report the id of its outer "
		"tag"
	);

	struct packet *egressed = published_egress(untagged_entry_id, &packet);
	TEST_ASSERT_NOT_NULL(
		egressed,
		"the untagged device must return a double-tagged frame"
	);
	TEST_ASSERT_EQUAL(
		rte_pktmbuf_pkt_len(packet_to_mbuf(egressed)),
		(uint32_t)VLAN_TEST_TAGGED_MIN_LEN,
		"strip path must shrink a double-tagged frame by one tag"
	);
	TEST_ASSERT_EQUAL(
		egressed->vlan,
		(uint16_t)VLAN_TEST_INNER_VID,
		"strip path must report the id of the tag left on a "
		"double-tagged frame"
	);
	free_packet(egressed);
	return TEST_SUCCESS;
}

static int
run_retag_reports_device_vlan_test(void) {
	// A frame retagged with the device's VLAN leaves reporting that id,
	// not the one it arrived with.
	uint8_t frame[VLAN_TEST_TAGGED_IPV4_LEN];
	fill_tagged_ipv4_frame(frame);
	struct packet packet;
	TEST_ASSERT_SUCCESS(
		parsed_frame_packet(&packet, frame, sizeof(frame)),
		"tagged IPv4 frame build failed"
	);
	TEST_ASSERT_EQUAL(
		packet.vlan,
		(uint16_t)VLAN_TEST_FRAME_VID,
		"a parsed tagged frame must report the id of its tag"
	);

	struct packet *egressed = published_egress(tagged_entry_id, &packet);
	TEST_ASSERT_NOT_NULL(
		egressed, "the tagged device must return a tagged IPv4 frame"
	);
	TEST_ASSERT_EQUAL(
		frame_vlan_tci(packet_to_mbuf(egressed)),
		(uint16_t)VLAN_TEST_VLAN,
		"retag path must write its VLAN into the tag"
	);
	TEST_ASSERT_EQUAL(
		egressed->vlan,
		(uint16_t)VLAN_TEST_VLAN,
		"retag path must report the id it wrote into the tag"
	);
	free_packet(egressed);
	return TEST_SUCCESS;
}

static int
run_inject_reports_device_vlan_test(void) {
	// A frame that gains the device's tag leaves reporting the injected
	// id, not the untagged state it arrived in.
	uint8_t frame[VLAN_TEST_UNTAGGED_LEN];
	fill_untagged_frame(frame, VLAN_TEST_UNTAGGED_LEN);
	struct packet packet;
	TEST_ASSERT_SUCCESS(
		frame_packet(
			&packet,
			frame,
			VLAN_TEST_UNTAGGED_LEN,
			VLAN_TEST_INJECT_HEADROOM
		),
		"untagged frame build failed"
	);

	struct packet *egressed = published_egress(tagged_entry_id, &packet);
	TEST_ASSERT_NOT_NULL(
		egressed, "the tagged device must return an untagged frame"
	);
	TEST_ASSERT_EQUAL(
		rte_pktmbuf_pkt_len(packet_to_mbuf(egressed)),
		(uint32_t)(VLAN_TEST_UNTAGGED_LEN + sizeof(struct rte_vlan_hdr)
		),
		"tag injection must grow the frame by the tag size"
	);
	TEST_ASSERT_EQUAL(
		egressed->vlan,
		(uint16_t)VLAN_TEST_VLAN,
		"tag injection must report the injected id"
	);
	free_packet(egressed);
	return TEST_SUCCESS;
}

static int
run_inject_reports_twelve_bit_id_test(void) {
	// A configured vlan with bits above the 12-bit id is written into
	// the tag whole, and the packet reports that id alone.
	uint8_t frame[VLAN_TEST_UNTAGGED_LEN];
	fill_untagged_frame(frame, VLAN_TEST_UNTAGGED_LEN);
	struct packet packet;
	TEST_ASSERT_SUCCESS(
		frame_packet(
			&packet,
			frame,
			VLAN_TEST_UNTAGGED_LEN,
			VLAN_TEST_INJECT_HEADROOM
		),
		"untagged frame build failed"
	);

	struct packet *egressed = published_egress(wide_entry_id, &packet);
	TEST_ASSERT_NOT_NULL(
		egressed,
		"the device with a vlan above the 12-bit id must return an "
		"untagged frame"
	);
	TEST_ASSERT_EQUAL(
		frame_vlan_tci(packet_to_mbuf(egressed)),
		(uint16_t)VLAN_TEST_WIDE_VLAN,
		"tag injection must write the configured vlan into the tag "
		"whole"
	);
	TEST_ASSERT_EQUAL(
		egressed->vlan,
		(uint16_t)VLAN_TEST_VLAN,
		"tag injection must report the 12-bit id of the configured vlan"
	);
	free_packet(egressed);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	const char *devs_to_load[] = {"vlan"};
	struct dataplane_ut_config ut_cfg = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices_to_load = devs_to_load,
		.devices_to_load_count = 1,
	};

	struct dataplane_ut *ut = dataplane_ut_new(&ut_cfg);
	TEST_ASSERT_NOT_NULL(ut, "dataplane_ut_new failed");
	struct yanet_shm *shm = dataplane_ut_shm(ut);
	TEST_ASSERT_NOT_NULL(shm, "dataplane_ut_shm failed");

	yanet_error *err = NULL;
	struct agent *agent = agent_attach(shm, 0, "vlan-test", 1u << 22, &err);
	TEST_ASSERT_NOT_NULL(
		agent,
		"agent_attach failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	// One vlan device per output tag, created through the control-plane
	// API so the handler sees the published configuration shape.
	struct cp_device_vlan_config *untagged_cfg =
		cp_device_vlan_config_new("vlan-untagged", 1, 1, 0, &err);
	TEST_ASSERT_NOT_NULL(untagged_cfg, "untagged config new failed");
	struct cp_device *untagged_device =
		cp_device_vlan_new(agent, untagged_cfg, &err);
	cp_device_vlan_config_free(untagged_cfg);
	TEST_ASSERT_NOT_NULL(untagged_device, "untagged device new failed");

	struct cp_device_vlan_config *tagged_cfg = cp_device_vlan_config_new(
		"vlan-tagged", 1, 1, VLAN_TEST_VLAN, &err
	);
	TEST_ASSERT_NOT_NULL(tagged_cfg, "tagged config new failed");
	struct cp_device *tagged_device =
		cp_device_vlan_new(agent, tagged_cfg, &err);
	cp_device_vlan_config_free(tagged_cfg);
	TEST_ASSERT_NOT_NULL(tagged_device, "tagged device new failed");

	memset(&untagged_ectx, 0, sizeof(untagged_ectx));
	untagged_ectx.abs_cp_device = untagged_device;
	memset(&tagged_ectx, 0, sizeof(tagged_ectx));
	tagged_ectx.abs_cp_device = tagged_device;

	struct dp_config *dp_config = yanet_shm_dp_config(shm, 0);
	uint64_t device_idx;
	TEST_ASSERT_EQUAL(
		dp_config_lookup_device(dp_config, "vlan", &device_idx),
		0,
		"the vlan device type must be loaded"
	);
	struct dp_device *dp_devices = ADDR_OF(&dp_config->dp_devices);
	test_output_handler = dp_devices[device_idx].output_handler;
	TEST_ASSERT_NOT_NULL(
		test_output_handler, "vlan device type has no output handler"
	);

	// Twins of the two devices above and of a wide one, published with an
	// empty output pipeline so their scenarios run the output entry the
	// way a worker round does. They stay with their generation: only the
	// dangling devices are released below.
	const struct {
		const char *name;
		uint16_t vlan;
	} published[] = {
		{"vlan-published-untagged", 0},
		{"vlan-published-tagged", VLAN_TEST_VLAN},
		{"vlan-published-wide", VLAN_TEST_WIDE_VLAN},
	};
	const size_t published_count = sizeof(published) / sizeof(published[0]);
	struct cp_pipeline_config *egress_pipeline =
		cp_pipeline_config_create(VLAN_TEST_EGRESS_PIPELINE, 0);
	TEST_ASSERT_NOT_NULL(
		egress_pipeline, "egress pipeline allocation failed"
	);
	struct cp_pipeline_config *pipelines[] = {egress_pipeline};
	TEST_ASSERT_SUCCESS(
		agent_update_pipelines(agent, 1, pipelines, &err),
		"pipeline update failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_pipeline_config_free(egress_pipeline);

	struct cp_device
		*published_devices[sizeof(published) / sizeof(published[0])];
	for (size_t idx = 0; idx < published_count; idx++) {
		struct cp_device_vlan_config *config =
			cp_device_vlan_config_new(
				published[idx].name,
				0,
				1,
				published[idx].vlan,
				&err
			);
		TEST_ASSERT_NOT_NULL(config, "published config new failed");
		TEST_ASSERT_SUCCESS(
			cp_device_vlan_config_set_output_pipeline(
				config, 0, VLAN_TEST_EGRESS_PIPELINE, 1
			),
			"published device pipeline setup failed"
		);
		published_devices[idx] =
			cp_device_vlan_new(agent, config, &err);
		cp_device_vlan_config_free(config);
		TEST_ASSERT_NOT_NULL(
			published_devices[idx], "published device new failed"
		);
	}
	TEST_ASSERT_SUCCESS(
		agent_update_devices(
			agent, published_count, published_devices, &err
		),
		"device update failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	harness = ut;
	untagged_entry_id = published_device_id(published_devices[0]);
	tagged_entry_id = published_device_id(published_devices[1]);
	wide_entry_id = published_device_id(published_devices[2]);
	TEST_ASSERT(
		untagged_entry_id != UINT16_MAX,
		"the published generation must carry the untagged device"
	);
	TEST_ASSERT(
		tagged_entry_id != UINT16_MAX,
		"the published generation must carry the tagged device"
	);
	TEST_ASSERT(
		wide_entry_id != UINT16_MAX,
		"the published generation must carry the wide device"
	);

	int res = run_strip_truncated_tag_test();
	if (res == TEST_SUCCESS) {
		res = run_strip_tagged_boundary_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_retag_truncated_tag_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_retag_tagged_boundary_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_untagged_passthrough_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_inject_tag_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_strip_split_tag_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_retag_split_tag_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_strip_chained_tag_in_head_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_strip_reports_untagged_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_strip_double_tag_reports_inner_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_retag_reports_device_vlan_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_inject_reports_device_vlan_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_inject_reports_twelve_bit_id_test();
	}

	TEST_ASSERT_EQUAL(
		cp_device_vlan_free(untagged_device, &err),
		0,
		"a dangling untagged device must destroy on release"
	);
	TEST_ASSERT_EQUAL(
		cp_device_vlan_free(tagged_device, &err),
		0,
		"a dangling tagged device must destroy on release"
	);

	agent_detach(agent);
	dataplane_ut_free(ut);

	return (res == TEST_SUCCESS) ? 0 : 1;
}
