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

// poison makes the control-plane zone, from the offset on, addressable but
// for the runs the client's sanitizer holds unaddressable: its free blocks
// and the tails of its blocks past their requests. A run past the storage
// panics.
func poison(storage []byte, from uint64, runs []helperproto.Range) {
	zone := storage[from:]
	C.__asan_unpoison_memory_region(unsafe.Pointer(&zone[0]), C.size_t(len(zone)))
	for _, run := range runs {
		region := storage[run.Offset : run.Offset+run.Size]
		C.__asan_poison_memory_region(unsafe.Pointer(unsafe.SliceData(region)), C.size_t(len(region)))
	}
}

// prepareExit collects unreachable Go wrappers before the exit leak check.
//
// Their C pointers would otherwise keep leaked allocations reachable to LSan.
func prepareExit() {
	runtime.GC()
}
