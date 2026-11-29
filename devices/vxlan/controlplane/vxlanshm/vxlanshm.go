//go:build linux && (amd64 || arm64)

// Package vxlanshm builds vxlan devices in shared memory without cgo, as
// the C vxlan api does: a device header and the tunnel its output
// encapsulates packets into.
package vxlanshm

import (
	"encoding/binary"
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// deviceType is the dataplane device a vxlan device configures.
const deviceType = "vxlan"

// NewDevice builds a vxlan device in the agent's memory whose output
// encapsulates packets into the tunnel of the settings, as
// cp_device_vxlan_new does.
//
// A name its field cannot hold whole, a pipeline weighing past the bound
// and settings the device cannot carry are refused before anything is
// allocated. A header that cannot be prepared returns the device's block;
// an exhausted agent fails with the allocator's out-of-memory error.
func NewDevice(owner *agent.Agent, config cpconfig.DeviceConfig, settings Settings) (*layout.CpDevice, error) {
	if err := cpconfig.CheckDevice(deviceType, config); err != nil {
		return nil, err
	}
	if err := settings.Check(); err != nil {
		return nil, fmt.Errorf("vxlan device %q: %w", config.Name, err)
	}
	context := &owner.Agent.MemoryContext
	device := shmalloc.AllocNode[layout.CpDeviceVxlan](context, 0)
	if device == nil {
		return nil, fmt.Errorf("allocate vxlan device %q: %w", config.Name, shmalloc.ErrNoMemory)
	}
	*device = layout.CpDeviceVxlan{}
	if err := cpconfig.InitDevice(&device.CpDevice, owner, deviceType, config); err != nil {
		shmalloc.FreeNode(context, device, 0)
		return nil, err
	}
	device.Vni = settings.VNI
	device.DstPort = settings.DstPort
	device.SrcMac = settings.SrcMAC
	device.DstMac = settings.DstMAC
	// The device holds the addresses in network order: the four address
	// bytes read as a native word are that on either endianness.
	src, dst := settings.SrcIP.As4(), settings.DstIP.As4()
	device.SrcIp = binary.NativeEndian.Uint32(src[:])
	device.DstIp = binary.NativeEndian.Uint32(dst[:])
	return &device.CpDevice, nil
}

// FreeDevice frees a vxlan device no generation holds, as
// cp_device_vxlan_free does.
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

// deviceOf returns the vxlan device a device header opens.
func deviceOf(device *layout.CpDevice) *layout.CpDeviceVxlan {
	offset := unsafe.Offsetof(layout.CpDeviceVxlan{}.CpDevice)
	return (*layout.CpDeviceVxlan)(unsafe.Add(unsafe.Pointer(device), -int(offset)))
}
