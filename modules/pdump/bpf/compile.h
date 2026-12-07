#pragma once

#include <stddef.h>
#include <stdint.h>

// How severe a log line of a compile is.
enum pdump_bpf_severity {
	PDUMP_BPF_ERROR,
	PDUMP_BPF_WARNING,
	PDUMP_BPF_INFO,
	PDUMP_BPF_DEBUG,
};

// One line DPDK or the compiler logged during a compile.
struct pdump_bpf_log_line {
	enum pdump_bpf_severity severity;
	char *message;
};

// What a compile leaves: the program on success, and either way the lines
// it logged and the reason, every line at notice level or more severe,
// warnings included, joined.
struct pdump_bpf_result {
	// One word per instruction, in DPDK's eBPF encoding.
	uint64_t *ins;
	uint32_t ins_count;
	char *reason;
	struct pdump_bpf_log_line *lines;
	size_t line_count;
	size_t line_capacity;
};

// Compile a pcap filter for Ethernet frames into a verified eBPF program.
//
// It runs libpcap's compiler, DPDK's converter from classic BPF and DPDK's
// verifier. The snapshot length is the capture's. Returns 0, -EINVAL for
// a filter refused at any step, or -ENOMEM. The result is filled either
// way and must be freed.
__attribute__((visibility("default"))) int
pdump_bpf_compile(
	const char *filter, uint32_t snaplen, struct pdump_bpf_result *result
);

// Release what a compile left in the result.
__attribute__((visibility("default"))) void
pdump_bpf_result_free(struct pdump_bpf_result *result);
