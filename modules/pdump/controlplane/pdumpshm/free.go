//go:build linux && (amd64 || arm64)

package pdumpshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeConfig frees a pdump configuration no generation holds, as
// pdump_module_config_free does.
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

// configOf returns the pdump configuration a module header opens.
func configOf(module *layout.CpModule) *layout.PdumpModuleConfig {
	offset := unsafe.Offsetof(layout.PdumpModuleConfig{}.CpModule)
	return (*layout.PdumpModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroy frees a pdump configuration's bucket, then its filter text, its
// program, its header and its block.
//
// Every free is safe on a part left zeroed, so a configuration whose build
// failed part way takes the same walk.
func destroy(config *layout.PdumpModuleConfig) {
	owner := config.CpModule.Entity.Agent.Get()
	context := &owner.MemoryContext
	if bucket := config.RateBucket.Get(); bucket != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(bucket), bucketSize)
	}
	if text := config.Filter.Get(); text != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(text), textLen(text)+1)
	}
	if program := config.FilterIns.Get(); program != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(program), instructionSize*uintptr(config.FilterInsCount))
	}
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(context, unsafe.Pointer(config), configSize)
}

// textLen returns the length of a NUL-terminated text, as strlen does.
func textLen(text *byte) uintptr {
	length := uintptr(0)
	for *(*byte)(unsafe.Add(unsafe.Pointer(text), length)) != 0 {
		length++
	}
	return length
}
