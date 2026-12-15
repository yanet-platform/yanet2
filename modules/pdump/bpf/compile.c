#include "compile.h"

#include <errno.h>
#include <stdlib.h>
#include <string.h>

#include <pcap/pcap.h>
#include <rte_bpf.h>

#include "hacks.h"

_Static_assert(
	sizeof(struct ebpf_insn) == sizeof(uint64_t),
	"a program is handed over as one word per instruction"
);

// The result of the compile running on this thread, NULL between
// compiles.
static __thread struct pdump_bpf_result *pdump_bpf_current;

#define pdump_bpf_log(level, ...) rte_log(level, 0, __VA_ARGS__)

static enum pdump_bpf_severity
pdump_bpf_severity_of(uint32_t level) {
	if (level <= RTE_LOG_ERR) {
		return PDUMP_BPF_ERROR;
	}
	if (level == RTE_LOG_WARNING) {
		return PDUMP_BPF_WARNING;
	}
	if (level <= RTE_LOG_INFO) {
		return PDUMP_BPF_INFO;
	}
	return PDUMP_BPF_DEBUG;
}

// Append a message to the reason, which keeps it when no memory is left
// for the longer one.
static void
pdump_bpf_add_reason(struct pdump_bpf_result *result, const char *message) {
	size_t used = result->reason == NULL ? 0 : strlen(result->reason);
	size_t length = strlen(message) + 1;
	char *reason = realloc(result->reason, used + length);
	if (reason == NULL) {
		return;
	}
	memcpy(reason + used, message, length);
	result->reason = reason;
}

static void
pdump_bpf_log_line(uint32_t level, const char *msg) {
	struct pdump_bpf_result *result = pdump_bpf_current;
	if (result == NULL) {
		return;
	}
	// The reason joins every line at notice level or more severe, warnings
	// included: the converter's, the verifier's and the compiler's own.
	if (level <= RTE_LOG_NOTICE) {
		pdump_bpf_add_reason(result, msg);
	}
	if (result->line_count == result->line_capacity) {
		size_t capacity = result->line_capacity == 0
					  ? 8
					  : 2 * result->line_capacity;
		struct pdump_bpf_log_line *lines =
			realloc(result->lines, capacity * sizeof(*lines));
		if (lines == NULL) {
			return;
		}
		result->lines = lines;
		result->line_capacity = capacity;
	}
	char *message = strdup(msg);
	if (message == NULL) {
		return;
	}
	result->lines[result->line_count++] = (struct pdump_bpf_log_line){
		.severity = pdump_bpf_severity_of(level),
		.message = message,
	};
}

// The return code of a failed converter or verifier step, from the error
// it left.
static int
pdump_bpf_failure(void) {
	return rte_errno == ENOMEM ? -ENOMEM : -EINVAL;
}

// Load the converted program to run DPDK's verifier on it, jump targets
// included: the check that keeps a bad program out of a configuration. The
// dataplane verifies the program again when it loads it.
//
// The loaded copy is dropped: it holds the instructions unchanged, so the
// converter's array is the verified program.
static int
pdump_bpf_verify(const struct rte_bpf_prm *prm) {
	if (prm->nb_xsym != 0) {
		pdump_bpf_log(
			RTE_LOG_ERR, "eBPF external symbols are not supported"
		);
		return -EINVAL;
	}
	struct rte_bpf *loaded = rte_bpf_load(prm);
	if (loaded == NULL) {
		int rc = pdump_bpf_failure();
		pdump_bpf_log(RTE_LOG_ERR, "failed to load bpf");
		return rc;
	}
	rte_bpf_destroy(loaded);
	return 0;
}

static int
pdump_bpf_run(
	const char *filter, uint32_t snaplen, struct pdump_bpf_result *result
) {
	pcap_t *pcap = pcap_open_dead(DLT_EN10MB, (int)snaplen);
	if (pcap == NULL) {
		pdump_bpf_log(RTE_LOG_ERR, "failed to initialize pcap handler");
		return -ENOMEM;
	}
	struct bpf_program bf;
	if (pcap_compile(pcap, &bf, filter, 1, PCAP_NETMASK_UNKNOWN) != 0) {
		pdump_bpf_log(
			RTE_LOG_ERR,
			"failed to compile pcap filter: %s",
			pcap_geterr(pcap)
		);
		pcap_close(pcap);
		return -EINVAL;
	}
	struct rte_bpf_prm *prm = rte_bpf_convert(&bf);
	pcap_freecode(&bf);
	pcap_close(pcap);
	if (prm == NULL) {
		int rc = pdump_bpf_failure();
		pdump_bpf_log(
			RTE_LOG_ERR, "failed to convert pcap BPF to dpdk eBPF"
		);
		return rc;
	}
	pdump_bpf_log(
		RTE_LOG_INFO,
		"filter '%s' compiles to %u instructions, with %u xsym",
		filter,
		prm->nb_ins,
		prm->nb_xsym
	);

	// The converter allocates its result through the stand-in of the EAL
	// heap, which takes it from the C heap, so its stand-in release returns
	// it there.
	int rc = pdump_bpf_verify(prm);
	if (rc == 0) {
		size_t size = (size_t)prm->nb_ins * sizeof(*prm->ins);
		result->ins = malloc(size);
		if (result->ins == NULL) {
			rc = -ENOMEM;
		} else {
			memcpy(result->ins, prm->ins, size);
			result->ins_count = prm->nb_ins;
		}
	}
	rte_free(prm);
	return rc;
}

int
pdump_bpf_compile(
	const char *filter, uint32_t snaplen, struct pdump_bpf_result *result
) {
	memset(result, 0, sizeof(*result));
	pdump_bpf_current = result;
	int rc = pdump_bpf_run(filter, snaplen, result);
	pdump_bpf_current = NULL;
	return rc;
}

void
pdump_bpf_result_free(struct pdump_bpf_result *result) {
	for (size_t idx = 0; idx < result->line_count; ++idx) {
		free(result->lines[idx].message);
	}
	free(result->lines);
	free(result->reason);
	free(result->ins);
	memset(result, 0, sizeof(*result));
}
