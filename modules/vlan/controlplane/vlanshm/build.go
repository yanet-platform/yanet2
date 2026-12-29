// Package vlanshm builds VLAN module configurations in shared memory.
package vlanshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// NewConfig preserves all 16 TCI bits, including priority and drop eligibility.
func NewConfig(owner *agent.Agent, name string, tci uint16) (*layout.CpModule, error) {
	if err := cpconfig.CheckModuleNames("vlan", name); err != nil {
		return nil, err
	}
	context := &owner.Agent.MemoryContext
	config := shmalloc.AllocNode[layout.VlanModuleConfig](context, 0)
	if config == nil {
		return nil, shmalloc.ErrNoMemory
	}
	if err := cpconfig.InitModule(&config.CpModule, owner, "vlan", name); err != nil {
		shmalloc.FreeNode(context, config, 0)
		return nil, err
	}
	config.Tci = tci
	return &config.CpModule, nil
}

// FreeConfig releases a configuration once no generation references it.
func FreeConfig(module *layout.CpModule) error {
	if err := cpconfig.TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	cpconfig.FiniModule(module)
	// The module header is the first field of the allocation.
	shmalloc.FreeNode(&owner.MemoryContext, (*layout.VlanModuleConfig)(unsafe.Pointer(module)), 0)
	cpconfig.DestroyReleased(owner)
	return nil
}
