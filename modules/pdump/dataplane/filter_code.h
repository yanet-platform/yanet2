#pragma once

#include <stdint.h>

struct dp_config;
struct pdump_module_config;

// Filters whose native code one dataplane holds at once.
//
// A commit releases the code of the configs no generation carries anymore,
// so a dataplane holds little beyond the filters of its live captures. The
// filters committed past this many stay interpreted until a commit commits
// their configs again.
#define PDUMP_FILTER_CODE_MAX 64

// The native code of a filter: it takes the mbuf of a packet and returns
// zero for a packet the filter rejects.
typedef uint64_t (*pdump_filter_code)(void *);

// Compile a config's filter to native code and keep it for the config's
// execution contexts.
//
// A generation's commit calls it once per config new at its place, never
// for one it takes over there. The code embeds the address of a DPDK
// function, so every dataplane compiles its own; it lives until a later
// commit of the same instance finds the config in neither the generation
// that instance's workers run nor the one being committed. A filter that
// has no instructions, that the code generator cannot run correctly or
// that fails to load is interpreted. Only the x86-64 code generator is
// used: a filter elsewhere is always interpreted.
void
pdump_filter_code_compile(
	struct dp_config *dp_config, struct pdump_module_config *config
);

// The native code compiled for the config, or NULL when its filter is
// interpreted.
//
// A context commit asks for it while the context is derived. The code is
// the config's own: code compiled for the same address from another filter
// is not returned.
pdump_filter_code
pdump_filter_code_find(const struct pdump_module_config *config);
