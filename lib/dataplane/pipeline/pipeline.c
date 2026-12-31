#include "pipeline.h"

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
	// Each worker owns its row. The assigner can sample it during
	// publication, so keep both accesses atomic without a locked add.
	__atomic_store_n(
		&values[0],
		__atomic_load_n(&values[0], __ATOMIC_RELAXED) + packets,
		__ATOMIC_RELAXED
	);
	__atomic_store_n(
		&values[1],
		__atomic_load_n(&values[1], __ATOMIC_RELAXED) + bytes,
		__ATOMIC_RELAXED
	);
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
	struct function_ectx *function_ectx,
	struct chain_ectx *chain_ectx,
	struct packet_front *packet_front
) {
	// A chain with no modules is a wire: pass input through to output so
	// the caller's merge carries the packets onward.
	if (chain_ectx->length == 0) {
		counter_add_packets_bytes(
			function_ectx->abs_counter_packet_in,
			packet_front_input_count(packet_front),
			packet_front_input_bytes(packet_front)
		);
		counter_add_packets_bytes(
			function_ectx->abs_counter_packet_out,
			packet_front_input_count(packet_front),
			packet_front_input_bytes(packet_front)
		);
		packet_front_pass(packet_front);
		return;
	}

	// A chain of one module runs it from the context itself, on the line
	// the inbox of the chain takes.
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
}

// Run the function's only chain.
//
// Earlier functions left state on the pipeline front. A fresh front
// keeps those drops and reschedules hidden from the chain's modules.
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

	chain_ectx_process(dp_worker, function_ectx, chain_ectx, &stage);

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

		chain_ectx_process(
			dp_worker, function_ectx, chain_ectx, &stage
		);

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
	counter_add_packets_bytes(
		function_ectx->abs_counter_packet_in,
		packet_front_output_count(packet_front),
		packet_front_output_bytes(packet_front)
	);

	counter_add_packets_bytes(
		function_ectx->abs_counter_packet_drop,
		packet_front_output_count(packet_front),
		packet_front_output_bytes(packet_front)
	);
	packet_front_drop_output(packet_front);

	function_ectx_run_chains(dp_worker, function_ectx, packet_front);
}

// A stage may reuse its caller's front when only output is live.
//
// Switching lists replaces the input counts even if the preceding
// handler drained the input without clearing its counts.
static inline bool
front_can_reuse(const struct packet_front *front) {
	return !front->input.first && !front->drop_count &&
	       !front->reschedule_count;
}

static inline void
function_ectx_process(
	struct dp_worker *dp_worker,
	struct function_ectx *function_ectx,
	struct packet_front *packet_front,
	bool only_function
) {
	if (function_ectx->chain_map_size == 0) {
		function_ectx_drain(dp_worker, function_ectx, packet_front);
	} else if (function_ectx->chain_count == 1 &&
		   (only_function || front_can_reuse(packet_front))) {
		// A sole function inherits the pipeline's clean front.
		packet_front_switch(packet_front);
		chain_ectx_process(
			dp_worker,
			function_ectx,
			function_ectx->abs_chain,
			packet_front
		);
	} else if (function_ectx->chain_count == 1) {
		function_ectx_run_single_chain(
			dp_worker, function_ectx, packet_front
		);
	} else {
		function_ectx_run_chains(
			dp_worker, function_ectx, packet_front
		);
	}
}

static inline void
pipeline_ectx_process(
	struct dp_worker *dp_worker,
	struct pipeline_ectx *pipeline_ectx,
	struct packet_front *packet_front
) {
	if (pipeline_ectx->length == 1) {
		function_ectx_process(
			dp_worker,
			pipeline_ectx->abs_function,
			packet_front,
			true
		);
	} else if (pipeline_ectx->length != 0) {
		for (uint64_t idx = 0; idx < pipeline_ectx->length; ++idx) {
			function_ectx_process(
				dp_worker,
				pipeline_ectx->abs_functions[idx],
				packet_front,
				false
			);
		}
	} else {
		counter_add_packets_bytes(
			pipeline_ectx->abs_counter_packet_in,
			packet_front_output_count(packet_front),
			packet_front_output_bytes(packet_front)
		);

		counter_add_packets_bytes(
			pipeline_ectx->abs_counter_packet_out,
			packet_front_output_count(packet_front),
			packet_front_output_bytes(packet_front)
		);
	}
}

// Distribute packets across the entry's pipelines by hash.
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

		pipeline_ectx_process(dp_worker, pipeline_ectx, &stage);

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
	// No pipeline received this batch. Account for it here before
	// running any timer-driven modules on their empty fronts.
	uint64_t packets = packet_front_output_count(packet_front);
	uint64_t bytes = packet_front_output_bytes(packet_front);
	counter_add_packets_bytes(
		device_entry_ectx_counter(entry_ectx, device_entry_counter_rx),
		packets,
		bytes
	);
	counter_add_packets_bytes(
		device_entry_ectx_counter(
			entry_ectx, device_entry_counter_entry
		),
		packets,
		bytes
	);
	counter_add_packets_bytes(
		device_entry_ectx_counter(
			entry_ectx, device_entry_counter_drop
		),
		packets,
		bytes
	);
	packet_front_drop_output(packet_front);

	if (entry_ectx->pipeline_count > 0) {
		device_entry_ectx_dispatch_many(
			dp_worker, entry_ectx, packet_front
		);
	}
}

// Distribute packets across the entry's pipelines.
static inline void
device_entry_ectx_dispatch(
	struct dp_worker *dp_worker,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front
) {
	if (entry_ectx->pipeline_map_size == 0) {
		device_entry_ectx_drain(dp_worker, entry_ectx, packet_front);
	} else if (entry_ectx->pipeline_count == 1) {
		pipeline_ectx_process(
			dp_worker, entry_ectx->abs_pipeline, packet_front
		);
	} else {
		device_entry_ectx_dispatch_many(
			dp_worker, entry_ectx, packet_front
		);
	}
}

// Run an entry whose first function has a single way to go.
//
// Its first module reads the batch where the inbox left it, on the input
// list. Returns false, with nothing done, for any other entry.
static inline bool
device_entry_ectx_run_direct(
	struct dp_worker *dp_worker,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front
) {
	if (entry_ectx->pipeline_count != 1 ||
	    entry_ectx->pipeline_map_size == 0) {
		return false;
	}
	struct pipeline_ectx *pipeline_ectx = entry_ectx->abs_pipeline;
	if (pipeline_ectx->length == 0) {
		return false;
	}
	struct function_ectx **functions = pipeline_ectx->abs_functions;
	if (functions[0]->chain_count != 1 ||
	    functions[0]->chain_map_size == 0) {
		return false;
	}

	chain_ectx_process(
		dp_worker, functions[0], functions[0]->abs_chain, packet_front
	);
	for (uint64_t idx = 1; idx < pipeline_ectx->length; ++idx) {
		function_ectx_process(
			dp_worker, functions[idx], packet_front, false
		);
	}
	return true;
}

// Run an entry from its prepared calls, without reading the contexts between
// the entry and its modules.
//
// The first module reads the batch where the inbox left it, on the input
// list. A later function runs on the same front, or on a fresh one that
// hides the drops and reschedules of earlier functions from its modules.
static inline void
device_entry_ectx_run_calls(
	struct dp_worker *dp_worker,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front
) {
	struct packet_front stage;
	struct packet_front *active = packet_front;
	const struct device_entry_call *call = entry_ectx->calls;
	uint32_t ends = entry_ectx->call_ends;

	while (true) {
		struct module_ectx *module_ectx = call->abs_module_ectx;
		// While this call runs, the first cache line of the next one's
		// context is loaded. The last call has no next one and names
		// its own again.
		call += ends > 1;
		__builtin_prefetch(call->abs_module_ectx);
		module_ectx_process(dp_worker, module_ectx, active);

		bool function_ends = ends & 1;
		ends >>= 1;
		if (!function_ends) {
			packet_front_switch(active);
			continue;
		}

		// The drops of a finished function go to the final drop list
		// of the round, as those of any chain do.
		if (active->drop.first != NULL) {
			packet_list_concat(
				&module_ectx->abs_config_gen_ectx->packet_front
					 .drop,
				&active->drop
			);
		}
		if (active != packet_front) {
			packet_front_merge(packet_front, active);
			active = packet_front;
		}
		if (ends == 0) {
			return;
		}

		if (front_can_reuse(packet_front)) {
			packet_front_switch(packet_front);
		} else {
			packet_front_init(&stage);
			packet_front_take_input(&stage, packet_front);
			active = &stage;
		}
	}
}

void
device_entry_ectx_process(
	struct dp_worker *dp_worker,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front
) {
	if (entry_ectx->call_ends != 0) {
		device_entry_ectx_run_calls(
			dp_worker, entry_ectx, packet_front
		);
		return;
	}
	if (device_entry_ectx_run_direct(dp_worker, entry_ectx, packet_front)) {
		return;
	}
	packet_front_pass(packet_front);
	device_entry_ectx_dispatch(dp_worker, entry_ectx, packet_front);
}
