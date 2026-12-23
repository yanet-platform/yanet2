#pragma once

#include <stdint.h>

struct pdump_module_config;

// The native code of a filter: it takes the mbuf of a packet and returns
// zero for a packet the filter rejects.
typedef uint64_t (*pdump_filter_code)(void *);

// Compile a config's filter to native code and store the code in the config.
//
// A config that already holds native code keeps it. A failed compilation
// leaves the filter interpreted.
void
pdump_filter_code_compile(struct pdump_module_config *config);

// The native code a config holds, or NULL when its filter is interpreted.
pdump_filter_code
pdump_filter_code_of(const struct pdump_module_config *config);

// Free the native code a config holds.
void
pdump_filter_code_release(struct pdump_module_config *config);
