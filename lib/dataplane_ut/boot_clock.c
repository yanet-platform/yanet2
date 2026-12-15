// Script boot time for one synchronous round linked with --wrap=clock_gettime.

#include <errno.h>
#include <pthread.h>
#include <stdlib.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#include "lib/dataplane/config/zone.h"
#include "dataplane_ut.inc.h"

static _Thread_local const uint64_t *samples;
static _Thread_local uint64_t reads;

struct round_pair {
	struct dataplane_ut *ut;
	struct dataplane_ut_lane *lanes;
	uint16_t device;
	pthread_mutex_t lock;
	pthread_cond_t changed;
	struct timespec deadline;
	bool reached[2];
	int error;
};

static _Thread_local struct round_pair *active_pair;
static _Thread_local unsigned worker;

// Every wait shares the same real deadline, independent of scripted time.
static void
wait_for_lane(struct round_pair *pair, unsigned other) {
	while (!pair->reached[other] && !pair->error) {
		int err = pthread_cond_timedwait(
			&pair->changed, &pair->lock, &pair->deadline
		);
		if (err) {
			pair->error = err;
			pthread_cond_broadcast(&pair->changed);
		}
	}
}

// Let the control plane finish a takeover before the first lane resumes.
static int
wait_for_control(const struct timespec *deadline) {
	const char *path = getenv("YANET_UT_PAIR_PAUSE");
	if (!path || !*path) {
		return 0;
	}
	if (mkdir(path, 0700)) {
		return errno;
	}
	while (!access(path, F_OK)) {
		struct timespec now;
		if (clock_gettime(CLOCK_MONOTONIC, &now)) {
			return errno;
		}
		if (now.tv_sec > deadline->tv_sec ||
		    (now.tv_sec == deadline->tv_sec &&
		     now.tv_nsec >= deadline->tv_nsec)) {
			return ETIMEDOUT;
		}
		nanosleep(&(struct timespec){.tv_nsec = 1000000}, NULL);
	}
	return errno == ENOENT ? 0 : errno;
}

static void
reach_gate(struct round_pair *pair) {
	pthread_mutex_lock(&pair->lock);
	pair->reached[worker] = true;
	pthread_cond_broadcast(&pair->changed);
	wait_for_lane(pair, 1 - worker);
	if (!worker && !pair->error && !pair->lanes[1].gate) {
		pair->error = wait_for_control(&pair->deadline);
	}
	pthread_mutex_unlock(&pair->lock);
}

int
__real_clock_gettime(clockid_t clock, struct timespec *instant);

int
__wrap_clock_gettime(clockid_t clock, struct timespec *instant) {
	if (clock != CLOCK_BOOTTIME || !samples) {
		return __real_clock_gettime(clock, instant);
	}
	reads++;
	if (active_pair && reads == active_pair->lanes[worker].gate) {
		reach_gate(active_pair);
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

uint64_t
dataplane_ut_run_timed(
	struct dataplane_ut *ut,
	size_t worker_idx,
	const uint16_t *device_ids,
	struct packet_list *input,
	struct dataplane_ut_round_result *result,
	const uint64_t *script
) {
	samples = script;
	reads = 0;
	dataplane_ut_run(ut, worker_idx, device_ids, input, result);
	samples = NULL;
	return reads;
}

static void
run_lane(struct round_pair *pair, unsigned idx) {
	struct dataplane_ut_lane *lane = &pair->lanes[idx];
	worker = idx;
	reads = 0;
	samples = lane->script;
	active_pair = pair;
	dataplane_ut_run_locked(
		pair->ut, idx, &pair->device, &lane->input, &lane->result
	);
	active_pair = NULL;
	samples = NULL;
	lane->reads = reads;
	pthread_mutex_lock(&pair->lock);
	if (lane->gate == 0) {
		pair->reached[idx] = true;
	}
	if (!pair->error &&
	    (!pair->reached[idx] || reads != lane->script[0])) {
		pair->error = EPROTO;
	}
	pthread_cond_broadcast(&pair->changed);
	pthread_mutex_unlock(&pair->lock);
}

static void *
second_lane(void *arg) {
	struct round_pair *pair = arg;
	// A completion gate must witness the entire second round while
	// worker zero is paused, including when worker one reads no clock.
	if (!pair->lanes[1].gate) {
		pthread_mutex_lock(&pair->lock);
		wait_for_lane(pair, 0);
		int err = pair->error;
		pthread_mutex_unlock(&pair->lock);
		if (err) {
			return NULL;
		}
	}
	run_lane(pair, 1);
	return NULL;
}

int
dataplane_ut_run_pair(
	struct dataplane_ut *ut, uint16_t device, struct dataplane_ut_lane lanes[2]
) {
	if (ut->dp_config->worker_count < 2 || !lanes[0].gate ||
	    lanes[0].input.first == lanes[1].input.first ||
	    (device && device >= ut->dp_config->dp_topology.device_count)) {
		return -EINVAL;
	}
	for (unsigned idx = 0; idx < 2; idx++) {
		const struct dataplane_ut_lane *lane = &lanes[idx];
		if (!lane->input.first || lane->input.first->next ||
		    !lane->script || lane->gate > lane->script[0]) {
			return -EINVAL;
		}
	}
	struct round_pair pair = {
		.ut = ut,
		.device = device,
		.lanes = lanes,
		.lock = PTHREAD_MUTEX_INITIALIZER,
	};
	pthread_condattr_t attr;
	int err = pthread_condattr_init(&attr);
	if (err) {
		goto done;
	}
	err = pthread_condattr_setclock(&attr, CLOCK_MONOTONIC);
	if (!err) {
		err = pthread_cond_init(&pair.changed, &attr);
	}
	pthread_condattr_destroy(&attr);
	if (err) {
		goto done;
	}
	pthread_mutex_t *lock = dp_config_external_round_lock(ut->dp_config);
	pthread_mutex_lock(lock);
	if (clock_gettime(CLOCK_MONOTONIC, &pair.deadline)) {
		err = errno;
	} else {
		pair.deadline.tv_sec += 2;
		pthread_t thread;
		err = pthread_create(&thread, NULL, second_lane, &pair);
		if (!err) {
			run_lane(&pair, 0);
			// Never let a thread retain a pointer into this stack.
			if (pthread_join(thread, NULL)) {
				abort();
			}
			err = pair.error;
		}
	}
	pthread_mutex_unlock(lock);
	pthread_cond_destroy(&pair.changed);
done:
	pthread_mutex_destroy(&pair.lock);
	return -err;
}
