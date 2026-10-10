#include "oom_shim.h"
#include "rename.h"

#undef classify_decode
#define classify_decode l3b_probe_classify_decode_impl
#include "lib/classify/compiler/helper.c"
#undef classify_decode

_Thread_local struct l3b_probe_state *l3b_probe_active;

// Witnesses come from the real decoder result, not an allocation ordinal.
int
l3b_probe_classify_decode(
	struct memory_context *memory_context,
	const char *name,
	const struct classifier *cls,
	const struct classifier_rule *const *rules,
	uint32_t rule_count,
	struct vline *rule_map
) {
	struct l3b_probe_state *state = l3b_probe_active;
	int is_ip6 = strcmp(name, "ip6:rules") == 0;
	if (state != NULL && is_ip6) {
		state->ip6_decode_entered = 1;
		state->in_ip6_decode = 1;
	}
	int rc = l3b_probe_classify_decode_impl(
		memory_context, name, cls, rules, rule_count, rule_map
	);
	if (state != NULL) {
		state->in_ip6_decode = 0;
		if (rc == 0 && strcmp(name, "ip4:rules") == 0) {
			state->ip4_decode_succeeded = 1;
		}
	}
	return rc;
}
