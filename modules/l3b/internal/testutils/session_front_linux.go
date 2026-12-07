package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <stdlib.h>
#include "modules/l3b/dataplane/l3b_session_front_v2.h"

// Test the native copy, independently of target, roster and guard acquisition.
static bool copy_front_row(const uint8_t *addresses, uint64_t key) {
	const uint32_t bytes = l3b_session_front_bytes(L3B_SESSION_FRONT_LOCAL_SLOTS, 1);
	struct l3b_session_front_v2 *front = calloc(1, bytes);
	if (front == NULL) {
		return false;
	}
	front->record.bytes = bytes;
	front->workers = 1;
	front->slots = L3B_SESSION_FRONT_LOCAL_SLOTS;
	struct l3b_session_front_local_tail *tail = (void *)(front->admitted + 1);
	tail->sequence = 2;
	uint64_t *row = tail->rows[0];
	memcpy(row, addresses, 48);
	row[L3B_FRONT_REAL_INCARNATION] = 7;
	row[L3B_FRONT_DEADLINE] = 9;
	row[L3B_FRONT_SESSION_INCARNATION] = 2;
	row[L3B_FRONT_KEY] = key;
	struct l3b_session_front_local_copy copy = {.sequence = UINT64_MAX};
	const bool matched = l3b_session_front_local_read(front, &copy) &&
		copy.sequence == 2 && memcmp(copy.rows, tail->rows, sizeof(copy.rows)) == 0;
	free(front);
	return matched;
}
*/
import "C"

import (
	"runtime"
	"unsafe"
)

// CopyFrontRow checks the native FRONT copy against a private one-row fixture.
func CopyFrontRow(addresses [48]byte, key uint64) bool {
	var pins runtime.Pinner
	pins.Pin(&addresses)
	defer pins.Unpin()
	return bool(C.copy_front_row((*C.uint8_t)(unsafe.Pointer(&addresses[0])), C.uint64_t(key)))
}
