package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_bootstrap_layout.h"
*/
import "C"

import (
	"crypto/sha256"
	"encoding/binary"
	"unsafe"
)

// BootstrapLayoutDigest binds attach to the compiled header and authority records.
//
// This does not cover catalogue payloads or deployment geometry.
// Each process computes it locally, without reading the backing descriptor.
func BootstrapLayoutDigest() [sha256.Size]byte {
	layout := C.l3b_bootstrap_layout()
	words := unsafe.Slice(layout.words, int(layout.count))
	input := make([]byte, 0, len(words)*8)
	for _, word := range words {
		input = binary.BigEndian.AppendUint64(input, uint64(word))
	}
	return sha256.Sum256(input)
}
