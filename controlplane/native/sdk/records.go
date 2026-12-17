//go:build linux && (amd64 || arm64)

package sdk

import (
	"fmt"
	"math/bits"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// BuildPerWorker builds a fresh field in its final location with one whole
// record of R for each of the instance's workers, the Rust PerWorker<R> of a
// component's record. It installs the zeroed slots, then calls build for each
// worker in turn with that worker's record in place. build gives the
// record's descriptors storage of the worker's own, as BuildChunks and
// BuildZeroedSlice do, and the worker index lets it draw keys apart.
//
// The all-zero record must be a valid empty one. A zero-sized record has no
// slot block, and its slots are at the field's own address.
//
// BuildPerWorker never frees. A failure leaves the slots and whatever the
// records took in place, and the owner releases them with FreePerWorker, as
// the generated ReleaseResources does. Exhaustion returns
// shmalloc.ErrNoMemory. Only an error of a worker's build is wrapped with
// the worker it failed for.
func BuildPerWorker[R any](ctx *layout.MemoryContext, field *shm.PerWorker[R], workers uint64, build func(worker uint64, record *R) error) error {
	if err := BuildZeroedSlots(ctx, field, workers); err != nil {
		return err
	}
	for worker := range workers {
		if err := build(worker, field.Slot(worker)); err != nil {
			return fmt.Errorf("worker %d: %w", worker, err)
		}
	}
	return nil
}

// ChargePerWorker returns the bytes BuildPerWorker takes from the allocator's
// free lists for workers records, each of whose builds charges record bytes:
// the slot block and every worker's record. It refuses the slot blocks
// BuildZeroedSlots refuses and a sum that overflows.
func ChargePerWorker[R any](workers, record uint64) (uint64, error) {
	slots, err := slotBytes[R](workers)
	if err != nil {
		return 0, err
	}
	high, records := bits.Mul64(workers, record)
	total, carry := bits.Add64(uint64(shmalloc.Charge(uintptr(slots))), records, 0)
	if high != 0 || carry != 0 {
		return 0, fmt.Errorf("%w: %d workers' records of %d bytes each overflow a charge", ErrInvalidArgument, workers, record)
	}
	return total, nil
}

// FreePerWorker releases what each worker's record owns through release,
// the last worker first, then the slots, and resets the field. It handles an
// empty field, a partial build, whose records not yet built are zero, and a
// complete one, and release must handle such records too, as FreeChunks and
// FreeSlice handle their descriptors. The owner must first ensure no worker
// can still access the field.
func FreePerWorker[R any](ctx *layout.MemoryContext, field *shm.PerWorker[R], release func(*layout.MemoryContext, *R)) {
	if !field.Slots.IsNil() {
		for worker := field.Workers; worker > 0; worker-- {
			release(ctx, field.Slot(worker-1))
		}
	}
	FreeSlots(ctx, field)
}
