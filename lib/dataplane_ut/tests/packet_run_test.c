// A handler takes the input list off its front, follows the links batch
// by batch and places a run of consecutive packets with one splice, on a
// front's own lists or through the module routing onto a device entry.
//
// The scenarios pin that a detached list keeps its order and its received
// totals and leaves an input that takes packets again, that placing a
// batch leaves the rest of the list intact, that a run lands in list
// order with the byte totals of its packets, that a routed run or a
// routed packet reaches the entry's schedule, spends one redirect and is
// counted as rescheduled on the originating front, that a route the
// redirect budget refuses drops the packet on that front and counts it as
// rescheduled all the same, and that a run of no packet routes nothing.

#include "common/rlist.h"
#include "common/test_assert.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/pipeline/schedule.h"

#include <rte_mbuf.h>

#include <stdio.h>
#include <string.h>

#define PACKET_RUN_TEST_PACKETS 5

// A packet of the scenarios: zeroed, with a byte length and, through a
// stand-in mbuf beside it, the same packet length.
struct packet_run_test_packet {
	struct packet packet;
	struct rte_mbuf mbuf;
};

// The module side of the routing scenarios: a module context under a
// redirect budget of four and the counters of the target entry, a row of
// six of two values whose recirculation drops are the fifth.
//
// The generation and the entry end in a flexible array, so a scenario
// holds each as an object of its own and this struct carries neither.
struct packet_run_test_target {
	struct module_ectx module;
	uint64_t counters[12];
};

// The values of the recirculation drop counter of the target entry: the
// fifth of its row, behind four counters of two values.
static const uint64_t *
packet_run_test_drop_counter(const struct packet_run_test_target *target) {
	return target->counters + 2 * 4;
}

// Receives five packets of distinct byte lengths on the input list of an
// initialised front.
static void
packet_run_test_fill(
	struct packet_front *front, struct packet_run_test_packet *packets
) {
	packet_front_init(front);
	for (uint32_t idx = 0; idx < PACKET_RUN_TEST_PACKETS; ++idx) {
		memset(&packets[idx], 0, sizeof(packets[idx]));
		packets[idx].packet.mbuf = &packets[idx].mbuf;
		packets[idx].packet.data_len = 10 * (idx + 1);
		packets[idx].mbuf.pkt_len = 10 * (idx + 1);
		packet_front_input(front, &packets[idx].packet);
	}
}

// Builds the routing target: the entry sits on the generation's home
// list with an empty schedule, counting its recirculation drops in the
// counter of the target, whose module context routes under the
// generation.
static void
packet_run_test_target_init(
	struct packet_run_test_target *target,
	struct config_gen_ectx *gen,
	struct device_entry_ectx *entry
) {
	memset(target, 0, sizeof(*target));
	memset(gen, 0, sizeof(*gen));
	memset(entry, 0, sizeof(*entry));
	rlist_init(&gen->entry_list);
	rlist_init(&gen->ready_list);
	packet_inbox_init(&entry->schedule);
	rlist_add(&gen->entry_list, &entry->schedule_node);
	entry->schedule_list = device_entry_schedule_home;
	entry->counter_packet = (struct counter_value_handle *)target->counters;
	target->module.packet_recirc_limit = 4;
	target->module.abs_config_gen_ectx = gen;
}

// Asserts that the first count packets of a routed run each spent one
// redirect: what remains of the budget of each is one below the limit.
static int
packet_run_test_assert_redirected(
	const struct packet_run_test_target *target,
	const struct packet_run_test_packet *packets,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		TEST_ASSERT_EQUAL(
			packets[idx].packet.recirc_remaining,
			target->module.packet_recirc_limit - 1,
			"each routed packet spent one redirect, at %u",
			idx
		);
	}
	return TEST_SUCCESS;
}

// Collects a batch off a detached list as a handler does, stepping past
// each packet it takes, and returns how many it took.
static uint32_t
packet_run_test_next_batch(
	struct packet **rest, struct packet **batch, uint32_t capacity
) {
	uint32_t count = 0;
	for (; *rest != NULL && count < capacity; ++count) {
		batch[count] = *rest;
		*rest = batch[count]->next;
	}
	return count;
}

// Takes the input list off the front and collects its first batch, for a
// scenario that leaves the rest of the packets alone.
static uint32_t
packet_run_test_first_batch(
	struct packet_front *front, struct packet **batch, uint32_t capacity
) {
	struct packet *rest = packet_front_detach_input(front);
	return packet_run_test_next_batch(&rest, batch, capacity);
}

// Detaching takes every packet in one step: they stay linked in list
// order, the input list is empty and the received totals stay.
static int
run_packet_run_detach_all_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);

	struct packet *packet = packet_front_detach_input(&front);
	for (uint32_t idx = 0; idx < PACKET_RUN_TEST_PACKETS; ++idx) {
		TEST_ASSERT_EQUAL(
			(long)packet,
			(long)&packets[idx].packet,
			"the packets stay linked in list order, at %u",
			idx
		);
		packet = packet->next;
	}
	TEST_ASSERT_NULL(packet, "the last packet ends the list");

	TEST_ASSERT_NULL(packet_list_first(&front.input), "the list is empty");
	TEST_ASSERT_NULL(front.input.last, "the tail is reset with the list");
	TEST_ASSERT_EQUAL(
		5, packet_front_input_count(&front), "the received count stays"
	);
	TEST_ASSERT_EQUAL(
		150, packet_front_input_bytes(&front), "the received bytes stay"
	);
	return TEST_SUCCESS;
}

// A detached list is worked through batch by batch: placing a batch cuts
// it off the rest, which stays linked and follows as the next batch.
static int
run_packet_run_detach_batches_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct packet *rest = packet_front_detach_input(&front);

	struct packet *batch[3];
	uint32_t count = packet_run_test_next_batch(&rest, batch, 3);
	TEST_ASSERT_EQUAL(3, count, "the batch holds what was asked for");
	TEST_ASSERT_EQUAL(
		(long)batch[0], (long)&packets[0].packet, "first of the batch"
	);
	TEST_ASSERT_EQUAL(
		(long)batch[1], (long)&packets[1].packet, "second of the batch"
	);
	TEST_ASSERT_EQUAL(
		(long)batch[2], (long)&packets[2].packet, "third of the batch"
	);

	packet_front_output_run(&front, batch, count);
	TEST_ASSERT_NULL(
		packets[2].packet.next, "the placed batch ends at its last"
	);
	TEST_ASSERT_EQUAL(
		(long)rest,
		(long)&packets[3].packet,
		"the rest starts behind the batch"
	);

	count = packet_run_test_next_batch(&rest, batch, 3);
	TEST_ASSERT_EQUAL(2, count, "the next batch holds the rest");
	TEST_ASSERT_EQUAL(
		(long)batch[0], (long)&packets[3].packet, "first of the rest"
	);
	TEST_ASSERT_EQUAL(
		(long)batch[1], (long)&packets[4].packet, "last of the rest"
	);
	TEST_ASSERT_NULL(rest, "nothing is left");

	packet_front_output_run(&front, batch, count);
	TEST_ASSERT_EQUAL(
		(long)packets[2].packet.next,
		(long)&packets[3].packet,
		"the batches are listed one behind the other"
	);
	TEST_ASSERT_EQUAL(
		5, packet_list_count(&front.output), "with every packet"
	);
	TEST_ASSERT_EQUAL(
		5, packet_front_output_count(&front), "every packet is counted"
	);
	TEST_ASSERT_EQUAL(
		150, packet_front_output_bytes(&front), "with its bytes"
	);
	return TEST_SUCCESS;
}

// A list emptied by a detach takes packets again, after its tail.
static int
run_packet_run_detach_refill_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	packet_front_detach_input(&front);

	packet_front_input(&front, &packets[2].packet);
	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&front.input),
		(long)&packets[2].packet,
		"a packet listed on the emptied list is its head"
	);
	TEST_ASSERT_NULL(
		packets[2].packet.next, "the packet listed last ends the list"
	);

	packet_front_input(&front, &packets[0].packet);
	TEST_ASSERT_EQUAL(
		(long)packets[2].packet.next,
		(long)&packets[0].packet,
		"the next one follows it"
	);

	TEST_ASSERT_EQUAL(
		(long)packet_front_detach_input(&front),
		(long)&packets[2].packet,
		"the next detach returns the packets listed since"
	);
	TEST_ASSERT_NULL(
		packets[0].packet.next, "and only the packets listed since"
	);
	return TEST_SUCCESS;
}

// Detaching with nothing listed returns no packet and leaves the empty
// list as it is.
static int
run_packet_run_detach_nothing_test(void) {
	struct packet_front front;
	packet_front_init(&front);

	TEST_ASSERT_NULL(
		packet_front_detach_input(&front), "an empty list has no packet"
	);
	TEST_ASSERT_NULL(front.input.first, "the empty list keeps no head");
	TEST_ASSERT_NULL(front.input.last, "the empty list keeps no tail");
	TEST_ASSERT_EQUAL(
		0, packet_front_input_count(&front), "nothing was received"
	);
	return TEST_SUCCESS;
}

// A run appended to an empty output list and one appended behind it
// land in list order, each counted with the bytes of its packets.
static int
run_packet_run_output_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct packet *batch[PACKET_RUN_TEST_PACKETS];
	packet_run_test_first_batch(&front, batch, PACKET_RUN_TEST_PACKETS);

	packet_front_output_run(&front, batch, 3);
	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&front.output),
		(long)&packets[0].packet,
		"the first run starts the output"
	);
	TEST_ASSERT_EQUAL(
		3, packet_front_output_count(&front), "the first run is counted"
	);
	TEST_ASSERT_EQUAL(
		60, packet_front_output_bytes(&front), "with its bytes"
	);

	packet_front_output_run(&front, batch + 3, 2);
	TEST_ASSERT_EQUAL(
		(long)packets[2].packet.next,
		(long)&packets[3].packet,
		"the second run follows the first"
	);
	TEST_ASSERT_EQUAL(
		(long)front.output.last,
		(long)&packets[4].packet.next,
		"the tail ends at the second run"
	);
	TEST_ASSERT_NULL(
		packets[4].packet.next, "the last packet ends the list"
	);
	TEST_ASSERT_EQUAL(5, packet_list_count(&front.output), "every packet");
	TEST_ASSERT_EQUAL(
		5, packet_front_output_count(&front), "the runs are counted"
	);
	TEST_ASSERT_EQUAL(
		150, packet_front_output_bytes(&front), "with their bytes"
	);
	return TEST_SUCCESS;
}

// A dropped run lands in list order on the drop list, counted with the
// bytes of its packets, and a later dropped packet follows it.
static int
run_packet_run_drop_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct packet *batch[PACKET_RUN_TEST_PACKETS];
	packet_run_test_first_batch(&front, batch, PACKET_RUN_TEST_PACKETS);

	packet_front_drop_run(&front, batch + 1, 3);
	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&front.drop),
		(long)&packets[1].packet,
		"the run starts the drop list"
	);
	TEST_ASSERT_EQUAL(
		3, packet_list_count(&front.drop), "with every packet"
	);
	TEST_ASSERT_EQUAL(
		3, packet_front_drop_count(&front), "the run is counted"
	);
	TEST_ASSERT_EQUAL(
		90, packet_front_drop_bytes(&front), "with its bytes"
	);

	packet_front_drop(&front, &packets[0].packet);
	TEST_ASSERT_EQUAL(
		(long)packets[3].packet.next,
		(long)&packets[0].packet,
		"a packet dropped later follows the run"
	);
	TEST_ASSERT_EQUAL(
		4, packet_front_drop_count(&front), "and is counted after it"
	);
	TEST_ASSERT_EQUAL(
		100, packet_front_drop_bytes(&front), "with its bytes"
	);
	return TEST_SUCCESS;
}

// A run appended to a listed input lands behind the listed packets and
// is counted with the bytes of its packets.
static int
run_packet_run_input_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct packet *batch[PACKET_RUN_TEST_PACKETS];
	packet_run_test_first_batch(&front, batch, PACKET_RUN_TEST_PACKETS);

	packet_front_input_run(&front, batch, 2);
	packet_front_input_run(&front, batch + 2, 3);
	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&front.input),
		(long)&packets[0].packet,
		"the first run starts the input"
	);
	TEST_ASSERT_EQUAL(
		(long)packets[1].packet.next,
		(long)&packets[2].packet,
		"the second run follows the first"
	);
	TEST_ASSERT_EQUAL(
		(long)front.input.last,
		(long)&packets[4].packet.next,
		"the tail ends at the second run"
	);
	TEST_ASSERT_EQUAL(
		5, packet_list_count(&front.input), "every packet is listed"
	);
	// The five received before the detach stay counted beside the two
	// runs.
	TEST_ASSERT_EQUAL(
		10, packet_front_input_count(&front), "the received packets"
	);
	TEST_ASSERT_EQUAL(
		300, packet_front_input_bytes(&front), "and their bytes"
	);
	return TEST_SUCCESS;
}

// A run routed to an output entry moves the entry onto the ready list
// and lands on its schedule in order, counted as rescheduled on the
// originating front and as input on the schedule.
static int
run_packet_run_route_output_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct config_gen_ectx gen;
	struct device_entry_ectx entry;
	struct packet_run_test_target target;
	packet_run_test_target_init(&target, &gen, &entry);
	struct packet *batch[3];
	uint32_t count = packet_run_test_first_batch(&front, batch, 3);
	TEST_ASSERT_EQUAL(3, count, "the batch holds three packets");

	module_ectx_route_output_run(
		&target.module, &front, &entry, batch, count
	);

	TEST_ASSERT_EQUAL(
		device_entry_schedule_ready,
		entry.schedule_list,
		"the entry is ready for the round"
	);
	TEST_ASSERT(rlist_empty(&gen.entry_list), "and left the home list");
	TEST_ASSERT(!rlist_empty(&gen.ready_list), "for the ready list");

	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&entry.schedule.input),
		(long)&packets[0].packet,
		"the run starts the schedule"
	);
	TEST_ASSERT_EQUAL(
		3, packet_list_count(&entry.schedule.input), "with every packet"
	);
	TEST_ASSERT_EQUAL(3, entry.schedule.input_count, "counted as input");
	TEST_ASSERT_EQUAL(60, entry.schedule.input_bytes, "with its bytes");
	TEST_ASSERT_EQUAL(
		3,
		packet_front_reschedule_count(&front),
		"rescheduled on the origin"
	);
	TEST_ASSERT_EQUAL(
		60, packet_front_reschedule_bytes(&front), "with its bytes"
	);
	TEST_ASSERT_EQUAL(
		0, packet_front_drop_count(&front), "nothing is dropped"
	);
	TEST_ASSERT_EQUAL(
		0,
		packet_run_test_drop_counter(&target)[0],
		"no recirculation drop"
	);
	TEST_ASSERT_SUCCESS(
		packet_run_test_assert_redirected(&target, packets, count),
		"every packet of the run spent one redirect"
	);
	return TEST_SUCCESS;
}

// A run routed to an input entry counts a reschedule on the originating
// front too.
static int
run_packet_run_route_input_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct config_gen_ectx gen;
	struct device_entry_ectx entry;
	struct packet_run_test_target target;
	packet_run_test_target_init(&target, &gen, &entry);
	struct packet *batch[PACKET_RUN_TEST_PACKETS];
	packet_run_test_first_batch(&front, batch, PACKET_RUN_TEST_PACKETS);

	module_ectx_route_input_run(
		&target.module, &front, &entry, batch, PACKET_RUN_TEST_PACKETS
	);

	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&entry.schedule.input),
		(long)&packets[0].packet,
		"the run starts the schedule"
	);
	TEST_ASSERT_EQUAL(
		5,
		entry.schedule.input_count,
		"counted as input on the schedule"
	);
	TEST_ASSERT_EQUAL(
		5,
		packet_front_reschedule_count(&front),
		"rescheduled on the origin"
	);
	TEST_ASSERT_EQUAL(
		150, packet_front_reschedule_bytes(&front), "with its bytes"
	);
	TEST_ASSERT_SUCCESS(
		packet_run_test_assert_redirected(
			&target, packets, PACKET_RUN_TEST_PACKETS
		),
		"every packet of the run spent one redirect"
	);
	return TEST_SUCCESS;
}

// A run of no packet, given as no array at all, routes nothing: the
// entry stays on its home list and the front counts no reschedule.
static int
run_packet_run_route_empty_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct config_gen_ectx gen;
	struct device_entry_ectx entry;
	struct packet_run_test_target target;
	packet_run_test_target_init(&target, &gen, &entry);

	module_ectx_route_output_run(&target.module, &front, &entry, NULL, 0);

	TEST_ASSERT_EQUAL(
		device_entry_schedule_home,
		entry.schedule_list,
		"the entry stays on its home list"
	);
	TEST_ASSERT(rlist_empty(&gen.ready_list), "nothing is ready");
	TEST_ASSERT(
		packet_list_first(&entry.schedule.input) == NULL,
		"the schedule holds no packet"
	);
	TEST_ASSERT_EQUAL(
		0,
		packet_front_reschedule_count(&front),
		"nothing is rescheduled"
	);
	TEST_ASSERT_EQUAL(
		0, packet_front_reschedule_bytes(&front), "and no byte"
	);
	return TEST_SUCCESS;
}

// A packet out of redirect budget inside a run is dropped on the
// originating schedule and counted for the target entry, while the
// packets around it reach the entry in order.
static int
run_packet_run_route_exhausted_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct config_gen_ectx gen;
	struct device_entry_ectx entry;
	struct packet_run_test_target target;
	packet_run_test_target_init(&target, &gen, &entry);
	struct packet *batch[4];
	uint32_t count = packet_run_test_first_batch(&front, batch, 4);
	TEST_ASSERT_EQUAL(4, count, "the batch holds four packets");

	packets[1].packet.recirc_initialized = 1;
	packets[1].packet.recirc_remaining = 0;

	module_ectx_route_output_run(
		&target.module, &front, &entry, batch, count
	);

	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&entry.schedule.input),
		(long)&packets[0].packet,
		"the stretch before the dropped packet starts the schedule"
	);
	TEST_ASSERT_EQUAL(
		(long)packets[0].packet.next,
		(long)&packets[2].packet,
		"the stretch after it follows the one before"
	);
	TEST_ASSERT_EQUAL(
		3, packet_list_count(&entry.schedule.input), "three packets"
	);
	TEST_ASSERT_EQUAL(80, entry.schedule.input_bytes, "their bytes");
	// Every routed packet spent one redirect, the dropped one kept none.
	TEST_ASSERT_SUCCESS(
		packet_run_test_assert_redirected(&target, packets, 1),
		"the packet before the dropped one spent one redirect"
	);
	TEST_ASSERT_SUCCESS(
		packet_run_test_assert_redirected(&target, packets + 2, 2),
		"the packets after the dropped one spent one redirect each"
	);
	TEST_ASSERT_EQUAL(
		0,
		packets[1].packet.recirc_remaining,
		"the dropped one kept none"
	);

	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&front.drop),
		(long)&packets[1].packet,
		"the exhausted packet is dropped on the origin"
	);
	TEST_ASSERT_EQUAL(
		1, packet_front_drop_count(&front), "and only that one"
	);
	TEST_ASSERT_EQUAL(
		1,
		packet_run_test_drop_counter(&target)[0],
		"the entry counts the recirculation drop"
	);
	TEST_ASSERT_EQUAL(
		20,
		packet_run_test_drop_counter(&target)[1],
		"with the bytes of the dropped packet"
	);
	TEST_ASSERT_EQUAL(
		4,
		packet_front_reschedule_count(&front),
		"every packet is rescheduled"
	);
	TEST_ASSERT_EQUAL(
		100, packet_front_reschedule_bytes(&front), "with every byte"
	);
	return TEST_SUCCESS;
}

// A packet routed on its own to an output entry reaches the schedule of
// the entry, spends one redirect and counts as rescheduled on the
// originating front, with its bytes.
static int
run_packet_route_output_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct config_gen_ectx gen;
	struct device_entry_ectx entry;
	struct packet_run_test_target target;
	packet_run_test_target_init(&target, &gen, &entry);
	struct packet *batch[1];
	TEST_ASSERT_EQUAL(
		1,
		packet_run_test_first_batch(&front, batch, 1),
		"the batch holds one packet"
	);

	module_ectx_route_output(&target.module, &front, &entry, batch[0]);

	TEST_ASSERT_EQUAL(
		device_entry_schedule_ready,
		entry.schedule_list,
		"the entry is ready for the round"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&entry.schedule.input),
		(long)batch[0],
		"the packet starts the schedule"
	);
	TEST_ASSERT_EQUAL(1, entry.schedule.input_count, "counted as input");
	TEST_ASSERT_EQUAL(10, entry.schedule.input_bytes, "with its bytes");
	TEST_ASSERT_EQUAL(
		1,
		packet_front_reschedule_count(&front),
		"rescheduled on the origin"
	);
	TEST_ASSERT_EQUAL(
		10, packet_front_reschedule_bytes(&front), "with its bytes"
	);
	TEST_ASSERT_EQUAL(
		0, packet_front_drop_count(&front), "nothing is dropped"
	);
	TEST_ASSERT_EQUAL(
		0,
		packet_run_test_drop_counter(&target)[0],
		"no recirculation drop"
	);
	TEST_ASSERT_SUCCESS(
		packet_run_test_assert_redirected(&target, packets, 1),
		"the packet spent one redirect"
	);
	return TEST_SUCCESS;
}

// A packet routed on its own with no redirect left is dropped on the
// originating front and counted for the target entry, which it does not
// reach, and counts as rescheduled on the front all the same, with its
// bytes.
static int
run_packet_route_input_exhausted_test(void) {
	struct packet_front front;
	struct packet_run_test_packet packets[PACKET_RUN_TEST_PACKETS];
	packet_run_test_fill(&front, packets);
	struct config_gen_ectx gen;
	struct device_entry_ectx entry;
	struct packet_run_test_target target;
	packet_run_test_target_init(&target, &gen, &entry);
	struct packet *batch[1];
	TEST_ASSERT_EQUAL(
		1,
		packet_run_test_first_batch(&front, batch, 1),
		"the batch holds one packet"
	);

	packets[0].packet.recirc_initialized = 1;
	packets[0].packet.recirc_remaining = 0;

	module_ectx_route_input(&target.module, &front, &entry, batch[0]);

	TEST_ASSERT_EQUAL(
		device_entry_schedule_home,
		entry.schedule_list,
		"the entry stays on its home list"
	);
	TEST_ASSERT(rlist_empty(&gen.ready_list), "nothing is ready");
	TEST_ASSERT(
		packet_list_first(&entry.schedule.input) == NULL,
		"the schedule holds no packet"
	);
	TEST_ASSERT_EQUAL(
		0,
		packets[0].packet.recirc_remaining,
		"the packet spent no redirect"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_first(&front.drop),
		(long)batch[0],
		"the exhausted packet is dropped on the origin"
	);
	TEST_ASSERT_EQUAL(
		1, packet_front_drop_count(&front), "and only that one"
	);
	TEST_ASSERT_EQUAL(
		1,
		packet_run_test_drop_counter(&target)[0],
		"the entry counts the recirculation drop"
	);
	TEST_ASSERT_EQUAL(
		10,
		packet_run_test_drop_counter(&target)[1],
		"with the bytes of the dropped packet"
	);
	TEST_ASSERT_EQUAL(
		1,
		packet_front_reschedule_count(&front),
		"rescheduled on the origin"
	);
	TEST_ASSERT_EQUAL(
		10, packet_front_reschedule_bytes(&front), "with its bytes"
	);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("info");
	int res = run_packet_run_detach_all_test();
	if (res == TEST_SUCCESS) {
		res = run_packet_run_detach_batches_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_run_detach_refill_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_run_detach_nothing_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_run_output_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_run_drop_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_run_input_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_run_route_output_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_run_route_input_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_run_route_exhausted_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_run_route_empty_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_route_output_test();
	}
	if (res == TEST_SUCCESS) {
		res = run_packet_route_input_exhausted_test();
	}
	if (res != TEST_SUCCESS) {
		LOG(ERROR, "test packet_run failed");
		return 1;
	}
	LOG(INFO, "test packet_run passed");
	return 0;
}
