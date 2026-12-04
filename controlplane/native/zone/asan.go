//go:build linux && (amd64 || arm64) && asan

package zone

// #include <sanitizer/asan_interface.h>
import "C"

import "unsafe"

// unpoisonMapping clears allocator marks before an address range is reused.
//
// Direct system-call unmapping bypasses AddressSanitizer's libc interceptor.
func unpoisonMapping(memory []byte) {
	if len(memory) == 0 {
		return
	}
	C.__asan_unpoison_memory_region(unsafe.Pointer(&memory[0]), C.size_t(len(memory)))
}
