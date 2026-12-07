#include "l3b_session_table_object.h"

#include "common/strutils.h"
#include "lib/dataplane/object/object.h"

#include <stdlib.h>

struct object *
new_object_l3b_session_table() {
	struct object *object =
		(struct object *)calloc(1, sizeof(struct object));
	if (object == NULL) {
		return NULL;
	}
	strtcpy(object->name,
		L3B_SESSION_TABLE_OBJECT_TYPE,
		sizeof(object->name));
	return object;
}
