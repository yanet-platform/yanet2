/*
 * The file is under construction.
 * The first thought was  about providing device and queue identifiers into
 * worker. Worker processes infinite loop consisting of:
 *  - queue read
 *  - pipepline invocation
 *  - device routing and queue write
 * However the concept is not good as may be because of:
 *  - worker should know about device mapping
 *  - worker should implement logic for logical device routing as vlan/vxlan/
 *    bond/lagg/etc
 *  - multiple pipelines are hard to implement here as the are configured
 *    inside dataplane and shared across workers
 *  - inter-worker-communication to pass packets between numa-nodes
 *
 * New idea is:
 *  - dataplane is responsible for RX/TX and provides function callback to
 *    workers
 *  - concept of logical devices and multiple pipelines, each pipeline could
 *    be assigned to multiple logical devices whereas one logical device
 *    may have only one assigned pipeline. This will reduce pipeline
 *    configuration in case of virtual routers.
 *  - dataplane is responsible for L2 processing and routing packets between
 *    logical devices, merging and balancing laggs and so on
 *  - read and write callbacks should return packages with information about
 *    pipeline assigned to each packet.
 *
 * The only question is how pipeline should be attached to packet/mbuf
 * readings:
 *  - inside packet metadata
 *  - packets are clustered by pipeline and separate array with pipeline range
 *    provided
 *  - anything else
 */

#include "lib/dataplane/time/clock.h"
#include "lib/errors/errors.h"
#include "yanet_build_config.h"

#include "worker.h"

#include "dataplane/dataplane.h"
#include "dataplane/device.h"

#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/pipeline/pipeline.h"
#include "lib/dataplane/time/clock.h"

#include "lib/controlplane/config/econtext.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/pipeline/schedule.h"
#include "lib/dataplane/worker/counters.h"
#include "lib/dataplane/worker/pipeline_round.h"
#include "lib/dataplane/worker/round.h"
#include "lib/dataplane/worker/rx_service.h"
#include "lib/dataplane/worker/tx_pipe.h"

#include "lib/logging/log.h"

#include "objects/l3b/api/l3b_publisher_v2_ready.h"

#include <rte_errno.h>
#include <rte_ethdev.h>
#include <rte_lcore.h>
#include <rte_mempool.h>
#include <rte_prefetch.h>

#include <string.h>

// Receive the next batches and warm their coldest lines ahead of the
// parse.
//
// Every received packet costs two cache lines nobody has touched lately:
// its metadata in the headroom, last written a whole pool rotation ago,
// and the first line of the frame, written by the NIC. Each assignment's
// batches are held until the next round and parsed only after this round
// transmits their predecessor, giving the prefetches a whole transmit to
// land. An assignment takes up to its weight bursts per round; a burst
// that does not fill the read window leaves the queue drained and ends
// its service for the round.
static void
worker_rx_stage(struct dataplane_worker *worker) {
	for (uint32_t asgn_idx = 0; asgn_idx < worker->assignment_count;
	     ++asgn_idx) {
		struct worker_assignment *assignment =
			worker->assignments + asgn_idx;
		struct worker_read_ctx *ctx = &assignment->read_ctx;

		for (uint16_t burst = 0; burst < ctx->weight; ++burst) {
			struct rte_mbuf **burst_mbufs =
				ctx->staged + ctx->staged_count;

			uint16_t read = rte_eth_rx_burst(
				assignment->port_id,
				assignment->queue_id,
				burst_mbufs,
				ctx->read_size
			);
			ctx->staged_count += read;

			*(worker->dp_worker->rx_count) += read;
			if (worker->dp_worker->rx_bursts != NULL) {
				worker->dp_worker->rx_bursts[read] += 1;
			}

			for (uint16_t idx = 0; idx < read; ++idx) {
				rte_prefetch0(burst_mbufs[idx]->buf_addr);
				rte_prefetch0(
					rte_pktmbuf_mtod(burst_mbufs[idx], void *)
				);
			}

			if (!worker_rx_service_continues(
				    read, ctx->read_size
			    )) {
				break;
			}
		}
	}
}

// Parse the staged batches and schedule them into the pipeline.
//
// The batches were received at the end of the previous round and
// prefetched then. The execution context is the one this round
// snapshotted and must be non-NULL. Packets carry the device of the
// assignment that received them.
static void
worker_process_staged(
	struct dataplane_worker *worker, struct config_gen_ectx *config_gen_ectx
) {
	for (uint32_t asgn_idx = 0; asgn_idx < worker->assignment_count;
	     ++asgn_idx) {
		struct worker_assignment *assignment =
			worker->assignments + asgn_idx;
		struct worker_read_ctx *ctx = &assignment->read_ctx;

		for (uint16_t idx = 0; idx < ctx->staged_count; ++idx) {
			struct packet *packet =
				mbuf_to_packet(ctx->staged[idx]);
			memset(packet, 0, sizeof(struct packet));
			// FIXME update packet fields
			packet->mbuf = ctx->staged[idx];

			// The packet enters on the registry slot this
			// assignment's physical device backs, resolved at
			// build through the reverse backing table. The
			// absent-device sentinel resolves no device below,
			// so receive drops into it.
			uint16_t entry_device_id =
				config_gen_ectx->abs_backing_registry
					[assignment->device_id];

			// Ingress policy: every packet the pipeline sees
			// is single-segment. The parse layer bounds its
			// reads by the whole-chain length but dereferences
			// through the head segment, so a chained mbuf
			// would desynchronize the two for every
			// downstream consumer. Drop and count it before
			// parsing; the freed packet is also disposed.
			if (!worker_rx_admits(ctx->staged[idx])) {
				rte_pktmbuf_free(ctx->staged[idx]);
				*(worker->dp_worker->rx_chained_drops) += 1;
				*(worker->dp_worker->disposed_count) += 1;
				continue;
			}

			if (parse_packet(packet)) {
				struct rte_mbuf *mbuf = packet_to_mbuf(packet);
				rte_pktmbuf_free(mbuf);
				*(worker->dp_worker->disposed_count) += 1;
				continue;
			}

			struct device_ectx *device_ectx =
				config_gen_ectx_get_device(
					config_gen_ectx, entry_device_id
				);
			if (device_ectx == NULL) {
				rte_pktmbuf_free(ctx->staged[idx]);
				*(worker->dp_worker->disposed_count) += 1;
				continue;
			}
			device_entry_ectx_schedule(
				config_gen_ectx,
				device_ectx->abs_input_pipelines,
				packet
			);
		}

		ctx->staged_count = 0;
	}
}

static void
worker_drop_staged(struct dataplane_worker *worker) {
	for (uint32_t asgn_idx = 0; asgn_idx < worker->assignment_count;
	     ++asgn_idx) {
		struct worker_read_ctx *ctx =
			&worker->assignments[asgn_idx].read_ctx;

		for (uint16_t idx = 0; idx < ctx->staged_count; ++idx) {
			rte_pktmbuf_free(ctx->staged[idx]);
		}

		*(worker->dp_worker->disposed_count) += ctx->staged_count;
		ctx->staged_count = 0;
	}
}

// Where a drained rx pipe's packets must go: the worker plus the queue
// the connection wired the pipe to.
struct worker_tx_target {
	struct dataplane_worker *worker;
	uint16_t port_id;
	uint16_t queue_id;
};

static size_t
worker_tx_transmit_cb(struct rte_mbuf **mbufs, size_t count, void *data) {
	struct worker_tx_target *target = (struct worker_tx_target *)data;
	struct dataplane_worker *worker = target->worker;

	(*worker->dp_worker->remote_rx_count) += count;

	uint16_t burst_count =
		count > UINT16_MAX ? UINT16_MAX : (uint16_t)count;
	size_t written = rte_eth_tx_burst(
		target->port_id, target->queue_id, mbufs, burst_count
	);
	*(worker->dp_worker->tx_count) += written;

	size_t dropped = count - written;
	if (dropped > 0) {
		*(worker->dp_worker->local_tx_drops) += dropped;
		*(worker->dp_worker->disposed_count) += dropped;
	}

	return written;
}

static void
worker_collect_from_port(struct dataplane_worker *worker) {
	for (uint32_t conn_idx = 0; conn_idx < worker->dataplane->device_count;
	     ++conn_idx) {
		struct worker_tx_connection *tx_conn =
			worker->write_ctx.tx_connections + conn_idx;
		for (uint32_t pipe_idx = 0; pipe_idx < tx_conn->count;
		     ++pipe_idx) {
			worker_tx_pipe_reclaim(tx_conn->pipes + pipe_idx);
		}
	}
}

static void
worker_submit_burst(
	struct dataplane_worker *worker,
	struct worker_assignment *assignment,
	struct rte_mbuf **mbufs,
	uint16_t count,
	struct packet_list *failed
) {
	uint16_t written = rte_eth_tx_burst(
		assignment->port_id, assignment->queue_id, mbufs, count
	);

	*(worker->dp_worker->tx_count) += written;

	uint16_t dropped = count - written;
	if (dropped > 0) {
		*(worker->dp_worker->local_tx_drops) += dropped;
	}

	for (uint16_t idx = written; idx < count; ++idx) {
		packet_list_add(failed, mbuf_to_packet(mbufs[idx]));
	}
}

static void
worker_write(
	struct dataplane_worker *worker,
	struct config_gen_ectx *config_gen_ectx,
	struct packet_front *packet_front,
	bool tx_buckets_filled
) {
	struct packet_list failed;
	packet_list_init(&failed);

	struct worker_write_ctx *ctx = &worker->write_ctx;
	struct rte_mbuf *mbufs[ctx->write_size];

	// Free all ready mbufs from tx write channels
	worker_collect_from_port(worker);

	uint16_t to_write = 0;
	// The assignment the pending burst accumulates for: a burst must not
	// mix queues, so a change of target submits what is already staged.
	uint32_t burst_assignment = worker->assignment_count;

	// Drain the transmit buckets the output-entry terminals filled.
	//
	// Each bucket is already the egress decision for its packets, so
	// this worker's own devices go straight into the local burst and
	// every other device's bucket crosses through its pipes. No
	// per-packet destination is read here. Only a terminal lands packets
	// in a bucket and the walk drains every bucket it runs on, so a
	// round whose terminals landed none finds them all empty: the walk
	// runs only on a round that reported a landing, and an idle round
	// pays one branch.
	if (config_gen_ectx != NULL && tx_buckets_filled) {
		struct packet_list *buckets = config_gen_ectx->abs_tx_buckets;
		for (uint32_t bucket_idx = 0;
		     bucket_idx < config_gen_ectx->tx_bucket_count;
		     ++bucket_idx) {
			// The worker transmits locally through the
			// assignment owning this bucket's device.
			uint32_t assignment_idx = worker->assignment_count;
			if (bucket_idx < worker->dataplane->device_count) {
				assignment_idx = worker->owned[bucket_idx];
			}

			struct packet *packet;
			while ((packet = packet_list_pop(buckets + bucket_idx)
			       ) != NULL) {
				if (assignment_idx < worker->assignment_count) {
					if (to_write == ctx->write_size ||
					    (to_write > 0 &&
					     burst_assignment != assignment_idx
					    )) {
						worker_submit_burst(
							worker,
							worker->assignments +
								burst_assignment,
							mbufs,
							to_write,
							&failed
						);
						to_write = 0;
					}
					burst_assignment = assignment_idx;

					mbufs[to_write] =
						packet_to_mbuf(packet);
					++to_write;
				} else {
					if (to_write > 0) {
						worker_submit_burst(
							worker,
							worker->assignments +
								burst_assignment,
							mbufs,
							to_write,
							&failed
						);
						to_write = 0;
					}

					worker_tx_stage(
						worker->write_ctx
							.tx_connections,
						worker->dataplane->device_count,
						worker->dp_worker,
						packet,
						(uint16_t)bucket_idx,
						&failed
					);
				}
			}
		}
	}

	if (to_write > 0) {
		worker_submit_burst(
			worker,
			worker->assignments + burst_assignment,
			mbufs,
			to_write,
			&failed
		);
	}

	// Batches staged above cross to their consumers here, before the round
	// ends and their packets are discarded.
	worker_tx_flush_all(
		worker->write_ctx.tx_connections,
		worker->dataplane->device_count,
		worker->dp_worker,
		&failed
	);

	// Move failures back to the output list, restoring counters.
	struct packet *failed_packet;
	while ((failed_packet = packet_list_pop(&failed)) != NULL) {
		packet_front_output(packet_front, failed_packet);
	}

	// Read incoming mbufs from remote workers and write them to the
	// queue each pipe is bound for
	for (uint32_t pipe_idx = 0; pipe_idx < ctx->rx_pipe_count; ++pipe_idx) {
		struct worker_rx_pipe *rx_pipe = ctx->rx_pipes + pipe_idx;
		struct worker_tx_target target = {
			.worker = worker,
			.port_id = rx_pipe->port_id,
			.queue_id = rx_pipe->queue_id,
		};
		worker_tx_pipe_drain(
			&rx_pipe->pipe, worker_tx_transmit_cb, &target
		);
	}

	// Give the PMD a chance to reclaim completed TX descriptors even
	// when no packet was transmitted this round. On virtio this is the
	// only way to drain the accepted-but-unreclaimed tail of the last
	// burst at quiescence (the driver does not reclaim outside a nonzero
	// tx_burst without this op). For PMDs that already reclaim inside
	// tx_burst it is a cheap no-op; for those without the op (e.g. ring)
	// it returns -ENOTSUP, which we ignore.
	for (uint32_t asgn_idx = 0; asgn_idx < worker->assignment_count;
	     ++asgn_idx) {
		struct worker_assignment *assignment =
			worker->assignments + asgn_idx;
		rte_eth_tx_done_cleanup(
			assignment->port_id, assignment->queue_id, 0
		);
	}
}

static void
worker_loop_round(struct dataplane_worker *worker) {
	uint64_t current_time_ns =
		tsc_clock_get_time_ns(&worker->dp_worker->clock);
	worker_rx_pool_sampler_sample(
		&worker->rx_pool_sampler, current_time_ns
	);
	struct worker_round round =
		worker_round_prepare(worker->dp_worker, current_time_ns);
	struct cp_config_gen *cp_config_gen = round.cp_config_gen;
	struct config_gen_ectx *config_gen_ectx = round.config_gen_ectx;

	// No configuration has been installed yet (startup): free the
	// staged batches and keep the rings drained.
	//
	// The batches polled during the last configuration-less round are the
	// only pre-configuration traffic that survives the transition, and
	// they are parsed by a round that already holds the new configuration,
	// never stale. The write side still runs to drain remote rx pipes
	// and reclaim tx pipes.
	if (config_gen_ectx == NULL) {
		worker_drop_staged(worker);

		struct packet_front packet_front;
		packet_front_init(&packet_front);

		worker_rx_stage(worker);

		// The empty front means the backing table is never read; the
		// write side still runs to drain remote rx pipes and reclaim
		// tx pipes.
		worker_write(worker, NULL, &packet_front, false);
		return;
	}

	struct packet_front *packet_front = &config_gen_ectx->packet_front;

	worker_process_staged(worker, config_gen_ectx);

	bool tx_buckets_filled = worker_pipeline_round(
		worker->dp_worker, cp_config_gen, config_gen_ectx
	);

	// Poll the next batches and warm their lines just before the
	// transmit: parsing waits for the next round, so the prefetches
	// overlap the whole transmit instead of stalling the parse.
	worker_rx_stage(worker);

	worker_write(worker, config_gen_ectx, packet_front, tx_buckets_filled);

	/*
	 * `output` now contains failed-to-transmit packets which should be
	 * freed.
	 */
	packet_front_drop_output(packet_front);

	*(worker->dp_worker->disposed_count) += packet_front->drop_count;
	dataplane_drop_packets(worker->dataplane, &packet_front->drop);
	packet_front_recycle(packet_front);
}

static void *
worker_thread_start(void *arg) {
	struct dataplane_worker *worker = (struct dataplane_worker *)arg;

	// Give the thread an lcore id so the pool cache serves it.
	//
	// The mempool cache is indexed by lcore id, and a plain thread has
	// none: every alloc and free then goes through the pool ring, which
	// recycles mbufs in FIFO order over the whole pool. With the cache a
	// freed mbuf is the next one the NIC gets back, its lines still in
	// L2. Registering also disables DPDK multi-process support for the
	// rest of the process, so no secondary process can attach afterwards.
	// The call fails when EAL has no lcore id left or the multi-process
	// channel is already in use, and the worker then runs without the
	// cache.
	if (rte_thread_register() != 0) {
		LOG(ERROR,
		    "failed to register worker core_id=%u as an lcore, running "
		    "without the pool cache: %s",
		    worker->config.core_id,
		    rte_strerror(rte_errno));
	}

	// The worker marks itself in the v2 roster: a row that exists is a
	// worker that entered its loop, and no other process writes it.
	if (worker->dataplane->publisher_v2_roster != NULL) {
		// The journal this worker drains is not known here: it is
		// assigned by the launch mapping (D4), so the row records the
		// worker and leaves the journal at zero instead of claiming the
		// worker's number is one.
		l3b_publisher_v2_roster_started(
			worker->dataplane->publisher_v2_roster,
			worker->dataplane->publisher_v2_workers,
			worker->index,
			0
		);
	}

	while (1) {
		worker_loop_round(worker);
		// A v1 launch never sets stop_on_request: its loops keep
		// running until the process is signalled, exactly as before.
		// Only the v2 stop request ends a loop.
		if (worker->dataplane->stop_on_request &&
		    __atomic_load_n(
			    &worker->stop_requested, __ATOMIC_RELAXED
		    )) {
			break;
		}
	}

	// The loop is over: this worker records its own drain before returning,
	// so a joined thread is a drained worker rather than an inference.
	if (worker->dataplane->publisher_v2_roster != NULL) {
		l3b_publisher_v2_roster_drained_mark(
			worker->dataplane->publisher_v2_roster,
			worker->dataplane->publisher_v2_workers,
			worker->index
		);
	}

	return NULL;
}

int
dataplane_worker_init(
	struct dataplane *dataplane,
	struct dataplane_worker *worker,
	struct dataplane_worker_config *config
) {
	// FIXME: free resources on error
	LOG(DEBUG,
	    "initialize worker core=%u, instance=%u with %u assignments",
	    config->core_id,
	    config->instance_id,
	    config->assignment_count);

	worker->thread_started = false;
	worker->stop_requested = false;

	if (config->instance_id >= dataplane->instance_count) {
		LOG(ERROR,
		    "worker core=%u references instance=%u but only %u "
		    "instances are configured",
		    config->core_id,
		    config->instance_id,
		    dataplane->instance_count);
		return -1;
	}

	if (config->assignment_count == 0 || config->assignments == NULL) {
		LOG(ERROR,
		    "worker core=%u has no device assignments",
		    config->core_id);
		return -1;
	}

	for (uint32_t asgn_idx = 0; asgn_idx < config->assignment_count;
	     ++asgn_idx) {
		struct dataplane_assignment_config *assignment =
			config->assignments + asgn_idx;
		if (assignment->device_id >= dataplane->device_count) {
			LOG(ERROR,
			    "worker core=%u assignment %u references device=%u "
			    "but only %u devices are configured",
			    config->core_id,
			    asgn_idx,
			    assignment->device_id,
			    dataplane->device_count);
			return -1;
		}
		if (assignment->queue_id >=
		    dataplane->devices[assignment->device_id].queue_count) {
			LOG(ERROR,
			    "worker core=%u assignment %u references queue=%u "
			    "of "
			    "device=%u which declares only %u queues",
			    config->core_id,
			    asgn_idx,
			    assignment->queue_id,
			    assignment->device_id,
			    dataplane->devices[assignment->device_id]
				    .queue_count);
			return -1;
		}
		if (assignment->weight == 0 ||
		    assignment->weight > WORKER_RX_WEIGHT_MAX) {
			LOG(ERROR,
			    "worker core=%u assignment %u carries weight=%u "
			    "outside 1..%u",
			    config->core_id,
			    asgn_idx,
			    assignment->weight,
			    WORKER_RX_WEIGHT_MAX);
			return -1;
		}
	}

	worker->dataplane = dataplane;
	worker->instance = dataplane->instances + config->instance_id;
	worker->config = *config;
	worker->assignment_count = config->assignment_count;

	worker->assignments = (struct worker_assignment *)calloc(
		config->assignment_count, sizeof(struct worker_assignment)
	);
	if (worker->assignments == NULL) {
		return -1;
	}

	// The pools array backs the occupancy sampler; each entry is filled
	// by the assignment loop below.
	worker->rx_pools = (struct rte_mempool **)calloc(
		config->assignment_count, sizeof(struct rte_mempool *)
	);
	if (worker->rx_pools == NULL) {
		free(worker->assignments);
		return -1;
	}

	worker->owned =
		(uint32_t *)malloc(sizeof(uint32_t) * dataplane->device_count);
	if (worker->owned == NULL) {
		free(worker->assignments);
		return -1;
	}
	for (uint32_t dev_idx = 0; dev_idx < dataplane->device_count;
	     ++dev_idx) {
		worker->owned[dev_idx] = config->assignment_count;
	}

	struct dp_config *dp_config = worker->instance->dp_config;
	struct dp_worker *dp_worker = (struct dp_worker *)memory_balloc(
		&dp_config->memory_context, sizeof(struct dp_worker)
	);
	if (dp_worker == NULL) {
		free(worker->owned);
		free(worker->rx_pools);
		free(worker->assignments);
		return -1;
	}
	memset(dp_worker, 0, sizeof(struct dp_worker));
	dp_worker->idx = dp_config->worker_count;
	// Set before dp_config->worker_count is incremented below: a reader
	// bounds its walk of dp_config->workers by that count, so these
	// fields must be live before the count moves, not still zeroed.
	dp_worker->core_id = config->core_id;
	dp_worker->rx_burst_size = WORKER_RX_BURST_SIZE;
	dp_worker->assignment_count = config->assignment_count;

	struct dp_worker_assignment *dp_assignments =
		(struct dp_worker_assignment *)memory_balloc(
			&dp_config->memory_context,
			sizeof(struct dp_worker_assignment) *
				config->assignment_count
		);
	if (dp_assignments == NULL) {
		memory_bfree(
			&dp_config->memory_context,
			dp_worker,
			sizeof(struct dp_worker)
		);
		free(worker->owned);
		free(worker->rx_pools);
		free(worker->assignments);
		return -1;
	}
	for (uint32_t asgn_idx = 0; asgn_idx < config->assignment_count;
	     ++asgn_idx) {
		struct dataplane_assignment_config *assignment =
			config->assignments + asgn_idx;
		dp_assignments[asgn_idx] = (struct dp_worker_assignment){
			.device_id = assignment->device_id,
			.queue_id = assignment->queue_id,
			.weight = assignment->weight,
		};
	}
	SET_OFFSET_OF(&dp_worker->assignments, dp_assignments);

	// Init worker clock
	int init_clock_result = tsc_clock_init(&dp_worker->clock);
	if (init_clock_result != 0) {
		memory_bfree(
			&dp_config->memory_context,
			dp_assignments,
			sizeof(struct dp_worker_assignment) *
				config->assignment_count
		);
		memory_bfree(
			&dp_config->memory_context,
			dp_worker,
			sizeof(struct dp_worker)
		);
		free(worker->owned);
		free(worker->rx_pools);
		free(worker->assignments);
		return -1;
	}

	worker->dp_worker = dp_worker;
	struct dp_worker **new_workers = (struct dp_worker **)memory_balloc(
		&dp_config->memory_context,
		sizeof(struct dp_worker **) * (dp_config->worker_count + 1)
	);
	if (new_workers == NULL) {
		memory_bfree(
			&dp_config->memory_context,
			dp_assignments,
			sizeof(struct dp_worker_assignment) *
				config->assignment_count
		);
		memory_bfree(
			&dp_config->memory_context,
			dp_worker,
			sizeof(struct dp_worker)
		);
		free(worker->owned);
		free(worker->rx_pools);
		free(worker->assignments);
		return -1;
	}
	struct dp_worker **old_workers = ADDR_OF(&dp_config->workers);
	for (uint64_t idx = 0; idx < dp_config->worker_count; ++idx) {
		SET_OFFSET_OF(new_workers + idx, ADDR_OF(old_workers + idx));
	}

	SET_OFFSET_OF(new_workers + dp_config->worker_count, dp_worker);
	// FIXME workers should be set up after device initialization
	SET_OFFSET_OF(&dp_config->workers, new_workers);
	memory_bfree(
		&dp_config->memory_context,
		old_workers,
		sizeof(struct dp_worker **) * dp_config->worker_count
	);
	dp_config->worker_count += 1;

	worker->write_ctx.write_size = 32;
	worker->write_ctx.rx_pipe_count = 0;
	worker->write_ctx.rx_pipes = NULL;

	// Initialize device rx and tx queues, one pair per assignment
	for (uint32_t asgn_idx = 0; asgn_idx < config->assignment_count;
	     ++asgn_idx) {
		struct dataplane_assignment_config *assignment_config =
			config->assignments + asgn_idx;
		struct worker_assignment *assignment =
			worker->assignments + asgn_idx;

		struct dataplane_device *device =
			dataplane->devices + assignment_config->device_id;
		assignment->device_id = assignment_config->device_id;
		assignment->port_id = device->port_id;
		assignment->queue_id = assignment_config->queue_id;
		assignment->read_ctx.read_size = WORKER_RX_BURST_SIZE;
		assignment->read_ctx.weight = assignment_config->weight;
		assignment->read_ctx.staged_count = 0;
		assignment->read_ctx.staged = (struct rte_mbuf **)malloc(
			sizeof(struct rte_mbuf *) *
			assignment->read_ctx.weight *
			assignment->read_ctx.read_size
		);
		if (assignment->read_ctx.staged == NULL) {
			LOG(ERROR,
			    "failed to allocate the rx staging of assignment "
			    "%u for worker core=%u",
			    asgn_idx,
			    config->core_id);
			goto error_assignments;
		}

		// The device's first assignment is its designated transmit
		// queue; later assignments of the same device keep their own
		// receive path but do not displace it.
		if (worker->owned[assignment->device_id] ==
		    worker->assignment_count) {
			worker->owned[assignment->device_id] = asgn_idx;
		}

		// The declared queue carries the effective sizing: a field the
		// queue left unset already took the device default or the
		// built-in one at config parse.
		const struct dataplane_queue_config *queue_config =
			device->queues + assignment_config->queue_id;
		uint16_t rx_queue_len = queue_config->rx_queue_len;
		uint16_t tx_queue_len = queue_config->tx_queue_len;

		if (rte_eth_tx_queue_setup(
			    assignment->port_id,
			    assignment->queue_id,
			    tx_queue_len,
			    config->instance_id,
			    NULL
		    )) {
			LOG(ERROR,
			    "failed to setup TX queue for port id=%u "
			    "instance=%u",
			    assignment->port_id,
			    config->instance_id);
			goto error_assignments;
		}

		char mempool_name[80];
		snprintf(
			mempool_name,
			sizeof(mempool_name) - 1,
			"wrk_rx_pool_%d_%d",
			assignment->port_id,
			assignment->queue_id
		);

		uint32_t num_mbufs = queue_config->num_mbufs;

		// Sized under both limits the pool enforces, so a small pool
		// degrades instead of failing to start.
		//
		// The pool refuses a cache above its own maximum, or one whose
		// flush threshold, one and a half times the cache, exceeds the
		// pool.
		uint32_t cache_size =
			RTE_MIN((uint32_t)RTE_MEMPOOL_CACHE_MAX_SIZE,
				num_mbufs / 2);

		assignment->rx_mempool = rte_mempool_create(
			mempool_name,
			num_mbufs,
			MBUF_MAX_SIZE,
			cache_size,
			sizeof(struct rte_pktmbuf_pool_private),
			rte_pktmbuf_pool_init,
			NULL,
			rte_pktmbuf_init,
			NULL,
			config->instance_id,
			MEMPOOL_F_SP_PUT | MEMPOOL_F_SC_GET
		);
		if (assignment->rx_mempool == NULL) {
			LOG(ERROR,
			    "failed to create worker rx pool %s",
			    mempool_name);
			goto error_assignments;
		}
		worker->rx_pools[asgn_idx] = assignment->rx_mempool;

		if (rte_eth_rx_queue_setup(
			    assignment->port_id,
			    assignment->queue_id,
			    rx_queue_len,
			    config->instance_id,
			    NULL,
			    assignment->rx_mempool
		    )) {
			LOG(ERROR,
			    "failed to setup RX queue for port id=%u "
			    "instance=%u",
			    assignment->port_id,
			    config->instance_id);
			goto error_assignments;
		}
	}

	// The primary pool backs helper allocations (packet cloning, test
	// injection).
	dp_worker->rx_mempool = worker->assignments[0].rx_mempool;

	// Allocate connection data for each dataplane device
	worker->write_ctx.tx_connections = (struct worker_tx_connection *)
		malloc(sizeof(struct worker_tx_connection) *
		       dataplane->device_count);
	if (worker->write_ctx.tx_connections == NULL) {
		goto error_assignments;
	}

	memset(worker->write_ctx.tx_connections,
	       0,
	       sizeof(struct worker_tx_connection) * dataplane->device_count);

	// Initialize zero rx connections
	worker->write_ctx.rx_pipe_count = 0;

	return 0;

error_assignments:
	for (uint32_t asgn_idx = 0; asgn_idx < config->assignment_count;
	     ++asgn_idx) {
		free(worker->assignments[asgn_idx].read_ctx.staged);
		if (worker->assignments[asgn_idx].rx_mempool != NULL) {
			rte_mempool_free(
				worker->assignments[asgn_idx].rx_mempool
			);
		}
	}

	free(worker->owned);
	free(worker->rx_pools);
	free(worker->assignments);

	return -1;
}

int
dataplane_worker_start(struct dataplane_worker *worker) {
	pthread_attr_t wrk_th_attr;
	pthread_attr_init(&wrk_th_attr);

	cpu_set_t mask;
	CPU_ZERO(&mask);
	CPU_SET(worker->config.core_id, &mask);

	pthread_attr_setaffinity_np(&wrk_th_attr, sizeof(cpu_set_t), &mask);

	int rc = pthread_create(
		&worker->thread_id, &wrk_th_attr, worker_thread_start, worker
	);

	pthread_attr_destroy(&wrk_th_attr);

	if (rc != 0) {
		LOG(ERROR,
		    "failed to create thread for worker core_id=%u: %s",
		    worker->config.core_id,
		    strerror(rc));
		return -1;
	}

	worker->thread_started = true;

	return 0;
}

void
dataplane_worker_stop(struct dataplane_worker *worker) {
	if (!worker->thread_started) {
		return;
	}

	// The loop leaves only after this request, so the join below proves the
	// worker ended on request rather than being killed or parked.
	__atomic_store_n(&worker->stop_requested, true, __ATOMIC_RELEASE);
	pthread_join(worker->thread_id, NULL);
	worker->thread_started = false;
}
