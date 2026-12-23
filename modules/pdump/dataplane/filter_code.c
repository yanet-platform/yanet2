#include "filter_code.h"

#include <stdint.h>

#include <bpf_impl.h>
#include <rte_bpf.h>
#include <rte_errno.h>

#include "common/memory_address.h"

#include "lib/logging/log.h"

#include "config.h"

#ifdef RTE_ARCH_X86_64
// Compile the config's filter to native code, or return NULL with the
// reason logged.
static struct rte_bpf *
load_program(const struct pdump_module_config *config) {
	const struct ebpf_insn *ins = ADDR_OF(&config->filter_ins);
	struct rte_bpf_prm prm = {
		.ins = ins,
		.nb_ins = config->filter_ins_count,
		.prog_arg =
			{
				.type = RTE_BPF_ARG_PTR_MBUF,
				.size = sizeof(struct rte_mbuf),
			},
	};
	// The load verifies the instructions again, derives the stack the
	// native code runs on and copies the instructions into the program.
	struct rte_bpf *program = rte_bpf_load(&prm);
	if (program == NULL) {
		LOG(ERROR,
		    "pdump config '%s': its filter did not load and is "
		    "interpreted (errno %d)",
		    config->cp_module.name,
		    rte_errno);
		return NULL;
	}

	if (program->jit.func == NULL) {
		// The code generator declined the verified program.
		rte_bpf_destroy(program);
		LOG(WARN,
		    "pdump config '%s': its filter got no native code and is "
		    "interpreted",
		    config->cp_module.name);
		return NULL;
	}
	return program;
}
#else
// Nothing is compiled on a processor whose code generator is not used.
static struct rte_bpf *
load_program(const struct pdump_module_config *config) {
	(void)config;
	return NULL;
}
#endif

void
pdump_filter_code_compile(struct pdump_module_config *config) {
	// A config that holds native code keeps it: every acquire after the
	// one that compiled the filter finds it in place.
	if (config->abs_filter_program != NULL) {
		return;
	}

	// A config without a filter has nothing to compile; its contexts
	// capture nothing.
	const struct ebpf_insn *ins = ADDR_OF(&config->filter_ins);
	if (ins == NULL || config->filter_ins_count == 0) {
		return;
	}

	config->abs_filter_program = load_program(config);
}

pdump_filter_code
pdump_filter_code_of(const struct pdump_module_config *config) {
	return config->abs_filter_program != NULL
		       ? config->abs_filter_program->jit.func
		       : NULL;
}

void
pdump_filter_code_release(struct pdump_module_config *config) {
	rte_bpf_destroy(config->abs_filter_program);
	config->abs_filter_program = NULL;
}
