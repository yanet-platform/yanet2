package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_writer.h"
*/
import "C"

import "errors"

// ErrWriterArenaSize reports an impossible writer-arena size.
var ErrWriterArenaSize = errors.New("l3b testutils: writer arena size")

// WriterArenaBytes returns the exact block-12 size for the given capacities.
func WriterArenaBytes(permitCapacity, mutationSlots uint64) (uint64, error) {
	capacity := C.struct_l3b_block12_capacity{
		permit_capacity: C.uint64_t(permitCapacity),
		mutation_slots:  C.uint64_t(mutationSlots),
	}
	bytes := uint64(C.l3b_writer_arena_bytes(&capacity))
	if bytes == 0 {
		return 0, ErrWriterArenaSize
	}

	return bytes, nil
}
