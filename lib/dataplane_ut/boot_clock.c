// Script boot time for one synchronous round linked with --wrap=clock_gettime.

#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include "dataplane_ut.inc.h"

static _Thread_local struct dataplane_ut_clock *active_clock;

void
dataplane_ut_set_clock(struct dataplane_ut_clock *script) {
	active_clock = script;
}

void
dataplane_ut_checkpoint(void) {
	struct dataplane_ut_clock *script = active_clock;
	if (!script) {
		return;
	}
	if (script->gate == DATAPLANE_UT_CHECKPOINT) {
		script->gate = 0;
		script->on_gate();
	} else if (!script->samples && ++script->checkpoints % 32 == 0) {
		nanosleep(&(struct timespec){.tv_nsec = 1}, NULL);
	}
}

int
__real_clock_gettime(clockid_t clock, struct timespec *instant);

int
__wrap_clock_gettime(clockid_t clock, struct timespec *instant) {
	struct dataplane_ut_clock *script = active_clock;
	if (clock != CLOCK_BOOTTIME || !script) {
		return __real_clock_gettime(clock, instant);
	}
	const uint64_t *samples = script->samples;
	uint64_t reads = ++script->reads;
	if (!samples) {
		// Block briefly within the round so even a single CPU can run
		// a concurrent writer between bursts of real clock reads.
		if (reads % 32 == 0) {
			nanosleep(&(struct timespec){.tv_nsec = 1}, NULL);
		}
		return __real_clock_gettime(clock, instant);
	}
	if (reads == script->gate) {
		script->on_gate();
	}
	if (reads > samples[0] || samples[reads] == UINT64_MAX) {
		errno = EIO;
		return -1;
	}
	uint64_t milliseconds = samples[reads];
	instant->tv_sec = milliseconds / 1000;
	instant->tv_nsec = (milliseconds % 1000) * 1000000;
	return 0;
}

int
dataplane_ut_run_timed(
	struct dataplane_ut *ut,
	size_t worker_idx,
	const uint16_t *device_ids,
	struct packet_list *input,
	struct dataplane_ut_round_result *result,
	const uint64_t *script,
	uint64_t *reads
) {
	struct dataplane_ut_clock timer = {.samples = script};
	const char *mode = getenv("YANET_DATAPLANE_UT_YIELD_ON_CLOCK");
	bool yield = mode && strcmp(mode, "1") == 0;
	dataplane_ut_set_clock(script || yield ? &timer : NULL);
	int status =
		dataplane_ut_run(ut, worker_idx, device_ids, input, result);
	dataplane_ut_set_clock(NULL);
	*reads = timer.reads;
	return status;
}
