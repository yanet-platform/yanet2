//go:build cgo && linux && (amd64 || arm64) && asan

package main

/*
#include <sanitizer/asan_interface.h>
*/
import "C"

import (
	"runtime"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
)

// unpoison makes the memory addressable to the helper's sanitizer.
func unpoison(memory []byte) {
	C.__asan_unpoison_memory_region(unsafe.Pointer(unsafe.SliceData(memory)), C.size_t(len(memory)))
}

// poison makes the runs of the storage unaddressable: the blocks the
// client's sanitizer holds free and the tails of its blocks past their
// requests.
func poison(storage []byte, runs []helperproto.Range) {
	for _, run := range runs {
		C.__asan_poison_memory_region(unsafe.Pointer(&storage[run.Offset]), C.size_t(run.Size))
	}
}

// prepareExit collects unreachable Go wrappers before the exit leak check.
//
// Their C pointers would otherwise keep leaked allocations reachable to LSan.
func prepareExit() {
	runtime.GC()
}
