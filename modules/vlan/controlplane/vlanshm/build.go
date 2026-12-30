// Package vlanshm builds VLAN module configurations in shared memory.
package vlanshm

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	vlanfb "github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanfb/v1"
)

// NewConfig preserves all 16 TCI bits, including priority and drop eligibility.
func NewConfig(owner *agent.Agent, name string, tci *uint16, devices []*vlanfb.DeviceTagT) (*layout.CpModule, error) {
	if err := cpconfig.CheckModuleNames("vlan", name); err != nil {
		return nil, err
	}
	for _, tag := range devices {
		if tag == nil || tag.Device == "" {
			return nil, fmt.Errorf("%w: device is required", cpconfig.ErrInvalidInput)
		}
		if err := cpconfig.CheckDeviceName(tag.Device); err != nil {
			return nil, err
		}
	}
	tail := uintptr(len(devices)) * unsafe.Sizeof(uint16(0))
	context := &owner.Agent.MemoryContext
	config := shmalloc.AllocNode[layout.VlanModuleConfig](context, tail)
	if config == nil {
		return nil, shmalloc.ErrNoMemory
	}
	if err := cpconfig.InitModule(&config.CpModule, owner, "vlan", name); err != nil {
		shmalloc.FreeNode(context, config, tail)
		return nil, err
	}
	config.Passthrough = 0
	if tci == nil {
		config.Passthrough = 1
	} else {
		config.Tci = *tci
	}
	if len(devices) > 0 {
		tags := unsafe.Slice((*uint16)(unsafe.Add(unsafe.Pointer(config), unsafe.Sizeof(*config))), len(devices))
		for idx, tag := range devices {
			id, err := cpconfig.LinkDevice(&config.CpModule, tag.Device)
			if err == nil && id != uint64(idx+1) {
				err = fmt.Errorf("%w: duplicate device %q", cpconfig.ErrInvalidInput, tag.Device)
			}
			if err != nil {
				cpconfig.FiniModule(&config.CpModule)
				shmalloc.FreeNode(context, config, tail)
				return nil, err
			}
			tags[id-1] = tag.Tci
		}
	}
	return &config.CpModule, nil
}

// FreeConfig releases a configuration once no generation references it.
func FreeConfig(module *layout.CpModule) error {
	if err := cpconfig.TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	tail := uintptr(module.DeviceCount-1) * unsafe.Sizeof(uint16(0))
	cpconfig.FiniModule(module)
	// The module header is the first field of the allocation.
	shmalloc.FreeNode(&owner.MemoryContext, (*layout.VlanModuleConfig)(unsafe.Pointer(module)), tail)
	cpconfig.DestroyReleased(owner)
	return nil
}
