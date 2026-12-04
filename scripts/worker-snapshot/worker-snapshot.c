// Samples one worker's counters straight from the dataplane shared memory.
//
// The storage file is mapped read-only, so nothing is locked or written: a
// dataplane of another ABI, an instance that is not ready yet or a worker
// index out of range is refused. Each sample carries the TSC read just
// before the counters, together with the wall-clock time, and every worker
// is sampled in turn on each pass.
// Two columns follow the runs of large bursts, and one the packets the
// worker's devices dropped for lack of receive buffers. Around each line
// where that count grew, the lines within the window are the only ones
// printed, as they are the ones a drop can be tied to.
// Samples that observed the same iteration as the previous one of their
// worker are dropped; the rest accumulate in memory until SIGINT, when
// the workers are printed one after another: the first line of each as
// absolute values, every following one as the delta from its predecessor.

// Usage:
//
//	worker-snapshot [--storage path] [--interval us] [--window ms]
//	    <instance> <worker>...
#include <errno.h>
#include <fcntl.h>
#include <getopt.h>
#include <inttypes.h>
#include <signal.h>
#include <stdarg.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#if defined(__x86_64__)
#include <x86intrin.h>
#elif defined(__aarch64__)
#else
#error "worker-snapshot supports x86_64 and aarch64 only"
#endif

#include "lib/counters/counters.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/worker/counters.h"

#define DEFAULT_STORAGE_PATH "/dev/hugepages/yanet"

// Samples taken and discarded while a round completes under them.
#define READ_ATTEMPTS 64

// A sample: the worker's counters as read between two equal iteration
// counts.
struct snapshot {
	uint64_t tsc;
	struct timespec realtime;
	uint64_t iterations;
	uint64_t gen;
	uint64_t rx_packets;
	uint64_t tx_packets;
	// The sum of the out-of-buffer statistic over the worker's devices.
	uint64_t out_of_buffer;
	uint64_t rx_bursts[WORKER_RX_BURST_SIZE + 1];
};

// The device statistics a worker's out-of-buffer column adds up: one
// value per device the worker polls.
struct device_stats {
	const uint64_t **values;
	size_t count;
};

// The counters of one worker, resolved once and read on every sample.
struct worker_counters {
	struct dp_worker *worker;
	const uint64_t *iterations;
	const uint64_t *rx;
	const uint64_t *tx;
	const uint64_t *rx_bursts;
	size_t rx_burst_count;
	struct device_stats out_of_buffer;
};

struct snapshot_log {
	struct snapshot *entries;
	size_t count;
	size_t capacity;
};

// One worker being sampled: its counters and what was kept of them.
struct worker_capture {
	uint64_t index;
	struct worker_counters counters;
	struct snapshot_log log;
	uint64_t last_iterations;
};

// The most workers one run samples.
#define MAX_WORKERS 256

// The default half-width of the printed window around a drop, and the
// largest one accepted, a day.
#define DEFAULT_WINDOW_US 20000
#define MAX_WINDOW_MS (24ULL * 60 * 60 * 1000)

static volatile sig_atomic_t stopped = false;

// Half-width of the printed window around each line with a drop; zero
// prints every line.
static uint64_t window_us = DEFAULT_WINDOW_US;

static size_t
print_snapshots(const struct snapshot_log *log);

static uint64_t
read_tsc(void) {
#if defined(__x86_64__)
	return __rdtsc();
#else
	uint64_t ticks;
	asm volatile("mrs %0, cntvct_el0" : "=r"(ticks));
	return ticks;
#endif
}

static void
on_stop(int signo) {
	(void)signo;
	stopped = true;
}

static void
usage(const char *program) {
	fprintf(stderr,
		"usage: %s [-s storage] [-i us] [-w ms] <instance> "
		"<worker>...\n"
		"       options: --storage path, --interval us, --window ms\n",
		program);
	exit(2);
}

static void
fail(const char *format, ...) {
	va_list args;
	va_start(args, format);
	fprintf(stderr, "worker-snapshot: ");
	vfprintf(stderr, format, args);
	fputc('\n', stderr);
	va_end(args);
	exit(1);
}

static uint64_t
parse_index(const char *text, const char *what) {
	char *end = NULL;
	errno = 0;
	unsigned long long value = strtoull(text, &end, 10);
	if (errno != 0 || end == text || *end != '\0') {
		fail("%s %s is not a number", what, text);
	}
	return value;
}

// Finds a counter of the expected size in a registry; false when the
// registry carries no such counter or another size under that name.
static bool
find_counter(
	const struct counter_registry *registry,
	const char *name,
	uint64_t expected_size,
	uint64_t *id
) {
	const struct counter *names = ADDR_OF(&registry->names);
	if (names == NULL) {
		return false;
	}
	for (uint64_t idx = 0; idx < registry->count; ++idx) {
		if (strncmp(names[idx].name, name, COUNTER_NAME_LEN) == 0 &&
		    names[idx].size == expected_size) {
			*id = idx;
			return true;
		}
	}
	return false;
}

// Loads one worker counter's value block, refusing a name the registry
// does not carry or one of another size than the reader expects.
static const uint64_t *
load_counter_values(
	struct dp_config *dp_config,
	struct counter_storage *storage,
	const char *name,
	uint64_t expected_size
) {
	uint64_t id = 0;
	if (!find_counter(
		    &dp_config->worker_counters, name, expected_size, &id
	    )) {
		fail("the worker counter registry has no '%s' counter of "
		     "%" PRIu64 " values",
		     name,
		     expected_size);
	}
	return counter_get_address(id, storage);
}

// Refuses a value block a foreign file could place outside the mapping.
static const uint64_t *
bound_values(
	const uint8_t *mapping,
	size_t mapping_size,
	const uint64_t *values,
	size_t count,
	const char *name
) {
	const uint8_t *start = (const uint8_t *)values;
	if (start < mapping || (size_t)(start - mapping) > mapping_size ||
	    count * sizeof(*values) >
		    mapping_size - (size_t)(start - mapping)) {
		fail("counter '%s' lies outside the storage mapping", name);
	}
	return values;
}

// Resolves the out-of-buffer statistic of every device the worker polls.
//
// The statistic is the port's `rx_out_of_buffer` where it carries one, as
// mlx5 ports do, and its `rx_missed_errors` otherwise. A device with
// neither contributes nothing; a worker without assignments gets none.
static struct device_stats
resolve_out_of_buffer(
	struct dp_config *dp_config,
	struct dp_worker *worker,
	const uint8_t *mapping,
	size_t mapping_size
) {
	struct device_stats stats = {0};
	struct dp_port_counters *ports = ADDR_OF(&dp_config->port_counters);
	if (ports == NULL || worker->assignment_count == 0) {
		return stats;
	}
	const struct dp_worker_assignment *assignments =
		ATOMIC_ADDR_OF(&worker->assignments);
	if (assignments == NULL) {
		fail("worker %" PRIu64 " has no assignments table",
		     worker->idx);
	}
	size_t capacity = worker->assignment_count;
	stats.values = calloc(capacity, sizeof(*stats.values));
	if (stats.values == NULL) {
		fail("out of memory resolving the port statistics");
	}
	for (size_t idx = 0; idx < capacity; ++idx) {
		uint32_t device_id = assignments[idx].device_id;
		bool seen = false;
		for (size_t prev = 0; prev < idx; ++prev) {
			seen = seen || assignments[prev].device_id == device_id;
		}
		if (seen || device_id >= dp_config->port_count) {
			continue;
		}
		struct dp_port_counters *port = ports + device_id;
		struct counter_storage *storage = ADDR_OF(&port->storage);
		uint64_t id = 0;
		if (storage == NULL ||
		    (!find_counter(
			     &port->registry, "rx_out_of_buffer", 1, &id
		     ) &&
		     !find_counter(&port->registry, "rx_missed_errors", 1, &id)
		    )) {
			continue;
		}
		stats.values[stats.count++] = counter_get_address(id, storage);
	}
	// The device statistics are read like the worker counters: every
	// value must lie inside the mapping.
	for (size_t idx = 0; idx < stats.count; ++idx) {
		stats.values[idx] = bound_values(
			mapping,
			mapping_size,
			stats.values[idx],
			1,
			"port out-of-buffer statistic"
		);
	}
	return stats;
}

// Resolves the counters of worker_idx of one instance through its own
// counter storage, the path a foreign process can follow: the pointers the
// worker holds are addresses of the dataplane's space.
static struct worker_counters
resolve_worker(
	struct dp_config *dp_config,
	uint64_t worker_idx,
	const uint8_t *mapping,
	size_t mapping_size
) {
	if (dp_config->worker_count == 0 || dp_config->workers == NULL) {
		fail("the instance has no workers");
	}
	if (worker_idx >= dp_config->worker_count) {
		fail("worker %" PRIu64
		     " is out of range: the instance has %" PRIu64 " workers",
		     worker_idx,
		     dp_config->worker_count);
	}
	if (worker_idx >= dp_config->worker_counter_storage_count) {
		fail("worker %" PRIu64 " has no counter storage", worker_idx);
	}
	if (ADDR_OF(&dp_config->worker_counter_storages) == NULL) {
		fail("the instance has no worker counter storages");
	}

	struct dp_worker **workers = ADDR_OF(&dp_config->workers);
	struct counter_storage **storages =
		ADDR_OF(&dp_config->worker_counter_storages);
	struct counter_storage *storage = ADDR_OF(storages + worker_idx);
	if (storage == NULL) {
		fail("worker %" PRIu64 " has no counter storage", worker_idx);
	}
	if (ADDR_OF(workers + worker_idx) == NULL) {
		fail("worker %" PRIu64 " is missing", worker_idx);
	}

	struct worker_counters counters = {
		.worker = ADDR_OF(workers + worker_idx),
		.iterations = bound_values(
			mapping,
			mapping_size,
			load_counter_values(
				dp_config, storage, "iterations", 1
			),
			1,
			"iterations"
		),
		.rx = bound_values(
			mapping,
			mapping_size,
			load_counter_values(dp_config, storage, "rx", 2),
			2,
			"rx"
		),
		.tx = bound_values(
			mapping,
			mapping_size,
			load_counter_values(dp_config, storage, "tx", 2),
			2,
			"tx"
		),
	};
	counters.rx_bursts = load_counter_values(
		dp_config, storage, "rx_bursts", WORKER_RX_BURST_SIZE + 1
	);
	counters.rx_burst_count = WORKER_RX_BURST_SIZE + 1;
	counters.rx_bursts = bound_values(
		mapping,
		mapping_size,
		counters.rx_bursts,
		counters.rx_burst_count,
		"rx_bursts"
	);
	counters.out_of_buffer = resolve_out_of_buffer(
		dp_config, counters.worker, mapping, mapping_size
	);
	return counters;
}

// Reads the worker's counters between two reads of the iteration count.
//
// A round that completes under the read makes the counters a mix of two
// iterations, so the read is retried; the last attempt is kept whatever it
// saw, as a worker that never quiesces must still yield a sample.
static struct snapshot
read_snapshot(const struct worker_counters *counters) {
	struct snapshot snapshot = {0};
	for (int attempt = 0; attempt < READ_ATTEMPTS; ++attempt) {
		snapshot.tsc = read_tsc();
		clock_gettime(CLOCK_REALTIME, &snapshot.realtime);
		uint64_t before = atomic_load_explicit(
			counters->iterations, memory_order_relaxed
		);
		snapshot.rx_packets = atomic_load_explicit(
			counters->rx, memory_order_relaxed
		);
		snapshot.tx_packets = atomic_load_explicit(
			counters->tx, memory_order_relaxed
		);
		snapshot.out_of_buffer = 0;
		for (size_t idx = 0; idx < counters->out_of_buffer.count;
		     ++idx) {
			snapshot.out_of_buffer += atomic_load_explicit(
				counters->out_of_buffer.values[idx],
				memory_order_relaxed
			);
		}
		for (size_t idx = 0; idx < counters->rx_burst_count; ++idx) {
			snapshot.rx_bursts[idx] = atomic_load_explicit(
				counters->rx_bursts + idx, memory_order_relaxed
			);
		}
		snapshot.gen = atomic_load_explicit(
			&counters->worker->gen, memory_order_relaxed
		);
		snapshot.iterations = atomic_load_explicit(
			counters->iterations, memory_order_relaxed
		);
		if (before == snapshot.iterations) {
			break;
		}
	}
	return snapshot;
}

// Appends a snapshot, growing the log; false when memory ran out.
static bool
log_push(struct snapshot_log *log, const struct snapshot *snapshot) {
	if (log->count == log->capacity) {
		size_t capacity = log->capacity == 0 ? 4096 : log->capacity * 2;
		struct snapshot *entries =
			realloc(log->entries, capacity * sizeof(*entries));
		if (entries == NULL) {
			return false;
		}
		log->entries = entries;
		log->capacity = capacity;
	}
	log->entries[log->count++] = *snapshot;
	return true;
}

// The numbers of one printed line.
struct line {
	struct timespec realtime;
	uint64_t tsc;
	int64_t iterations;
	int64_t gen;
	int64_t rx_packets;
	int64_t tx_packets;
	int64_t out_of_buffer;
	int64_t rx_bursts[WORKER_RX_BURST_SIZE + 1];
};

// The smallest burst size the wide series counts.
#define WIDE_SERIES_MIN_SIZE 30

// The two series lengths a line ends or breaks: of full-size bursts and of
// bursts of at least the wide series' size.
struct series {
	int64_t full;
	int64_t wide;
};

// The length of the run of bursts of at least min_size a line ends or
// breaks.
//
// The counters do not record the order of bursts, only their sizes, so a
// line extends the run when every burst it holds is that large, keeps it
// when it holds none, and ends it when a smaller burst appears, as the
// break's place inside the line is not known. A counter that went
// backwards, as after a dataplane restart, ends the run too.
static int64_t
next_series(const struct line *line, int64_t previous, size_t min_size) {
	int64_t large = 0;
	for (size_t bucket = min_size; bucket <= WORKER_RX_BURST_SIZE;
	     ++bucket) {
		if (line->rx_bursts[bucket] < 0) {
			return 0;
		}
		large += line->rx_bursts[bucket];
	}
	for (size_t bucket = 0; bucket < min_size; ++bucket) {
		if (line->rx_bursts[bucket] != 0) {
			return 0;
		}
	}
	return previous + large;
}

// Advances both series of a worker over one line.
static struct series
next_series_pair(const struct line *line, const struct series *previous) {
	return (struct series){
		.full = next_series(line, previous->full, WORKER_RX_BURST_SIZE),
		.wide = next_series(line, previous->wide, WIDE_SERIES_MIN_SIZE),
	};
}

// The first line holds absolute values, each following one the difference
// to the line before it.
static void
line_values(const struct snapshot_log *log, size_t idx, struct line *line) {
	const struct snapshot *current = &log->entries[idx];
	line->realtime = current->realtime;
	line->tsc = current->tsc;
	line->iterations = (int64_t)current->iterations;
	line->gen = (int64_t)current->gen;
	line->rx_packets = (int64_t)current->rx_packets;
	line->tx_packets = (int64_t)current->tx_packets;
	line->out_of_buffer = (int64_t)current->out_of_buffer;
	for (size_t bucket = 0; bucket < WORKER_RX_BURST_SIZE + 1; ++bucket) {
		line->rx_bursts[bucket] = (int64_t)current->rx_bursts[bucket];
	}
	if (idx == 0) {
		return;
	}
	const struct snapshot *previous = &log->entries[idx - 1];
	line->tsc -= previous->tsc;
	line->iterations -= (int64_t)previous->iterations;
	line->gen -= (int64_t)previous->gen;
	line->rx_packets -= (int64_t)previous->rx_packets;
	line->tx_packets -= (int64_t)previous->tx_packets;
	line->out_of_buffer -= (int64_t)previous->out_of_buffer;
	for (size_t bucket = 0; bucket < WORKER_RX_BURST_SIZE + 1; ++bucket) {
		line->rx_bursts[bucket] -= (int64_t)previous->rx_bursts[bucket];
	}
}

static size_t
max_size(size_t left, size_t right) {
	return left > right ? left : right;
}

// The decimal width of an unsigned value.
static size_t
width_u64(uint64_t value) {
	size_t width = 1;
	while (value >= 10) {
		value /= 10;
		++width;
	}
	return width;
}

// The decimal width of a signed value, the minus sign included.
static size_t
width_i64(int64_t value) {
	size_t width = value < 0 ? 2 : 1;
	uint64_t magnitude = value < 0 ? -(uint64_t)value : (uint64_t)value;
	while (magnitude >= 10) {
		magnitude /= 10;
		++width;
	}
	return width;
}

// The column widths of a whole capture: every value fits, and so does the
// header.
struct columns {
	size_t tsc;
	size_t iterations;
	size_t gen;
	size_t rx_packets;
	size_t tx_packets;
	size_t out_of_buffer;
	size_t series_full;
	size_t series_wide;
};

static struct columns
column_widths(const struct snapshot_log *log, const bool *kept) {
	struct columns widths = {
		.tsc = strlen("tsc"),
		.iterations = strlen("iterations"),
		.gen = strlen("gen"),
		.rx_packets = strlen("rx"),
		.tx_packets = strlen("tx"),
		.out_of_buffer = strlen("oob"),
		.series_full = strlen("series32"),
		.series_wide = strlen("series30"),
	};
	struct line line = {0};
	struct series series = {0};
	for (size_t idx = 0; idx < log->count; ++idx) {
		line_values(log, idx, &line);
		series = next_series_pair(&line, &series);
		if (kept != NULL && !kept[idx]) {
			continue;
		}
		widths.series_full =
			max_size(widths.series_full, width_i64(series.full));
		widths.series_wide =
			max_size(widths.series_wide, width_i64(series.wide));
		widths.tsc = max_size(widths.tsc, width_u64(line.tsc));
		widths.iterations =
			max_size(widths.iterations, width_i64(line.iterations));
		widths.gen = max_size(widths.gen, width_i64(line.gen));
		widths.rx_packets =
			max_size(widths.rx_packets, width_i64(line.rx_packets));
		widths.tx_packets =
			max_size(widths.tx_packets, width_i64(line.tx_packets));
		widths.out_of_buffer = max_size(
			widths.out_of_buffer, width_i64(line.out_of_buffer)
		);
	}
	return widths;
}

// Prints a wall-clock time as UTC YYYY-MM-DDTHH:MM:SS.nnnnnnnnn, a fixed
// width on every line. UTC keeps the column monotonic across daylight
// saving changes and comparable with logs of other hosts.
static void
print_realtime(const struct timespec *realtime) {
	struct tm broken = {0};
	gmtime_r(&realtime->tv_sec, &broken);
	printf("%04d-%02d-%02dT%02d:%02d:%02d.%09ld",
	       broken.tm_year + 1900,
	       broken.tm_mon + 1,
	       broken.tm_mday,
	       broken.tm_hour,
	       broken.tm_min,
	       broken.tm_sec,
	       realtime->tv_nsec);
}

static void
print_bursts(const int64_t *bursts, size_t count) {
	bool any = false;
	for (size_t idx = 0; idx < count; ++idx) {
		if (bursts[idx] != 0) {
			printf("%s%zu:%" PRId64,
			       any ? "," : "",
			       idx,
			       bursts[idx]);
			any = true;
		}
	}
	if (!any) {
		putchar('-');
	}
}

// A wall-clock time in nanoseconds since the epoch.
static int64_t
realtime_ns(const struct timespec *realtime) {
	return (int64_t)realtime->tv_sec * 1000000000 + realtime->tv_nsec;
}

// Asks for every line to be printed after the selection could not be
// made, rather than lose the capture, which exists only in memory.
static void
give_up_selection(void) {
	fprintf(stderr,
		"worker-snapshot: out of memory selecting the lines; "
		"printing all of them\n");
	window_us = 0;
}

// Marks the lines to print: those within the window of a line where the
// out-of-buffer count grew. With no window every line is marked. Returns
// how many lines are marked.
static size_t
mark_kept(const struct snapshot_log *log, bool *kept) {
	int64_t *drops = NULL;
	if (window_us != 0) {
		drops = calloc(log->count + 1, sizeof(*drops));
		if (drops == NULL) {
			give_up_selection();
		}
	}
	if (drops == NULL) {
		memset(kept, true, log->count);
		return log->count;
	}
	size_t drop_count = 0;
	struct line line = {0};
	for (size_t idx = 1; drops != NULL && idx < log->count; ++idx) {
		line_values(log, idx, &line);
		// The first line carries an absolute count, not an increase.
		if (line.out_of_buffer > 0) {
			drops[drop_count++] = realtime_ns(&line.realtime);
		}
	}
	int64_t window_ns = (int64_t)window_us * 1000;
	size_t kept_count = 0;
	size_t next_drop = 0;
	for (size_t idx = 0; idx < log->count; ++idx) {
		int64_t time = realtime_ns(&log->entries[idx].realtime);
		while (next_drop < drop_count &&
		       drops[next_drop] < time - window_ns) {
			++next_drop;
		}
		kept[idx] = next_drop < drop_count &&
			    drops[next_drop] <= time + window_ns;
		kept_count += kept[idx];
	}
	free(drops);
	return kept_count;
}

// Prints the marked snapshots in order, right-aligned in columns sized to
// the marked lines; the series runs are followed over the whole capture.
// The burst histogram lists the buckets that hold a value as bucket:count,
// last and unaligned as its length varies. Returns how many lines printed.
static size_t
print_snapshots(const struct snapshot_log *log) {
	bool *kept = calloc(log->count + 1, sizeof(*kept));
	if (kept == NULL) {
		give_up_selection();
	}
	size_t kept_count = kept == NULL ? log->count : mark_kept(log, kept);
	struct columns widths = column_widths(log, kept);
	printf("# %-29s  %*s  %*s  %*s  %*s  %*s  %*s  %*s  %*s  rx_bursts\n",
	       "time",
	       (int)widths.tsc,
	       "tsc",
	       (int)widths.iterations,
	       "iterations",
	       (int)widths.gen,
	       "gen",
	       (int)widths.rx_packets,
	       "rx",
	       (int)widths.tx_packets,
	       "tx",
	       (int)widths.out_of_buffer,
	       "oob",
	       (int)widths.series_full,
	       "series32",
	       (int)widths.series_wide,
	       "series30");
	struct series series = {0};
	for (size_t idx = 0; idx < log->count; ++idx) {
		struct line line = {0};
		line_values(log, idx, &line);
		series = next_series_pair(&line, &series);
		if (kept != NULL && !kept[idx]) {
			continue;
		}
		print_realtime(&line.realtime);
		printf("  %*" PRIu64 "  %*" PRId64 "  %*" PRId64 "  %*" PRId64
		       "  %*" PRId64 "  %*" PRId64 "  %*" PRId64 "  %*" PRId64
		       "  ",
		       (int)widths.tsc,
		       line.tsc,
		       (int)widths.iterations,
		       line.iterations,
		       (int)widths.gen,
		       line.gen,
		       (int)widths.rx_packets,
		       line.rx_packets,
		       (int)widths.tx_packets,
		       line.tx_packets,
		       (int)widths.out_of_buffer,
		       line.out_of_buffer,
		       (int)widths.series_full,
		       series.full,
		       (int)widths.series_wide,
		       series.wide);
		print_bursts(line.rx_bursts, WORKER_RX_BURST_SIZE + 1);
		putchar('\n');
	}
	free(kept);
	return kept_count;
}

// Maps the storage read-only and checks that the instance is ready.
static struct dp_config *
attach(const char *path,
       uint64_t instance_idx,
       uint8_t **out_mapping,
       size_t *out_mapping_size) {
	int fd = open(path, O_RDONLY | O_CLOEXEC);
	if (fd < 0) {
		fail("open %s: %s", path, strerror(errno));
	}
	struct stat info;
	if (fstat(fd, &info) != 0) {
		fail("stat %s: %s", path, strerror(errno));
	}
	if ((size_t)info.st_size < sizeof(struct dp_config)) {
		fail("%s: too small for a dataplane zone", path);
	}
	size_t mapping_size = (size_t)info.st_size;
	void *mapping = mmap(NULL, mapping_size, PROT_READ, MAP_SHARED, fd, 0);
	close(fd);
	if (mapping == MAP_FAILED) {
		fail("map %s: %s", path, strerror(errno));
	}

	struct dp_config *first = mapping;
	uint64_t magic =
		atomic_load_explicit(&first->ready_magic, memory_order_acquire);
	if (magic != DP_CONFIG_READY_MAGIC) {
		fail("%s: instance 0 is not ready or was made by a dataplane "
		     "of "
		     "another version (magic %#" PRIx64 ")",
		     path,
		     magic);
	}
	uint32_t instance_count = atomic_load_explicit(
		&first->instance_count, memory_order_acquire
	);
	if (instance_idx >= instance_count) {
		fail("instance %" PRIu64
		     " is out of range: the dataplane has %u "
		     "instances",
		     instance_idx,
		     instance_count);
	}
	// Each instance starts where the previous one's storage ends, and
	// the instance read must lie whole inside the mapping, counters
	// included.
	struct dp_config *dp_config = first;
	for (uint64_t idx = 0;; ++idx) {
		uint8_t *start = (uint8_t *)dp_config;
		if (dp_config->storage_size < sizeof(*dp_config) ||
		    (size_t)(start - (uint8_t *)first) >
			    mapping_size - sizeof(*dp_config) ||
		    dp_config->storage_size >
			    mapping_size - (size_t)(start - (uint8_t *)first)) {
			fail("instance %" PRIu64 " lies outside %s", idx, path);
		}
		if (idx == instance_idx) {
			break;
		}
		dp_config =
			(struct dp_config *)(start + dp_config->storage_size);
	}
	magic = atomic_load_explicit(
		&dp_config->ready_magic, memory_order_acquire
	);
	if (magic != DP_CONFIG_READY_MAGIC) {
		fail("instance %" PRIu64 " is not ready (magic %#" PRIx64 ")",
		     instance_idx,
		     magic);
	}
	*out_mapping = mapping;
	*out_mapping_size = mapping_size;
	return dp_config;
}

int
main(int argc, char **argv) {
	const char *path = DEFAULT_STORAGE_PATH;
	uint64_t interval_us = 0;
	static const struct option options[] = {
		{"storage", required_argument, NULL, 's'},
		{"interval", required_argument, NULL, 'i'},
		{"window", required_argument, NULL, 'w'},
		{"help", no_argument, NULL, 'h'},
		{NULL, 0, NULL, 0},
	};
	int opt = 0;
	while ((opt = getopt_long(argc, argv, "s:i:w:h", options, NULL)) != -1
	) {
		switch (opt) {
		case 's':
			path = optarg;
			break;
		case 'i':
			interval_us = parse_index(optarg, "interval");
			break;
		case 'w':
			uint64_t window_ms = parse_index(optarg, "window");
			if (window_ms > MAX_WINDOW_MS) {
				fail("--window of %" PRIu64 " ms is too large",
				     window_ms);
			}
			window_us = window_ms * 1000;
			break;
		case 'h':
			usage(argv[0]);
			break;
		default:
			usage(argv[0]);
		}
	}
	argc -= optind;
	argv += optind;
	if (argc < 2) {
		usage(argv[-optind]);
	}
	uint64_t instance_idx = parse_index(argv[0], "instance");
	uint64_t worker_count = 0;
	uint64_t worker_indices[MAX_WORKERS];
	for (int arg = 1; arg < argc; ++arg) {
		char *item = NULL;
		for (item = argv[arg]; item != NULL;) {
			char *comma = strchr(item, ',');
			if (comma != NULL) {
				*comma = '\0';
			}
			if (worker_count == MAX_WORKERS) {
				fail("at most %d workers", MAX_WORKERS);
			}
			uint64_t worker_idx = parse_index(item, "worker");
			for (uint64_t idx = 0; idx < worker_count; ++idx) {
				if (worker_indices[idx] == worker_idx) {
					fail("worker %" PRIu64
					     " is named twice",
					     worker_idx);
				}
			}
			worker_indices[worker_count++] = worker_idx;
			item = comma == NULL ? NULL : comma + 1;
		}
	}

	uint8_t *mapping = NULL;
	size_t mapping_size = 0;
	struct dp_config *dp_config =
		attach(path, instance_idx, &mapping, &mapping_size);

	struct worker_capture captures[MAX_WORKERS];
	for (uint64_t idx = 0; idx < worker_count; ++idx) {
		captures[idx] = (struct worker_capture){
			.index = worker_indices[idx],
			.counters = resolve_worker(
				dp_config,
				worker_indices[idx],
				mapping,
				mapping_size
			),
		};
	}

	if (signal(SIGINT, on_stop) == SIG_ERR ||
	    signal(SIGTERM, on_stop) == SIG_ERR) {
		fail("cannot install the signal handler: %s", strerror(errno));
	}
	setvbuf(stdout, NULL, _IOFBF, 1 << 20);
	for (uint64_t idx = 0; idx < worker_count; ++idx) {
		fprintf(stderr,
			"worker-snapshot: sampling instance %" PRIu64
			" worker %" PRIu64 " (core %u)\n",
			instance_idx,
			captures[idx].index,
			captures[idx].counters.worker->core_id);
	}
	fprintf(stderr, "worker-snapshot: press Ctrl-C to print\n");

	struct timespec pause = {
		.tv_sec = interval_us / 1000000,
		.tv_nsec = (interval_us % 1000000) * 1000,
	};
	bool memory_exhausted = false;
	uint64_t exhausted = 0;
	while (!stopped && !memory_exhausted) {
		for (uint64_t idx = 0; idx < worker_count; ++idx) {
			struct worker_capture *capture = &captures[idx];
			struct snapshot snapshot =
				read_snapshot(&capture->counters);
			if (capture->log.count != 0 &&
			    snapshot.iterations == capture->last_iterations) {
				continue;
			}
			if (!log_push(&capture->log, &snapshot)) {
				// The captures so far are the only copy, so
				// they are printed before the process gives
				// up on memory.
				memory_exhausted = true;
				exhausted = idx;
				break;
			}
			capture->last_iterations = snapshot.iterations;
		}
		if (interval_us != 0) {
			nanosleep(&pause, NULL);
		}
	}

	size_t printed = 0;
	for (uint64_t idx = 0; idx < worker_count; ++idx) {
		printf("# worker %" PRIu64 " (core %u)\n",
		       captures[idx].index,
		       captures[idx].counters.worker->core_id);
		printed += print_snapshots(&captures[idx].log);
	}
	if (window_us != 0 && printed == 0) {
		fprintf(stderr,
			"worker-snapshot: no out-of-buffer increase in the "
			"capture\n");
	}
	if (memory_exhausted) {
		fflush(stdout);
		fail("out of memory keeping the capture of worker %" PRIu64,
		     captures[exhausted].index);
	}
	if (fflush(stdout) != 0 || ferror(stdout)) {
		fail("writing the snapshots: %s", strerror(errno));
	}
	return 0;
}
