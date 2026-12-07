#include "tx_stage.h"

#include <stdbool.h>
#include <stdlib.h>
#include <string.h>

#include <rte_mbuf.h>

#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/worker/tx_stage.h"
#include "lib/dataplane_ut/mempool.h"

struct dataplane_ut_tx_stage {
	struct rte_mempool *mempool;

	struct worker_tx_table table;
	struct worker_tx_pipe *pipes;
	uint32_t pipes_per_device;

	struct dp_worker dp_worker;
	uint64_t tx_count;
	uint64_t tx_drops;

	struct packet_list failed;

	// Mbufs an uncompleted receive took off a pipe and its consumer still
	// holds, until a completion frees them.
	struct rte_mbuf **received;
	size_t received_count;
};

struct dataplane_ut_tx_stage *
dataplane_ut_tx_stage_new(uint32_t device_count, uint32_t pipes_per_device) {
	struct dataplane_ut_tx_stage *fixture =
		(struct dataplane_ut_tx_stage *)calloc(1, sizeof(*fixture));
	if (fixture == NULL) {
		return NULL;
	}

	fixture->mempool =
		test_mempool_create_sized(TEST_MEMPOOL_TX_FIXTURE_SIZE);
	if (fixture->mempool == NULL) {
		free(fixture);
		return NULL;
	}

	// A consumer can hold every mbuf the pool has, and no more.
	fixture->received = (struct rte_mbuf **)calloc(
		TEST_MEMPOOL_TX_FIXTURE_SIZE, sizeof(struct rte_mbuf *)
	);
	fixture->table.connections = (struct worker_tx_connection *)calloc(
		device_count, sizeof(struct worker_tx_connection)
	);
	fixture->pipes = (struct worker_tx_pipe *)calloc(
		(size_t)device_count * pipes_per_device + 1,
		sizeof(struct worker_tx_pipe)
	);
	if (fixture->received == NULL || fixture->table.connections == NULL ||
	    fixture->pipes == NULL) {
		dataplane_ut_tx_stage_free(fixture);
		return NULL;
	}

	fixture->table.device_count = device_count;
	fixture->table.dp_worker = &fixture->dp_worker;
	fixture->pipes_per_device = pipes_per_device;

	// Count pipes as they come up, never before: a failed pipe leaves its
	// own storage released, so teardown must not visit it.
	for (uint32_t device = 0; device < device_count; ++device) {
		struct worker_tx_connection *connection =
			fixture->table.connections + device;
		connection->count = 0;
		connection->pipes =
			fixture->pipes + (size_t)device * pipes_per_device;

		for (uint32_t pipe = 0; pipe < pipes_per_device; ++pipe) {
			if (worker_tx_pipe_init(connection->pipes + pipe)) {
				dataplane_ut_tx_stage_free(fixture);
				return NULL;
			}
			++connection->count;
		}
	}

	fixture->dp_worker.remote_tx_count = &fixture->tx_count;
	fixture->dp_worker.remote_tx_drops = &fixture->tx_drops;
	packet_list_init(&fixture->failed);

	return fixture;
}

void
dataplane_ut_tx_stage_free(struct dataplane_ut_tx_stage *fixture) {
	if (fixture == NULL) {
		return;
	}

	if (fixture->pipes != NULL && fixture->table.connections != NULL) {
		for (uint32_t device = 0; device < fixture->table.device_count;
		     ++device) {
			struct worker_tx_connection *connection =
				fixture->table.connections + device;
			for (uint32_t pipe = 0; pipe < connection->count;
			     ++pipe) {
				worker_tx_pipe_fini(connection->pipes + pipe);
			}
		}
	}

	free(fixture->received);
	free(fixture->pipes);
	free(fixture->table.connections);
	if (fixture->mempool != NULL) {
		test_mempool_free(fixture->mempool);
	}
	free(fixture);
}

struct packet *
dataplane_ut_tx_stage_packet(
	struct dataplane_ut_tx_stage *fixture, uint32_t hash
) {
	struct rte_mbuf *mbuf = rte_pktmbuf_alloc(fixture->mempool);
	if (mbuf == NULL) {
		return NULL;
	}

	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	packet->hash = hash;

	return packet;
}

void
dataplane_ut_tx_stage_offer(
	struct dataplane_ut_tx_stage *fixture,
	struct packet *packet,
	uint16_t device_id
) {
	worker_tx_stage(&fixture->table, packet, device_id, &fixture->failed);
}

void
dataplane_ut_tx_stage_flush(struct dataplane_ut_tx_stage *fixture) {
	worker_tx_flush_all(&fixture->table, &fixture->failed);
}

void
dataplane_ut_tx_stage_reclaim(struct dataplane_ut_tx_stage *fixture) {
	worker_tx_reclaim(&fixture->table);
}

struct dataplane_ut_tx_stage_transmit_ctx {
	struct dataplane_ut_tx_stage *fixture;
	bool completed;
};

// The consumer's transmit callback: a completed transmit hands every mbuf
// back at once, an uncompleted one leaves the consumer holding them.
static size_t
dataplane_ut_tx_stage_transmit(
	struct rte_mbuf **mbufs, size_t count, void *data
) {
	struct dataplane_ut_tx_stage_transmit_ctx *ctx =
		(struct dataplane_ut_tx_stage_transmit_ctx *)data;

	if (ctx->completed) {
		for (size_t idx = 0; idx < count; ++idx) {
			rte_pktmbuf_free(mbufs[idx]);
		}
	} else {
		struct dataplane_ut_tx_stage *fixture = ctx->fixture;
		memcpy(fixture->received + fixture->received_count,
		       mbufs,
		       count * sizeof(struct rte_mbuf *));
		fixture->received_count += count;
	}

	return count;
}

void
dataplane_ut_tx_stage_receive(
	struct dataplane_ut_tx_stage *fixture,
	uint32_t device,
	uint32_t pipe,
	bool completed
) {
	struct worker_tx_pipe *tx_pipe =
		fixture->table.connections[device].pipes + pipe;
	struct dataplane_ut_tx_stage_transmit_ctx ctx = {
		.fixture = fixture,
		.completed = completed,
	};

	worker_tx_pipe_drain(
		&tx_pipe->pipe, dataplane_ut_tx_stage_transmit, &ctx
	);
}

// The read of a round that completes its transmit at once: every mbuf is
// free of its consumer, and the ring publishes what is reported as handled,
// so nothing handled means the read stays unpublished.
static size_t
dataplane_ut_tx_stage_hold(void **item, size_t count, void *data) {
	struct rte_mbuf **mbufs = (struct rte_mbuf **)item;
	(void)data;

	for (size_t idx = 0; idx < count; ++idx) {
		rte_pktmbuf_free(mbufs[idx]);
	}
	return 0;
}

void
dataplane_ut_tx_stage_receive_holding(
	struct dataplane_ut_tx_stage *fixture, uint32_t device, uint32_t pipe
) {
	struct worker_tx_pipe *tx_pipe =
		fixture->table.connections[device].pipes + pipe;

	data_pipe_item_pop(&tx_pipe->pipe, dataplane_ut_tx_stage_hold, NULL);
}

// The transmit of a round that publishes what it read and transmits
// nothing of it.
static size_t
dataplane_ut_tx_stage_transmit_nothing(
	struct rte_mbuf **mbufs, size_t count, void *data
) {
	(void)mbufs;
	(void)data;

	return count;
}

void
dataplane_ut_tx_stage_publish(
	struct dataplane_ut_tx_stage *fixture, uint32_t device, uint32_t pipe
) {
	struct worker_tx_pipe *tx_pipe =
		fixture->table.connections[device].pipes + pipe;

	worker_tx_pipe_drain(
		&tx_pipe->pipe, dataplane_ut_tx_stage_transmit_nothing, NULL
	);
}

void
dataplane_ut_tx_stage_complete(struct dataplane_ut_tx_stage *fixture) {
	for (size_t idx = 0; idx < fixture->received_count; ++idx) {
		rte_pktmbuf_free(fixture->received[idx]);
	}
	fixture->received_count = 0;
}

uint64_t
dataplane_ut_tx_stage_staged(struct dataplane_ut_tx_stage *fixture) {
	return fixture->table.staged;
}

uint64_t
dataplane_ut_tx_stage_outstanding(struct dataplane_ut_tx_stage *fixture) {
	return fixture->table.outstanding;
}

uint32_t
dataplane_ut_tx_stage_unfreed(struct dataplane_ut_tx_stage *fixture) {
	return fixture->table.unfreed;
}

size_t
dataplane_ut_tx_stage_pool_outstanding(struct dataplane_ut_tx_stage *fixture) {
	return test_mempool_outstanding(fixture->mempool);
}

uint32_t
dataplane_ut_tx_stage_held(
	struct dataplane_ut_tx_stage *fixture, uint32_t device, uint32_t pipe
) {
	return fixture->table.connections[device].pipes[pipe].batch_count;
}

uint64_t
dataplane_ut_tx_stage_placed(
	struct dataplane_ut_tx_stage *fixture, uint32_t device, uint32_t pipe
) {
	return fixture->table.connections[device].pipes[pipe].pending_stop;
}

uint64_t
dataplane_ut_tx_stage_tx_count(struct dataplane_ut_tx_stage *fixture) {
	return fixture->tx_count;
}

uint64_t
dataplane_ut_tx_stage_tx_drops(struct dataplane_ut_tx_stage *fixture) {
	return fixture->tx_drops;
}

size_t
dataplane_ut_tx_stage_failed_count(struct dataplane_ut_tx_stage *fixture) {
	size_t count = 0;
	for (struct packet *packet = packet_list_first(&fixture->failed);
	     packet != NULL;
	     packet = packet->next) {
		++count;
	}
	return count;
}

struct packet *
dataplane_ut_tx_stage_failed_at(
	struct dataplane_ut_tx_stage *fixture, size_t idx
) {
	struct packet *packet = packet_list_first(&fixture->failed);
	while (packet != NULL && idx-- > 0) {
		packet = packet->next;
	}
	return packet;
}
