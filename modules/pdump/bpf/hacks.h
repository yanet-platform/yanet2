#pragma once

#include <rte_debug.h>
#include <rte_errno.h>
#include <rte_log.h>
#include <rte_malloc.h>
#include <rte_mbuf.h>
#include <stdio.h>

// Hand one log line to the compile running on this thread.
//
// The caller keeps the line; the callee copies what it keeps.
static void
pdump_bpf_log_line(uint32_t level, const char *msg);

// HACK: Fix undefined reference to unused functions and variables

__thread int per_lcore__rte_errno = 0;

// __rte_pktmbuf_read is referenced only by the JIT the verifier's load
// builds. The control plane drops that JIT, so nothing calls this
// stand-in: the dataplane runs generated code with the BPF library's own
// copy of the function.
const void *
__rte_pktmbuf_read( // NOLINT(readability-identifier-naming)
	const struct rte_mbuf *m,
	uint32_t off,
	uint32_t len,
	void *buf
) {
	(void)m, (void)off, (void)len, (void)buf;
	return NULL;
}

void
__rte_panic( // NOLINT(readability-identifier-naming)
	const char *funcname,
	const char *format,
	...
) {
	(void)funcname, (void)format;
	abort();
}

int
rte_log_register_type_and_pick_level(const char *name, uint32_t level_def) {
	(void)name, (void)level_def;
	return 0;
}

// HACK: Provide custom implementations for EAL-guarded external functions

// The converter's result comes from the C heap, and the release below
// returns it there. The alignment DPDK's callers ask for is at most the C
// heap's.
void *
rte_zmalloc(const char *type, size_t size, unsigned align) {
	(void)type, (void)align;
	return calloc(1, size);
}

void
rte_free(void *ptr) {
	free(ptr);
}

int
rte_log(uint32_t level, uint32_t logtype, const char *format, ...) {
	(void)logtype;

	va_list ap;
	int ret;
	char *msg = NULL;

	va_start(ap, format);
	ret = vasprintf(&msg, format, ap);
	va_end(ap);
	if (ret > 0) {
		pdump_bpf_log_line(level, msg);
	}
	free(msg);
	return ret;
}
