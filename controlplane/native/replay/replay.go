// Package replay owns the shared frame storage and per-worker pacing state.
package replay

import (
	"errors"
	"fmt"
	"math"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// maxFrameLength is the largest frame the dataplane replays: it reserves
// a frame's room in a packet with a 16-bit length.
const maxFrameLength = math.MaxUint16

// ErrInvalidFrames marks frames the generator cannot replay.
var ErrInvalidFrames = errors.New("invalid replay frames")

// Frames are the frames the generator replays, in order: their bytes
// back to back and the length of each.
type Frames struct {
	Data    []byte
	Lengths []uint32
}

// CheckFrames refuses frames the generator cannot replay.
//
// Every frame must end within the range a frame offset can address: a
// length sum past 32 bits wraps the offset of every later frame.
func CheckFrames(frames Frames) error {
	if uint64(len(frames.Lengths)) > math.MaxUint32 {
		return fmt.Errorf("%w: %d frames, at most %d", ErrInvalidFrames, len(frames.Lengths), uint64(math.MaxUint32))
	}
	var total uint64
	for idx, length := range frames.Lengths {
		if length > maxFrameLength {
			return fmt.Errorf("%w: frame %d is %d bytes, past %d", ErrInvalidFrames, idx, length, maxFrameLength)
		}
		total += uint64(length)
		if total > math.MaxUint32 {
			return fmt.Errorf("%w: frame %d ends past the 32-bit offset range", ErrInvalidFrames, idx)
		}
	}
	if total != uint64(len(frames.Data)) {
		return fmt.Errorf("%w: frame lengths sum to %d bytes, the frames hold %d", ErrInvalidFrames, total, len(frames.Data))
	}
	return nil
}

// Init copies validated frames into a zeroed configuration. Free also
// releases partial allocations if the arena runs out.
func Init(target *layout.TrafgenReplay, context *layout.MemoryContext, workers uint64, frames Frames, ratePps uint64) error {
	if workers > 0 {
		states, ok := shmalloc.AllocArray[layout.TrafgenWorkerState](context, workers)
		if !ok {
			return fmt.Errorf("allocate replay worker states: %w", shmalloc.ErrNoMemory)
		}
		clear(states)
		target.WorkerStates.Set(&states[0])
		target.WorkerCount = workers
	}

	target.RatePps = ratePps
	if len(frames.Lengths) == 0 || len(frames.Data) == 0 {
		return nil
	}

	count := uint64(len(frames.Lengths))
	target.FramesSize = uint64(len(frames.Data))
	target.FrameCount = uint32(count)

	data, ok := shmalloc.AllocArray[byte](context, target.FramesSize)
	if !ok {
		return fmt.Errorf("allocate frame bytes: %w", shmalloc.ErrNoMemory)
	}
	target.Frames.Set(&data[0])
	lengths, ok := shmalloc.AllocArray[uint32](context, count)
	if !ok {
		return fmt.Errorf("allocate frame lengths: %w", shmalloc.ErrNoMemory)
	}
	target.FrameLengths.Set(&lengths[0])
	offsets, ok := shmalloc.AllocArray[uint32](context, count)
	if !ok {
		return fmt.Errorf("allocate frame offsets: %w", shmalloc.ErrNoMemory)
	}
	target.FrameOffsets.Set(&offsets[0])

	copy(data, frames.Data)
	var offset uint32
	for idx, length := range frames.Lengths {
		lengths[idx] = length
		offsets[idx] = offset
		offset += length
	}
	return nil
}

// Free returns all replay allocations to the owning memory context.
func Free(target *layout.TrafgenReplay, context *layout.MemoryContext) {
	if states := target.WorkerStates.Get(); states != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(states), unsafe.Sizeof(*states)*uintptr(target.WorkerCount))
		target.WorkerStates.Set(nil)
	}
	if frames := target.Frames.Get(); frames != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(frames), uintptr(target.FramesSize))
		target.Frames.Set(nil)
	}
	index := unsafe.Sizeof(uint32(0)) * uintptr(target.FrameCount)
	if lengths := target.FrameLengths.Get(); lengths != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(lengths), index)
		target.FrameLengths.Set(nil)
	}
	if offsets := target.FrameOffsets.Get(); offsets != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(offsets), index)
		target.FrameOffsets.Set(nil)
	}
}
