#include "filter_code.h"

#include <pthread.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include <bpf_impl.h>
#include <rte_bpf.h>
#include <rte_errno.h>

#include "common/memory_address.h"

#include "lib/controlplane/config/cp_module.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/logging/log.h"

#include "config.h"

// One compiled filter.
struct pdump_compiled_filter {
	// The instance that committed the filter: a release from another one
	// leaves it alone.
	struct dp_config *dp_config;
	// The config the code belongs to; execution contexts name it to find
	// the code.
	const struct pdump_module_config *config;
	// The verified program with its native code.
	struct rte_bpf *program;
	// The next filter of the process.
	struct pdump_compiled_filter *next;
};

// Guarded as a whole: the instances of one dataplane commit and derive
// their contexts each from their own thread.
static pthread_mutex_t store_lock = PTHREAD_MUTEX_INITIALIZER;

// The compiled filters of the process, one per config that holds native
// code.
static struct pdump_compiled_filter *compiled_filters;

// Whether the code was compiled from exactly the config's filter.
//
// A config's address names another filter once the control plane recycles
// it, so the address alone is no proof.
static bool
compiled_from(
	const struct pdump_compiled_filter *held,
	const struct pdump_module_config *config
) {
	if (held->config != config) {
		return false;
	}
	const struct ebpf_insn *ins = ADDR_OF(&config->filter_ins);
	return ins != NULL &&
	       held->program->prm.nb_ins == config->filter_ins_count &&
	       memcmp(ins,
		      held->program->prm.ins,
		      (size_t)config->filter_ins_count * sizeof(*ins)) == 0;
}

// The place in the store of the filter compiled for the config's address,
// or NULL.
static struct pdump_compiled_filter **
link_of(const struct pdump_module_config *config) {
	for (struct pdump_compiled_filter **link = &compiled_filters;
	     *link != NULL;
	     link = &(*link)->next) {
		if ((*link)->config == config) {
			return link;
		}
	}
	return NULL;
}

// Free the filter at the link, which then names the one after it.
static void
release_at(struct pdump_compiled_filter **link) {
	struct pdump_compiled_filter *held = *link;

	rte_bpf_destroy(held->program);
	*link = held->next;
	free(held);
}

void
pdump_filter_code_release(
	struct dp_config *dp, const struct pdump_module_config *config
) {
	pthread_mutex_lock(&store_lock);
	struct pdump_compiled_filter **link = link_of(config);
	if (link != NULL && (*link)->dp_config == dp) {
		release_at(link);
	}
	pthread_mutex_unlock(&store_lock);
}

size_t
pdump_filter_code_held(void) {
	pthread_mutex_lock(&store_lock);
	size_t held = 0;
	for (const struct pdump_compiled_filter *filter = compiled_filters;
	     filter != NULL;
	     filter = filter->next) {
		++held;
	}
	pthread_mutex_unlock(&store_lock);
	return held;
}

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

static void
compile_held(struct dp_config *dp_config, struct pdump_module_config *config) {
	// The address may still name an earlier config: one with the same
	// filter is already compiled, one with another is replaced. No worker
	// runs the earlier one: the control plane recycles a config's memory
	// only after every worker left the generation carrying it.
	struct pdump_compiled_filter **link = link_of(config);
	if (link != NULL && compiled_from(*link, config)) {
		return;
	}

	// A config without a filter has nothing to compile; its contexts
	// capture nothing.
	const struct ebpf_insn *ins = ADDR_OF(&config->filter_ins);
	if (ins == NULL || config->filter_ins_count == 0) {
		return;
	}

	struct rte_bpf *program = load_program(config);
	if (program == NULL) {
		return;
	}

	struct pdump_compiled_filter *held = malloc(sizeof(*held));
	if (held == NULL) {
		rte_bpf_destroy(program);
		LOG(WARN,
		    "pdump config '%s': its filter got no room for its native "
		    "code and is interpreted",
		    config->cp_module.name);
		return;
	}

	// The earlier code goes only once the new one is mapped.
	//
	// The new code never lands where the old one was: a pointer left to the
	// old code faults instead of running the new filter.
	if (link != NULL) {
		release_at(link);
	}

	*held = (struct pdump_compiled_filter){
		.dp_config = dp_config,
		.config = config,
		.program = program,
		.next = compiled_filters,
	};
	compiled_filters = held;
}

void
pdump_filter_code_compile(
	struct dp_config *dp_config, struct pdump_module_config *config
) {
	pthread_mutex_lock(&store_lock);
	compile_held(dp_config, config);
	pthread_mutex_unlock(&store_lock);
}

pdump_filter_code
pdump_filter_code_find(const struct pdump_module_config *config) {
	pdump_filter_code code = NULL;
	pthread_mutex_lock(&store_lock);
	struct pdump_compiled_filter **link = link_of(config);
	if (link != NULL && compiled_from(*link, config)) {
		code = (*link)->program->jit.func;
	}
	pthread_mutex_unlock(&store_lock);
	return code;
}
