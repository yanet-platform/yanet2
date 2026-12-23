//go:build linux && (amd64 || arm64)

package nat64shm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeConfig frees a nat64s configuration no generation holds.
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

// configOf returns the nat64s configuration a module header opens.
func configOf(module *layout.CpModule) *layout.Nat64sModuleConfig {
	return (*layout.Nat64sModuleConfig)(unsafe.Pointer(module))
}

// destroy frees a nat64s configuration's prefixes and pool, its header and
// its block.
//
// Every free is safe on a part left zeroed, so a configuration whose build
// failed part way takes the same walk.
func destroy(config *layout.Nat64sModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	shmalloc.ContextFree(context, unsafe.Pointer(config.Prefixes.List.Get()), uintptr(prefixLength)*uintptr(config.Prefixes.Count))
	shmalloc.ContextFree(context, unsafe.Pointer(config.Pool.Pool.Get()), unsafe.Sizeof(uint32(0))*uintptr(config.Pool.Count))

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}
