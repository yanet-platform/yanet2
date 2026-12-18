#pragma once

/*
 * Shared capture fixture for handler tests and benchmarks.
 *
 * Builds a capture config and publishes it in a generation, as the control
 * plane does, then hand-links its execution context to it and to a stand-in
 * ring object, without a pipeline.
 */

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "common/test_assert.h"

#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/pipeline/econtext.h"

#include "lib/errors/errors.h"

#include "modules/pdump/dataplane/config.h"

struct agent;
struct cp_object;
struct dataplane_ut;
struct module;
struct packet;
struct ring_worker;

// Worker clock a built fixture stamps into every captured record.
#define PDUMP_TEST_TIMESTAMP 123456789ULL

// Compile a classic filter into verified eBPF instructions.
//
// Returns the instructions as a configured filter stores them, together
// with their number, the way the control plane compiles a filter. Returns
// NULL and describes the failure in the error given for it; the caller
// frees a non-NULL result with free().
struct ebpf_insn *
pdump_test_compile_filter(
	const char *filter, uint32_t snaplen, uint32_t *count, yanet_error **err
);

// Whether a classic filter accepts a frame, by libpcap's own filter.
//
// The reference the dataplane's filter must agree with for every way of
// segmenting the frame. Returns 1 or 0, or -1 when the filter does not
// compile.
int
pdump_test_filter_accepts(const char *filter, const uint8_t *frame, size_t len);

// Free every packet left on a front's input, output and drop lists.
void
pdump_test_free_front(struct packet_front *pf);

// Build one Ethernet frame mbuf with an incrementing byte pattern.
//
// A captured prefix can be checked against the source bytes, and the "ip"
// filter sees exactly the ethertype asked for. Returns NULL on mbuf
// exhaustion.
struct packet *
pdump_test_build_packet(struct dataplane_ut *ut, bool ipv4, uint16_t total_len);

// Build one frame of the given bytes as a packet.
//
// A head shorter than the frame puts the rest on a second mbuf segment,
// so a filter load across the split reads across segments; a head at
// least as long as the frame leaves the frame on one. Returns NULL on mbuf
// exhaustion.
struct packet *
pdump_test_build_frame_packet(
	struct dataplane_ut *ut,
	const uint8_t *frame,
	size_t len,
	size_t head_len
);

// Stand-in configuration generation with one execution context per worker,
// so the module's context commit handler finds its worker the way it does
// in a published generation.
struct pdump_test_gen {
	struct cp_config_gen cp_config_gen;
	struct config_gen_ectx *ectxs;
	struct config_gen_ectx **ectx_ptrs;
};

// Allocate gen's per-worker execution contexts.
//
// Returns TEST_SUCCESS, or TEST_FAILED on allocation failure. The caller
// still owns gen's storage and must call pdump_test_gen_destroy exactly
// once either way.
int
pdump_test_gen_init(struct pdump_test_gen *gen, size_t worker_count);

void
pdump_test_gen_destroy(struct pdump_test_gen *gen);

// Execution context for the given worker, or NULL past worker_count.
struct config_gen_ectx *
pdump_test_gen_worker_ectx(struct pdump_test_gen *gen, uint64_t worker_idx);

// Registry device the fixture's single placement executes on.
#define PDUMP_TEST_FIXTURE_DEVICE_ID 9

// One pdump capture harness: a fresh agent, a stand-in ring object, a
// config published through a generation, and a hand-linked module context
// resolving to the two.
//
// The generation is real, so the filter's native code comes and goes the
// way it does in the dataplane. The execution context stands in for what a
// pipeline's build wires up for a published generation, since no pipeline
// places the module.
struct pdump_test_fixture {
	struct agent *agent;
	struct cp_object *ring_object;
	struct ring_worker *ring;
	uint8_t *ring_data;
	// The published capture, in the agent's memory.
	struct pdump_module_config *config;
	struct token_bucket rate_bucket;
	struct module_ectx module_ectx;
	void *prepared;
	struct module_object_link_ectx link;
	struct object_ectx ring_object_ectx;
	struct dp_worker dp_worker;

	struct module *module;
	struct pdump_test_gen *gen;
	// Whether the published generation carries the config.
	bool published;
};

struct pdump_test_fixture_params {
	const char *agent_name;
	const char *ring_name;
	uint32_t capacity;
	uint32_t publish_batch;
	uint32_t snaplen;
	uint64_t rate_pps;
	uint64_t worker_idx;

	// Borrowed: the fixture resolves against these but does not own or
	// free them.
	struct module *module;
	struct ebpf_insn *filter_ins;
	uint32_t filter_ins_count;
	struct pdump_test_gen *gen;
};

// Build a fixture: publish its config, then commit its context once.
//
// It attaches the agent, builds the stand-in ring, publishes the config
// with its filter and wires the config to the ring. Returns TEST_SUCCESS or
// TEST_FAILED; either way the caller must call
// pdump_test_fixture_destroy exactly once.
int
pdump_test_fixture_build(
	struct dataplane_ut *ut,
	const struct pdump_test_fixture_params *params,
	struct pdump_test_fixture *fx
);

// Run the module's context commit handler for the fixture's worker again,
// returning its status.
//
// A test that changes the config's link calls this, as a new generation
// would. The handler links the filter's native code when the config still
// has some, and leaves the filter interpreted otherwise.
int
pdump_test_fixture_commit(struct pdump_test_fixture *fx);

// Run the module's commit handler for the fixture's config again, as a
// generation does when the config moves to another registry slot.
void
pdump_test_fixture_module_commit(struct pdump_test_fixture *fx);

// The dataplane instance the fixture's config was published to.
struct dp_config *
pdump_test_fixture_dp_config(const struct pdump_test_fixture *fx);

// Publish a generation without the fixture's config, as removing the
// capture does.
//
// The config's memory and its context stay. The native code of its filter
// stays too, until a later commit of another pdump config of this dataplane
// finds the config in no generation: the context must not run before
// pdump_test_fixture_commit linked the filter again. Idempotent.
void
pdump_test_fixture_retire(struct pdump_test_fixture *fx);

// Release everything pdump_test_fixture_build allocated. NULL-field-safe:
// a fixture that failed partway through build may be destroyed too.
//
// A config its generation carries until here is retired first, and the
// native code of the dataplane instance is released right after: the code
// is held per process, and a test must leave none to the tests after it.
void
pdump_test_fixture_destroy(struct pdump_test_fixture *fx);
