#include "config.h"

#include <string.h>

#include <bpf_impl.h>
#include <rte_bpf.h>

#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

#include "common/likely.h"

#include "lib/controlplane/config/econtext.h"
#include "lib/controlplane/config/zone.h"

#include "objects/ring/api/ring_object.h"

#include "filter_code.h"
#include "limit.h"
#include "record.h"

// Per-worker state of one execution context, set by the context commit
// handler for the worker that runs the context.
//
// The ring and its data area are the linked ring object's entry for that
// worker. The filter is a descriptor around the config's instructions, at
// their absolute address, carrying the native code the config's commit
// compiled when the dataplane holds it; without native code the
// instructions are interpreted. A NULL ring leaves capture disabled.
struct pdump_prepared {
	struct ring_worker *ring;
	uint8_t *ring_data;
	struct rte_bpf bpf;
	struct token_bucket *rate_bucket;
	uint64_t *rate_skipped;
};

// Worker index of an execution context whose worker is not known.
#define PDUMP_WORKER_IDX_NONE UINT64_MAX

// Find the index of the worker whose execution context holds the given
// module context.
//
// A context commit handler is not told its worker: the generation keeps
// one context per worker at the worker's index, so the index is where the
// module's own context appears. Returns PDUMP_WORKER_IDX_NONE when the
// context is not found. A copy of the fwstate helper of the same purpose.
static inline uint64_t
pdump_worker_idx(struct module_ectx *module_ectx) {
	struct config_gen_ectx *own = module_ectx->abs_config_gen_ectx;
	if (own == NULL) {
		return PDUMP_WORKER_IDX_NONE;
	}
	struct cp_config_gen *config_gen = ADDR_OF(&own->cp_config_gen);
	if (config_gen == NULL) {
		return PDUMP_WORKER_IDX_NONE;
	}
	for (uint64_t idx = 0; idx < config_gen->config_gen_ectx_count; ++idx) {
		if (cp_config_gen_worker_ectx(config_gen, idx) == own) {
			return idx;
		}
	}
	return PDUMP_WORKER_IDX_NONE;
}

// Write one capture record: the ring frame, the metadata, then the
// captured bytes, front to back.
//
// A record larger than the ring's max record size is refused and the
// packet stays uncaptured. A full ring never refuses: it evicts published
// records instead. The captured length fits 16 bits, so the record length
// cannot wrap.
static inline void
pdump_ring_write_msg(
	struct ring_worker *ring,
	uint8_t *ring_data,
	const struct pdump_record_hdr *hdr,
	const uint8_t *payload,
	uint16_t capture_len
) {
	uint32_t total_len =
		RING_RECORD_FRAME_SIZE + sizeof(*hdr) + capture_len;
	if (ring_worker_prepare(ring, ring_data, total_len) != 0) {
		return;
	}
	ring_worker_write(
		ring,
		ring_data,
		RING_RECORD_FRAME_SIZE,
		(const uint8_t *)hdr,
		sizeof(*hdr)
	);
	ring_worker_write(
		ring,
		ring_data,
		RING_RECORD_FRAME_SIZE + sizeof(*hdr),
		payload,
		capture_len
	);
	ring_worker_commit(ring, total_len);
}

// clang's function type check reads a prefix in front of the callee, which
// the code DPDK generates at run time does not have.
#if defined(__clang__)
#define PDUMP_NO_FUNCTION_TYPE_CHECK __attribute__((no_sanitize("function")))
#else
#define PDUMP_NO_FUNCTION_TYPE_CHECK
#endif

static inline PDUMP_NO_FUNCTION_TYPE_CHECK uint64_t
run_native(pdump_filter_code code, struct rte_mbuf *mbuf) {
	return code(mbuf);
}

static inline void
process_queue(
	struct packet *first_pkt,
	uint64_t count,
	const struct pdump_prepared *prepared,
	const struct dp_worker *dp_worker,
	uint16_t device_id,
	uint32_t snaplen,
	enum pdump_mode queue
) {
	// Stamp every record from the worker clock, which is the same time
	// base the rest of the dataplane uses. Hardware RX timestamps are not
	// portable nanoseconds: mlx5 hands over a raw device counter unless
	// the NIC runs in real-time mode, so they cannot share this field.
	uint64_t timestamp = dp_worker->current_time;
	if (prepared->rate_bucket != NULL &&
	    token_bucket_full(prepared->rate_bucket, timestamp)) {
		*prepared->rate_skipped += count;
		return;
	}
	uint64_t remaining = count;

	// The filter's native code; NULL leaves the filter interpreted.
	pdump_filter_code code = prepared->bpf.jit.func;

	for (struct packet *pkt = first_pkt; pkt != NULL; pkt = pkt->next) {
		--remaining;
		struct rte_mbuf *mbuf = packet_to_mbuf(pkt);

		uint64_t rc = code != NULL ? run_native(code, mbuf)
					   : rte_bpf_exec(&prepared->bpf, mbuf);
		if (rc == 0) {
			continue;
		}
		if (prepared->rate_bucket != NULL &&
		    !token_bucket_take(prepared->rate_bucket, timestamp)) {
			++*prepared->rate_skipped;
			if (token_bucket_full(
				    prepared->rate_bucket, timestamp
			    )) {
				*prepared->rate_skipped += remaining;
				break;
			}
			continue;
		}

		// NOTE: We do not support multi-segment mbuf;
		// therefore, data_len must equal pkt_len.
		uint16_t packet_len = rte_pktmbuf_data_len(mbuf);
		uint16_t capture_len =
			packet_len > snaplen ? (uint16_t)snaplen : packet_len;
		struct pdump_record_hdr hdr = {
			.magic = PDUMP_RECORD_MAGIC,
			.packet_len = packet_len,
			.timestamp = timestamp,
			.worker_idx = (uint32_t)dp_worker->idx,
			// FIXME
			// .pipeline_idx = pkt->pipeline_idx,
			// The receive slot stays in the record format for
			// old readers; new captures carry no receive
			// device, so the slot ships zeroed.
			.rx_device_id = 0,
			.device_id = device_id,
			.queue = (uint8_t)queue,
		};

		pdump_ring_write_msg(
			prepared->ring,
			prepared->ring_data,
			&hdr,
			rte_pktmbuf_mtod(mbuf, uint8_t *),
			capture_len
		);
	}
}

void
pdump_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	struct pdump_module_config *config = container_of(
		module_ectx->abs_cp_module,
		struct pdump_module_config,
		cp_module
	);

	// The worker's ring and the filter were resolved when the context was
	// committed. A context with no resolved ring captures nothing.
	const struct pdump_prepared *prepared =
		module_ectx->abs_module_prepared;
	uint16_t device_id = module_ectx_global_device_id(module_ectx);
	struct ring_worker *ring = prepared->ring;
	if (likely(ring != NULL)) {
		// First, process dropped packets.
		if (config->mode & PDUMP_DROPS &&
		    packet_front->drop.first != NULL) {
			process_queue(
				packet_front->drop.first,
				packet_front_drop_count(packet_front),
				prepared,
				dp_worker,
				device_id,
				config->snaplen,
				PDUMP_DROPS
			);
		}

		// Then process the input packets.
		if (config->mode & PDUMP_INPUT &&
		    packet_front->input.first != NULL) {
			process_queue(
				packet_front->input.first,
				packet_front_input_count(packet_front),
				prepared,
				dp_worker,
				device_id,
				config->snaplen,
				PDUMP_INPUT
			);
		}

		// Publish once per call, after both queues, so a call that
		// commits fewer records than the publish batch still leaves
		// them readable when it returns.
		ring_worker_publish(ring);
	}

	// We should always pass the packets in the input queue
	packet_front_pass(packet_front);
}

struct pdump_module {
	struct module module;
};

// Compile the config's filter to native code stored in the config.
//
// The code embeds the address of a DPDK function, so every dataplane
// compiles its own. The acquire that finds no code in the config compiles
// it; every later one keeps what is there.
static int
pdump_module_commit(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;
	struct pdump_module_config *config =
		container_of(cp_module, struct pdump_module_config, cp_module);

	pdump_filter_code_compile(config);
	return 0;
}

// Free the native code the config holds.
//
// It runs when the last context of the config is released, after no worker
// runs a generation that carries the config.
static void
pdump_module_release(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;
	pdump_filter_code_release(
		container_of(cp_module, struct pdump_module_config, cp_module)
	);
}

// Resolve an execution context's worker entry in the linked ring and the
// config's filter.
//
// An absent link, an unresolved object, a worker past the ring's own
// count or a missing filter give a zeroed result with a NULL ring, so the
// context captures nothing.
static struct pdump_prepared
pdump_resolve_prepared(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct pdump_prepared result = {0};

	struct pdump_module_config *config =
		container_of(cp_module, struct pdump_module_config, cp_module);
	struct ebpf_insn *filter_ins = ADDR_OF(&config->filter_ins);
	if (filter_ins == NULL ||
	    config->ring_link_idx == PDUMP_RING_LINK_NONE) {
		return result;
	}
	struct module_object_link_ectx *link =
		object_link_get_address(module_ectx, config->ring_link_idx);
	if (link == NULL || link->abs_object_ectx == NULL) {
		return result;
	}
	struct cp_object *ring_object = link->abs_object_ectx->abs_cp_object;
	if (ring_object == NULL) {
		return result;
	}
	uint64_t worker_idx = pdump_worker_idx(module_ectx);
	struct ring_worker *ring = ring_object_worker(ring_object, worker_idx);
	if (ring == NULL) {
		return result;
	}
	result.rate_bucket = ADDR_OF(&config->rate_bucket);
	result.rate_skipped = counter_get_address(
		config->rate_skipped_counter_id,
		module_ectx->abs_counter_storage
	);

	// Describe the verified instructions as DPDK describes a converted
	// classic filter, and attach the native code the config holds.
	//
	// The interpreter reads only the instructions and runs on its own
	// fixed stack, so the descriptor leaves out the stack size the
	// verifier derived: only native code needs it, and the compiled code
	// carries its own.
	result.bpf.prm.ins = filter_ins;
	result.bpf.prm.nb_ins = config->filter_ins_count;
	result.bpf.prm.prog_arg.type = RTE_BPF_ARG_PTR_MBUF;
	result.bpf.prm.prog_arg.size = sizeof(struct rte_mbuf);
	result.bpf.jit.func = pdump_filter_code_of(config);
	result.ring_data = ADDR_OF(&ring->local.data);
	result.ring = ring;
	return result;
}

// Link an execution context to its worker's entry in the linked ring and
// to the config's filter.
//
// Runs once per context, before any worker switches to its generation,
// and stores the result with one assignment.
static int
pdump_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct pdump_prepared *prepared = module_ectx->abs_module_prepared;
	if (prepared == NULL) {
		return 0;
	}
	*prepared = pdump_resolve_prepared(module_ectx, cp_module);
	return 0;
}

struct module *
new_module_pdump() {
	struct pdump_module *module =
		(struct pdump_module *)malloc(sizeof(struct pdump_module));

	if (module == NULL) {
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so
	// heap garbage must not survive in the ones this constructor
	// leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(
		module->module.name, sizeof(module->module.name), "%s", "pdump"
	);
	module->module.handler = pdump_handle_packets;
	module->module.commit_handler = pdump_module_commit;
	module->module.release_handler = pdump_module_release;
	module->module.commit_ectx_handler = pdump_module_commit_ectx;
	module->module.prepared_size = sizeof(struct pdump_prepared);

	return &module->module;
}
