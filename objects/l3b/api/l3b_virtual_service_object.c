#include "l3b_virtual_service_object.h"

#include "common/strutils.h"
#include "lib/controlplane/config/cp_object.h"
#include "lib/dataplane/object/object.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "objects/l3b/api/l3b_policy_slot.h"

extern bool
l3b_dataplane_prepare_policy_slot(uint64_t, const char *, struct l3b_policy_read_slot *)
	__attribute__((weak));

#include <stdlib.h>

static void
l3b_virtual_service_commit_ectx(
	struct object_ectx *object_ectx, struct cp_object *cp_object
) {
	struct l3b_policy_read_slot *slot = object_ectx->abs_object_prepared;
	memset(slot, 0, sizeof(*slot));
	if (l3b_dataplane_prepare_policy_slot == NULL) {
		slot->state = L3B_POLICY_SLOT_ABSENT;
		return;
	}
	l3b_dataplane_prepare_policy_slot(
		object_ectx->worker_idx, cp_object->name, slot
	);
}

struct object *
new_object_l3b_virtual_service() {
	struct object *object =
		(struct object *)calloc(1, sizeof(struct object));
	if (object == NULL) {
		return NULL;
	}
	strtcpy(object->name,
		L3B_VIRTUAL_SERVICE_OBJECT_TYPE,
		sizeof(object->name));
	object->commit_ectx_handler = l3b_virtual_service_commit_ectx;
	object->prepared_size = sizeof(struct l3b_policy_read_slot);
	return object;
}
