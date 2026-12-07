#include "l3b_virtual_service_object.h"

#include "common/strutils.h"
#include "lib/dataplane/object/object.h"

#include <stdlib.h>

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
	return object;
}
