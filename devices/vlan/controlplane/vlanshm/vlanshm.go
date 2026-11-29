//go:build linux && (amd64 || arm64)

// Package vlanshm builds vlan devices in shared memory without cgo, as the
// C vlan api does: a device header and the tag the device's output
// writes.
package vlanshm

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// deviceType is the dataplane device a vlan device configures.
const deviceType = "vlan"

// NewDevice builds a vlan device in the agent's memory whose output tags
// packets with the vlan, as cp_device_vlan_new does; vlan 0 leaves them
// untagged.
//
// A name its field cannot hold whole and a pipeline weighing past the
// bound are refused before anything is allocated. A header that cannot be
// prepared returns the device's block; an exhausted agent fails with the
// allocator's out-of-memory error.
func NewDevice(owner *agent.Agent, config cpconfig.DeviceConfig, vlan uint16) (*layout.CpDevice, error) {
	if err := cpconfig.CheckDevice(deviceType, config); err != nil {
		return nil, err
	}
	context := &owner.Agent.MemoryContext
	device := shmalloc.AllocNode[layout.CpDeviceVlan](context, 0)
	if device == nil {
		return nil, fmt.Errorf("allocate vlan device %q: %w", config.Name, shmalloc.ErrNoMemory)
	}
	*device = layout.CpDeviceVlan{}
	if err := cpconfig.InitDevice(&device.CpDevice, owner, deviceType, config); err != nil {
		shmalloc.FreeNode(context, device, 0)
		return nil, err
	}
	device.Vlan = vlan
	return &device.CpDevice, nil
}

// FreeDevice frees a vlan device no generation holds, as
// cp_device_vlan_free does.
//
// One a generation holds is refused as still referenced, and nothing is
// freed. The release of the agent's hold reclaims the agent when a later
// attach superseded it during the free.
func FreeDevice(device *layout.CpDevice) error {
	if err := cpconfig.TryDestroyDevice(device); err != nil {
		return err
	}
	owner := device.Entity.Agent.Get()
	cpconfig.FiniDevice(device)
	shmalloc.FreeNode(&owner.MemoryContext, deviceOf(device), 0)
	cpconfig.DestroyReleased(owner)
	return nil
}

// Vlan returns the vlan of the vlan device of a name the generation
// publishes, as cp_device_vlan_get_vlan reads it, and whether there is
// one.
func Vlan(gen *zone.Generation, name string) (uint16, bool) {
	device := gen.LookupDevice(deviceType, name)
	if device == nil {
		return 0, false
	}
	return deviceOf(device).Vlan, true
}

// deviceOf returns the vlan device a device header opens.
func deviceOf(device *layout.CpDevice) *layout.CpDeviceVlan {
	offset := unsafe.Offsetof(layout.CpDeviceVlan{}.CpDevice)
	return (*layout.CpDeviceVlan)(unsafe.Add(unsafe.Pointer(device), -int(offset)))
}
