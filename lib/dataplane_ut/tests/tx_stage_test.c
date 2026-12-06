// Worker tx staging preserves flow affinity and accounts for every offer.
//
// A refusal must return the original packet to the failure list in order,
// whether the destination is unreachable or its pipe has filled.

#include "lib/dataplane_ut/tx_stage.h"

#include <assert.h>
#include <string.h>

// Keep the packet identity so refusals can be matched against offer order.
static struct packet *
offer(struct dataplane_ut_tx_stage *stage, uint16_t device, uint32_t hash) {
	struct packet *packet = dataplane_ut_tx_stage_packet(stage, hash);
	assert(packet != NULL);
	dataplane_ut_tx_stage_offer(stage, packet, device);
	return packet;
}

static void
run_hold_until_flush_test(struct dataplane_ut_tx_stage *stage) {
	for (size_t idx = 0; idx < 5; ++idx) {
		offer(stage, 1, 0);
	}
	assert(dataplane_ut_tx_stage_held(stage, 1, 0) == 5);
	assert(dataplane_ut_tx_stage_placed(stage, 1, 0) == 0);
	assert(dataplane_ut_tx_stage_tx_count(stage) == 0);

	dataplane_ut_tx_stage_flush(stage);
	assert(dataplane_ut_tx_stage_held(stage, 1, 0) == 0);
	assert(dataplane_ut_tx_stage_placed(stage, 1, 0) == 5);
	assert(dataplane_ut_tx_stage_tx_count(stage) == 5);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 0);
}

static void
run_destination_device_test(struct dataplane_ut_tx_stage *stage) {
	offer(stage, 0, 0);
	offer(stage, 2, 0);
	offer(stage, 2, 0);
	assert(dataplane_ut_tx_stage_held(stage, 0, 0) == 1);
	assert(dataplane_ut_tx_stage_held(stage, 1, 0) == 0);
	assert(dataplane_ut_tx_stage_held(stage, 2, 0) == 2);
}

static void
run_flow_affinity_test(struct dataplane_ut_tx_stage *stage) {
	for (uint32_t hash = 0; hash < 4; ++hash) {
		offer(stage, 0, hash);
	}
	for (uint32_t pipe = 0; pipe < 4; ++pipe) {
		assert(dataplane_ut_tx_stage_held(stage, 0, pipe) == 1);
	}
	for (size_t idx = 0; idx < 3; ++idx) {
		offer(stage, 0, 2);
	}
	assert(dataplane_ut_tx_stage_held(stage, 0, 2) == 4);
}

static void
run_mid_round_flush_test(struct dataplane_ut_tx_stage *stage) {
	enum { batch = 32 };
	for (size_t idx = 0; idx < batch; ++idx) {
		offer(stage, 0, 0);
	}
	assert(dataplane_ut_tx_stage_held(stage, 0, 0) == batch);
	assert(dataplane_ut_tx_stage_placed(stage, 0, 0) == 0);

	offer(stage, 0, 0);
	assert(dataplane_ut_tx_stage_placed(stage, 0, 0) == batch);
	assert(dataplane_ut_tx_stage_held(stage, 0, 0) == 1);
	assert(dataplane_ut_tx_stage_tx_count(stage) == batch);
}

static void
run_unreachable_device_test(struct dataplane_ut_tx_stage *stage) {
	struct packet *first = offer(stage, 0, 0);
	struct packet *second = offer(stage, 1, 0);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 2);
	assert(dataplane_ut_tx_stage_failed_at(stage, 0) == first);
	assert(dataplane_ut_tx_stage_failed_at(stage, 1) == second);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == 2);
	assert(dataplane_ut_tx_stage_tx_count(stage) == 0);
}

static void
run_unknown_device_test(struct dataplane_ut_tx_stage *stage) {
	enum { devices = 2 };
	struct packet *just_past = offer(stage, devices, 0);
	struct packet *well_past = offer(stage, devices + 16, 0);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 2);
	assert(dataplane_ut_tx_stage_failed_at(stage, 0) == just_past);
	assert(dataplane_ut_tx_stage_failed_at(stage, 1) == well_past);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == 0);
}

static void
run_full_pipe_refusal_test(struct dataplane_ut_tx_stage *stage) {
	enum { offered = (1 << 10) + 32 };
	struct packet *packets[offered];
	for (size_t idx = 0; idx < offered; ++idx) {
		packets[idx] = offer(stage, 0, 0);
	}
	dataplane_ut_tx_stage_flush(stage);

	size_t failed = dataplane_ut_tx_stage_failed_count(stage);
	assert(failed > 0 && failed <= offered);
	assert(dataplane_ut_tx_stage_tx_count(stage) +
		       dataplane_ut_tx_stage_tx_drops(stage) ==
	       offered);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == failed);
	for (size_t idx = 0; idx < failed; ++idx) {
		assert(dataplane_ut_tx_stage_failed_at(stage, idx) ==
		       packets[offered - failed + idx]);
	}
}

int
main(int argc, char **argv) {
	static const struct {
		const char *name;
		uint32_t devices;
		uint32_t pipes_per_device;
		void (*run)(struct dataplane_ut_tx_stage *);
	} cases[] = {
		{"TestStageHoldsPacketsUntilFlush",
		 2,
		 1,
		 run_hold_until_flush_test},
		{"TestStageRoutesByDestinationDevice",
		 3,
		 1,
		 run_destination_device_test},
		{"TestStageSpreadsFlowsAcrossPipes",
		 1,
		 4,
		 run_flow_affinity_test},
		{"TestStageFlushesAFullPipeMidRound",
		 1,
		 1,
		 run_mid_round_flush_test},
		{"TestStageRequeuesPacketsForAnUnreachableDevice",
		 2,
		 0,
		 run_unreachable_device_test},
		{"TestStageRequeuesAnOutOfRangeDeviceUncounted",
		 2,
		 1,
		 run_unknown_device_test},
		{"TestStageRequeuesWhatAPipeRefuses",
		 1,
		 1,
		 run_full_pipe_refusal_test},
	};
	assert(argc == 2);
	for (size_t idx = 0; idx < sizeof(cases) / sizeof(cases[0]); ++idx) {
		if (strcmp(argv[1], cases[idx].name) == 0) {
			struct dataplane_ut_tx_stage *stage =
				dataplane_ut_tx_stage_new(
					cases[idx].devices,
					cases[idx].pipes_per_device
				);
			assert(stage != NULL);
			cases[idx].run(stage);
			dataplane_ut_tx_stage_free(stage);
			return 0;
		}
	}
	return 1;
}
