package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "objects/l3b/api/l3b_writer.h"
*/
import "C"

import "errors"

// ErrWriterArenaSize reports an impossible writer-arena size.
var ErrWriterArenaSize = errors.New("l3b testutils: writer arena size")

// WriterArenaBytes returns the exact block-12 size for the given capacities.
func WriterArenaBytes(permitCapacity, mutationSlots uint64) (uint64, error) {
	bytes := uint64(C.l3b_writer_arena_bytes(
		C.uint64_t(permitCapacity),
		C.uint64_t(mutationSlots),
	))
	if bytes == 0 {
		return 0, ErrWriterArenaSize
	}

	return bytes, nil
}
