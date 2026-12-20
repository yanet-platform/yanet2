//go:build linux && (amd64 || arm64)

package mirrorshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeConfig frees a mirror configuration no generation holds.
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

func configOf(module *layout.CpModule) *layout.MirrorModuleConfig {
	offset := unsafe.Offsetof(layout.MirrorModuleConfig{}.CpModule)
	return (*layout.MirrorModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroy frees a mirror configuration's targets and classifiers, its
// header and its block.
//
// Every free is safe on a part left zeroed, so a configuration whose
// build failed part way takes the same walk.
func destroy(config *layout.MirrorModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	if targets := config.Targets.Get(); targets != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(targets), targetSize*uintptr(config.TargetCount))
		config.Targets.Set(nil)
	}

	vlan := &config.ClassifierVlan
	classify.FreeDevice(&vlan.DevAttr)
	classify.FreeLine(&vlan.VlanAttr)
	classify.FreeJoin(&vlan.Joint, &config.CpModule.Entity)
	classify.FreeDecode(&vlan.RuleMap)

	ip4 := &config.ClassifierIp4
	classify.FreeDevice(&ip4.DevAttr)
	classify.FreeLine(&ip4.VlanAttr)
	classify.FreeNet4(&ip4.Net4SrcAttr, &config.CpModule.Entity)
	classify.FreeNet4(&ip4.Net4DstAttr, &config.CpModule.Entity)
	classify.FreeJoin(&ip4.DevVlanJoint, &config.CpModule.Entity)
	classify.FreeJoin(&ip4.NetsJoint, &config.CpModule.Entity)
	classify.FreeJoin(&ip4.RootJoint, &config.CpModule.Entity)
	classify.FreeDecode(&ip4.RuleMap)

	ip6 := &config.ClassifierIp6
	classify.FreeDevice(&ip6.DevAttr)
	classify.FreeLine(&ip6.VlanAttr)
	classify.FreeNet6(&ip6.Net6SrcAttr, &config.CpModule.Entity)
	classify.FreeNet6(&ip6.Net6DstAttr, &config.CpModule.Entity)
	classify.FreeJoin(&ip6.DevVlanJoint, &config.CpModule.Entity)
	classify.FreeJoin(&ip6.NetsJoint, &config.CpModule.Entity)
	classify.FreeJoin(&ip6.RootJoint, &config.CpModule.Entity)
	classify.FreeDecode(&ip6.RuleMap)

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}
