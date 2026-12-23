#pragma once

#include <stdint.h>

#include "lib/controlplane/config/cp_module.h"

#include "limit.h"
#include "mode.h"

struct ebpf_insn;
struct rte_bpf;

// Sentinel for "no ring linked". A link index past the configured links
// resolves to nothing, so a config with no link at this slot resolves to
// no ring and the handler captures nothing.
#define PDUMP_RING_LINK_NONE UINT64_MAX

struct pdump_module_config {
	struct cp_module cp_module;

	// The compiled filter: eBPF instructions in DPDK's encoding.
	//
	// The control plane stores them and leaves their native code to the
	// dataplane. NULL with a zero count while no filter is set.
	struct ebpf_insn *filter_ins;
	uint32_t filter_ins_count;
	enum pdump_mode mode;
	uint32_t snaplen;
	// Shared capture budget; NULL while the rate is unlimited.
	struct token_bucket *rate_bucket;
	// Counts refused matches and packets skipped without filter evaluation.
	uint64_t rate_skipped_counter_id;

	// Object link index of the ring this config captures into.
	//
	// The control plane declares the link by ring name; the dataplane
	// resolves it into a per-worker ring context whenever it builds the
	// execution contexts. PDUMP_RING_LINK_NONE marks an absent link.
	uint64_t ring_link_idx;

	// The filter's native code: process-local, the dataplane's alone.
	//
	// The control plane builds a config with the field zeroed. The
	// dataplane compiles the filter into it when a generation first
	// acquires the config and frees it when the last one releases it. The
	// code is compiled from the instructions as they are at that first
	// acquire, so they stay as they are until the release. NULL while the
	// filter runs interpreted.
	struct rte_bpf *abs_filter_program;
};
