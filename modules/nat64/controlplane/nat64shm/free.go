//go:build linux && (amd64 || arm64)

package nat64shm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeConfig frees a nat64 configuration no generation holds, as
// nat64_module_config_free does.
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

// configOf returns the nat64 configuration a module header opens.
func configOf(module *layout.CpModule) *layout.Nat64ModuleConfig {
	offset := unsafe.Offsetof(layout.Nat64ModuleConfig{}.CpModule)
	return (*layout.Nat64ModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroy frees a nat64 configuration's prefix trees, its mappings and
// prefixes at the capacity they grew to, its header and its block, as
// nat64_module_config_destroy does.
//
// Every free is safe on a part left zeroed, so a configuration whose build
// failed part way takes the same walk.
func destroy(config *layout.Nat64ModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	lpm.Free(&config.Mappings.V4ToV6)
	lpm.Free(&config.Mappings.V6ToV4)
	lpm.Free(&config.Prefixes.V6Prefixes)
	shmalloc.FreeExpArray(context, config.Mappings.List.Get(), config.Mappings.Count)
	shmalloc.FreeExpArray(context, config.Prefixes.Prefixes.Get(), config.Prefixes.Count)

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}
