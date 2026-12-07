package testutils

/*
#cgo CFLAGS: -I../../../../
#include "modules/l3b/dataplane/l3b_flow_key.h"
*/
import "C"

import "unsafe"

// FlowKeyBytes exposes the exact shared key bytes written over poisoned storage.
func FlowKeyBytes(family, transport uint8, client, vip [16]byte, ports *[4]byte) ([40]byte, bool) {
	var key C.struct_l3b_flow_key
	C.memset(unsafe.Pointer(&key), 0xff, C.sizeof_struct_l3b_flow_key)
	var portBytes *C.uint8_t
	if ports != nil {
		portBytes = (*C.uint8_t)(unsafe.Pointer(ports))
	}
	ok := C.l3b_flow_key_set(
		&key,
		C.uint8_t(family), C.uint8_t(transport),
		(*C.uint8_t)(unsafe.Pointer(&client)), (*C.uint8_t)(unsafe.Pointer(&vip)),
		portBytes,
	)
	return *(*[40]byte)(unsafe.Pointer(&key)), bool(ok)
}
