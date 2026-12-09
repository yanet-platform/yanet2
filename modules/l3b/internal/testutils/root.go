package testutils

/*
#cgo CFLAGS: -I../../../../
#include "modules/l3b/dataplane/l3b_root.h"

static uint32_t l3b_test_root_transition(void) {
	struct l3b_root root = {0};
	struct l3b_root_guard reader = {0};
	struct l3b_root_guard next_reader = {0};
	if (l3b_root_acquire_once(&root, &reader) != L3B_ROOT_EMPTY ||
	    reader.location != 0) {
		return 1;
	}
	if (l3b_root_publish(&root, 0, 0) ||
	    !l3b_root_publish(&root, 0, 16) ||
	    l3b_root_acquire_once(&root, &reader) != L3B_ROOT_ACQUIRED) {
		return 2;
	}
	if (!l3b_root_publish(&root, 16, 32) ||
	    l3b_root_publish(&root, 16, 48) ||
	    l3b_root_publish(&root, 32, 32)) {
		return 3;
	}
	if (l3b_root_acquire_once(&root, &reader) != L3B_ROOT_GUARD_BUSY ||
	    reader.location != 16 ||
	    l3b_root_acquire_once(&root, &next_reader) != L3B_ROOT_ACQUIRED ||
	    next_reader.location != 32) {
		return 4;
	}
	l3b_root_guard_release(&reader);
	if (reader.location != 0 || next_reader.location != 32) {
		return 5;
	}
	return 0;
}
*/
import "C"

// RootTransitionFailure returns the failed checkpoint of a root switch, or zero.
func RootTransitionFailure() uint32 {
	return uint32(C.l3b_test_root_transition())
}
