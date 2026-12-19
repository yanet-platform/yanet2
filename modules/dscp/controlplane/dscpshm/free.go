//go:build linux && (amd64 || arm64)

package dscpshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeConfig frees a dscp configuration no generation holds.
//
// One a generation holds is refused as still referenced, and nothing is
// freed. The release of the agent's hold reclaims the agent when a later
// attach superseded it during the free.
func FreeConfig(module *layout.CpModule) error {
	if err := cpconfig.TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	destroy(configOf(module))
	cpconfig.DestroyReleased(owner)
	return nil
}

// configOf returns the dscp configuration a module header opens.
func configOf(module *layout.CpModule) *layout.DscpModuleConfig {
	offset := unsafe.Offsetof(layout.DscpModuleConfig{}.CpModule)
	return (*layout.DscpModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroy frees a dscp configuration's four prefix trees, its header and
// its block.
//
// Every tree free is safe on a tree left zeroed, so a configuration whose
// build failed part way takes the same walk.
func destroy(config *layout.DscpModuleConfig) {
	entity := &config.CpModule.Entity
	lpm.Free(&config.SourceLpmV4, entity)
	lpm.Free(&config.SourceLpmV6, entity)
	lpm.Free(&config.DestinationLpmV4, entity)
	lpm.Free(&config.DestinationLpmV6, entity)

	owner := entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}
