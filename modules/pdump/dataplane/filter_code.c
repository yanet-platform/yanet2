#include "filter_code.h"

#include <pthread.h>
#include <stdbool.h>
#include <stdint.h>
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

// One held filter.
struct pdump_filter_slot {
	// The instance whose commit compiled the filter and, as that instance
	// counts them, the generation it had committed last when it did:
	// every slot compiled by one commit pass shares it.
	struct dp_config *dp_config;
	uint64_t committed_gen_seq;
	// The config the code belongs to; execution contexts name it to find
	// the code.
	const struct pdump_module_config *config;
	// The verified program with its native code; NULL for a free slot.
	struct rte_bpf *program;
};

// Guarded as a whole: the instances of one dataplane commit and derive
// their contexts each from its own thread.
static pthread_mutex_t slot_lock = PTHREAD_MUTEX_INITIALIZER;
static struct pdump_filter_slot slots[PDUMP_FILTER_CODE_MAX];

// Whether the slot's code was compiled from exactly the config's filter.
//
// A config's address names another filter once the control plane recycles
// it, so the address alone is no proof.
static bool
slot_holds_filter(
	const struct pdump_filter_slot *slot,
	const struct pdump_module_config *config
) {
	if (slot->config != config) {
		return false;
	}
	const struct ebpf_insn *ins = ADDR_OF(&config->filter_ins);
	return ins != NULL &&
	       slot->program->prm.nb_ins == config->filter_ins_count &&
	       memcmp(ins,
		      slot->program->prm.ins,
		      (size_t)config->filter_ins_count * sizeof(*ins)) == 0;
}

// Whether the generation the instance's workers run still carries the
// module.
static bool
workers_still_run_config(
	const struct dp_config *dp_config, const struct cp_module *module
) {
	struct cp_config_gen *committed = ADDR_OF(&dp_config->committed_gen);
	if (committed == NULL) {
		return false;
	}
	size_t size = cp_module_registry_size(&committed->module_registry);
	for (size_t idx = 0; idx < size; ++idx) {
		if (cp_module_registry_get(&committed->module_registry, idx) ==
		    module) {
			return true;
		}
	}
	return false;
}

// The slot holding the code compiled for the config's address, or NULL.
static struct pdump_filter_slot *
slot_of(const struct pdump_module_config *config) {
	for (uint64_t idx = 0; idx < PDUMP_FILTER_CODE_MAX; ++idx) {
		if (slots[idx].program != NULL && slots[idx].config == config) {
			return &slots[idx];
		}
	}
	return NULL;
}

// The first free slot, or NULL when everyone is held.
static struct pdump_filter_slot *
free_slot(void) {
	for (uint64_t idx = 0; idx < PDUMP_FILTER_CODE_MAX; ++idx) {
		if (slots[idx].program == NULL) {
			return &slots[idx];
		}
	}
	return NULL;
}

static void
release_slot(struct pdump_filter_slot *slot) {
	rte_bpf_destroy(slot->program);
	slot->program = NULL;
}

// Release the code no worker of the instance can run anymore.
//
// A worker runs only contexts of the generation its instance committed
// last, so the code of a config is unreferenced once that generation and
// the pass being committed both lack the config; a pass keeps its own
// work, as the new configs of one generation are committed one after
// another. Only the slots of the committing instance are examined, and
// only through it: another instance releases its own at its next commit,
// and the instance of a test harness already freed is never read again.
static void
release_unused_slots(const struct dp_config *dp_config) {
	for (uint64_t idx = 0; idx < PDUMP_FILTER_CODE_MAX; ++idx) {
		struct pdump_filter_slot *slot = &slots[idx];
		if (slot->program == NULL || slot->dp_config != dp_config) {
			continue;
		}
		if (slot->committed_gen_seq == dp_config->committed_gen_seq) {
			continue;
		}
		if (workers_still_run_config(
			    dp_config, &slot->config->cp_module
		    )) {
			continue;
		}
		release_slot(slot);
	}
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
	release_unused_slots(dp_config);

	// The address may still name an earlier config: one with the same
	// filter is already compiled, one with another is replaced. No worker
	// runs the earlier one: the control plane recycles a config's memory
	// only after every worker left the generation carrying it.
	struct pdump_filter_slot *slot = slot_of(config);
	if (slot != NULL) {
		if (slot_holds_filter(slot, config)) {
			return;
		}
	} else {
		slot = free_slot();
		if (slot == NULL) {
			LOG(WARN,
			    "pdump config '%s': the native code of %d filters "
			    "is already held, its filter is interpreted until "
			    "the config is committed again",
			    config->cp_module.name,
			    PDUMP_FILTER_CODE_MAX);
			return;
		}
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

	release_slot(slot);
	*slot = (struct pdump_filter_slot){
		.dp_config = dp_config,
		.committed_gen_seq = dp_config->committed_gen_seq,
		.config = config,
		.program = program,
	};
}

void
pdump_filter_code_compile(
	struct dp_config *dp_config, struct pdump_module_config *config
) {
	pthread_mutex_lock(&slot_lock);
	compile_held(dp_config, config);
	pthread_mutex_unlock(&slot_lock);
}

pdump_filter_code
pdump_filter_code_find(const struct pdump_module_config *config) {
	pdump_filter_code code = NULL;
	pthread_mutex_lock(&slot_lock);
	struct pdump_filter_slot *slot = slot_of(config);
	if (slot != NULL && slot_holds_filter(slot, config)) {
		code = slot->program->jit.func;
	}
	pthread_mutex_unlock(&slot_lock);
	return code;
}
