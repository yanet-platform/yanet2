/*
 * Pdump capture onto a ring object.
 *
 * Pins the producer contract: one publish per handler call, no seqno gap
 * across a filtered packet, a record payload laid out as the 32-byte
 * pdump metadata followed by the captured bytes, mode selecting which
 * queue's packets a config captures and tags, and a missing ring link
 * leaving capture disabled without touching any ring. An oversize record
 * is not covered here: it is unreachable in production (bind refuses
 * rings under PDUMP_MIN_RING_CAPACITY), and tests/common/ring_test.c
 * already pins that a refused record writes nothing and takes no seqno.
 * Pins too the native code of the filter: its verdicts are libpcap's, whole
 * frames and segmented alike, and its call of the packet read helper finds
 * the stack aligned; a program the code generator misencodes, and one the
 * verifier refuses, stays interpreted; the code follows the generations
 * carrying its config, belongs to that filter alone, is bounded per
 * dataplane, and never makes a commit read the instance of a harness
 * already freed.
 */

#include <stdatomic.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>

#include <rte_bpf.h>
#include <rte_eal.h>
#include <rte_mbuf.h>

#include "common/ring.h"
#include "common/strutils.h"
#include "common/test_assert.h"

#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"
#include "lib/logging/log.h"

#include "modules/pdump/dataplane/config.h"
#include "modules/pdump/dataplane/dataplane.h"
#include "modules/pdump/dataplane/filter_code.h"
#include "modules/pdump/dataplane/record.h"

#include "objects/ring/api/ring_object.h"

#include "fixture.h"

#define PDUMP_TEST_RING_CAPACITY 4096u
#define PDUMP_TEST_RX_DEVICE_ID 7
#define PDUMP_TEST_TX_DEVICE_ID 9
#define PDUMP_TEST_WORKER_COUNT 2
#define PDUMP_TEST_MAX_RECORDS 64
// Capture length cap of a fixture the filter tests build.
#define PDUMP_TEST_SNAPLEN 128u

static void
run_handler(struct pdump_test_fixture *fx, struct packet_front *pf) {
	fx->module->handler(&fx->dp_worker, &fx->module_ectx, pf);
}

// Interpreter calls the packet path made.
//
// The native code and the interpreter agree on every verdict, so the calls
// are what tells which of the two ran a context's packets. The test links
// with the calls wrapped.
static unsigned long interpreter_calls;

uint64_t
__real_rte_bpf_exec(const struct rte_bpf *bpf, void *arg);

uint64_t
__wrap_rte_bpf_exec(const struct rte_bpf *bpf, void *arg) {
	++interpreter_calls;
	return __real_rte_bpf_exec(bpf, arg);
}

#if defined(__x86_64__)
// Calls the native code made of the packet read helper, and how many of
// them it made with the stack misaligned.
//
// The helper's entry takes the stack pointer before any prolog moves it
// and jumps to the helper itself. A call made as the ABI requires leaves
// the pointer eight bytes off the 16-byte alignment. The test links with
// the helper wrapped.
unsigned long pdump_test_helper_calls;
unsigned long pdump_test_helper_misaligned_calls;

__asm__(".text\n"
	".globl __wrap___rte_pktmbuf_read\n"
	".type __wrap___rte_pktmbuf_read, @function\n"
	"__wrap___rte_pktmbuf_read:\n"
	"\tincq pdump_test_helper_calls(%rip)\n"
	"\tmovq %rsp, %r11\n"
	"\tandl $8, %r11d\n"
	"\tjnz 1f\n"
	"\tincq pdump_test_helper_misaligned_calls(%rip)\n"
	"1:\n"
	"\tjmp __real___rte_pktmbuf_read\n");
#endif

// One pdump record as a reader decodes it: the generic frame, the
// metadata block and the captured bytes.
//
// Copied out field by field, because a ring record is only 4-byte
// aligned.
struct pdump_test_record {
	uint32_t total_len;
	uint32_t seqno;
	struct pdump_record_hdr hdr;
	uint8_t payload[256];
};

// Copy one record at the given logical ring position into rec, the way
// a real reader must: every field is copied out before it is read,
// because a ring record is only 4-byte aligned.
static void
read_ring_record(
	struct ring_worker *ring,
	uint8_t *ring_data,
	uint64_t pos,
	struct pdump_test_record *rec
) {
	uint32_t mask = ring->local.mask;

	struct ring_record_frame frame;
	for (size_t i = 0; i < sizeof(frame); ++i) {
		((uint8_t *)&frame)[i] = ring_data[(pos + i) & mask];
	}
	rec->total_len = frame.total_len;
	rec->seqno = frame.seqno;

	uint64_t hdr_pos = pos + sizeof(frame);
	for (size_t i = 0; i < sizeof(rec->hdr); ++i) {
		((uint8_t *)&rec->hdr)[i] = ring_data[(hdr_pos + i) & mask];
	}

	uint32_t payload_len = frame.total_len - (uint32_t)sizeof(frame) -
			       (uint32_t)sizeof(rec->hdr);
	if (payload_len > sizeof(rec->payload)) {
		payload_len = sizeof(rec->payload);
	}
	uint64_t payload_pos = hdr_pos + sizeof(rec->hdr);
	for (uint32_t i = 0; i < payload_len; ++i) {
		rec->payload[i] = ring_data[(payload_pos + i) & mask];
	}
}

// Acquire the writer's published boundary before decoding ring records.
static uint64_t
load_published(const _Atomic uint64_t *pos) {
	return atomic_load_explicit(pos, memory_order_acquire);
}

// Decode every record published from the given position into out.
//
// The walk must land exactly on the published write position: a gap or an
// overrun would mean a corrupt or short record. out must hold at least max
// records; more records than that fail the test.
static int
read_published_records(
	struct pdump_test_fixture *fx,
	uint64_t from,
	struct pdump_test_record *out,
	int max,
	int *count
) {
	uint64_t write_idx = load_published(&fx->ring->published.write_idx);
	uint64_t pos = from;
	int seen = 0;
	while (pos < write_idx) {
		TEST_ASSERT(
			seen < max,
			"more published records than the case expects"
		);
		read_ring_record(fx->ring, fx->ring_data, pos, &out[seen]);
		pos += ring_align4(out[seen].total_len);
		++seen;
	}
	TEST_ASSERT_EQUAL(
		(long)pos,
		(long)write_idx,
		"records must exactly fill the published range"
	);
	*count = seen;
	return TEST_SUCCESS;
}

// One handler call publishes its records and filtered packets leave no seqno
// gap.
//
// The call commits fewer records than the ring's publish batch, yet they
// are readable once it returns, and a packet the filter rejects between
// accepted ones takes no sequence number.
static int
run_publish_per_call_filtered_no_gap_body(
	struct dataplane_ut *ut,
	struct pdump_test_fixture *fx,
	struct packet_front *pf
) {
	const bool accept[] = {true, false, true, false, true};
	const int total = (int)(sizeof(accept) / sizeof(accept[0]));
	int expected_records = 0;
	for (int i = 0; i < total; ++i) {
		if (accept[i]) {
			++expected_records;
		}
	}
	TEST_ASSERT(
		expected_records < (int)RING_PUBLISH_BATCH_DEFAULT,
		"the scenario needs fewer accepted packets than the publish "
		"batch, so the handler's own end-of-call publish is what "
		"makes them readable"
	);

	for (int i = 0; i < total; ++i) {
		struct packet *packet =
			pdump_test_build_packet(ut, accept[i], 60);
		TEST_ASSERT_NOT_NULL(packet, "failed to build a test packet");
		packet_front_input(pf, packet);
	}

	run_handler(fx, pf);

	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&pf->input),
		0L,
		"the handler must always pass every input packet"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&pf->output),
		(long)total,
		"every packet, filtered or not, must reach the output list"
	);

	struct pdump_test_record records[PDUMP_TEST_MAX_RECORDS];
	int count = 0;
	TEST_ASSERT_SUCCESS(
		read_published_records(
			fx, 0, records, PDUMP_TEST_MAX_RECORDS, &count
		),
		"failed to read the published records"
	);
	TEST_ASSERT_EQUAL(
		(long)count,
		(long)expected_records,
		"only the accepted packets must produce a record"
	);
	for (int i = 0; i < count; ++i) {
		TEST_ASSERT_EQUAL(
			(long)records[i].seqno,
			(long)i,
			"record %d must carry seqno %d, leaving no gap for the "
			"filtered packets interspersed between accepted ones",
			i,
			i
		);
	}

	return TEST_SUCCESS;
}

// A record's payload is the 32-byte pdump metadata, naming the capturing
// worker, the original packet and its devices, followed by
// min(snaplen, data_len) bytes of the packet itself.
static int
run_record_layout_body(
	struct dataplane_ut *ut,
	struct pdump_test_fixture *fx,
	struct packet_front *pf
) {
	const uint32_t snaplen = fx->config->snaplen;
	const uint16_t packet_len = 60;
	// The source bytes the captured record's payload must match,
	// snapshotted before capture runs.
	uint8_t expected[64];
	TEST_ASSERT(
		snaplen < packet_len && snaplen <= sizeof(expected),
		"the case needs a snaplen below the %u-byte packet",
		packet_len
	);

	struct packet *packet = pdump_test_build_packet(ut, true, packet_len);
	TEST_ASSERT_NOT_NULL(packet, "failed to build a test packet");
	memcpy(expected,
	       rte_pktmbuf_mtod(packet_to_mbuf(packet), uint8_t *),
	       snaplen);
	packet_front_input(pf, packet);

	run_handler(fx, pf);

	struct pdump_test_record records[PDUMP_TEST_MAX_RECORDS];
	int count = 0;
	TEST_ASSERT_SUCCESS(
		read_published_records(
			fx, 0, records, PDUMP_TEST_MAX_RECORDS, &count
		),
		"failed to read the published records"
	);
	TEST_ASSERT_EQUAL(
		(long)count,
		1L,
		"the accepted packet must produce exactly one record"
	);

	struct pdump_test_record *rec = &records[0];
	uint32_t expected_total_len =
		(uint32_t)sizeof(struct ring_record_frame) +
		(uint32_t)sizeof(struct pdump_record_hdr) + snaplen;
	TEST_ASSERT_EQUAL(
		(long)rec->total_len,
		(long)expected_total_len,
		"total_len must be the frame, the metadata and the capped "
		"capture length"
	);
	TEST_ASSERT_EQUAL(
		(long)rec->hdr.magic,
		(long)PDUMP_RECORD_MAGIC,
		"magic must identify the metadata block"
	);
	TEST_ASSERT_EQUAL(
		(long)rec->hdr.worker_idx,
		(long)fx->dp_worker.idx,
		"worker_idx must name the capturing worker"
	);
	TEST_ASSERT_EQUAL(
		(long)rec->hdr.packet_len,
		(long)packet_len,
		"packet_len must be the original packet length, not the "
		"capped capture length"
	);
	TEST_ASSERT_EQUAL(
		(long)rec->hdr.timestamp,
		(long)PDUMP_TEST_TIMESTAMP,
		"timestamp must be the worker clock the handler read"
	);
	TEST_ASSERT_EQUAL(
		(long)rec->hdr.rx_device_id,
		0L,
		"the receive slot of the record format ships zeroed"
	);
	TEST_ASSERT_EQUAL(
		(long)rec->hdr.device_id,
		(long)PDUMP_TEST_FIXTURE_DEVICE_ID,
		"device_id must name the device whose pipeline executed the "
		"packet"
	);
	TEST_ASSERT_EQUAL(
		(long)rec->hdr.queue,
		(long)PDUMP_INPUT,
		"queue must name the input list"
	);
	TEST_ASSERT_EQUAL(
		memcmp(rec->payload, expected, snaplen),
		0,
		"the captured bytes must be the packet's first min(snaplen, "
		"data_len) bytes"
	);

	return TEST_SUCCESS;
}

// One row of the mode table.
//
// The drop-list and input-list packets have distinguishable lengths, so a
// record's packet length proves which one produced it.
struct pdump_mode_row {
	const char *name;
	enum pdump_mode mode;
	uint16_t drop_len;
	uint16_t input_len;
	// DROPS mode never reads the input list, so it produces one record;
	// ALL mode reads both lists, drop first, for two.
	int expected_records;
};

// A config's mode selects the lists it captures and tags each record.
//
// DROPS captures only the drop list; ALL captures both, drop before input.
// Neither mode drains the drop list itself, which the pipeline still
// routes, and the input list reaches the output list in every mode.
static int
run_mode_selects_and_tags_queue_body(
	struct dataplane_ut *ut,
	struct pdump_test_fixture *fx,
	struct packet_front *pf
) {
	static const struct pdump_mode_row rows[] = {
		{"drops", PDUMP_DROPS, 60, 80, 1},
		{"all", PDUMP_ALL, 60, 80, 2},
	};

	uint64_t from = 0;
	for (size_t i = 0; i < sizeof(rows) / sizeof(rows[0]); ++i) {
		const struct pdump_mode_row *row = &rows[i];
		fx->config->mode = row->mode;

		struct packet *dropped =
			pdump_test_build_packet(ut, true, row->drop_len);
		TEST_ASSERT_NOT_NULL(dropped, "failed to build a test packet");
		packet_front_drop(pf, dropped);

		struct packet *input =
			pdump_test_build_packet(ut, true, row->input_len);
		TEST_ASSERT_NOT_NULL(input, "failed to build a test packet");
		packet_front_input(pf, input);

		run_handler(fx, pf);

		TEST_ASSERT_EQUAL(
			(long)packet_list_count(&pf->drop),
			1L,
			"%s: the drop list must stay for the pipeline to "
			"route, "
			"not be drained",
			row->name
		);
		TEST_ASSERT_EQUAL(
			(long)packet_list_count(&pf->output),
			1L,
			"%s: the input packet must still reach the output list",
			row->name
		);

		struct pdump_test_record records[PDUMP_TEST_MAX_RECORDS];
		int count = 0;
		TEST_ASSERT_SUCCESS(
			read_published_records(
				fx,
				from,
				records,
				PDUMP_TEST_MAX_RECORDS,
				&count
			),
			"%s: failed to read the published records",
			row->name
		);
		TEST_ASSERT_EQUAL(
			(long)count,
			(long)row->expected_records,
			"%s: unexpected record count",
			row->name
		);
		TEST_ASSERT_EQUAL(
			(long)records[0].hdr.queue,
			(long)PDUMP_DROPS,
			"%s: the first record must come from the drop queue",
			row->name
		);
		TEST_ASSERT_EQUAL(
			(long)records[0].hdr.packet_len,
			(long)row->drop_len,
			"%s: the first record must be the drop-list packet",
			row->name
		);
		if (count > 1) {
			TEST_ASSERT_EQUAL(
				(long)records[1].hdr.queue,
				(long)PDUMP_INPUT,
				"%s: the second record must come from the "
				"input "
				"queue",
				row->name
			);
			TEST_ASSERT_EQUAL(
				(long)records[1].hdr.packet_len,
				(long)row->input_len,
				"%s: the second record must be the input-list "
				"packet",
				row->name
			);
		}

		from = load_published(&fx->ring->published.write_idx);
		pdump_test_free_front(pf);
	}

	return TEST_SUCCESS;
}

// A config with no ring link leaves capture disabled: nothing is
// written to the ring it would otherwise use, and every packet still
// passes.
static int
run_no_ring_link_captures_nothing_body(
	struct dataplane_ut *ut,
	struct pdump_test_fixture *fx,
	struct packet_front *pf
) {
	fx->config->ring_link_idx = PDUMP_RING_LINK_NONE;
	pdump_test_fixture_commit(fx);

	struct packet *packet = pdump_test_build_packet(ut, true, 60);
	TEST_ASSERT_NOT_NULL(packet, "failed to build a test packet");
	packet_front_input(pf, packet);

	run_handler(fx, pf);

	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&pf->input),
		0L,
		"the handler must still pass the packet with no ring link"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&pf->output),
		1L,
		"the handler must still pass the packet with no ring link"
	);
	TEST_ASSERT_EQUAL(
		(long)load_published(&fx->ring->published.write_idx),
		0L,
		"a config with no ring link must never write to the ring it "
		"would otherwise use"
	);

	return TEST_SUCCESS;
}

// A config without a filter holds no native code and captures nothing.
static int
run_filterless_captures_nothing_body(
	struct dataplane_ut *ut,
	struct pdump_test_fixture *fx,
	struct packet_front *pf
) {
	TEST_ASSERT_NULL(
		pdump_filter_code_find(fx->config),
		"a config without a filter holds no native code"
	);

	struct packet *packet = pdump_test_build_packet(ut, true, 60);
	TEST_ASSERT_NOT_NULL(packet, "failed to build a test packet");
	packet_front_input(pf, packet);

	run_handler(fx, pf);

	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&pf->output),
		1L,
		"the handler must pass the packet on without a filter"
	);
	TEST_ASSERT_EQUAL(
		(long)load_published(&fx->ring->published.write_idx),
		0L,
		"a config without a filter must capture nothing"
	);

	return TEST_SUCCESS;
}

// Check bounded links as well as identity, order and the append position.
static int
assert_packet_list(
	struct packet_list *list, struct packet *const *expected, size_t count
) {
	struct packet *packet = list->first;
	for (size_t idx = 0; idx < count; ++idx) {
		TEST_ASSERT_EQUAL(
			packet, expected[idx], "packet identity at %zu", idx
		);
		packet = packet->next;
	}
	TEST_ASSERT_NULL(packet, "list must end after the expected packets");
	TEST_ASSERT_EQUAL(
		list->last,
		count == 0 ? NULL : &expected[count - 1]->next,
		"append position must follow the final packet"
	);
	return TEST_SUCCESS;
}

// A captured prefix remains readable while all packets keep their queue path.
static int
run_rate_prefix_and_refill_body(
	struct dataplane_ut *ut,
	struct pdump_test_fixture *fx,
	struct packet_front *pf
) {
	struct packet *packets[43];
	struct packet *dropped[2];
	for (unsigned idx = 0; idx < 2; ++idx) {
		dropped[idx] = pdump_test_build_packet(ut, false, 60);
		TEST_ASSERT_NOT_NULL(
			dropped[idx], "failed to build dropped packet"
		);
		packet_front_drop(pf, dropped[idx]);
	}
	for (unsigned idx = 0; idx < 43; ++idx) {
		bool matches = (idx >= 3 && idx < 35) || idx == 38;
		struct packet *packet =
			pdump_test_build_packet(ut, matches, 60);
		TEST_ASSERT_NOT_NULL(packet, "failed to build packet");
		packets[idx] = packet;
		packet_front_input(pf, packet);
	}
	run_handler(fx, pf);
	TEST_ASSERT_EQUAL(packet_front_output_count(pf), 43, "all inputs pass");
	TEST_ASSERT_SUCCESS(
		assert_packet_list(&pf->input, NULL, 0), "input drained"
	);
	TEST_ASSERT_SUCCESS(
		assert_packet_list(&pf->output, packets, 43),
		"prefix forwarding"
	);
	TEST_ASSERT_SUCCESS(
		assert_packet_list(&pf->drop, dropped, 2), "drop unchanged"
	);
	struct pdump_test_record records[PDUMP_TEST_MAX_RECORDS];
	int count = 0;
	TEST_ASSERT_SUCCESS(
		read_published_records(
			fx, 0, records, PDUMP_TEST_MAX_RECORDS, &count
		),
		"read prefix"
	);
	TEST_ASSERT_EQUAL(count, 32, "one worker spends the whole burst");
	for (int idx = 0; idx < count; ++idx) {
		TEST_ASSERT_EQUAL(
			records[idx].seqno,
			(uint32_t)idx,
			"prefix has no sequence gap"
		);
	}
	uint64_t *skipped = counter_get_address(
		fx->config->rate_skipped_counter_id,
		fx->module_ectx.abs_counter_storage
	);
	TEST_ASSERT_EQUAL(
		*skipped,
		5,
		"only refused match and unexamined tail count as skips"
	);
	pdump_test_free_front(pf);
	packet_front_init(pf);

	uint64_t from = load_published(&fx->ring->published.write_idx);
	fx->dp_worker.current_time += 1000000;
	struct packet *packet;
	for (unsigned idx = 0; idx < 2; ++idx) {
		dropped[idx] = pdump_test_build_packet(ut, false, 60);
		TEST_ASSERT_NOT_NULL(
			dropped[idx], "failed to build dropped packet"
		);
		packet_front_drop(pf, dropped[idx]);
		packet = pdump_test_build_packet(ut, true, 60);
		TEST_ASSERT_NOT_NULL(packet, "failed to build packet");
		packets[idx] = packet;
		packet_front_input(pf, packet);
	}
	run_handler(fx, pf);
	TEST_ASSERT_SUCCESS(
		assert_packet_list(&pf->input, NULL, 0),
		"input drained after refill"
	);
	TEST_ASSERT_SUCCESS(
		assert_packet_list(&pf->output, packets, 2), "refill forwarding"
	);
	TEST_ASSERT_SUCCESS(
		assert_packet_list(&pf->drop, dropped, 2),
		"drop unchanged after refill"
	);
	TEST_ASSERT_SUCCESS(
		read_published_records(
			fx, from, records, PDUMP_TEST_MAX_RECORDS, &count
		),
		"read refill"
	);
	TEST_ASSERT_EQUAL(
		count, 1, "one millisecond refills exactly one packet"
	);
	TEST_ASSERT_EQUAL(*skipped, 6, "rejection adds no debt before refill");
	return TEST_SUCCESS;
}

// Exhausted queues count every unexamined packet and preserve both lists.
static int
run_rate_exhausted_both_queues_body(
	struct dataplane_ut *ut,
	struct pdump_test_fixture *fx,
	struct packet_front *pf
) {
	for (unsigned idx = 0; idx < 32; ++idx) {
		TEST_ASSERT(
			token_bucket_take(
				&fx->rate_bucket, fx->dp_worker.current_time
			),
			"fill bucket"
		);
	}
	fx->config->mode = PDUMP_ALL;
	pdump_test_fixture_commit(fx);
	struct packet *packets[7];
	for (unsigned idx = 0; idx < 7; ++idx) {
		struct packet *packet = pdump_test_build_packet(ut, false, 60);
		TEST_ASSERT_NOT_NULL(packet, "failed to build packet");
		packets[idx] = packet;
		if (idx < 3) {
			packet_front_drop(pf, packet);
		} else {
			packet_front_input(pf, packet);
		}
	}
	run_handler(fx, pf);
	TEST_ASSERT_SUCCESS(
		assert_packet_list(&pf->input, NULL, 0),
		"exhausted input drained"
	);
	TEST_ASSERT_SUCCESS(
		assert_packet_list(&pf->output, packets + 3, 4),
		"exhausted input forwarding"
	);
	TEST_ASSERT_SUCCESS(
		assert_packet_list(&pf->drop, packets, 3),
		"exhausted drop unchanged"
	);
	TEST_ASSERT_EQUAL(
		packet_front_output_count(pf), 4, "all input packets pass"
	);
	TEST_ASSERT_EQUAL(
		packet_front_drop_count(pf), 3, "drop queue stays intact"
	);
	TEST_ASSERT_EQUAL(
		load_published(&fx->ring->published.write_idx),
		0,
		"exhaustion writes nothing"
	);
	uint64_t *skipped = counter_get_address(
		fx->config->rate_skipped_counter_id,
		fx->module_ectx.abs_counter_storage
	);
	TEST_ASSERT_EQUAL(
		*skipped, 7, "both unexamined queues count every packet"
	);
	return TEST_SUCCESS;
}

// Worker-local counters accompany one shared config budget, not worker shares.
static int
run_rate_shared_workers_and_independent_configs_body(
	struct dataplane_ut *ut,
	struct pdump_test_fixture *fx,
	struct packet_front *pf
) {
	for (unsigned idx = 0; idx < 32; ++idx) {
		struct packet *packet = pdump_test_build_packet(ut, true, 60);
		TEST_ASSERT_NOT_NULL(packet, "failed to build packet");
		packet_front_input(pf, packet);
	}
	run_handler(fx, pf);
	TEST_ASSERT_EQUAL(
		fx->ring->local.next_seqno,
		32,
		"skewed worker spends full burst"
	);
	pdump_test_free_front(pf);
	packet_front_init(pf);

	struct module_ectx other = fx->module_ectx;
	other.abs_module_prepared = calloc(1, fx->module->prepared_size);
	TEST_ASSERT_NOT_NULL(
		other.abs_module_prepared, "allocate second context"
	);
	other.abs_config_gen_ectx = pdump_test_gen_worker_ectx(fx->gen, 1);
	other.abs_counter_storage = counter_storage_spawn(
		ADDR_OF(&fx->config->cp_module.counter_registry.memory_context),
		NULL,
		&fx->config->cp_module.counter_registry
	);
	TEST_ASSERT_NOT_NULL(
		other.abs_counter_storage, "allocate worker-local counters"
	);
	struct dp_worker worker = fx->dp_worker;
	worker.idx = 1;
	fx->module->commit_ectx_handler(&other, &fx->config->cp_module);
	struct packet *packet = pdump_test_build_packet(ut, true, 60);
	TEST_ASSERT_NOT_NULL(packet, "failed to build packet");
	packet_front_input(pf, packet);
	fx->module->handler(&worker, &other, pf);
	struct ring_worker *other_ring = ring_object_worker(fx->ring_object, 1);
	TEST_ASSERT_EQUAL(
		other_ring->local.next_seqno,
		0,
		"second worker has no separate credit"
	);
	uint64_t *skipped = counter_get_address(
		fx->config->rate_skipped_counter_id, other.abs_counter_storage
	);
	TEST_ASSERT_EQUAL(
		*skipped, 1, "second worker owns its skipped counter"
	);
	uint64_t *first_skipped = counter_get_address(
		fx->config->rate_skipped_counter_id,
		fx->module_ectx.abs_counter_storage
	);
	TEST_ASSERT_EQUAL(
		*first_skipped, 0, "first worker's counter is unchanged"
	);
	pdump_test_free_front(pf);
	packet_front_init(pf);

	struct pdump_module_config independent = {0};
	struct token_bucket bucket;
	pdump_rate_init(&bucket, 1000, fx->dp_worker.current_time);
	independent.mode = PDUMP_INPUT;
	independent.snaplen = fx->config->snaplen;
	independent.rate_skipped_counter_id =
		fx->config->rate_skipped_counter_id;
	SET_OFFSET_OF(
		&independent.filter_ins, ADDR_OF(&fx->config->filter_ins)
	);
	independent.filter_ins_count = fx->config->filter_ins_count;
	SET_OFFSET_OF(&independent.rate_bucket, &bucket);
	other.abs_cp_module = &independent.cp_module;
	fx->module->commit_ectx_handler(&other, &independent.cp_module);
	for (unsigned idx = 0; idx < 32; ++idx) {
		packet = pdump_test_build_packet(ut, true, 60);
		TEST_ASSERT_NOT_NULL(packet, "failed to build packet");
		packet_front_input(pf, packet);
	}
	fx->module->handler(&worker, &other, pf);
	TEST_ASSERT_EQUAL(
		other_ring->local.next_seqno,
		32,
		"new config on same ring has independent credit"
	);
	TEST_ASSERT_EQUAL(*skipped, 1, "no skips for independent config burst");
	counter_storage_free(other.abs_counter_storage);
	free(other.abs_module_prepared);
	return TEST_SUCCESS;
}

// Unlimited capture leaves the budget and skip counter out of the hot path.
static int
run_rate_unlimited_body(
	struct dataplane_ut *ut,
	struct pdump_test_fixture *fx,
	struct packet_front *pf
) {
	pdump_rate_init(&fx->rate_bucket, 1000, fx->dp_worker.current_time);
	fx->config->rate_bucket = NULL;
	fx->module->commit_ectx_handler(
		&fx->module_ectx, &fx->config->cp_module
	);
	for (unsigned idx = 0; idx < 40; ++idx) {
		struct packet *packet = pdump_test_build_packet(ut, true, 60);
		TEST_ASSERT_NOT_NULL(packet, "failed to build packet");
		packet_front_input(pf, packet);
	}
	run_handler(fx, pf);
	TEST_ASSERT_EQUAL(
		fx->ring->local.next_seqno,
		40,
		"unlimited captures beyond burst"
	);
	uint64_t *skipped = counter_get_address(
		fx->config->rate_skipped_counter_id,
		fx->module_ectx.abs_counter_storage
	);
	TEST_ASSERT_EQUAL(*skipped, 0, "unlimited capture never rate-skips");
	TEST_ASSERT_EQUAL(packet_front_output_count(pf), 40, "all inputs pass");
	return TEST_SUCCESS;
}

// Frames of the filter parity matrix.
#define PDUMP_TEST_FRAME_COUNT 15

// Whether a filter runs as native code on this build: the x86-64 code
// generator is the only one held against the interpreter.
static bool
native_expected(void) {
#ifdef RTE_ARCH_X86_64
	return true;
#else
	return false;
#endif
}

// A built fixture and the filter its config carries.
struct pdump_test_built {
	struct pdump_test_fixture fx;
	struct ebpf_insn *filter_ins;
	uint32_t filter_ins_count;
	// The compiled copy the fixture owns; NULL for borrowed instructions.
	struct ebpf_insn *owned;
};

// Build a fixture named name whose config carries the given instructions.
static int
build_fixture_with_filter(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen,
	const char *name,
	struct ebpf_insn *filter_ins,
	uint32_t filter_ins_count,
	struct pdump_test_built *built
) {
	char agent_name[64];
	char ring_name[64];
	snprintf(agent_name, sizeof(agent_name), "pdump-%s", name);
	snprintf(ring_name, sizeof(ring_name), "ring-%s", name);

	struct pdump_test_fixture_params params = {
		.agent_name = agent_name,
		.ring_name = ring_name,
		.capacity = PDUMP_TEST_RING_CAPACITY,
		.publish_batch = RING_PUBLISH_BATCH_DEFAULT,
		.snaplen = PDUMP_TEST_SNAPLEN,
		.worker_idx = 0,
		.module = module,
		.filter_ins = filter_ins,
		.filter_ins_count = filter_ins_count,
		.gen = gen,
	};

	// The instructions stay the caller's.
	built->filter_ins = filter_ins;
	built->filter_ins_count = filter_ins_count;
	built->owned = NULL;
	return pdump_test_fixture_build(ut, &params, &built->fx);
}

// Build a fixture named name whose config carries a classic filter.
static int
build_fixture(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen,
	const char *name,
	const char *filter,
	struct pdump_test_built *built
) {
	yanet_error *err = NULL;
	uint32_t count = 0;
	struct ebpf_insn *filter_ins = pdump_test_compile_filter(
		filter, PDUMP_TEST_SNAPLEN, &count, &err
	);
	if (filter_ins == NULL) {
		LOG(ERROR,
		    "failed to compile the '%s' filter: %s",
		    filter,
		    err ? yanet_error_message(err) : "?");
		return TEST_FAILED;
	}
	int rc = build_fixture_with_filter(
		ut, module, gen, name, filter_ins, count, built
	);
	if (rc == TEST_SUCCESS) {
		built->owned = filter_ins;
	} else {
		free(filter_ins);
	}
	return rc;
}

static void
destroy_fixture(struct pdump_test_built *built) {
	pdump_test_fixture_destroy(&built->fx);
	free(built->owned);
}

// Run one packet through the handler and tell whether it left a record.
static int
handler_captures(
	struct pdump_test_fixture *fx, struct packet *packet, bool *captured
) {
	struct packet_front pf;
	packet_front_init(&pf);
	packet_front_input(&pf, packet);
	uint64_t before = load_published(&fx->ring->published.write_idx);

	run_handler(fx, &pf);

	*captured = load_published(&fx->ring->published.write_idx) != before;
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&pf.output),
		1L,
		"the handler must pass the packet on, captured or not"
	);
	pdump_test_free_front(&pf);
	return TEST_SUCCESS;
}

// A frame the filter tests send.
struct pdump_test_frame {
	const char *name;
	uint8_t bytes[128];
	size_t len;
};

#define PDUMP_TEST_ETHERTYPE_IPV4 0x0800
#define PDUMP_TEST_ETHERTYPE_IPV6 0x86dd
#define PDUMP_TEST_ETHERTYPE_ARP 0x0806
#define PDUMP_TEST_PROTOCOL_TCP 6
#define PDUMP_TEST_PROTOCOL_UDP 17

// Ethernet header of two fixed addresses and the given ethertype.
static void
put_ethernet(uint8_t *frame, uint16_t ethertype) {
	uint8_t header[14] = {0x02, 0, 0, 0, 0, 1, 0x02, 0, 0, 0, 0, 2};
	header[12] = (uint8_t)(ethertype >> 8);
	header[13] = (uint8_t)ethertype;
	memcpy(frame, header, sizeof(header));
}

// An IPv4 frame of the given length: Ethernet, an IPv4 header naming the
// protocol, then a transport header of the two ports, TCP with the flags
// given. A length that cuts into the headers leaves them truncated.
static struct pdump_test_frame
ipv4_transport_frame(
	const char *name,
	uint8_t protocol,
	uint16_t sport,
	uint16_t dport,
	uint8_t tcp_flags,
	size_t len
) {
	struct pdump_test_frame frame = {.name = name, .len = len};
	put_ethernet(frame.bytes, PDUMP_TEST_ETHERTYPE_IPV4);

	uint8_t *ip = frame.bytes + 14;
	uint16_t total_len = (uint16_t)(len - 14);
	ip[0] = 0x45;
	ip[2] = (uint8_t)(total_len >> 8);
	ip[3] = (uint8_t)total_len;
	ip[8] = 64;
	ip[9] = protocol;
	ip[12] = 10;
	ip[16] = 10;
	ip[19] = 2;

	uint8_t *transport = ip + 20;
	transport[0] = (uint8_t)(sport >> 8);
	transport[1] = (uint8_t)sport;
	transport[2] = (uint8_t)(dport >> 8);
	transport[3] = (uint8_t)dport;
	if (protocol == PDUMP_TEST_PROTOCOL_TCP) {
		transport[12] = 0x50;
		transport[13] = tcp_flags;
	}
	return frame;
}

// An IPv6 frame carrying a TCP header to port 443.
static struct pdump_test_frame
ipv6_tcp_frame(const char *name) {
	struct pdump_test_frame frame = {.name = name, .len = 74};
	put_ethernet(frame.bytes, PDUMP_TEST_ETHERTYPE_IPV6);

	uint8_t *ipv6 = frame.bytes + 14;
	ipv6[0] = 0x60;
	ipv6[6] = PDUMP_TEST_PROTOCOL_TCP;
	ipv6[7] = 64;

	uint8_t *tcp = ipv6 + 40;
	tcp[0] = (uint8_t)(50000 >> 8);
	tcp[1] = (uint8_t)50000;
	tcp[2] = (uint8_t)(443 >> 8);
	tcp[3] = (uint8_t)443;
	tcp[12] = 0x50;
	tcp[13] = 0x02;
	return frame;
}

// An ARP request.
static struct pdump_test_frame
arp_frame(const char *name) {
	struct pdump_test_frame frame = {.name = name, .len = 42};
	put_ethernet(frame.bytes, PDUMP_TEST_ETHERTYPE_ARP);

	uint8_t *arp = frame.bytes + 14;
	arp[1] = 1;
	arp[2] = 0x08;
	arp[4] = 6;
	arp[5] = 4;
	arp[7] = 1;
	return frame;
}

// The frames of the filter tests: transports the filters tell apart, frames
// of a single TCP flag, other address families, and frames cut short of
// what a filter reads. Returns their number, zero for an array too small.
static size_t
build_frames(struct pdump_test_frame frames[], size_t capacity) {
	if (capacity < PDUMP_TEST_FRAME_COUNT) {
		return 0;
	}
	size_t count = 0;
	frames[count++] = ipv4_transport_frame(
		"tcp-to-443-syn", PDUMP_TEST_PROTOCOL_TCP, 50000, 443, 0x02, 74
	);
	frames[count++] = ipv4_transport_frame(
		"tcp-from-443-ack",
		PDUMP_TEST_PROTOCOL_TCP,
		443,
		50000,
		0x10,
		74
	);
	frames[count++] = ipv4_transport_frame(
		"tcp-to-80-ack", PDUMP_TEST_PROTOCOL_TCP, 50001, 80, 0x10, 74
	);
	frames[count++] = ipv4_transport_frame(
		"tcp-with-ns-only",
		PDUMP_TEST_PROTOCOL_TCP,
		50006,
		443,
		0x80,
		74
	);
	frames[count++] = ipv4_transport_frame(
		"tcp-with-cwr-only",
		PDUMP_TEST_PROTOCOL_TCP,
		50007,
		443,
		0x40,
		74
	);
	frames[count++] = ipv4_transport_frame(
		"tcp-without-header",
		PDUMP_TEST_PROTOCOL_TCP,
		50004,
		443,
		0x02,
		34
	);
	frames[count++] = ipv4_transport_frame(
		"ip-without-header",
		PDUMP_TEST_PROTOCOL_TCP,
		50005,
		443,
		0x02,
		33
	);
	frames[count++] = ipv4_transport_frame(
		"udp-to-53", PDUMP_TEST_PROTOCOL_UDP, 50002, 53, 0, 66
	);
	frames[count++] = ipv4_transport_frame(
		"udp-to-123", PDUMP_TEST_PROTOCOL_UDP, 50003, 123, 0, 66
	);
	frames[count++] = ipv4_transport_frame(
		"tcp-to-8500-ack",
		PDUMP_TEST_PROTOCOL_TCP,
		50009,
		8500,
		0x10,
		74
	);
	// The one frame longer than a hundred bytes.
	frames[count++] = ipv4_transport_frame(
		"tcp-to-443-long",
		PDUMP_TEST_PROTOCOL_TCP,
		50010,
		443,
		0x10,
		128
	);
	frames[count++] = ipv6_tcp_frame("ipv6-tcp-to-443");
	frames[count++] = arp_frame("arp");

	struct pdump_test_frame cut = {
		.name = "ethertype-cut-short", .len = 13
	};
	put_ethernet(cut.bytes, PDUMP_TEST_ETHERTYPE_IPV4);
	frames[count++] = cut;

	struct pdump_test_frame tiny = {
		.name = "one-byte",
		.bytes = {0x45},
		.len = 1,
	};
	frames[count++] = tiny;
	return count;
}

// Check one frame's capture verdicts against libpcap's.
//
// A context that runs native code sees the frame whole and split before
// every header boundary a filter loads across. An interpreted one sees it
// whole only: the interpreter reads a later segment through a typed pointer
// at the offset the filter names, which clang's undefined behaviour checks
// report for a load that lands misaligned.
static int
check_frame_verdicts(
	struct dataplane_ut *ut,
	struct pdump_test_built *built,
	const char *filter,
	bool native,
	const struct pdump_test_frame *frame
) {
	int accepted =
		pdump_test_filter_accepts(filter, frame->bytes, frame->len);
	TEST_ASSERT(
		accepted == 0 || accepted == 1,
		"libpcap must evaluate '%s'",
		filter
	);

	bool segmented = native;
	const size_t splits[] = {
		1,
		8,
		12,
		13,
		14,
		20,
		23,
		33,
		34,
		35,
		36,
		38,
		40,
		54,
		73,
		frame->len - 1,
		frame->len,
	};
	for (size_t idx = 0; idx < sizeof(splits) / sizeof(splits[0]); ++idx) {
		size_t split = splits[idx];
		// A split at zero is no split; the whole frame is the last.
		if (split == 0 || split > frame->len) {
			continue;
		}
		if (!segmented && split != frame->len) {
			continue;
		}
		struct packet *packet = pdump_test_build_frame_packet(
			ut, frame->bytes, frame->len, split
		);
		TEST_ASSERT_NOT_NULL(packet, "failed to build a packet");

		bool captured = false;
		int rc = handler_captures(&built->fx, packet, &captured);
		if (rc != TEST_SUCCESS) {
			return rc;
		}
		TEST_ASSERT_EQUAL(
			(long)captured,
			(long)(accepted != 0),
			"'%s' on %s split at %zu: the capture verdict must be "
			"libpcap's",
			filter,
			frame->name,
			split
		);
	}
	return TEST_SUCCESS;
}

// The frames are split across two mbuf segments, which takes the slow path
// of packet access, and cut short of what a filter reads. A filter runs as
// native code exactly where the dataplane compiles it, and its native code
// calls the packet read helper with the stack the ABI requires.
static int
run_filter_verdict_matches_libpcap_test(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen
) {
	static const struct {
		const char *filter;
		// Whether the dataplane compiles the filter to native code.
		bool native;
	} filters[] = {
		// One compare of the ethertype.
		{"ip", true},
		{"ip6", true},
		// A load at an index the filter reads out of the frame, and
		// compares of both ports.
		{"tcp port 443", true},
		// A range of both ports, over IPv4 and over IPv6.
		{"portrange 8000-9000", true},
		// The packet length, then the ethertype and the protocol.
		{"len < 100 and tcp", true},
		// A two-byte load.
		{"ip[2:2] < 56", true},
		// Arithmetic on a loaded byte: a mask with a product, then a
		// quotient and a remainder.
		{"(ip[0] & 0xf) * 4 = 20", true},
		{"ip[0] / 5 = 13", true},
		{"ip[0] % 7 = 6", true},
		// A bit test by a mask past a byte: the generator encodes it.
		{"tcp[13] & 0x80 != 0", true},
		// A bit test by a mask that fits in a byte: the generator
		// misencodes it, so the filter stays interpreted.
		{"tcp[13] & 0x7f != 0", false},
	};

	struct pdump_test_frame frames[PDUMP_TEST_FRAME_COUNT];
	size_t frame_count = build_frames(frames, PDUMP_TEST_FRAME_COUNT);
	TEST_ASSERT_EQUAL(
		(long)frame_count,
		(long)PDUMP_TEST_FRAME_COUNT,
		"every frame of the matrix must be built"
	);

	for (size_t idx = 0; idx < sizeof(filters) / sizeof(filters[0]);
	     ++idx) {
		const char *filter = filters[idx].filter;
		bool native = native_expected() && filters[idx].native;
		struct pdump_test_built built;
		TEST_ASSERT_SUCCESS(
			build_fixture(
				ut, module, gen, "parity", filter, &built
			),
			"failed to build the fixture of '%s'",
			filter
		);

		int rc = TEST_SUCCESS;
		unsigned long interpreted_before = interpreter_calls;
#if defined(__x86_64__)
		unsigned long helper_before = pdump_test_helper_calls;
		unsigned long misaligned_before =
			pdump_test_helper_misaligned_calls;
#endif
		for (size_t fidx = 0; rc == TEST_SUCCESS && fidx < frame_count;
		     ++fidx) {
			rc = check_frame_verdicts(
				ut, &built, filter, native, &frames[fidx]
			);
		}
		if (rc == TEST_SUCCESS &&
		    (interpreter_calls != interpreted_before) != !native) {
			LOG(ERROR,
			    "'%s': the packet path must run a context's "
			    "packets through the interpreter exactly when it "
			    "carries no native code",
			    filter);
			rc = TEST_FAILED;
		}
#if defined(__x86_64__)
		// The frames cut short and the split ones make a load leave
		// the first segment, which is what calls the helper.
		if (rc == TEST_SUCCESS && native &&
		    pdump_test_helper_calls == helper_before) {
			LOG(ERROR,
			    "'%s': the frames cut short must make the native "
			    "code of a filter call the packet read helper",
			    filter);
			rc = TEST_FAILED;
		}
		if (rc == TEST_SUCCESS && native &&
		    pdump_test_helper_misaligned_calls != misaligned_before) {
			LOG(ERROR,
			    "'%s': the native code of a filter must call the "
			    "packet read helper with the stack the ABI "
			    "requires",
			    filter);
			rc = TEST_FAILED;
		}
#endif

		destroy_fixture(&built);
		if (rc != TEST_SUCCESS) {
			return rc;
		}
	}
	return TEST_SUCCESS;
}

// Accepts the frames libpcap's "ip" accepts, after a left shift by a count
// no classic filter compiles to: the x86-64 generator writes the count in
// four bytes where the instruction takes one.
static const struct ebpf_insn shift_by_wide_count[] = {
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_K, .dst_reg = 2, .imm = 1},
	{.code = EBPF_ALU64 | BPF_LSH | BPF_K, .dst_reg = 2, .imm = 300},
	// A packet load reads the mbuf from the register the verifier names.
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_X, .dst_reg = 6, .src_reg = 1},
	{.code = BPF_LD | BPF_ABS | BPF_H, .imm = 12},
	{.code = BPF_JMP | BPF_JEQ | BPF_K,
	 .dst_reg = 0,
	 .imm = 0x0800,
	 .off = 2},
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_K, .dst_reg = 0, .imm = 0},
	{.code = BPF_JMP | EBPF_EXIT},
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_K, .dst_reg = 0, .imm = 1},
	{.code = BPF_JMP | EBPF_EXIT},
};

// The same, shifting by a negative count a byte cannot hold.
static const struct ebpf_insn shift_by_negative_count[] = {
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_K, .dst_reg = 2, .imm = 1},
	{.code = EBPF_ALU64 | BPF_LSH | BPF_K, .dst_reg = 2, .imm = -300},
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_X, .dst_reg = 6, .src_reg = 1},
	{.code = BPF_LD | BPF_ABS | BPF_H, .imm = 12},
	{.code = BPF_JMP | BPF_JEQ | BPF_K,
	 .dst_reg = 0,
	 .imm = 0x0800,
	 .off = 2},
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_K, .dst_reg = 0, .imm = 0},
	{.code = BPF_JMP | EBPF_EXIT},
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_K, .dst_reg = 0, .imm = 1},
	{.code = BPF_JMP | EBPF_EXIT},
};

#define PDUMP_TEST_INSN_COUNT(program) (sizeof(program) / sizeof((program)[0]))

// A program with a shift the generator misencodes never runs as native
// code.
//
// The verifier takes the program, so the commit alone stands between it and
// the generator. The program is not run: the interpreter's verdict for such
// a shift is undefined.
static int
run_misencoded_shift_stays_interpreted_test(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen
) {
	static const struct {
		const char *name;
		const struct ebpf_insn *ins;
		uint32_t count;
	} programs[] = {
		{"shift-by-300",
		 shift_by_wide_count,
		 PDUMP_TEST_INSN_COUNT(shift_by_wide_count)},
		{"shift-by-negative",
		 shift_by_negative_count,
		 PDUMP_TEST_INSN_COUNT(shift_by_negative_count)},
	};

	for (size_t idx = 0; idx < sizeof(programs) / sizeof(programs[0]);
	     ++idx) {
		struct rte_bpf_prm prm = {
			.ins = programs[idx].ins,
			.nb_ins = programs[idx].count,
			.prog_arg =
				{
					.type = RTE_BPF_ARG_PTR_MBUF,
					.size = sizeof(struct rte_mbuf),
				},
		};
		struct rte_bpf *loaded = rte_bpf_load(&prm);
		TEST_ASSERT_NOT_NULL(
			loaded,
			"%s: the verifier must take the program",
			programs[idx].name
		);
		rte_bpf_destroy(loaded);

		struct pdump_test_built built;
		TEST_ASSERT_SUCCESS(
			build_fixture_with_filter(
				ut,
				module,
				gen,
				programs[idx].name,
				(struct ebpf_insn *)programs[idx].ins,
				programs[idx].count,
				&built
			),
			"failed to build the fixture of %s",
			programs[idx].name
		);

		int rc = TEST_SUCCESS;
		if (pdump_filter_code_find(built.fx.config) != NULL) {
			LOG(ERROR,
			    "%s: a shift the generator misencodes must stay "
			    "interpreted",
			    programs[idx].name);
			rc = TEST_FAILED;
		}

		destroy_fixture(&built);
		if (rc != TEST_SUCCESS) {
			return rc;
		}
	}
	return TEST_SUCCESS;
}

// A program jumping past its end: the verifier refuses it.
static const struct ebpf_insn jump_past_end[] = {
	{.code = BPF_JMP | BPF_JA, .off = 5},
	{.code = BPF_JMP | EBPF_EXIT},
};

// The control plane refuses such a program first; the dataplane's own load
// is the last line before the packet path.
static int
run_rejected_program_stays_interpreted_test(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen
) {
	struct pdump_test_built built;
	TEST_ASSERT_SUCCESS(
		build_fixture_with_filter(
			ut,
			module,
			gen,
			"rejected",
			(struct ebpf_insn *)jump_past_end,
			PDUMP_TEST_INSN_COUNT(jump_past_end),
			&built
		),
		"failed to build the fixture of the rejected program"
	);

	int rc = TEST_SUCCESS;
	if (pdump_filter_code_find(built.fx.config) != NULL) {
		LOG(ERROR,
		    "a program the verifier refuses must stay interpreted");
		rc = TEST_FAILED;
	}

	destroy_fixture(&built);
	return rc;
}

// Accepts the frames libpcap's "ip" accepts, with the mbuf parked on the
// program stack on the way: the generated code takes program stack of its
// own, and where it calls the packet read helper is not known.
static const struct ebpf_insn parks_mbuf_on_stack[] = {
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_X, .dst_reg = 6, .src_reg = 1},
	{.code = BPF_STX | BPF_MEM | EBPF_DW,
	 .dst_reg = 10,
	 .src_reg = 6,
	 .off = -16},
	{.code = BPF_LDX | BPF_MEM | EBPF_DW,
	 .dst_reg = 2,
	 .src_reg = 10,
	 .off = -16},
	{.code = BPF_LD | BPF_ABS | BPF_H, .imm = 12},
	{.code = BPF_JMP | BPF_JEQ | BPF_K,
	 .dst_reg = 0,
	 .imm = 0x0800,
	 .off = 2},
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_K, .dst_reg = 0, .imm = 0},
	{.code = BPF_JMP | EBPF_EXIT},
	{.code = EBPF_ALU64 | EBPF_MOV | BPF_K, .dst_reg = 0, .imm = 1},
	{.code = BPF_JMP | EBPF_EXIT},
};

// A program with program stack of its own never runs as native code.
//
// The verifier takes the program, so the commit alone keeps it from the
// generator. The program is not run: nothing in its verdicts is at stake.
static int
run_program_with_stack_stays_interpreted_test(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen
) {
	struct rte_bpf_prm prm = {
		.ins = parks_mbuf_on_stack,
		.nb_ins = PDUMP_TEST_INSN_COUNT(parks_mbuf_on_stack),
		.prog_arg =
			{
				.type = RTE_BPF_ARG_PTR_MBUF,
				.size = sizeof(struct rte_mbuf),
			},
	};
	struct rte_bpf *loaded = rte_bpf_load(&prm);
	TEST_ASSERT_NOT_NULL(loaded, "the verifier must take the program");
	rte_bpf_destroy(loaded);

	// Nothing is compiled where every filter stays interpreted.
	if (!native_expected()) {
		return TEST_SUCCESS;
	}

	struct pdump_test_built built;
	TEST_ASSERT_SUCCESS(
		build_fixture_with_filter(
			ut,
			module,
			gen,
			"own-stack",
			(struct ebpf_insn *)parks_mbuf_on_stack,
			PDUMP_TEST_INSN_COUNT(parks_mbuf_on_stack),
			&built
		),
		"failed to build the fixture of the program with stack"
	);

	int rc = TEST_SUCCESS;
	if (pdump_filter_code_find(built.fx.config) != NULL) {
		LOG(ERROR,
		    "a program with program stack of its own must stay "
		    "interpreted");
		rc = TEST_FAILED;
	}

	destroy_fixture(&built);
	return rc;
}

// The code stays while a generation carries the config, and through a
// generation that merely stops carrying it; the next commit of a pdump
// config releases it, and a context derived afterwards runs the filter
// interpreted, by the same verdicts.
static int
run_native_code_follows_generations_test(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen
) {
	struct pdump_test_built first = {0};
	struct pdump_test_built second = {0};
	struct pdump_test_built third = {0};
	TEST_ASSERT_SUCCESS(
		build_fixture(ut, module, gen, "lifetime-a", "ip", &first),
		"failed to build the first fixture"
	);

	int rc = TEST_SUCCESS;
	pdump_filter_code code = pdump_filter_code_find(first.fx.config);
	if ((code != NULL) != native_expected()) {
		LOG(ERROR,
		    "a published config's filter must get native code where "
		    "the dataplane compiles it");
		rc = TEST_FAILED;
	}

	// While a generation carries the config, its packets leave the
	// interpreter untouched.
	if (rc == TEST_SUCCESS) {
		unsigned long interpreted_before = interpreter_calls;
		struct packet *packet = pdump_test_build_packet(ut, true, 60);
		TEST_ASSERT_NOT_NULL(packet, "failed to build a packet");
		bool captured = false;
		rc = handler_captures(&first.fx, packet, &captured);
		if (rc == TEST_SUCCESS &&
		    (!captured || (native_expected() &&
				   interpreter_calls != interpreted_before))) {
			LOG(ERROR,
			    "while a generation carries the config, its "
			    "packets "
			    "must be captured without the interpreter where "
			    "the "
			    "dataplane compiles the filter");
			rc = TEST_FAILED;
		}
	}
	// A commit that finds the config again keeps the code it has.
	if (rc == TEST_SUCCESS) {
		pdump_test_fixture_module_commit(&first.fx);
		if (pdump_filter_code_find(first.fx.config) != code) {
			LOG(ERROR, "a repeated commit must keep the code");
			rc = TEST_FAILED;
		}
	}

	// A later generation that carries the config keeps the code.
	if (rc == TEST_SUCCESS) {
		rc = build_fixture(
			ut, module, gen, "lifetime-b", "tcp port 443", &second
		);
	}
	if (rc == TEST_SUCCESS) {
		if (pdump_filter_code_find(first.fx.config) != code ||
		    (pdump_filter_code_find(second.fx.config) != NULL) !=
			    native_expected()) {
			LOG(ERROR,
			    "a config a generation carries must keep its "
			    "native code");
			rc = TEST_FAILED;
		}
	}

	// A generation without the config frees nothing by itself.
	if (rc == TEST_SUCCESS) {
		pdump_test_fixture_retire(&first.fx);
		if (pdump_filter_code_find(first.fx.config) != code) {
			LOG(ERROR,
			    "the native code must stay until a later commit");
			rc = TEST_FAILED;
		}
	}

	// The next pdump commit finds the config in no generation.
	if (rc == TEST_SUCCESS) {
		rc = build_fixture(
			ut, module, gen, "lifetime-c", "ip6", &third
		);
	}
	if (rc == TEST_SUCCESS &&
	    pdump_filter_code_find(first.fx.config) != NULL) {
		LOG(ERROR,
		    "a later commit must release the native code of a config "
		    "no generation carries");
		rc = TEST_FAILED;
	}

	// A context derived after the release runs the filter interpreted.
	pdump_test_fixture_commit(&first.fx);
	unsigned long interpreted_before = interpreter_calls;
	for (unsigned idx = 0; rc == TEST_SUCCESS && idx < 4; ++idx) {
		struct packet *packet =
			pdump_test_build_packet(ut, idx % 2 == 0, 60);
		TEST_ASSERT_NOT_NULL(packet, "failed to build a packet");
		bool captured = false;
		rc = handler_captures(&first.fx, packet, &captured);
		if (rc == TEST_SUCCESS) {
			TEST_ASSERT_EQUAL(
				(long)captured,
				(long)(idx % 2 == 0),
				"an interpreted filter captures what it accepts"
			);
		}
	}
	if (rc == TEST_SUCCESS && interpreter_calls == interpreted_before) {
		LOG(ERROR,
		    "a context derived after the release must run its packets "
		    "through the interpreter");
		rc = TEST_FAILED;
	}

	// The configs a generation carries keep their code throughout.
	if (rc == TEST_SUCCESS && native_expected() &&
	    (pdump_filter_code_find(second.fx.config) == NULL ||
	     pdump_filter_code_find(third.fx.config) == NULL)) {
		LOG(ERROR,
		    "the configs a generation carries must keep running "
		    "native code");
		rc = TEST_FAILED;
	}

	if (third.fx.agent != NULL) {
		destroy_fixture(&third);
	}
	if (second.fx.agent != NULL) {
		destroy_fixture(&second);
	}
	destroy_fixture(&first);
	return rc;
}

// Commit a config of the test's own outside every generation, under a name
// and with the filter given.
static void
commit_unpublished_config(
	struct module *module,
	struct dp_config *dp_config,
	struct pdump_module_config *config,
	const char *name,
	struct ebpf_insn *filter_ins,
	uint32_t filter_ins_count
) {
	strtcpy(config->cp_module.type, "pdump", sizeof(config->cp_module.type)
	);
	strtcpy(config->cp_module.name, name, sizeof(config->cp_module.name));
	SET_OFFSET_OF(&config->filter_ins, filter_ins);
	config->filter_ins_count = filter_ins_count;
	module->commit_handler(dp_config, &config->cp_module);
}

// A config address that comes to name another filter never runs the code
// compiled from the one before it: the other filter's own commit replaces
// the code.
static int
run_filter_code_is_the_configs_own_test(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen
) {
	// Nothing is compiled where every filter stays interpreted.
	if (!native_expected()) {
		return TEST_SUCCESS;
	}

	struct pdump_test_built holder;
	TEST_ASSERT_SUCCESS(
		build_fixture(ut, module, gen, "recycled", "ip", &holder),
		"failed to build the holder fixture"
	);
	struct dp_config *dp_config = pdump_test_fixture_dp_config(&holder.fx);

	yanet_error *err = NULL;
	uint32_t other_count = 0;
	struct ebpf_insn *other = pdump_test_compile_filter(
		"ip6", PDUMP_TEST_SNAPLEN, &other_count, &err
	);
	if (other == NULL) {
		LOG(ERROR, "failed to compile the ip6 filter");
		destroy_fixture(&holder);
		return TEST_FAILED;
	}

	// A config standing at one address while the filter it names changes:
	// the other filter before its commit, and after it.
	struct pdump_module_config config = {0};
	commit_unpublished_config(
		module,
		dp_config,
		&config,
		"recycled",
		holder.filter_ins,
		holder.filter_ins_count
	);
	pdump_filter_code own = pdump_filter_code_find(&config);

	SET_OFFSET_OF(&config.filter_ins, other);
	config.filter_ins_count = other_count;
	pdump_filter_code stale = pdump_filter_code_find(&config);
	commit_unpublished_config(
		module, dp_config, &config, "recycled", other, other_count
	);
	pdump_filter_code replaced = pdump_filter_code_find(&config);

	free(other);
	destroy_fixture(&holder);

	TEST_ASSERT_NOT_NULL(
		own, "the first filter at an address must compile"
	);
	TEST_ASSERT_NULL(
		stale,
		"code compiled from another filter must not be handed out"
	);
	TEST_ASSERT(
		replaced != NULL && replaced != own,
		"another filter at the address must get code of its own"
	);
	return TEST_SUCCESS;
}

// A dataplane holds the native code of a bounded number of filters.
//
// No test leaves code behind, so the holder's config and all but one of
// the configs committed here fill the dataplane. The filter past the bound
// stays interpreted until a commit of a later pass releases the code of
// configs no generation carries.
static int
run_filter_code_is_bounded_test(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen
) {
	// Nothing is compiled where every filter stays interpreted.
	if (!native_expected()) {
		return TEST_SUCCESS;
	}

	struct pdump_test_built holder;
	TEST_ASSERT_SUCCESS(
		build_fixture(ut, module, gen, "bounded", "ip", &holder),
		"failed to build the holder fixture"
	);
	struct dp_config *dp_config = pdump_test_fixture_dp_config(&holder.fx);

	// As many configs outside every generation as there are slots, so the
	// fixture's own config leaves the last of them without room.
	struct pdump_module_config *held =
		calloc(PDUMP_FILTER_CODE_MAX, sizeof(*held));
	if (held == NULL) {
		LOG(ERROR, "failed to allocate the held configs");
		destroy_fixture(&holder);
		return TEST_FAILED;
	}
	size_t granted = 0;
	for (size_t idx = 0; idx < PDUMP_FILTER_CODE_MAX; ++idx) {
		char name[CP_MODULE_NAME_LEN];
		snprintf(name, sizeof(name), "held-%zu", idx);
		commit_unpublished_config(
			module,
			dp_config,
			&held[idx],
			name,
			holder.filter_ins,
			holder.filter_ins_count
		);
		granted += pdump_filter_code_find(&held[idx]) != NULL;
	}
	size_t last = PDUMP_FILTER_CODE_MAX - 1;
	bool refused = pdump_filter_code_find(&held[last]) == NULL;

	// A commit of a later pass.
	int installed = dataplane_ut_install_empty_pipeline(ut, "bounded-pass");
	module->commit_handler(dp_config, &held[last].cp_module);
	bool compiled = pdump_filter_code_find(&held[last]) != NULL;
	bool released = pdump_filter_code_find(&held[0]) == NULL;
	bool kept = pdump_filter_code_find(holder.fx.config) != NULL;

	free(held);
	destroy_fixture(&holder);

	TEST_ASSERT_EQUAL(
		(long)installed,
		0L,
		"failed to publish the generation of a later pass"
	);
	TEST_ASSERT_EQUAL(
		(long)granted,
		(long)PDUMP_FILTER_CODE_MAX - 1,
		"the dataplane holds the native code of at most "
		"PDUMP_FILTER_CODE_MAX filters"
	);
	TEST_ASSERT(refused, "the next filter stays interpreted");
	TEST_ASSERT(
		released,
		"a later commit releases the code of a config no generation "
		"carries"
	);
	TEST_ASSERT(
		compiled,
		"a filter that found no room compiles once the old code is "
		"released"
	);
	TEST_ASSERT(kept, "a config a generation carries keeps its code");
	return TEST_SUCCESS;
}

// The pdump minimum ring capacity holds the largest record pdump writes.
//
// The largest record is the ring frame, the metadata and 65535 captured
// bytes. A change to the ring's eviction chunk that shrinks what a ring of
// that capacity takes breaks this test instead of losing packets.
static int
run_pdump_min_ring_capacity_holds_largest_record_test(struct dataplane_ut *ut) {
	(void)ut;

	uint32_t capacity = PDUMP_MIN_RING_CAPACITY;
	TEST_ASSERT_EQUAL(
		(long)(capacity & (capacity - 1)),
		0L,
		"the minimum capacity must be a power of two a ring accepts"
	);

	struct ring_worker ring;
	ring_worker_init(&ring, capacity, RING_PUBLISH_BATCH_DEFAULT);
	uint64_t largest = RING_RECORD_FRAME_SIZE +
			   sizeof(struct pdump_record_hdr) + UINT16_MAX;
	TEST_ASSERT(
		ring_worker_batch_max(&ring) >= largest,
		"a ring of the minimum capacity takes records up to %u bytes, "
		"the largest pdump record is %lu",
		ring_worker_batch_max(&ring),
		(unsigned long)largest
	);

	return TEST_SUCCESS;
}

// One capture scenario: the fixture it needs and the body that drives a
// handler call through it.
struct pdump_capture_case {
	const char *name;
	// The classic filter the config carries; NULL leaves it filterless.
	const char *filter;
	uint32_t capacity;
	uint32_t snaplen;
	uint64_t worker_idx;
	uint64_t rate_pps;
	int (*body)(
		struct dataplane_ut *ut,
		struct pdump_test_fixture *fx,
		struct packet_front *pf
	);
};

// Build the case's fixture, run its body and always tear the fixture down.
//
// A failing case never leaks its agent or ring object into the cases that
// run after it.
static int
run_pdump_capture_case(
	struct dataplane_ut *ut,
	struct module *module,
	struct pdump_test_gen *gen,
	const struct pdump_capture_case *tc
) {
	char agent_name[64];
	char ring_name[64];
	snprintf(agent_name, sizeof(agent_name), "pdump-%s", tc->name);
	snprintf(ring_name, sizeof(ring_name), "ring-%s", tc->name);

	yanet_error *err = NULL;
	uint32_t filter_ins_count = 0;
	struct ebpf_insn *filter_ins = tc->filter == NULL
					       ? NULL
					       : pdump_test_compile_filter(
							 tc->filter,
							 tc->snaplen,
							 &filter_ins_count,
							 &err
						 );
	TEST_ASSERT(
		tc->filter == NULL || filter_ins != NULL,
		"failed to compile the '%s' filter: %s",
		tc->filter,
		err ? yanet_error_message(err) : "?"
	);

	struct pdump_test_fixture_params params = {
		.agent_name = agent_name,
		.ring_name = ring_name,
		.capacity = tc->capacity,
		.publish_batch = RING_PUBLISH_BATCH_DEFAULT,
		.snaplen = tc->snaplen,
		.worker_idx = tc->worker_idx,
		.rate_pps = tc->rate_pps,
		.module = module,
		.filter_ins = filter_ins,
		.filter_ins_count = filter_ins_count,
		.gen = gen,
	};

	struct pdump_test_fixture fx;
	struct packet_front pf;
	packet_front_init(&pf);

	int res = pdump_test_fixture_build(ut, &params, &fx);
	if (res == TEST_SUCCESS) {
		res = tc->body(ut, &fx, &pf);
	}

	pdump_test_free_front(&pf);
	pdump_test_fixture_destroy(&fx);
	free(filter_ins);

	return res;
}

// A harness with the pdump module and the ring object, on storage the test
// owns: freed, its instance can be taken away for good.
struct pdump_test_harness {
	struct dataplane_ut *ut;
	void *storage;
	size_t storage_size;
};

// Start a harness. Returns NULL on failure.
static struct pdump_test_harness *
harness_new(void) {
	const char *modules[] = {"pdump"};
	const char *objs_to_load[] = {RING_OBJECT_TYPE};
	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 26,
		.dp_memory = 1u << 20,
		.worker_count = PDUMP_TEST_WORKER_COUNT,
		.modules = modules,
		.module_count = 1,
		.objects_to_load = objs_to_load,
		.objects_to_load_count = 1,
	};

	struct pdump_test_harness *harness = calloc(1, sizeof(*harness));
	if (harness == NULL) {
		return NULL;
	}

	// Anonymous pages are zero-filled and page-aligned, as the storage
	// must be.
	long page_size = sysconf(_SC_PAGESIZE);
	harness->storage_size =
		(cfg.cp_memory + cfg.dp_memory + (size_t)page_size - 1) &
		~((size_t)page_size - 1);
	harness->storage =
		mmap(NULL,
		     harness->storage_size,
		     PROT_READ | PROT_WRITE,
		     MAP_PRIVATE | MAP_ANONYMOUS,
		     -1,
		     0);
	if (harness->storage == MAP_FAILED) {
		free(harness);
		return NULL;
	}
	cfg.storage = harness->storage;

	harness->ut = dataplane_ut_new(&cfg);
	if (harness->ut == NULL) {
		munmap(harness->storage, harness->storage_size);
		free(harness);
		return NULL;
	}
	return harness;
}

// Free a harness and close its storage for good.
//
// The mapping stays, closed to every access until the process ends, so its
// address is never handed to a later harness and a read of the freed
// instance faults.
static void
harness_free(struct pdump_test_harness *harness) {
	dataplane_ut_free(harness->ut);
	if (mprotect(harness->storage, harness->storage_size, PROT_NONE) != 0) {
		LOG(ERROR, "failed to close the storage of a freed harness");
	}
	free(harness);
}

// A commit never reads the dataplane instance of a harness already freed.
//
// The store of the native code outlives the harness that filled it. A
// first harness is freed holding all but one of the places, which it finds
// free because no test before leaves code behind, and a second one on
// storage of its own then commits and captures over the remains: its
// capture takes the last place and runs native code. What the first held
// stays held for good, which is why the test runs after every test that
// counts the code.
static int
run_commit_spares_a_freed_instance_test(void) {
	struct pdump_test_harness *gone = harness_new();
	struct module *module = new_module_pdump();
	struct pdump_test_gen gen;
	bool gen_ready = pdump_test_gen_init(&gen, PDUMP_TEST_WORKER_COUNT) ==
			 TEST_SUCCESS;

	struct pdump_test_harness *harness = NULL;
	struct pdump_test_built first = {0};
	struct pdump_test_built second = {0};
	int rc = TEST_SUCCESS;
	if (gone == NULL || module == NULL || !gen_ready) {
		LOG(ERROR, "failed to start the harnesses of the test");
		rc = TEST_FAILED;
	}

	if (rc == TEST_SUCCESS) {
		rc = build_fixture(
			gone->ut, module, &gen, "first-harness", "ip", &first
		);
	}

	// The capture's own code takes one place; configs outside every
	// generation take all but the last of the others.
	size_t outside = native_expected() ? PDUMP_FILTER_CODE_MAX - 2 : 0;
	struct pdump_module_config *held = calloc(outside, sizeof(*held));
	size_t granted = 0;
	if (rc == TEST_SUCCESS && outside != 0 && held == NULL) {
		LOG(ERROR, "failed to allocate the configs held");
		rc = TEST_FAILED;
	}
	struct dp_config *gone_config =
		first.fx.agent != NULL ? pdump_test_fixture_dp_config(&first.fx)
				       : NULL;
	for (size_t idx = 0; rc == TEST_SUCCESS && idx < outside; ++idx) {
		char name[CP_MODULE_NAME_LEN];
		snprintf(name, sizeof(name), "gone-held-%zu", idx);
		commit_unpublished_config(
			module,
			gone_config,
			&held[idx],
			name,
			first.filter_ins,
			first.filter_ins_count
		);
		granted += pdump_filter_code_find(&held[idx]) != NULL;
	}
	if (rc == TEST_SUCCESS && granted != outside) {
		LOG(ERROR,
		    "no test may leave native code behind: the first harness "
		    "got room for %zu of %zu filters",
		    granted,
		    outside);
		rc = TEST_FAILED;
	}
	free(held);

	// Freed with its capture in place, the code stays held. What the
	// fixture kept on the heap needs nothing of the harness.
	if (gone != NULL) {
		harness_free(gone);
	}
	free(first.owned);
	free(first.fx.prepared);

	if (rc == TEST_SUCCESS) {
		harness = harness_new();
		if (harness == NULL) {
			LOG(ERROR, "the second harness must start");
			rc = TEST_FAILED;
		}
	}
	if (rc == TEST_SUCCESS) {
		rc = build_fixture(
			harness->ut,
			module,
			&gen,
			"second-harness",
			"ip",
			&second
		);
		if (rc != TEST_SUCCESS) {
			LOG(ERROR,
			    "failed to build a fixture on the second harness");
		}
	}
	if (rc == TEST_SUCCESS) {
		unsigned long interpreted_before = interpreter_calls;
		for (unsigned idx = 0; rc == TEST_SUCCESS && idx < 2; ++idx) {
			struct packet *packet = pdump_test_build_packet(
				harness->ut, idx == 0, 60
			);
			TEST_ASSERT_NOT_NULL(
				packet, "failed to build a packet"
			);
			bool captured = false;
			rc = handler_captures(&second.fx, packet, &captured);
			if (rc == TEST_SUCCESS) {
				TEST_ASSERT_EQUAL(
					(long)captured,
					(long)(idx == 0),
					"a capture of the second harness must "
					"filter by libpcap's verdicts"
				);
			}
		}
		if (rc == TEST_SUCCESS && native_expected() &&
		    interpreter_calls != interpreted_before) {
			LOG(ERROR,
			    "the capture of the second harness must run native "
			    "code over the remains of the first");
			rc = TEST_FAILED;
		}
	}

	if (second.fx.agent != NULL) {
		destroy_fixture(&second);
	}
	if (harness != NULL) {
		harness_free(harness);
	}
	if (gen_ready) {
		pdump_test_gen_destroy(&gen);
	}
	free(module);
	return rc;
}

int
main(void) {
	log_enable_name("debug");

	// A minimal, hugepage-free EAL setup: just enough for rte_bpf_load's
	// mmap-based allocation and rte_malloc's heap, since this harness
	// never touches a NIC or a hugepage-backed mempool. It shares no EAL
	// config file, so test binaries running in parallel never contend
	// for the EAL lock.
	char prog_name[] = "pdump_capture_test";
	char *eal_argv[] = {
		prog_name,
		"--no-huge",
		"--no-pci",
		"-m",
		"128",
		"--iova-mode=va",
		"--no-shconf"
	};
	if (rte_eal_init(sizeof(eal_argv) / sizeof(eal_argv[0]), eal_argv) <
	    0) {
		fprintf(stderr, "rte_eal_init failed\n");
		return 1;
	}

	// The harness runs on storage of the test's own, closed with it
	// below.
	struct pdump_test_harness *harness = harness_new();
	if (harness == NULL) {
		fprintf(stderr, "failed to start the harness\n");
		return 1;
	}
	struct dataplane_ut *ut = harness->ut;

	struct module *module = new_module_pdump();
	if (module == NULL) {
		fprintf(stderr, "new_module_pdump failed\n");
		harness_free(harness);
		return 1;
	}

	struct pdump_test_gen gen;
	if (pdump_test_gen_init(&gen, PDUMP_TEST_WORKER_COUNT) !=
	    TEST_SUCCESS) {
		fprintf(stderr, "pdump_test_gen_init failed\n");
		free(module);
		harness_free(harness);
		return 1;
	}

	struct pdump_capture_case cases[] = {
		{"publish-per-call",
		 "ip",
		 PDUMP_TEST_RING_CAPACITY,
		 128,
		 0,
		 0,
		 run_publish_per_call_filtered_no_gap_body},
		{"record-layout",
		 "ip",
		 PDUMP_TEST_RING_CAPACITY,
		 40,
		 1,
		 0,
		 run_record_layout_body},
		{"mode-select",
		 "ip",
		 PDUMP_TEST_RING_CAPACITY,
		 128,
		 0,
		 0,
		 run_mode_selects_and_tags_queue_body},
		{"filterless",
		 NULL,
		 PDUMP_TEST_RING_CAPACITY,
		 128,
		 0,
		 0,
		 run_filterless_captures_nothing_body},
		{"no-ring-link",
		 "ip",
		 PDUMP_TEST_RING_CAPACITY,
		 128,
		 0,
		 0,
		 run_no_ring_link_captures_nothing_body},
		{"rate-prefix-refill",
		 "ip",
		 PDUMP_TEST_RING_CAPACITY,
		 40,
		 0,
		 1000,
		 run_rate_prefix_and_refill_body},
		{"rate-full-queues",
		 "ip",
		 PDUMP_TEST_RING_CAPACITY,
		 40,
		 0,
		 1000,
		 run_rate_exhausted_both_queues_body},
		{"rate-shared-workers",
		 "ip",
		 PDUMP_TEST_RING_CAPACITY,
		 40,
		 0,
		 1000,
		 run_rate_shared_workers_and_independent_configs_body},

		{"rate-unlimited",
		 "ip",
		 PDUMP_TEST_RING_CAPACITY,
		 40,
		 0,
		 0,
		 run_rate_unlimited_body},
	};

	int res = TEST_SUCCESS;
	for (size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); ++i) {
		LOG(INFO, "%s running", cases[i].name);
		res = run_pdump_capture_case(ut, module, &gen, &cases[i]);
		if (res != TEST_SUCCESS) {
			LOG(ERROR, "%s failed", cases[i].name);
			break;
		}
		LOG(INFO, "%s passed", cases[i].name);
	}

	static const struct {
		const char *name;
		int (*run)(
			struct dataplane_ut *ut,
			struct module *module,
			struct pdump_test_gen *gen
		);
	} tests[] = {
		{"filter_verdict_matches_libpcap",
		 run_filter_verdict_matches_libpcap_test},
		{"misencoded_shift_stays_interpreted",
		 run_misencoded_shift_stays_interpreted_test},
		{"rejected_program_stays_interpreted",
		 run_rejected_program_stays_interpreted_test},
		{"program_with_stack_stays_interpreted",
		 run_program_with_stack_stays_interpreted_test},
		{"native_code_follows_generations",
		 run_native_code_follows_generations_test},
		{"filter_code_is_the_configs_own",
		 run_filter_code_is_the_configs_own_test},
		{"filter_code_is_bounded", run_filter_code_is_bounded_test},
	};
	if (res == TEST_SUCCESS) {
		for (size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); ++i) {
			LOG(INFO, "%s running", tests[i].name);
			res = tests[i].run(ut, module, &gen);
			LOG(res == TEST_SUCCESS ? INFO : ERROR,
			    "%s %s",
			    tests[i].name,
			    res == TEST_SUCCESS ? "passed" : "failed");
			if (res != TEST_SUCCESS) {
				break;
			}
		}
	}

	if (res == TEST_SUCCESS) {
		LOG(INFO, "min_ring_capacity_holds_largest_record running");
		res = run_pdump_min_ring_capacity_holds_largest_record_test(ut);
		LOG(res == TEST_SUCCESS ? INFO : ERROR,
		    "min_ring_capacity_holds_largest_record %s",
		    res == TEST_SUCCESS ? "passed" : "failed");
	}

	pdump_test_gen_destroy(&gen);
	free(module);
	harness_free(harness);

	// The test leaves the code of a freed instance held for good, so it
	// runs after every test that counts the code.
	if (res == TEST_SUCCESS) {
		LOG(INFO, "commit_spares_a_freed_instance running");
		res = run_commit_spares_a_freed_instance_test();
		LOG(res == TEST_SUCCESS ? INFO : ERROR,
		    "commit_spares_a_freed_instance %s",
		    res == TEST_SUCCESS ? "passed" : "failed");
	}

	return (res == TEST_SUCCESS) ? 0 : 1;
}
