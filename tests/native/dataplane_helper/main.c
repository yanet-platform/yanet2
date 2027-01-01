// The dataplane test harness as a process of its own, for the native control
// plane's tests.
//
// The client creates the storage and passes its descriptor. The helper maps
// it, publishes its version and base in the channel at the storage's end and
// then answers one request at a time until quit, each with one call of the
// harness. The client lays the harness's configuration and the packets out in
// the storage and reads the results there; once the harness is created the
// client is the only allocator of the control-plane zone. The helper dies
// with the client by the parent-death signal the client starts it with.

#include <errno.h>
#include <limits.h>
#include <linux/futex.h>
#include <linux/mman.h>
#include <sched.h>
#include <stdio.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <time.h>
#include <unistd.h>

#include <rte_mbuf.h>

#include "common/asan.h"
#include "common/memory_address.h"
#include "common/memory_block.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/vmap.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/worker/counters.h"
#include "lib/dataplane_ut/dataplane_ut.inc.h"
#include "lib/dataplane_ut/mempool.h"
#include "lib/dataplane_ut/stages.h"
#include "lib/logging/log.h"

#include "dataplane_helper_version.h"
#include "protocol.h"

// How many times a waiter reads its word before it sleeps, so a request from
// a client on another CPU reaches a helper still running.
static int spins = 32768;

// The harness and what it holds between requests.
static struct dataplane_helper_channel *channel;
static uint32_t sequence;
static struct dataplane_ut *ut;
static struct dataplane_ut_round_result result;
static struct dataplane_ut_lane lanes[2];
static uint8_t *scratch;
static uint8_t *batch_memory;

// The worker can relink packets and a callback can overwrite scratch.
// All original slots live and die together, independently of their links.
static struct {
	struct rte_mempool *pool;
	size_t used;
	struct packet_list input;
	uint16_t *devices;
	struct dataplane_ut_batch *batch;
} benchmark;

static void
futex(uint32_t *word, int op, uint32_t value) {
	syscall(SYS_futex, word, op, value, NULL, NULL, 0);
}

static void
publish(uint32_t *word, uint32_t sequence) {
	__atomic_store_n(word, sequence, __ATOMIC_SEQ_CST);
	futex(word, FUTEX_WAKE, 1);
}

static void
await(uint32_t *word, uint32_t sequence) {
	for (int spin = 0;; spin++) {
		uint32_t value = __atomic_load_n(word, __ATOMIC_SEQ_CST);
		if (value == sequence) {
			return;
		}
		if (spin >= spins) {
			futex(word, FUTEX_WAIT, value);
		}
	}
}

// Only worker zero, on the request thread, can hand control to the client.
static int
pause_pair(const struct timespec *deadline) {
	channel->report.value = 1;
	publish(&channel->reply_sequence, sequence);
	sequence++;
	// Only the client can end the pause. Check the deadline afterward
	// so a late resume is detected even if it arrived before the wait.
	await(&channel->request_sequence, sequence);
	struct timespec now;
	if (clock_gettime(CLOCK_MONOTONIC, &now) != 0) {
		return errno;
	}
	if (now.tv_sec > deadline->tv_sec ||
	    (now.tv_sec == deadline->tv_sec && now.tv_nsec >= deadline->tv_nsec
	    )) {
		return ETIMEDOUT;
	}
	return channel->request.op == dataplane_helper_op_resume_pair ? 0
								      : EPROTO;
}

// Maps the storage at the block allocator's largest alignment.
//
// An arena the harness reserves then stays one block of the largest pool,
// whichever process splits it.
static uint8_t *
map_storage(size_t size) {
	const size_t align = MEMORY_BLOCK_ALLOCATOR_MAX_ALIGN;
	int flags = MAP_PRIVATE | MAP_ANONYMOUS;
	uint8_t *reserved = mmap(NULL, size + align, PROT_NONE, flags, -1, 0);
	if (reserved == MAP_FAILED) {
		return NULL;
	}
	void *aligned = (void *)(((uintptr_t)reserved + align - 1) & -align);
	int prot = PROT_READ | PROT_WRITE;
	flags = MAP_SHARED | MAP_FIXED;
	int fd = dataplane_helper_storage_FD;
	uint8_t *storage = mmap(aligned, size, prot, flags, fd, 0);
	return storage == MAP_FAILED ? NULL : storage;
}

#if defined(HAVE_ASAN)

// A zone of the storage the client allocates in, with the allocate and free
// sums of its pools at the last sync.
struct zone {
	struct block_allocator *allocator;
	uint8_t *start;
	uint8_t *end;
	uint64_t allocate;
	uint64_t free;
};

// The control-plane zone and the packet zone.
static struct zone zones[2];

// Records the sums of the zone's pools and reports whether they moved, for
// a caller holding the zone's lock.
static bool
zone_moved(struct zone *zone) {
	uint64_t allocate = 0;
	uint64_t free = 0;
	for (size_t idx = 0; idx < MEMORY_BLOCK_ALLOCATOR_EXP; idx++) {
		allocate += zone->allocator->pools[idx].allocate;
		free += zone->allocator->pools[idx].free;
	}
	bool moved = allocate != zone->allocate || free != zone->free;
	zone->allocate = allocate;
	zone->free = free;
	return moved;
}

// Makes this process's shadow of the zone match its free lists, the whole
// zone addressable but its free blocks, when the client moved blocks.
//
// The client allocates and frees in memory this process's sanitizer never
// sees it touch. The sums move with this process's own changes too, which
// its sanitizer saw, unless recorded after the answer that made them.
static void
sync_zone(struct zone *zone) {
	struct block_allocator *allocator = zone->allocator;
	spinlock_lock(&allocator->lock);
	if (zone_moved(zone)) {
		size_t size = (size_t)(zone->end - zone->start);
		asan_unpoison_memory_region(zone->start, size);
		for (size_t idx = 0; idx < MEMORY_BLOCK_ALLOCATOR_EXP; idx++) {
			size = block_allocator_pool_size(allocator, idx);
			void *block = ADDR_OF(&allocator->pools[idx].free_list);
			while (block != NULL) {
				void *next = ADDR_OF((void **)block);
				asan_poison_memory_region(block, size);
				block = next;
			}
		}
		if (zone == &zones[1]) {
			test_rx_sync_shadow(ut->mempool);
		}
	}
	spinlock_unlock(&allocator->lock);
}

// Records the zone's sums after this process's own answer, for a zone the
// client changes only between requests.
static void
mark_zone(struct zone *zone) {
	spinlock_lock(&zone->allocator->lock);
	zone_moved(zone);
	spinlock_unlock(&zone->allocator->lock);
}

#endif

// Poisons the rest of the block of each segment of a round or stage list the
// client built, past its buffer rounded up to the mbuf alignment.
//
// The parser may read up to that alignment. The client builds each such
// segment, its mbuf and buffer, in a block of its own.
static void
poison_tails(struct packet *packet) {
#if defined(HAVE_ASAN)
	const uintptr_t align = _Alignof(struct rte_mbuf);
	struct block_allocator *pools = zones[1].allocator;
	for (; packet != NULL; packet = packet->next) {
		struct rte_mbuf *mbuf = packet->mbuf;
		for (; mbuf != NULL; mbuf = mbuf->next) {
			if (mbuf->pool != NULL) {
				continue;
			}
			uintptr_t start = (uintptr_t)mbuf;
			uintptr_t used = (uintptr_t)mbuf->buf_addr +
					 mbuf->buf_len - start;
			size_t pool = block_allocator_pool_index(pools, used);
			uintptr_t end =
				start + block_allocator_pool_size(pools, pool);
			uintptr_t tail = (start + used + align - 1) & -align;
			if (tail < end) {
				asan_poison_memory_region(
					(void *)tail, end - tail
				);
			}
		}
	}
#else
	(void)packet;
#endif
}

static struct packet_list
list_of(const struct dataplane_helper_request *req) {
	return (struct packet_list){
		.first = (struct packet *)req->first,
		.last = (struct packet **)req->last,
	};
}

static void
free_list(struct packet_list list) {
	struct dataplane_ut_round_result packets = {.output = list};
	dataplane_ut_round_result_free(ut, &packets);
}

// Returns the packets a request hands over: the frames of its table built in
// the pool, or else its list, parsed unless it already is.
//
// A frame or a packet that cannot enter refuses the request, its packets
// freed.
static int
input(const struct dataplane_helper_request *req,
      bool parsed,
      struct packet_list *list) {
	*list = list_of(req);
	if (req->frames == 0) {
		poison_tails(list->first);
		if (!parsed && dataplane_ut_parse(list, NULL) != req->count) {
			free_list(*list);
			return -EINVAL;
		}
		return 0;
	}
	packet_list_init(list);
	const struct dataplane_helper_frame *frames = (void *)req->frames;
	for (uint64_t idx = 0; idx < req->count; idx++) {
		const uint8_t *data = (void *)frames[idx].data;
		struct packet *packet;
		int status = dataplane_ut_frame_packet(
			ut, data, frames[idx].length, &packet
		);
		if (status != 0) {
			free_list(*list);
			return status;
		}
		packet_list_add(list, packet);
	}
	return 0;
}

static void
release_benchmark(void) {
	if (benchmark.batch != NULL) {
		dataplane_ut_batch_free(benchmark.batch);
	}
	if (benchmark.pool != NULL) {
		asan_poison_memory_region(batch_memory, benchmark.used);
		test_mempool_free(benchmark.pool);
	}
	free(benchmark.devices);
	memset(&benchmark, 0, sizeof(benchmark));
}

// Lay out one dequeue in ring order, recording slots at delivery indices.
//
// A refill pops from the end, leaving any unused low slots in the cache.
// Advance the cursor only on success so a failed refill consumes no space.
static int
place_benchmark_bulk(
	uint8_t **cursor,
	struct dataplane_helper_frame *frames,
	size_t count,
	size_t missing,
	size_t cache
) {
	const size_t page = RTE_PGSIZE_2M;
	const size_t align = _Alignof(struct rte_mbuf);
	const size_t max_room = RTE_ALIGN_FLOOR((size_t)UINT16_MAX, align);
	struct rte_mempool *pool = benchmark.pool;
	const size_t stride = test_pool_of(pool)->stride;
	uint8_t *end = RTE_PTR_ALIGN_FLOOR(
		batch_memory + DATAPLANE_HELPER_BATCH_MEMORY, page
	);
	uint8_t *slot = *cursor;
	size_t slots = cache + missing;
	for (size_t pos = 0; pos < slots; ++pos) {
		size_t idx = cache ? slots - 1 - pos : pos;
		size_t length = idx < count ? frames[idx].length : 0;
		if (length > max_room - RTE_PKTMBUF_HEADROOM) {
			return -EINVAL;
		}
		size_t room = RTE_PKTMBUF_HEADROOM + length;
		size_t size = stride;
		if (room > pool->elt_size - sizeof(struct rte_mbuf)) {
			size = rte_mempool_calc_obj_size(
				sizeof(struct rte_mbuf) +
					RTE_ALIGN_CEIL(room, align),
				pool->flags,
				NULL
			);
		}
		if (size > page - (uintptr_t)slot % page) {
			slot = RTE_PTR_ALIGN_CEIL(slot, page);
		}
		if (size > (size_t)(end - slot)) {
			return -ENOMEM;
		}
		if (idx < count) {
			frames[idx].data = (uintptr_t)slot;
		}
		slot += size;
	}
	*cursor = slot;
	return 0;
}

static int
place_benchmark_slots(struct dataplane_helper_frame *frames, size_t count) {
	const size_t burst = WORKER_RX_BURST_SIZE;
	uint8_t *cursor = RTE_PTR_ALIGN_CEIL(batch_memory, RTE_PGSIZE_2M);
	size_t cache = RTE_MEMPOOL_CACHE_MAX_SIZE;
	for (size_t first = 0; first < count;) {
		size_t missing = RTE_MIN(count - first, burst - first % burst);
		int status = place_benchmark_bulk(
			&cursor, frames + first, count - first, missing, cache
		);
		if (status == -ENOMEM && cache != 0) {
			// DPDK retries only the outstanding burst directly
			// from the ring, in forward order.
			cache = 0;
			continue;
		}
		if (status != 0) {
			return status;
		}
		first += cache + missing;
		cache = RTE_MEMPOOL_CACHE_MAX_SIZE;
	}
	benchmark.used = cursor - batch_memory;
	return 0;
}

static int
reserve_benchmark(const struct dataplane_helper_request *req) {
	struct dataplane_helper_frame *frames = (void *)req->frames;
	const uint16_t *devices = (void *)req->address;
	size_t count = req->count;
	size_t available = batch_memory - scratch;
	if (count > UINT32_MAX ||
	    count > available / (sizeof(*frames) + sizeof(*devices))) {
		return -EINVAL;
	}
	// The client stages the frame table first, then the device IDs.
	if (count && (frames != (void *)scratch ||
		      devices != (void *)(frames + count))) {
		return -EINVAL;
	}
	struct rte_mempool *pool = test_mempool_create_in(count, NULL);
	if (pool == NULL) {
		return -ENOMEM;
	}
	benchmark.pool = pool;
	if (count == 0) {
		return 0;
	}
	int status = place_benchmark_slots(frames, count);
	if (status != 0) {
		return status;
	}
	benchmark.devices = malloc(count * sizeof(*devices));
	if (benchmark.devices == NULL) {
		return -ENOMEM;
	}
	memcpy(benchmark.devices, devices, count * sizeof(*devices));

	// Guard the gaps and the last slot before opening any live objects.
	size_t guarded =
		RTE_MIN((size_t)DATAPLANE_HELPER_BATCH_MEMORY,
			benchmark.used + RTE_MEMPOOL_ALIGN);
	asan_poison_memory_region(batch_memory, guarded);
	const size_t align = _Alignof(struct rte_mbuf);
	const size_t prefix = sizeof(struct rte_mbuf) + RTE_PKTMBUF_HEADROOM;
	void *last_page = NULL;
	for (size_t idx = 0; idx < count; ++idx) {
		size_t length = frames[idx].length;
		size_t end = RTE_PKTMBUF_HEADROOM + length;
		size_t padded = RTE_ALIGN_CEIL(end, align);
		void *slot = (void *)frames[idx].data;
		struct rte_mbuf *mbuf = test_pool_init_mbuf(pool, slot, prefix);
		if (end > mbuf->buf_len) {
			mbuf->buf_len = padded;
			asan_unpoison_memory_region(mbuf->buf_addr, padded);
		}
		// The parser may read through the last alignment boundary.
		size_t limit = RTE_MIN(padded, (size_t)mbuf->buf_len);
		memset((uint8_t *)mbuf->buf_addr + end, 0, limit - end);
		mbuf->data_len = length;
		mbuf->pkt_len = length;
		struct packet *packet = mbuf_to_packet(mbuf);
		packet->mbuf = mbuf;
		packet_list_add(&benchmark.input, packet);
		frames[idx].data = (uintptr_t)packet_data(packet);

		// Collapse needs a resident page. Ask only for populated RX
		// pages; older kernels can still run with base pages.
		void *page = RTE_PTR_ALIGN_FLOOR(slot, RTE_PGSIZE_2M);
		if (page != last_page) {
#ifdef MADV_COLLAPSE
			(void)madvise(page, RTE_PGSIZE_2M, MADV_COLLAPSE);
#else
			(void)madvise(page, RTE_PGSIZE_2M, MADV_HUGEPAGE);
#endif
			last_page = page;
		}
	}
	return 0;
}

static int
prepare_benchmark(
	const struct dataplane_helper_request *req,
	struct dataplane_helper_report *report
) {
	if (benchmark.pool == NULL || benchmark.batch != NULL) {
		return -EINVAL;
	}
	size_t count = benchmark.pool->size;
	// The client has consumed the frame table; reuse it for verdicts.
	if (dataplane_ut_parse(&benchmark.input, scratch) != count) {
		uint8_t *bad = memchr(scratch, 0, count);
		report->value = bad - scratch + 1;
		return -EINVAL;
	}
	benchmark.batch = dataplane_ut_batch_new(count, (int)req->flags);
	if (benchmark.batch == NULL) {
		return -ENOMEM;
	}
	return dataplane_ut_batch_take_bursts(
		benchmark.batch,
		&benchmark.input,
		req->count,
		req->burst_time_step_ns
	);
}

// Runs the request on the harness and returns its status.
static int
run(const struct dataplane_helper_request *req,
    uint8_t *storage,
    struct dataplane_helper_report *report) {
	void *address = (void *)req->address;
	struct packet_list list = list_of(req);
	int status = 0;
	switch (req->op) {
	case dataplane_helper_op_quit:
		release_benchmark();
		dataplane_ut_free(ut);
		ut = NULL;
		return 0;
	case dataplane_helper_op_start:
		if (batch_memory == NULL ||
		    (uintptr_t)address >= (uintptr_t)batch_memory) {
			return -EINVAL;
		}
		scratch = address;
		ut = dataplane_ut_new(address);
		if (ut == NULL) {
			return -EINVAL;
		}
		if (dp_vmap_attach_storage(
			    ut->dp_config,
			    dataplane_helper_storage_FD,
			    storage,
			    0,
			    ut->dp_config->storage_size
		    ) != 0) {
			dataplane_ut_free(ut);
			ut = NULL;
			return -EINVAL;
		}
		return 0;
	case dataplane_helper_op_deliver: {
		struct dp_config *dp = (struct dp_config *)storage;
		struct cp_config *cp = ADDR_OF(&dp->cp_config);
		struct cp_config_gen *gen = address;
		if (ATOMIC_ADDR_OF(&cp->proposal) == gen) {
			pthread_mutex_t *lock =
				dp_config_external_round_lock(dp);
			pthread_mutex_lock(lock);
			dp_config_prepare_proposal(dp);
			pthread_mutex_unlock(lock);
			return -(int)gen->verdict.error;
		}
		return dp_config_deliver_gen(dp, gen);
	}
	case dataplane_helper_op_reassign:
		return dataplane_ut_reassign(ut) != 0 ? -ENOENT : 0;
	case dataplane_helper_op_time:
		dataplane_ut_set_time_ns(ut, req->value);
		return 0;
	case dataplane_helper_op_probe_prepare: {
		if (req->count > INT_MAX) {
			return -EINVAL;
		}
		struct dataplane_ut_prepare_probe probe = {
			.prepared_size = req->value,
			.record = req->flags != 0,
			.refusal = (int)req->count,
			.refusing_worker = req->worker,
		};
		status = dataplane_ut_module_prepare_probe(ut, address, &probe);
		return status != 0 ? -ENOENT : 0;
	}
	case dataplane_helper_op_prepare_calls:
		status = dataplane_ut_probe_calls(ut, address, req->count);
		report->value = (uint64_t)status;
		return status < 0 ? -EOVERFLOW : 0;
	case dataplane_helper_op_allocation_budget:
		return dataplane_ut_set_allocation_budget(
			ut, (int64_t)req->value
		);
	case dataplane_helper_op_pool_count:
		return 0;
	case dataplane_helper_op_parse:
		report->value = dataplane_ut_parse(&list, address);
		return 0;
	case dataplane_helper_op_round:
		status = input(req, req->flags != 0, &list);
		if (status == 0) {
			status = dataplane_ut_run_timed(
				ut,
				req->worker,
				address,
				&list,
				&result,
				(const uint64_t *)req->value,
				&report->value
			);
		}
		return status;
	case dataplane_helper_op_resume_pair:
		return -EINVAL;
	case dataplane_helper_op_round_pair: {
		const struct dataplane_helper_request *requests = address;
		struct dataplane_helper_report *reports = (void *)req->value;
		for (unsigned idx = 0; idx < 2; idx++) {
			lanes[idx] = (struct dataplane_ut_lane){
				.script = (void *)requests[idx].value,
				.gate = requests[idx].flags,
			};
			// Parse both before starting either. input frees a
			// refused list, so only assign successfully transferred
			// packets.
			struct packet_list parsed;
			int err = input(&requests[idx], false, &parsed);
			if (err == 0) {
				lanes[idx].input = parsed;
			} else {
				status = err;
			}
		}
		// A stuck handler cannot safely be cancelled inside a round.
		// Bound the entire helper operation as well as the gate waits.
		bool parsed_both = status == 0;
		if (parsed_both) {
			alarm(10);
			status = dataplane_ut_run_pair(
				ut,
				(uint16_t)req->device,
				lanes,
				req->flags ? pause_pair : NULL
			);
			report->value = 0;
			alarm(0);
		}
		for (unsigned idx = 0; idx < 2; idx++) {
			struct dataplane_ut_lane *lane = &lanes[idx];
			// Only dispatched inputs can still need client
			// reclamation.
			bool dispatched = parsed_both && !lane->input.first;
			reports[idx] = (struct dataplane_helper_report){
				.status = dispatched ? 0 : -ECANCELED,
				.value = lane->reads,
				.output = (uint64_t)lane->result.output.first,
				.drop = (uint64_t)lane->result.drop.first,
			};
			free_list(lane->input);
		}
		return status;
	}
	case dataplane_helper_op_begin_round:
		return dataplane_ut_begin_round(ut, req->worker);
	case dataplane_helper_op_stage: {
		struct dataplane_ut_stage stage = {
			.worker_idx = req->worker,
			.device_id = (uint16_t)req->device,
			.output = req->value != 0,
			.packet_flags = (uint16_t)req->flags,
		};
		status = input(req, false, &list);
		if (status == 0) {
			status = dataplane_ut_run_stage(
				ut, &stage, &list, &result
			);
		}
		return status;
	}
	case dataplane_helper_op_release:
		dataplane_ut_round_result_free(ut, &result);
		for (unsigned idx = 0; idx < 2; idx++) {
			dataplane_ut_round_result_free(ut, &lanes[idx].result);
		}
		return 0;
	case dataplane_helper_op_free:
		free_list(list);
		return 0;
	case dataplane_helper_op_bench_reserve:
		if (benchmark.pool != NULL) {
			return -EBUSY;
		}
		status = reserve_benchmark(req);
		if (status != 0) {
			release_benchmark();
		}
		return status;
	case dataplane_helper_op_bench_prepare:
		return prepare_benchmark(req, report);
	case dataplane_helper_op_bench_run:
	case dataplane_helper_op_bench_profile: {
		if (benchmark.batch == NULL) {
			return -EINVAL;
		}
		if (req->op == dataplane_helper_op_bench_profile) {
			struct dataplane_ut_profile *profile = (void *)scratch;
			size_t available = batch_memory - scratch;
			if (req->count != ut->dp_config->module_count ||
			    available < sizeof(*profile) ||
			    req->count > (available - sizeof(*profile)) /
						 sizeof(*profile->modules)) {
				return -EINVAL;
			}
			return dataplane_ut_batch_profile(
				ut,
				benchmark.batch,
				benchmark.devices,
				req->value,
				profile,
				&report->value
			);
		}
		uint64_t start = dataplane_ut_now_ns();
		status = dataplane_ut_batch_run(
			ut, benchmark.batch, 0, benchmark.devices, req->value
		);
		report->value = dataplane_ut_now_ns() - start;
		return status;
	}
	case dataplane_helper_op_bench_parallel: {
		struct dataplane_ut_parallel run = {
			.streams = (void *)scratch,
			.count = req->count,
			.rounds = req->value,
			.histogram = req->flags != 0,
		};
		size_t available = batch_memory - scratch;
		if (benchmark.batch == NULL ||
		    run.count > available / sizeof(*run.streams)) {
			return -EINVAL;
		}
		return dataplane_ut_batch_parallel(
			ut, benchmark.batch, benchmark.devices, &run
		);
	}
	case dataplane_helper_op_bench_release:
		release_benchmark();
		return 0;
	}
	return 0;
}

int
main(void) {
	struct stat info;
	if (fstat(dataplane_helper_storage_FD, &info) != 0) {
		perror("dataplane helper: storage");
		return 1;
	}
	size_t size = (size_t)info.st_size;
	uint8_t *storage = map_storage(size);
	if (storage == NULL) {
		perror("dataplane helper: map the storage");
		close(dataplane_helper_storage_FD);
		return 1;
	}
	channel = (void *)(storage + ((size - sizeof(*channel)) & ~(size_t)63));
	if ((size_t)((uint8_t *)channel - storage) >=
	    DATAPLANE_HELPER_BATCH_MEMORY) {
		batch_memory =
			(uint8_t *)channel - DATAPLANE_HELPER_BATCH_MEMORY;
	}

	// A spinning helper pinned to the client's only CPU would starve it.
	cpu_set_t cpus;
	if (sched_getaffinity(0, sizeof(cpus), &cpus) == 0 &&
	    CPU_COUNT(&cpus) == 1) {
		spins = 0;
	}
	log_enable_name("warn");
	channel->version = DATAPLANE_HELPER_VERSION;
	channel->base = (uint64_t)storage;
	channel->optimized = (uint64_t)dataplane_ut_build_optimized();
	publish(&channel->reply_sequence, 1);

	for (sequence = 2;; sequence++) {
		await(&channel->request_sequence, sequence);
		// The request is the client's again once the reply is
		// published.
		struct dataplane_helper_request req = channel->request;
		struct dataplane_helper_report *report = &channel->report;
#if defined(HAVE_ASAN)
		if (ut != NULL) {
			sync_zone(&zones[0]);
			sync_zone(&zones[1]);
		}
#endif
		*report = (struct dataplane_helper_report){0};
		report->status = run(&req, storage, report);
		if (ut != NULL) {
			report->outstanding =
				dataplane_ut_mempool_outstanding(ut);
		}
		report->output = (uint64_t)result.output.first;
		report->drop = (uint64_t)result.drop.first;
		bool start = req.op == dataplane_helper_op_start;
#if defined(HAVE_ASAN)
		if (start && ut != NULL) {
			const struct dataplane_ut_config *config =
				(void *)req.address;
			struct dp_config *dp = (struct dp_config *)storage;
			uint8_t *cp = storage + config->dp_memory;
			zones[0] = (struct zone){
				.allocator = &ADDR_OF(&dp->cp_config)
						      ->block_allocator,
				.start = cp,
				.end = cp + config->cp_memory,
			};
			// The scratch arena behind the zone is never poisoned.
			zones[1] = (struct zone){
				.allocator = config->packet_allocator,
				.start = (uint8_t *)config->packet_allocator,
				.end = batch_memory,
			};
			// A fresh zone has no sums yet, so it syncs whole.
			sync_zone(&zones[0]);
			sync_zone(&zones[1]);
		} else if (ut != NULL) {
			// Only the packet zone takes this answer's own changes.
			//
			// The client builds packets only between requests,
			// while its control-plane changes may come at any time,
			// and this process allocates there no more once the
			// harness is created.
			mark_zone(&zones[1]);
		}
#endif
		int64_t status = report->status;
		publish(&channel->reply_sequence, sequence);
		if (start && status != 0) {
			close(dataplane_helper_storage_FD);
			return 1;
		}
		if (req.op == dataplane_helper_op_quit) {
			close(dataplane_helper_storage_FD);
			return 0;
		}
	}
}
