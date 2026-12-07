#include "tx_stage.h"

#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/packet/data.h"

// Hand one pipe's held packets over and account for the outcome.
static void
worker_tx_flush_pipe(
	struct worker_tx_pipe *tx_pipe,
	struct worker_tx_table *table,
	struct packet_list *failed
) {
	if (tx_pipe->batch_count == 0) {
		return;
	}

	// The whole batch leaves the producer's count, whatever the pipe
	// then takes: what it refuses goes back to the caller instead.
	table->staged -= tx_pipe->batch_count;

	struct rte_mbuf *rejected[WORKER_TX_BATCH_SIZE];
	size_t rejected_count = 0;
	size_t pushed =
		worker_tx_pipe_flush(tx_pipe, rejected, &rejected_count);

	struct dp_worker *dp_worker = table->dp_worker;
	*(dp_worker->remote_tx_count) += pushed;
	*(dp_worker->remote_tx_drops) += rejected_count;

	// Every mbuf that entered the pipe stays this worker's to release
	// until its consumer's transmit has completed.
	table->outstanding += pushed;

	for (size_t idx = 0; idx < rejected_count; ++idx) {
		packet_list_add(failed, mbuf_to_packet(rejected[idx]));
	}
}

void
worker_tx_stage(
	struct worker_tx_table *table,
	struct packet *packet,
	uint16_t device_id,
	struct packet_list *failed
) {
	// A device this worker has no connections for is not a transmit
	// failure, so it joins the failures without counting one.
	if (device_id >= table->device_count) {
		packet_list_add(failed, packet);
		return;
	}

	struct worker_tx_connection *connection =
		table->connections + device_id;
	if (!connection->count) {
		*(table->dp_worker->remote_tx_drops) += 1;
		packet_list_add(failed, packet);
		return;
	}

	struct worker_tx_pipe *tx_pipe =
		connection->pipes + packet->hash % connection->count;

	// A full pipe goes now so this packet has somewhere to land; the rest
	// leave together at the end of the round. The flush emptied the batch,
	// so the second attempt always lands the packet.
	if (!worker_tx_pipe_stage(tx_pipe, packet_to_mbuf(packet))) {
		worker_tx_flush_pipe(tx_pipe, table, failed);
		worker_tx_pipe_stage(tx_pipe, packet_to_mbuf(packet));
	}

	table->staged += 1;
}

void
worker_tx_flush_all(struct worker_tx_table *table, struct packet_list *failed) {
	// Nothing waits in a batch, so no pipe has anything to hand over.
	if (table->staged == 0) {
		return;
	}

	for (uint32_t conn_idx = 0; conn_idx < table->device_count;
	     ++conn_idx) {
		struct worker_tx_connection *connection =
			table->connections + conn_idx;

		for (uint32_t pipe_idx = 0; pipe_idx < connection->count;
		     ++pipe_idx) {
			worker_tx_flush_pipe(
				connection->pipes + pipe_idx, table, failed
			);
		}
	}
}

void
worker_tx_reclaim(struct worker_tx_table *table) {
	// With nothing outstanding and no pipe owing a free, the walk would
	// free and release nothing.
	if (table->outstanding == 0 && table->unfreed == 0) {
		return;
	}

	uint32_t unfreed = 0;
	for (uint32_t conn_idx = 0; conn_idx < table->device_count;
	     ++conn_idx) {
		struct worker_tx_connection *connection =
			table->connections + conn_idx;

		for (uint32_t pipe_idx = 0; pipe_idx < connection->count;
		     ++pipe_idx) {
			struct worker_tx_pipe *tx_pipe =
				connection->pipes + pipe_idx;

			table->outstanding -= worker_tx_pipe_reclaim(tx_pipe);
			if (worker_tx_pipe_owed_free(tx_pipe)) {
				++unfreed;
			}
		}
	}
	table->unfreed = unfreed;
}
