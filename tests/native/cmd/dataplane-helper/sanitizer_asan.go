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

// unpoisonList makes the packets of the list from the first one
// addressable: the client built them in blocks this process may have freed.
//
// Each buffer stays addressable up to the mbuf alignment, the padding its
// block has, as the parser reads a header split across segments past the
// first.
func (m *helper) unpoisonList(first uint64) {
	for address := first; address != 0; {
		packet := (*helperproto.Packet)(m.pointer(address))
		unpoison(unsafe.Slice((*byte)(unsafe.Pointer(packet)), unsafe.Sizeof(*packet)))
		for segment := uint64(packet.Mbuf); segment != 0; {
			mbuf := (*helperproto.RteMbuf)(m.pointer(segment))
			unpoison(unsafe.Slice((*byte)(unsafe.Pointer(mbuf)), unsafe.Sizeof(*mbuf)))
			unpoison(unsafe.Slice((*byte)(m.pointer(uint64(mbuf.BufAddr))), (uint32(mbuf.BufLen)+helperproto.MbufAlign-1)&^(helperproto.MbufAlign-1)))
			segment = uint64(mbuf.Next)
		}
		address = uint64(packet.Next)
	}
}

// prepareExit collects unreachable Go wrappers before the exit leak check.
//
// Their C pointers would otherwise keep leaked allocations reachable to LSan.
func prepareExit() {
	runtime.GC()
}
