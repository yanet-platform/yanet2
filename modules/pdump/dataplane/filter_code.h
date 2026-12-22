#pragma once

#include <stddef.h>
#include <stdint.h>

struct dp_config;
struct pdump_module_config;

// The native code of a filter: it takes the mbuf of a packet and returns
// zero for a packet the filter rejects.
typedef uint64_t (*pdump_filter_code)(void *);

// Compile a config's filter to native code and keep it for the config's
// execution contexts.
//
// The first execution context triggers compilation. A failed compilation
// leaves the filter interpreted.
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

// Drop the native program after the last context stops using it.
void
pdump_filter_code_release(struct dp_config *, const struct pdump_module_config *);

// The number of filters whose native code the process holds.
//
// A test compares the count around a commit and a release: the first raises
// it where the filter compiles, the second lowers it.
size_t
pdump_filter_code_held(void);
