//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// NewSetMSS builds an independent pipeline step without touching any VS.
func NewSetMSS(owner *agent.Agent, name string, limit uint16) (*layout.CpModule, error) {
	if err := cpconfig.CheckModuleNames("set_mss", name); err != nil {
		return nil, err
	}
	memory := &owner.Agent.MemoryContext
	config := (*layout.SetMssConfig)(shmalloc.ContextAlloc(memory, unsafe.Sizeof(layout.SetMssConfig{})))
	if config == nil {
		return nil, shmalloc.ErrNoMemory
	}
	*config = layout.SetMssConfig{Limit: limit}
	module := &config.CpModule
	if err := cpconfig.InitModule(module, owner, "set_mss", name); err != nil {
		shmalloc.ContextFree(memory, unsafe.Pointer(config), unsafe.Sizeof(*config))
		return nil, err
	}
	var err error
	config.MalformedMss, err = cpconfig.RegisterCounter(&module.CounterRegistry, "malformed_mss", 2)
	if err == nil {
		config.MssBuffer, err = cpconfig.RegisterCounter(&module.CounterRegistry, "mss_buffer", 2)
	}
	if err != nil {
		cpconfig.FiniModule(module)
		shmalloc.ContextFree(memory, unsafe.Pointer(config), unsafe.Sizeof(*config))
		return nil, err
	}
	return module, nil
}

// FreeSetMSS releases a candidate only after its last generation retires.
func FreeSetMSS(instance *zone.Instance, module *layout.CpModule) error {
	if err := cpconfig.TryDestroyEntity(instance, &module.Entity); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	DiscardSetMSS(module)
	cpconfig.DestroyReleasedIn(instance, owner)
	return nil
}

// DiscardSetMSS frees an unpublished candidate while the caller holds its owner.
func DiscardSetMSS(module *layout.CpModule) {
	owner := module.Entity.Agent.Get()
	cpconfig.FiniModule(module)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(module), unsafe.Sizeof(layout.SetMssConfig{}))
}
