//go:build linux && (amd64 || arm64)

package routemplsshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeConfig frees a route-mpls configuration no generation holds.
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

func configOf(module *layout.CpModule) *layout.RouteMplsModuleConfig {
	offset := unsafe.Offsetof(layout.RouteMplsModuleConfig{}.CpModule)
	return (*layout.RouteMplsModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroy frees a route-mpls configuration's classifiers and targets, its
// header and its block.
//
// The IPv6 classifier goes first, then the IPv4 one, then every target
// with its nexthops and the targets array. Every free is safe on a part
// left zeroed, so a configuration whose build failed part way takes the
// same walk.
func destroy(config *layout.RouteMplsModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	classify.FreeNet6(&config.ClassifierIp6.DstAttr, &config.CpModule.Entity)
	classify.FreeDecode(&config.ClassifierIp6.RuleMap)
	classify.FreeNet4(&config.ClassifierIp4.DstAttr, &config.CpModule.Entity)
	classify.FreeDecode(&config.ClassifierIp4.RuleMap)

	if targets := config.Targets.Get(); targets != nil {
		slots := unsafe.Slice(targets, config.TargetCount)
		for idx := range slots {
			target := slots[idx].Get()
			if target == nil {
				continue
			}
			nexthops := target.Nexthops.Get()
			shmalloc.ContextFree(context, unsafe.Pointer(nexthops), nexthopSize*uintptr(target.NexthopCount))
			shmalloc.ContextFree(context, unsafe.Pointer(target), targetBlockSize(target.NexthopMapSize))
		}
		shmalloc.FreeArray(context, slots)
		config.Targets.Set(nil)
		config.TargetCount = 0
	}

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}
