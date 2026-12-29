#include "pipeline.h"

#include <stdbool.h>

#include "lib/dataplane/pipeline/econtext.h"

#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/logging/log.h"

static inline void
counter_add_packets_bytes(
	struct counter_value_handle *counter, uint64_t packets, uint64_t bytes
) {
	if (packets == 0) {
		return;
	}

	uint64_t *values = counter_handle_get_value(counter);
	values[0] += packets;
	values[1] += bytes;
}

static inline void
module_ectx_process(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front

) {
	uint64_t reschedule_count = packet_front_reschedule_count(packet_front);
	uint64_t reschedule_bytes = packet_front_reschedule_bytes(packet_front);

	uint64_t drop_count = packet_front_drop_count(packet_front);
	uint64_t drop_bytes = packet_front_drop_bytes(packet_front);

	const size_t packets_count = packet_front_input_count(packet_front);

	const uint64_t input_bytes = packet_front_input_bytes(packet_front);
	counter_add_packets_bytes(
		module_ectx->rx_counter, packets_count, input_bytes
	);

	module_ectx->handler(dp_worker, module_ectx, packet_front);

	counter_add_packets_bytes(
		module_ectx->tx_counter,
		packet_front_output_count(packet_front),
		packet_front_output_bytes(packet_front)
	);
	counter_add_packets_bytes(
		module_ectx->drop_counter,
		packet_front_drop_count(packet_front) - drop_count,
		packet_front_drop_bytes(packet_front) - drop_bytes
	);
	counter_add_packets_bytes(
		module_ectx->reschedule_counter,
		packet_front_reschedule_count(packet_front) - reschedule_count,
		packet_front_reschedule_bytes(packet_front) - reschedule_bytes
	);
}

static inline void
chain_ectx_process(
	struct dp_worker *dp_worker,
	struct chain_ectx *chain_ectx,
	struct packet_front *packet_front
) {
	// A chain with no modules is a wire: pass input through to output so
	// the caller's merge carries the packets onward.
	if (chain_ectx->length == 0) {
		packet_front_pass(packet_front);
		return;
	}

	// A chain of one module runs it from the context itself, on the line
	// the counters and the inbox of the chain take.
	if (chain_ectx->length == 1) {
		module_ectx_process(
			dp_worker, chain_ectx->abs_module, packet_front
		);
	} else {
		for (uint64_t idx = 0; idx < chain_ectx->length; ++idx) {
			if (idx > 0) {
				packet_front_switch(packet_front);
			}

			module_ectx_process(
				dp_worker,
				chain_ectx->abs_modules[idx],
				packet_front
			);
		}
	}

	// A finished drop list is terminal: splice it straight into the
	// final drop list of the round and leave only the drop counters on
	// this front, so the merges upward account the drops without
	// carrying the packets.
	packet_list_concat(chain_ectx->abs_drop_sink, &packet_front->drop);

	counter_add_packets_bytes(
		chain_ectx->abs_counter_packet_reschedule,
		packet_front_reschedule_count(packet_front),
		packet_front_reschedule_bytes(packet_front)
	);
}

// Run the function's only chain.
//
// With a single chain every packet maps to chain 0, so the per-packet hash
// demux is skipped: the whole list is moved to a front of this call in one
// step. The chain still runs on a front of its own, so drops accumulated by
// earlier functions stay hidden from this chain's modules, matching the
// isolation the per-chain demux provided.
static void
function_ectx_run_single_chain(
	struct dp_worker *dp_worker,
	struct function_ectx *function_ectx,
	struct packet_front *packet_front
) {
	struct chain_ectx *chain_ectx = function_ectx->abs_chain;

	struct packet_front stage;
	packet_front_init(&stage);
	packet_front_take_input(&stage, packet_front);

	chain_ectx_process(dp_worker, chain_ectx, &stage);

	packet_front_merge(packet_front, &stage);
}

// Demultiplex packets across the function's chains by hash.
//
// Each chain is processed on a front of its own and the results are merged
// back into the caller's front.
static void
function_ectx_run_chains(
	struct dp_worker *dp_worker,
	struct function_ectx *function_ectx,
	struct packet_front *packet_front
) {
	uint64_t map_size = function_ectx->chain_map_size;

	struct packet *packet = packet_list_pop(&packet_front->output);
	while (packet != NULL) {
		uint64_t map_idx = ((uint64_t)packet->hash * map_size) >> 32;

		struct chain_ectx *chain_ectx =
			function_ectx->chain_map[map_idx];
		packet_inbox_input(&chain_ectx->schedule, packet);

		packet = packet_list_pop(&packet_front->output);
	}
	packet_front->output_count = 0;
	packet_front->output_bytes = 0;

	struct chain_ectx **chains = function_ectx->abs_chains;

	for (uint64_t idx = 0; idx < function_ectx->chain_count; ++idx) {
		struct chain_ectx *chain_ectx = chains[idx];

		// The chain takes what the demux listed on it onto a front of
		// this iteration, which leaves its inbox empty for the next
		// one.
		struct packet_front stage;
		packet_front_init(&stage);
		packet_front_take_inbox(&stage, &chain_ectx->schedule);

		chain_ectx_process(dp_worker, chain_ectx, &stage);

		packet_front_merge(packet_front, &stage);
	}
}

// Drain a function whose chains are all zero-weight (fully disabled).
//
// There is no chain to route packets to, so the output is dropped. The chains
// still run on empty fronts so their handlers can service and re-arm deadlines.
static void
function_ectx_drain(
	struct dp_worker *dp_worker,
	struct function_ectx *function_ectx,
	struct packet_front *packet_front
) {
	packet_front_drop_output(packet_front);

	function_ectx_run_chains(dp_worker, function_ectx, packet_front);
}

// Keep the path constant down to the chain dispatch. Otherwise the compiler
// can merge the runners back into one function with a runtime selector.
static inline __attribute__((always_inline)) void
function_ectx_process(
	struct dp_worker *dp_worker,
	struct function_ectx *function_ectx,
	struct packet_front *packet_front,
	bool single_chain
) {
	uint64_t drop_count = packet_front_drop_count(packet_front);
	uint64_t drop_bytes = packet_front_drop_bytes(packet_front);

	uint64_t reschedule_count = packet_front_reschedule_count(packet_front);
	uint64_t reschedule_bytes = packet_front_reschedule_bytes(packet_front);

	counter_add_packets_bytes(
		function_ectx->abs_counter_packet_in,
		packet_front_output_count(packet_front),
		packet_front_output_bytes(packet_front)
	);

	if (!single_chain && function_ectx->chain_map_size == 0) {
		function_ectx_drain(dp_worker, function_ectx, packet_front);
	} else if (single_chain || function_ectx->chain_count == 1) {
		function_ectx_run_single_chain(
			dp_worker, function_ectx, packet_front
		);
	} else {
		function_ectx_run_chains(
			dp_worker, function_ectx, packet_front
		);
	}

	counter_add_packets_bytes(
		function_ectx->abs_counter_packet_out,
		packet_front_output_count(packet_front),
		packet_front_output_bytes(packet_front)
	);
	counter_add_packets_bytes(
		function_ectx->abs_counter_packet_drop,
		packet_front_drop_count(packet_front) - drop_count,
		packet_front_drop_bytes(packet_front) - drop_bytes
	);
	counter_add_packets_bytes(
		function_ectx->abs_counter_packet_reschedule,
		packet_front_reschedule_count(packet_front) - reschedule_count,
		packet_front_reschedule_bytes(packet_front) - reschedule_bytes
	);
}

enum entry_path {
	entry_generic,
	entry_empty,
	entry_single,
	entry_linear,
};

static inline __attribute__((always_inline)) void
pipeline_ectx_process(
	struct dp_worker *dp_worker,
	struct pipeline_ectx *pipeline_ectx,
	struct packet_front *packet_front,
	enum entry_path path
) {
	// Packets arrive in output list, count them before processing
	counter_add_packets_bytes(
		pipeline_ectx->abs_counter_packet_in,
		packet_front_output_count(packet_front),
		packet_front_output_bytes(packet_front)
	);

	if (path == entry_single ||
	    (path == entry_generic && pipeline_ectx->length == 1)) {
		function_ectx_process(
			dp_worker,
			pipeline_ectx->abs_function,
			packet_front,
			path == entry_single
		);
	} else {
		for (uint64_t idx = 0; idx < pipeline_ectx->length; ++idx) {
			function_ectx_process(
				dp_worker,
				pipeline_ectx->abs_functions[idx],
				packet_front,
				path == entry_linear
			);
		}
	}

	counter_add_packets_bytes(
		pipeline_ectx->abs_counter_packet_out,
		packet_front_output_count(packet_front),
		packet_front_output_bytes(packet_front)
	);
	counter_add_packets_bytes(
		pipeline_ectx->abs_counter_packet_drop,
		packet_front_drop_count(packet_front),
		packet_front_drop_bytes(packet_front)
	);
	counter_add_packets_bytes(
		pipeline_ectx->abs_counter_packet_reschedule,
		packet_front_reschedule_count(packet_front),
		packet_front_reschedule_bytes(packet_front)
	);
}

// Run the entry's only pipeline.
//
// With a single pipeline every packet maps to pipeline 0, so the per-packet
// hash demux is skipped: the whole list is moved to a front of this call in
// one step. The pipeline still runs on a front of its own, so drops
// accumulated by the device handler stay hidden from its functions, matching
// the isolation the per-pipeline demux provided.
static inline __attribute__((always_inline)) void
device_entry_ectx_dispatch_single(
	struct dp_worker *dp_worker,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front,
	enum entry_path path
) {
	struct pipeline_ectx *pipeline_ectx = entry_ectx->abs_pipeline;

	struct packet_front stage;
	packet_front_init(&stage);
	packet_front_take_output(&stage, packet_front);

	pipeline_ectx_process(dp_worker, pipeline_ectx, &stage, path);

	packet_front_merge(packet_front, &stage);
}

// Demultiplex the handler output across the entry's pipelines by hash.
//
// Each pipeline is processed on a front of its own and the results are merged
// back into the caller's front.
static inline void
device_entry_ectx_dispatch_many(
	struct dp_worker *dp_worker,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front
) {
	struct pipeline_ectx **pipelines = entry_ectx->abs_pipelines;

	struct pipeline_ectx **pipeline_map = entry_ectx->pipeline_map;
	uint64_t map_size = entry_ectx->pipeline_map_size;

	struct packet *packet = packet_list_pop(&packet_front->output);
	while (packet != NULL) {
		uint64_t map_idx = ((uint64_t)packet->hash * map_size) >> 32;
		struct pipeline_ectx *pipeline_ectx = pipeline_map[map_idx];
		packet_inbox_input(&pipeline_ectx->schedule, packet);

		packet = packet_list_pop(&packet_front->output);
	}
	packet_front->output_count = 0;
	packet_front->output_bytes = 0;

	for (uint64_t idx = 0; idx < entry_ectx->pipeline_count; ++idx) {
		struct pipeline_ectx *pipeline_ectx = pipelines[idx];

		// The pipeline takes what the demux listed on it onto the
		// output side of a front of this iteration, where its first
		// function finds the output of the entry, and its inbox is left
		// empty for the next demux.
		struct packet_front stage;
		packet_front_init(&stage);
		packet_front_take_inbox_output(
			&stage, &pipeline_ectx->schedule
		);

		pipeline_ectx_process(
			dp_worker, pipeline_ectx, &stage, entry_generic
		);

		packet_front_merge(packet_front, &stage);
	}
}

// Drain a device entry that has no routable pipeline.
//
// The unroutable output is dropped. If the entry has pipelines but they are all
// zero-weight, they still run on empty fronts to service and re-arm deadlines.
// Reusing the demux is safe once the output list is empty: its packet loop
// never runs and the zero-sized pipeline map is never indexed. An entry
// without pipelines has nothing to dispatch.
static inline void
device_entry_ectx_drain(
	struct dp_worker *dp_worker,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front
) {
	packet_front_drop_output(packet_front);

	if (entry_ectx->pipeline_count > 0) {
		device_entry_ectx_dispatch_many(
			dp_worker, entry_ectx, packet_front
		);
	}
}

// The runner supplies a constant path, including for deadline-only calls.
static inline __attribute__((always_inline)) void
device_ectx_process_entry(
	struct dp_worker *dp_worker,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front,
	enum entry_path path
) {
	counter_add_packets_bytes(
		device_entry_ectx_counter(entry_ectx, device_entry_counter_rx),
		packet_front_input_count(packet_front),
		packet_front_input_bytes(packet_front)
	);

	entry_ectx->handler(
		dp_worker, entry_ectx->abs_device_ectx, packet_front
	);

	counter_add_packets_bytes(
		device_entry_ectx_counter(
			entry_ectx, device_entry_counter_entry
		),
		packet_front_output_count(packet_front),
		packet_front_output_bytes(packet_front)
	);

	if (path == entry_empty) {
		// Only the handler's output crosses the pipeline boundary.
		struct pipeline_ectx *pipeline = entry_ectx->abs_pipeline;
		uint64_t count = packet_front_output_count(packet_front);
		uint64_t bytes = packet_front_output_bytes(packet_front);
		counter_add_packets_bytes(
			pipeline->abs_counter_packet_in, count, bytes
		);
		counter_add_packets_bytes(
			pipeline->abs_counter_packet_out, count, bytes
		);
	} else if (path == entry_generic &&
		   entry_ectx->pipeline_map_size == 0) {
		device_entry_ectx_drain(dp_worker, entry_ectx, packet_front);
	} else if (path == entry_generic && entry_ectx->pipeline_count > 1) {
		device_entry_ectx_dispatch_many(
			dp_worker, entry_ectx, packet_front
		);
	} else {
		device_entry_ectx_dispatch_single(
			dp_worker, entry_ectx, packet_front, path
		);
	}

	counter_add_packets_bytes(
		device_entry_ectx_counter(entry_ectx, device_entry_counter_tx),
		packet_front_output_count(packet_front),
		packet_front_output_bytes(packet_front)
	);
	counter_add_packets_bytes(
		device_entry_ectx_counter(
			entry_ectx, device_entry_counter_drop
		),
		packet_front_drop_count(packet_front),
		packet_front_drop_bytes(packet_front)
	);
	counter_add_packets_bytes(
		device_entry_ectx_counter(
			entry_ectx, device_entry_counter_reschedule
		),
		packet_front_reschedule_count(packet_front),
		packet_front_reschedule_bytes(packet_front)
	);
}

static void
run_generic(
	struct dp_worker *worker,
	struct device_entry_ectx *entry,
	struct packet_front *front
) {
	device_ectx_process_entry(worker, entry, front, entry_generic);
}

static void
run_empty(
	struct dp_worker *worker,
	struct device_entry_ectx *entry,
	struct packet_front *front
) {
	device_ectx_process_entry(worker, entry, front, entry_empty);
}

static void
run_single(
	struct dp_worker *worker,
	struct device_entry_ectx *entry,
	struct packet_front *front
) {
	device_ectx_process_entry(worker, entry, front, entry_single);
}

static void
run_linear(
	struct dp_worker *worker,
	struct device_entry_ectx *entry,
	struct packet_front *front
) {
	device_ectx_process_entry(worker, entry, front, entry_linear);
}

void
device_entry_ectx_prepare(struct device_entry_ectx *entry) {
	// Even a zero-weight child must run on an empty front for deadlines.
	entry->run = run_generic;
	if (entry->pipeline_count != 1 || entry->pipeline_map_size == 0) {
		return;
	}

	struct pipeline_ectx *pipeline = entry->abs_pipeline;
	if (pipeline->length == 0) {
		entry->run = run_empty;
		return;
	}

	for (uint64_t idx = 0; idx < pipeline->length; ++idx) {
		struct function_ectx *function = pipeline->abs_functions[idx];
		if (function->chain_count != 1 ||
		    function->chain_map_size == 0) {
			return;
		}
	}
	entry->run = pipeline->length == 1 ? run_single : run_linear;
}
