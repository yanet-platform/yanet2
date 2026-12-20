//go:build linux && (amd64 || arm64)

package forwardshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeConfig frees a forward configuration no generation holds.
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

func configOf(module *layout.CpModule) *layout.ForwardModuleConfig {
	offset := unsafe.Offsetof(layout.ForwardModuleConfig{}.CpModule)
	return (*layout.ForwardModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroy frees a forward configuration's targets, filters and
// classifiers, its header and its block.
//
// The filters go before the classifiers they join. Every free is safe on
// a part left zeroed, so a configuration whose build failed part way takes
// the same walk.
func destroy(config *layout.ForwardModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	if targets := config.Targets.Get(); targets != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(targets), targetSize*uintptr(config.TargetCount))
		config.Targets.Set(nil)
	}

	classify.FreeDecode(&config.FilterVlan.RuleMap)

	classify.FreeJoin(&config.FilterIp4.RootJoint, &config.CpModule.Entity)
	classify.FreeJoin(&config.FilterIp6.RootJoint, &config.CpModule.Entity)

	core := &config.ClassifierCore
	classify.FreeDevice(&core.DevAttr)
	classify.FreeJoin(&core.Joint, &config.CpModule.Entity)

	net4 := &config.ClassifierNet4
	classify.FreeNet4(&net4.SrcAttr, &config.CpModule.Entity)
	classify.FreeNet4(&net4.DstAttr, &config.CpModule.Entity)
	classify.FreeJoin(&net4.Joint, &config.CpModule.Entity)

	net6 := &config.ClassifierNet6
	classify.FreeNet6(&net6.SrcAttr, &config.CpModule.Entity)
	classify.FreeNet6(&net6.DstAttr, &config.CpModule.Entity)
	classify.FreeJoin(&net6.Joint, &config.CpModule.Entity)

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}
