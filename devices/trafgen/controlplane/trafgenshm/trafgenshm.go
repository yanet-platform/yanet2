//go:build linux && (amd64 || arm64)

// Package trafgenshm builds trafgen devices in shared memory without cgo,
// as the C trafgen api does: a device header, the frames the device
// replays on its input, the rate it replays them at and a pacing state
// per dataplane worker.
package trafgenshm

import (
	"errors"
	"fmt"
	"math"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// deviceType is the dataplane device a trafgen device configures.
const deviceType = "trafgen"

// maxFrameLength is the largest frame the dataplane replays: it reserves
// a frame's room in a packet with a 16-bit length.
const maxFrameLength = math.MaxUint16

// ErrInvalidDevice marks frames a trafgen device cannot replay.
var ErrInvalidDevice = errors.New("invalid trafgen device")

// Frames are the frames a trafgen device replays, in order: their bytes
// back to back and the length of each.
type Frames struct {
	Data    []byte
	Lengths []uint32
}

// NewDevice builds a trafgen device in the agent's memory whose input
// replays the frames at the rate, in packets per second over all workers,
// as cp_device_trafgen_new, cp_device_trafgen_set_frames and
// cp_device_trafgen_set_rate do together.
//
// A name its field cannot hold whole, a pipeline weighing past the bound,
// lengths that do not sum to the frame bytes, more frames than the device
// counts, a frame longer than the dataplane replays and frames past the
// range an offset addresses are refused before anything is allocated.
// Once the header is prepared, a failure destroys what the build took,
// the block included, and unlinks the device's memory context; an
// exhausted agent fails with the allocator's out-of-memory error.
func NewDevice(owner *agent.Agent, config cpconfig.DeviceConfig, frames Frames, ratePps uint64) (_ *layout.CpDevice, err error) {
	if err := cpconfig.CheckDevice(deviceType, config); err != nil {
		return nil, err
	}
	if err := checkFrames(frames); err != nil {
		return nil, fmt.Errorf("trafgen device %q: %w", config.Name, err)
	}

	context := &owner.Agent.MemoryContext
	device := shmalloc.AllocNode[layout.CpDeviceTrafgen](context, 0)
	if device == nil {
		return nil, fmt.Errorf("allocate trafgen device %q: %w", config.Name, shmalloc.ErrNoMemory)
	}
	*device = layout.CpDeviceTrafgen{}
	if err := cpconfig.InitDevice(&device.CpDevice, owner, deviceType, config); err != nil {
		shmalloc.FreeNode(context, device, 0)
		return nil, err
	}
	// No generation has seen the device, so a failure destroys it at
	// once: every free of the walk is safe on a part the build left
	// zeroed.
	defer func() {
		if err != nil {
			destroy(device)
		}
	}()

	deviceContext := &device.CpDevice.Entity.MemoryContext
	if workers := owner.Instance.Dp.WorkerCount; workers > 0 {
		states, ok := shmalloc.AllocArray[layout.TrafgenWorkerState](deviceContext, workers)
		if !ok {
			return nil, fmt.Errorf("allocate worker states of trafgen device %q: %w", config.Name, shmalloc.ErrNoMemory)
		}
		clear(states)
		device.WorkerStates.Set(&states[0])
		device.WorkerCount = workers
	}
	if err := setFrames(device, frames); err != nil {
		return nil, fmt.Errorf("frames of trafgen device %q: %w", config.Name, err)
	}
	device.RatePps = ratePps
	return &device.CpDevice, nil
}

// FreeDevice frees a trafgen device no generation holds, as
// cp_device_trafgen_free does.
//
// One a generation holds is refused as still referenced, and nothing is
// freed. The release of the agent's hold reclaims the agent when a later
// attach superseded it during the free.
func FreeDevice(device *layout.CpDevice) error {
	if err := cpconfig.TryDestroyDevice(device); err != nil {
		return err
	}
	owner := device.Entity.Agent.Get()
	destroy(deviceOf(device))
	cpconfig.DestroyReleased(owner)
	return nil
}

// checkFrames refuses frames the device cannot replay.
//
// Every frame must end within the range a frame offset can address: a
// length sum past 32 bits wraps the offset of every later frame.
func checkFrames(frames Frames) error {
	if uint64(len(frames.Lengths)) > math.MaxUint32 {
		return fmt.Errorf("%w: %d frames, at most %d", ErrInvalidDevice, len(frames.Lengths), uint64(math.MaxUint32))
	}
	var total uint64
	for idx, length := range frames.Lengths {
		if length > maxFrameLength {
			return fmt.Errorf("%w: frame %d is %d bytes, past %d", ErrInvalidDevice, idx, length, maxFrameLength)
		}
		total += uint64(length)
		if total > math.MaxUint32 {
			return fmt.Errorf("%w: frame %d ends past the 32-bit offset range", ErrInvalidDevice, idx)
		}
	}
	if total != uint64(len(frames.Data)) {
		return fmt.Errorf("%w: frame lengths sum to %d bytes, the frames hold %d", ErrInvalidDevice, total, len(frames.Data))
	}
	return nil
}

// setFrames copies the frames into the device's memory with the offset
// of each, as cp_device_trafgen_set_frames does.
//
// No frames or no bytes leave the device without frames. A failure
// leaves what it took for the destroy.
func setFrames(device *layout.CpDeviceTrafgen, frames Frames) error {
	if len(frames.Lengths) == 0 || len(frames.Data) == 0 {
		return nil
	}
	context := &device.CpDevice.Entity.MemoryContext
	count := uint64(len(frames.Lengths))
	device.FramesSize = uint64(len(frames.Data))
	device.FrameCount = uint32(count)

	data, ok := shmalloc.AllocArray[byte](context, device.FramesSize)
	if !ok {
		return fmt.Errorf("allocate frame bytes: %w", shmalloc.ErrNoMemory)
	}
	device.Frames.Set(&data[0])
	lengths, ok := shmalloc.AllocArray[uint32](context, count)
	if !ok {
		return fmt.Errorf("allocate frame lengths: %w", shmalloc.ErrNoMemory)
	}
	device.FrameLengths.Set(&lengths[0])
	offsets, ok := shmalloc.AllocArray[uint32](context, count)
	if !ok {
		return fmt.Errorf("allocate frame offsets: %w", shmalloc.ErrNoMemory)
	}
	device.FrameOffsets.Set(&offsets[0])

	copy(data, frames.Data)
	var offset uint32
	for idx, length := range frames.Lengths {
		lengths[idx] = length
		offsets[idx] = offset
		offset += length
	}
	return nil
}

// destroy frees a trafgen device's worker states and frames, its header
// and its block, as cp_device_trafgen_destroy does.
//
// Every free is safe on a part left zeroed, so a device whose build
// failed part way takes the same walk.
func destroy(device *layout.CpDeviceTrafgen) {
	context := &device.CpDevice.Entity.MemoryContext
	if states := device.WorkerStates.Get(); states != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(states), unsafe.Sizeof(*states)*uintptr(device.WorkerCount))
		device.WorkerStates.Set(nil)
	}
	if frames := device.Frames.Get(); frames != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(frames), uintptr(device.FramesSize))
		device.Frames.Set(nil)
	}
	index := unsafe.Sizeof(uint32(0)) * uintptr(device.FrameCount)
	if lengths := device.FrameLengths.Get(); lengths != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(lengths), index)
		device.FrameLengths.Set(nil)
	}
	if offsets := device.FrameOffsets.Get(); offsets != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(offsets), index)
		device.FrameOffsets.Set(nil)
	}
	owner := device.CpDevice.Entity.Agent.Get()
	cpconfig.FiniDevice(&device.CpDevice)
	shmalloc.FreeNode(&owner.MemoryContext, device, 0)
}

// deviceOf returns the trafgen device a device header opens.
func deviceOf(device *layout.CpDevice) *layout.CpDeviceTrafgen {
	offset := unsafe.Offsetof(layout.CpDeviceTrafgen{}.CpDevice)
	return (*layout.CpDeviceTrafgen)(unsafe.Add(unsafe.Pointer(device), -int(offset)))
}
