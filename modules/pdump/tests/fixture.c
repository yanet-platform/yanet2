#include "fixture.h"

#include <stdlib.h>
#include <string.h>

#include <pcap/pcap.h>
#include <rte_bpf.h>
#include <rte_malloc.h>
#include <rte_mbuf.h>

#include "common/strutils.h"

#include "api/agent.h"
#include "lib/controlplane/agent/agent.h"

#include "common/memory_address.h"

#include "common/container_of.h"
#include "common/memory.h"

#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/logging/log.h"

#include "objects/ring/api/ring_object.h"

#define PDUMP_TEST_MEMORY_LIMIT (4u * 1024u * 1024u)

// Compile a classic filter for Ethernet frames, optimized, as the control
// plane compiles one. Returns 0, or -1 with the failure described for the
// caller.
static int
compile_classic(
	const char *filter,
	uint32_t snaplen,
	struct bpf_program *bf,
	yanet_error **err
) {
	pcap_t *pcap = pcap_open_dead(DLT_EN10MB, (int)snaplen);
	if (pcap == NULL) {
		yanet_error_add(err, "pcap_open_dead failed");
		return -1;
	}
	if (pcap_compile(pcap, bf, filter, 1, PCAP_NETMASK_UNKNOWN) != 0) {
		yanet_error_add(
			err, "pcap_compile failed: %s", pcap_geterr(pcap)
		);
		pcap_close(pcap);
		return -1;
	}
	pcap_close(pcap);
	return 0;
}

// Snaplen a filter is compiled for when no configured capture is at hand.
#define PDUMP_TEST_FILTER_SNAPLEN 262144u

struct ebpf_insn *
pdump_test_compile_filter(
	const char *filter, uint32_t snaplen, uint32_t *count, yanet_error **err
) {
	struct bpf_program bf;
	if (compile_classic(filter, snaplen, &bf, err) != 0) {
		return NULL;
	}

	struct rte_bpf_prm *prm = rte_bpf_convert(&bf);
	pcap_freecode(&bf);
	if (prm == NULL) {
		yanet_error_add(err, "rte_bpf_convert failed");
		return NULL;
	}

	// Verified as the control plane verifies a filter before storing it.
	struct rte_bpf *loaded = rte_bpf_load(prm);
	if (loaded == NULL) {
		rte_free(prm);
		yanet_error_add(err, "rte_bpf_load failed");
		return NULL;
	}
	rte_bpf_destroy(loaded);

	size_t ins_size = (size_t)prm->nb_ins * sizeof(struct ebpf_insn);
	struct ebpf_insn *ins = malloc(ins_size);
	if (ins == NULL) {
		rte_free(prm);
		yanet_error_add(err, "failed to allocate the filter copy");
		return NULL;
	}
	memcpy(ins, prm->ins, ins_size);
	*count = prm->nb_ins;
	rte_free(prm);

	return ins;
}

int
pdump_test_filter_accepts(
	const char *filter, const uint8_t *frame, size_t len
) {
	struct bpf_program bf;
	yanet_error *err = NULL;
	if (compile_classic(filter, PDUMP_TEST_FILTER_SNAPLEN, &bf, &err) !=
	    0) {
		yanet_error_free(err);
		return -1;
	}
	struct pcap_pkthdr hdr = {
		.caplen = (bpf_u_int32)len,
		.len = (bpf_u_int32)len,
	};
	// A classic filter returns the snapshot length for a frame it
	// accepts, and zero for one it rejects.
	int accepted = pcap_offline_filter(&bf, &hdr, frame) != 0;
	pcap_freecode(&bf);
	return accepted;
}

// A byte of the fixture's pattern is its offset in the frame, save that
// an Ethernet header carries the ethertype asked for.
static uint8_t
pattern_byte(size_t idx, bool ipv4) {
	if (idx == 12) {
		return ipv4 ? 0x08 : 0x99;
	}
	if (idx == 13) {
		return ipv4 ? 0x00 : 0x99;
	}
	return (uint8_t)idx;
}

// Start a packet on an mbuf the caller already owns.
static struct packet *
packet_start(struct rte_mbuf *mbuf) {
	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;
	return packet;
}

struct packet *
pdump_test_build_packet(
	struct dataplane_ut *ut, bool ipv4, uint16_t total_len
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(ut);
	if (mbuf == NULL) {
		return NULL;
	}
	struct packet *packet = packet_start(mbuf);

	uint8_t *data = (uint8_t *)rte_pktmbuf_append(mbuf, total_len);
	if (data == NULL) {
		rte_pktmbuf_free(mbuf);
		return NULL;
	}
	for (uint16_t i = 0; i < total_len; ++i) {
		data[i] = pattern_byte(i, ipv4);
	}
	packet->data_len = packet_data_len(packet);
	return packet;
}

struct packet *
pdump_test_build_frame_packet(
	struct dataplane_ut *ut,
	const uint8_t *frame,
	size_t len,
	size_t head_len
) {
	struct rte_mbuf *head = dataplane_ut_alloc_mbuf(ut);
	if (head == NULL) {
		return NULL;
	}
	struct rte_mbuf *tail = NULL;
	if (head_len < len) {
		tail = dataplane_ut_alloc_mbuf(ut);
		if (tail == NULL) {
			rte_pktmbuf_free(head);
			return NULL;
		}
	}
	struct packet *packet = packet_start(head);

	memcpy(rte_pktmbuf_append(head, (uint16_t)head_len), frame, head_len);
	if (tail != NULL) {
		memcpy(rte_pktmbuf_append(tail, (uint16_t)(len - head_len)),
		       frame + head_len,
		       len - head_len);
		rte_pktmbuf_chain(head, tail);
	}
	packet->data_len = packet_data_len(packet);
	return packet;
}

int
pdump_test_gen_init(struct pdump_test_gen *gen, size_t worker_count) {
	memset(gen, 0, sizeof(*gen));
	gen->ectxs = calloc(worker_count, sizeof(gen->ectxs[0]));
	gen->ectx_ptrs = calloc(worker_count, sizeof(gen->ectx_ptrs[0]));
	if (gen->ectxs == NULL || gen->ectx_ptrs == NULL) {
		free(gen->ectxs);
		free(gen->ectx_ptrs);
		gen->ectxs = NULL;
		gen->ectx_ptrs = NULL;
		return TEST_FAILED;
	}

	for (size_t idx = 0; idx < worker_count; ++idx) {
		SET_OFFSET_OF(
			&gen->ectxs[idx].cp_config_gen, &gen->cp_config_gen
		);
		SET_OFFSET_OF(&gen->ectx_ptrs[idx], &gen->ectxs[idx]);
	}
	SET_OFFSET_OF(&gen->cp_config_gen.config_gen_ectxs, gen->ectx_ptrs);
	gen->cp_config_gen.config_gen_ectx_count = worker_count;
	return TEST_SUCCESS;
}

void
pdump_test_gen_destroy(struct pdump_test_gen *gen) {
	free(gen->ectxs);
	free(gen->ectx_ptrs);
}

struct config_gen_ectx *
pdump_test_gen_worker_ectx(struct pdump_test_gen *gen, uint64_t worker_idx) {
	if (worker_idx >= gen->cp_config_gen.config_gen_ectx_count) {
		return NULL;
	}
	return &gen->ectxs[worker_idx];
}

// Build a stand-in of the ring object the control plane publishes, from
// the agent's memory: a zeroed object of the name with one empty ring per
// dataplane worker, each over its own zeroed data area.
//
// The handler reaches only the rings, so the rest of the object's header
// stays zeroed. Returns 0, or -1 when the agent has no memory left,
// leaving what it built for the fixture's destroy.
static int
pdump_test_ring_new(
	struct pdump_test_fixture *fx,
	const char *name,
	uint32_t capacity,
	uint32_t publish_batch
) {
	struct memory_context *ctx = &fx->agent->memory_context;
	struct dp_config *dp_config = ADDR_OF(&fx->agent->dp_config);

	struct ring_object *ring = memory_balloc(ctx, sizeof(*ring));
	if (ring == NULL) {
		return -1;
	}
	memset(ring, 0, sizeof(*ring));
	strtcpy(ring->cp_object.name, name, sizeof(ring->cp_object.name));
	fx->ring_object = &ring->cp_object;

	// The block aligns the array to its size rounded up to a power of
	// two, so every worker's entry starts on a cache line.
	size_t workers_size =
		sizeof(struct ring_worker) * dp_config->worker_count;
	struct ring_worker *workers = memory_balloc(ctx, workers_size);
	if (workers == NULL) {
		return -1;
	}
	memset(workers, 0, workers_size);
	SET_OFFSET_OF(&ring->workers, workers);
	ring->capacity = capacity;
	ring->publish_batch = publish_batch;
	for (uint64_t idx = 0; idx < dp_config->worker_count; ++idx) {
		uint8_t *data = memory_balloc(ctx, capacity);
		if (data == NULL) {
			return -1;
		}
		memset(data, 0, capacity);
		ring_worker_init(&workers[idx], capacity, publish_batch);
		SET_OFFSET_OF(&workers[idx].local.data, data);
		ring->worker_count = (uint16_t)(idx + 1);
	}
	return 0;
}

// Return the stand-in ring's memory to the agent.
static void
pdump_test_ring_free(struct pdump_test_fixture *fx) {
	struct ring_object *ring =
		container_of(fx->ring_object, struct ring_object, cp_object);
	struct memory_context *ctx = &fx->agent->memory_context;
	struct dp_config *dp_config = ADDR_OF(&fx->agent->dp_config);
	struct ring_worker *workers = ADDR_OF(&ring->workers);
	if (workers != NULL) {
		for (uint16_t idx = 0; idx < ring->worker_count; ++idx) {
			memory_bfree(
				ctx,
				ADDR_OF(&workers[idx].local.data),
				ring->capacity
			);
		}
		memory_bfree(
			ctx,
			workers,
			sizeof(struct ring_worker) * dp_config->worker_count
		);
	}
	memory_bfree(ctx, ring, sizeof(*ring));
}

// Free a config no generation carries anymore, as the control plane frees
// one. A config a generation still references is reported and left alone.
static void
config_free(struct pdump_module_config *config) {
	yanet_error *err = NULL;
	if (cp_module_try_destroy(&config->cp_module, &err) != 0) {
		LOG(ERROR,
		    "pdump test config '%s' stays referenced: %s",
		    config->cp_module.name,
		    yanet_error_message(err) ? yanet_error_message(err) : "?");
		yanet_error_free(err);
		return;
	}
	struct agent *owner = ADDR_OF(&config->cp_module.entity.agent);
	cp_module_fini(&config->cp_module);
	memory_bfree(&owner->memory_context, config, sizeof(*config));
	agent_destroy_released(owner);
}

int
pdump_test_fixture_build(
	struct dataplane_ut *ut,
	const struct pdump_test_fixture_params *params,
	struct pdump_test_fixture *fx
) {
	memset(fx, 0, sizeof(*fx));
	fx->module = params->module;
	fx->gen = params->gen;

	yanet_error *err = NULL;

	struct yanet_shm *shm = dataplane_ut_shm(ut);
	TEST_ASSERT_NOT_NULL(shm, "dataplane_ut_shm returned NULL");

	fx->agent = agent_attach(
		shm, 0, params->agent_name, PDUMP_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(
		fx->agent,
		"agent_attach failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	TEST_ASSERT_SUCCESS(
		pdump_test_ring_new(
			fx,
			params->ring_name,
			params->capacity,
			params->publish_batch
		),
		"failed to build the stand-in ring"
	);

	fx->ring = ring_object_worker(fx->ring_object, params->worker_idx);
	TEST_ASSERT_NOT_NULL(
		fx->ring,
		"ring object has no worker %lu",
		(unsigned long)params->worker_idx
	);
	fx->ring_data = ADDR_OF(&fx->ring->local.data);

	// The config lives in the agent's memory, as one the control plane
	// builds does.
	fx->config =
		memory_balloc(&fx->agent->memory_context, sizeof(*fx->config));
	TEST_ASSERT_NOT_NULL(fx->config, "failed to allocate the config");
	memset(fx->config, 0, sizeof(*fx->config));
	int init_rc = cp_module_init(
		&fx->config->cp_module,
		fx->agent,
		"pdump",
		params->agent_name,
		&err
	);
	if (init_rc != 0) {
		memory_bfree(
			&fx->agent->memory_context,
			fx->config,
			sizeof(*fx->config)
		);
		fx->config = NULL;
	}
	TEST_ASSERT_SUCCESS(
		init_rc,
		"failed to initialize the config: %s",
		err ? yanet_error_message(err) : "?"
	);

	fx->config->snaplen = params->snaplen;
	fx->config->mode = PDUMP_INPUT;
	fx->config->ring_link_idx = 0;
	if (params->rate_pps != 0) {
		pdump_rate_init(
			&fx->rate_bucket, params->rate_pps, PDUMP_TEST_TIMESTAMP
		);
		SET_OFFSET_OF(&fx->config->rate_bucket, &fx->rate_bucket);
	}
	SET_OFFSET_OF(&fx->config->filter_ins, params->filter_ins);
	fx->config->filter_ins_count = params->filter_ins_count;
	fx->config->rate_skipped_counter_id = counter_registry_register(
		&fx->config->cp_module.counter_registry,
		"pdump_rate_skipped",
		1,
		&err
	);
	TEST_ASSERT(
		fx->config->rate_skipped_counter_id != COUNTER_INVALID,
		"failed to register skipped counter"
	);
	TEST_ASSERT_SUCCESS(
		counter_registry_link(
			&fx->config->cp_module.counter_registry, NULL, &err
		),
		"failed to lay out counters"
	);

	// Publish the config: the generation's commit compiles its filter to
	// native code, as every dataplane does for a config it delivers.
	struct cp_module *cp_module = &fx->config->cp_module;
	TEST_ASSERT_SUCCESS(
		agent_update_modules(fx->agent, 1, &cp_module, &err),
		"failed to publish the config: %s",
		err ? yanet_error_message(err) : "?"
	);
	fx->published = true;

	fx->module_ectx.abs_counter_storage = counter_storage_spawn(
		&fx->agent->memory_context,
		NULL,
		&fx->config->cp_module.counter_registry
	);
	TEST_ASSERT_NOT_NULL(
		fx->module_ectx.abs_counter_storage,
		"failed to allocate counters"
	);

	fx->ring_object_ectx.abs_cp_object = fx->ring_object;
	fx->link.abs_object_ectx = &fx->ring_object_ectx;
	fx->module_ectx.object_link_count = 1;
	fx->module_ectx.abs_object_links = &fx->link;
	fx->module_ectx.abs_cp_module = &fx->config->cp_module;

	// One placement: the module executes on the test device.
	fx->module_ectx.registry_device_id = PDUMP_TEST_FIXTURE_DEVICE_ID;

	fx->dp_worker.idx = params->worker_idx;
	fx->dp_worker.current_time = PDUMP_TEST_TIMESTAMP;

	fx->prepared = calloc(1, fx->module->prepared_size);
	TEST_ASSERT_NOT_NULL(fx->prepared, "failed to allocate prepared");
	SET_OFFSET_OF(&fx->module_ectx.module_prepared, fx->prepared);
	fx->module_ectx.abs_module_prepared = fx->prepared;

	TEST_ASSERT_EQUAL(
		pdump_test_fixture_commit(fx), 0, "the context commit refused"
	);

	return TEST_SUCCESS;
}

int
pdump_test_fixture_commit(struct pdump_test_fixture *fx) {
	fx->module_ectx.abs_config_gen_ectx =
		pdump_test_gen_worker_ectx(fx->gen, fx->dp_worker.idx);
	return fx->module->commit_ectx_handler(
		&fx->module_ectx, &fx->config->cp_module
	);
}

void
pdump_test_fixture_module_commit(struct pdump_test_fixture *fx) {
	fx->module->commit_handler(
		pdump_test_fixture_dp_config(fx), &fx->config->cp_module
	);
}

struct dp_config *
pdump_test_fixture_dp_config(const struct pdump_test_fixture *fx) {
	return ADDR_OF(&fx->agent->dp_config);
}

void
pdump_test_fixture_retire(struct pdump_test_fixture *fx) {
	if (!fx->published) {
		return;
	}
	fx->published = false;
	yanet_error *err = NULL;
	int rc = agent_delete_module(
		fx->agent, "pdump", fx->config->cp_module.name, &err
	);
	if (rc != 0) {
		LOG(ERROR,
		    "pdump test config '%s' failed to retire: %s",
		    fx->config->cp_module.name,
		    yanet_error_message(err) ? yanet_error_message(err) : "?");
	}
	yanet_error_free(err);
}

// Release the native code the dataplane holds for the fixture's instance.
//
// The retirement of the config just published a generation, a later pass
// than any that compiled what the instance holds, and the commit of a
// config without a filter sweeps the code of every config no generation
// carries: the configs of fixtures still built keep theirs.
static void
release_native_code(const struct pdump_test_fixture *fx) {
	struct pdump_module_config config = {0};
	strtcpy(config.cp_module.type, "pdump", sizeof(config.cp_module.type));
	strtcpy(config.cp_module.name, "release", sizeof(config.cp_module.name)
	);
	fx->module->commit_handler(
		pdump_test_fixture_dp_config(fx), &config.cp_module
	);
}

void
pdump_test_fixture_destroy(struct pdump_test_fixture *fx) {
	free(fx->prepared);
	if (fx->module_ectx.abs_counter_storage != NULL) {
		counter_storage_free(fx->module_ectx.abs_counter_storage);
	}
	if (fx->config != NULL) {
		bool published = fx->published;
		pdump_test_fixture_retire(fx);
		config_free(fx->config);
		if (published) {
			release_native_code(fx);
		}
	}
	if (fx->ring_object != NULL) {
		pdump_test_ring_free(fx);
	}
	agent_destroy(fx->agent);
}

void
pdump_test_free_front(struct packet_front *pf) {
	struct packet_list *lists[] = {&pf->input, &pf->output, &pf->drop};
	for (size_t idx = 0; idx < sizeof(lists) / sizeof(lists[0]); ++idx) {
		struct packet *packet;
		while ((packet = packet_list_pop(lists[idx])) != NULL) {
			rte_pktmbuf_free(packet_to_mbuf(packet));
		}
	}
	packet_front_init(pf);
}
