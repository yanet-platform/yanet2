//go:build linux && (amd64 || arm64)

// Package trafgenshm builds trafgen devices in shared memory without cgo:
// a device header, the frames the device replays on its input, the rate it
// replays them at and a pacing state per dataplane worker.
package trafgenshm

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/replay"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// deviceType is the dataplane device a trafgen device configures.
const deviceType = "trafgen"

var ErrInvalidDevice = replay.ErrInvalidFrames

type Frames = replay.Frames

// NewDevice builds a trafgen device in the agent's memory whose input
// replays the frames at the rate, in packets per second over all workers.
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
	if err := replay.CheckFrames(frames); err != nil {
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

	if err := replay.Init(&device.Replay, &device.CpDevice.Entity.MemoryContext, owner.Instance.Dp.WorkerCount, frames, ratePps); err != nil {
		return nil, fmt.Errorf("trafgen device %q: %w", config.Name, err)
	}
	return &device.CpDevice, nil
}

// FreeDevice frees a trafgen device no generation holds.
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

// destroy frees a trafgen device's worker states and frames, its header
// and its block.
//
// Every free is safe on a part left zeroed, so a device whose build
// failed part way takes the same walk.
func destroy(device *layout.CpDeviceTrafgen) {
	replay.Free(&device.Replay, &device.CpDevice.Entity.MemoryContext)
	owner := device.CpDevice.Entity.Agent.Get()
	cpconfig.FiniDevice(&device.CpDevice)
	shmalloc.FreeNode(&owner.MemoryContext, device, 0)
}

// deviceOf returns the trafgen device a device header opens.
func deviceOf(device *layout.CpDevice) *layout.CpDeviceTrafgen {
	offset := unsafe.Offsetof(layout.CpDeviceTrafgen{}.CpDevice)
	return (*layout.CpDeviceTrafgen)(unsafe.Add(unsafe.Pointer(device), -int(offset)))
}
