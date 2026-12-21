#pragma once

struct config_gen_ectx;
struct cp_config_gen_verdict;

// Prepares a worker's execution context of a generation: derives the
// absolute addresses it runs the packet hot path on and fills its private
// per-context buffers.
//
// Resolves every stage's counter pointers and hop addresses and each
// object's and module's controlplane counterpart. A buffer is filled by
// the execution-context commit handler its object or module type
// registers, when there is one. Must run in the dataplane process, before
// the context is first released to a worker. Returns 0, or the negative
// errno of the first handler that refuses, whose object or module the
// verdict names then. On failure the caller must release the partially
// acquired context before discarding it or retrying.
int
config_gen_ectx_prepare(
	struct config_gen_ectx *config_gen_ectx,
	struct cp_config_gen_verdict *verdict
);

struct dp_config;

// Release acquired contexts in reverse order, including a partial worker.
void
config_gen_ectx_release(struct dp_config *, struct config_gen_ectx *);
