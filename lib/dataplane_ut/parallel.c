// Replay one batch on independent workers under a single generation lock.

#include <errno.h>
#include <limits.h>
#include <pthread.h>
#include <sched.h>
#include <stdlib.h>

#include <rte_pause.h>

#include "dataplane_ut.inc.h"
#include "lib/dataplane/config/zone.h"
#include "parallel.h"
#include "profile.h"

struct group {
	const struct dataplane_ut_replay *replay;
	const struct dataplane_ut_parallel *run;
	size_t burst_size;
	size_t ready;
	uint64_t start;
	int error;
};

struct lane {
	struct group *group;
	struct dataplane_ut_stream *stream;
	size_t first;
	pthread_t thread;
	uint64_t time_ns;
};

static void
cancel(struct lane *lane, int error, int64_t failed_at) {
	int expected = 0;
	if (__atomic_compare_exchange_n(
		    &lane->group->error,
		    &expected,
		    error,
		    false,
		    __ATOMIC_RELAXED,
		    __ATOMIC_RELAXED
	    )) {
		lane->stream->failed_at = failed_at;
	}
}

// A kernel affinity mask can be wider than cpu_set_t even for CPU zero.
// A child may narrow its inherited mask but never widen it.
static int
pin_worker(uint64_t cpu) {
	for (int width = CPU_SETSIZE; width <= INT_MAX / 2; width *= 2) {
		size_t bytes = CPU_ALLOC_SIZE(width);
		cpu_set_t *mask = CPU_ALLOC(width);
		if (mask == NULL) {
			return -ENOMEM;
		}
		if (sched_getaffinity(0, bytes, mask)) {
			int err = errno;
			CPU_FREE(mask);
			if (err != EINVAL) {
				return -err;
			}
			continue;
		}
		int rc = -EINVAL;
		if (cpu < (uint64_t)width && CPU_ISSET_S(cpu, bytes, mask)) {
			CPU_ZERO_S(bytes, mask);
			CPU_SET_S(cpu, bytes, mask);
			if (sched_setaffinity(0, bytes, mask) ||
			    sched_getaffinity(0, bytes, mask)) {
				rc = -errno;
			} else if (CPU_COUNT_S(bytes, mask) == 1 &&
				   CPU_ISSET_S(cpu, bytes, mask)) {
				rc = 0;
			}
		}
		CPU_FREE(mask);
		return rc;
	}
	return -EOVERFLOW;
}

static bool
cancelled(struct group *group) {
	return __atomic_load_n(&group->error, __ATOMIC_RELAXED) != 0;
}

// The last pinned thread releases the rest. A creation failure must also
// release threads already waiting for participants that will never arrive.
static uint64_t
start_together(struct group *group) {
	if (__atomic_add_fetch(&group->ready, 1, __ATOMIC_ACQ_REL) ==
	    group->run->count) {
		uint64_t start = dataplane_ut_now_ns();
		__atomic_store_n(&group->start, start, __ATOMIC_RELEASE);
		return start;
	}
	while (!cancelled(group)) {
		uint64_t start =
			__atomic_load_n(&group->start, __ATOMIC_ACQUIRE);
		if (start != 0) {
			return start;
		}
		rte_pause();
	}
	return 0;
}

// Absolute offsets keep short tails and late bursts from moving the next
// deadline. The caller checks the duration of the entire stream first.
static __uint128_t
offset_ns(uint64_t packets, uint64_t rate) {
	return (__uint128_t)packets * 1000000000 / rate;
}

static void *
run_stream(void *argument) {
	struct lane *lane = argument;
	struct group *group = lane->group;
	struct dataplane_ut_stream sample = *lane->stream;
	int err = pin_worker(sample.cpu);
	if (err) {
		cancel(lane, err, -1);
		return NULL;
	}
	if (!group->run->rounds) {
		return NULL;
	}
	struct dataplane_ut_replay replay = *group->replay;
	replay.worker = sample.worker;
	uint64_t time_ns = lane->time_ns;
	replay.time_ns = &time_ns;
	bool histogram = group->run->histogram;
	uint64_t start = start_together(group);
	if (start == 0) {
		return NULL;
	}
	sample.start_ns = dataplane_ut_now_ns() - start;
	for (uint64_t pass = 0; pass < group->run->rounds; ++pass) {
		size_t first = 0;
		do {
			size_t count =
				RTE_MIN(group->burst_size,
					sample.frames - first);
			uint64_t before = 0;
			if (sample.rate) {
				uint64_t due =
					start +
					offset_ns(sample.packets, sample.rate);
				while ((before = dataplane_ut_now_ns()) < due) {
					if (cancelled(group)) {
						goto done;
					}
					rte_pause();
				}
				sample.max_lag_ns =
					RTE_MAX(sample.max_lag_ns,
						before - due);
			} else if (histogram) {
				before = dataplane_ut_now_ns();
			}
			if (cancelled(group)) {
				goto done;
			}
			int rc = dataplane_ut_replay_burst(
				&replay, lane->first + first, count
			);
			if (rc) {
				cancel(lane, rc, sample.bursts + 1);
				goto done;
			}
			if (histogram) {
				uint64_t end = dataplane_ut_now_ns();
				uint64_t ns = end - before;
				sample.finish_ns = end - start;
				sample.max_burst_ns =
					RTE_MAX(sample.max_burst_ns, ns);
				++sample.histogram
					  [ns ? 64 - __builtin_clzll(ns) : 0];
			}
			++sample.bursts;
			sample.packets += count;
			first += count;
		} while (first < sample.frames);
	}
	if (!histogram) {
		sample.finish_ns = dataplane_ut_now_ns() - start;
	}
	*lane->stream = sample;
done:
	lane->time_ns = time_ns;
	return NULL;
}

static int
validate(const struct group *group, size_t packets, uint64_t step_ns) {
	const struct dataplane_ut *ut = group->replay->ut;
	const struct dataplane_ut_parallel *run = group->run;
	if (!run->count || run->count > ut->dp_config->worker_count) {
		return -EINVAL;
	}
	for (size_t idx = 0; idx < run->count; ++idx) {
		struct dataplane_ut_stream *stream = &run->streams[idx];
		stream->failed_at = -1;
		uint64_t frames = stream->frames;
		if (stream->worker >= ut->dp_config->worker_count ||
		    frames > packets || (stream->rate && !frames)) {
			return -EINVAL;
		}
		for (size_t prev = 0; prev < idx; ++prev) {
			if (run->streams[prev].worker == stream->worker ||
			    run->streams[prev].cpu == stream->cpu) {
				return -EINVAL;
			}
		}
		packets -= frames;
		uint64_t bursts =
			frames ? 1 + (frames - 1) / group->burst_size : 1;
		uint64_t remaining = UINT64_MAX - ut->mock_time_ns;
		if ((frames && run->rounds > UINT64_MAX / frames) ||
		    run->rounds > INT64_MAX / bursts ||
		    (step_ns && run->rounds > remaining / step_ns / bursts) ||
		    (stream->rate &&
		     offset_ns(frames * run->rounds, stream->rate) > INT64_MAX
		    )) {
			return -EOVERFLOW;
		}
		stream->failed_at = 0;
	}
	return packets ? -EINVAL : 0;
}

int
dataplane_ut_parallel_run(
	const struct dataplane_ut_replay *replay,
	const struct dataplane_ut_parallel *run,
	size_t packets,
	size_t burst_size,
	uint64_t step_ns
) {
	struct group group = {
		.replay = replay, .run = run, .burst_size = burst_size
	};
	int rc = validate(&group, packets, step_ns);
	if (rc) {
		return rc;
	}
	struct lane *lanes = calloc(run->count, sizeof(*lanes));
	if (lanes == NULL) {
		return -ENOMEM;
	}
	size_t first = 0;
	size_t started = 0;
	for (; started < run->count; ++started) {
		struct lane *lane = &lanes[started];
		lane->group = &group;
		lane->stream = &run->streams[started];
		lane->time_ns = replay->ut->mock_time_ns;
		lane->first = first;
		first += lane->stream->frames;
		int err = pthread_create(&lane->thread, NULL, run_stream, lane);
		if (err) {
			cancel(lane, -err, -1);
			break;
		}
	}
	uint64_t latest = replay->ut->mock_time_ns;
	for (size_t idx = 0; idx < started; ++idx) {
		if (pthread_join(lanes[idx].thread, NULL)) {
			abort();
		}
		latest = RTE_MAX(latest, lanes[idx].time_ns);
	}
	replay->ut->mock_time_ns = latest;
	free(lanes);
	return group.error;
}
