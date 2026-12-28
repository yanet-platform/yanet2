// Coordinate two worker rounds under one delivery lock.

#include <errno.h>
#include <pthread.h>
#include <stdlib.h>
#include <time.h>

#include "dataplane_ut.inc.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/worker/rx_service.h"

struct round_pair {
	struct dataplane_ut *ut;
	struct dataplane_ut_lane *lanes;
	uint16_t device;
	int (*pause)(const struct timespec *);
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

static void
reach_gate(void) {
	struct round_pair *pair = active_pair;
	pthread_mutex_lock(&pair->lock);
	pair->reached[worker] = true;
	pthread_cond_broadcast(&pair->changed);
	wait_for_lane(pair, 1 - worker);
	if (!worker && !pair->error && pair->pause) {
		pair->error = pair->pause(&pair->deadline);
	}
	pthread_mutex_unlock(&pair->lock);
}

static void
run_lane(struct round_pair *pair, unsigned idx) {
	struct dataplane_ut_lane *lane = &pair->lanes[idx];
	worker = idx;
	struct dataplane_ut_clock timer = {
		.samples = lane->script,
		.gate = lane->gate,
		.on_gate = reach_gate,
	};
	dataplane_ut_set_clock(&timer);
	active_pair = pair;
	dataplane_ut_run_locked(
		pair->ut, idx, &pair->device, &lane->input, &lane->result
	);
	active_pair = NULL;
	dataplane_ut_set_clock(NULL);
	lane->reads = timer.reads;
	pthread_mutex_lock(&pair->lock);
	if (lane->gate == 0) {
		pair->reached[idx] = true;
	}
	if (!pair->error &&
	    (!pair->reached[idx] || lane->reads != lane->script[0])) {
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
	struct dataplane_ut *ut,
	uint16_t device,
	struct dataplane_ut_lane lanes[2],
	int (*pause)(const struct timespec *)
) {
	if ((pause && lanes[1].gate) || ut->dp_config->worker_count < 2 ||
	    !lanes[0].gate || lanes[0].input.first == lanes[1].input.first ||
	    (device && device >= ut->dp_config->dp_topology.device_count)) {
		return -EINVAL;
	}
	for (unsigned idx = 0; idx < 2; idx++) {
		const struct dataplane_ut_lane *lane = &lanes[idx];
		if (!lane->input.first || lane->input.first->next ||
		    !worker_rx_admits(packet_to_mbuf(lane->input.first)) ||
		    !lane->script ||
		    (lane->gate != DATAPLANE_UT_CHECKPOINT &&
		     lane->gate > lane->script[0])) {
			return -EINVAL;
		}
	}
	struct round_pair pair = {
		.ut = ut,
		.device = device,
		.lanes = lanes,
		.pause = pause,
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
