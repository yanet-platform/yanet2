//go:build linux && (amd64 || arm64)

package unrdupshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeConfig frees an unrdup configuration no generation holds.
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

func configOf(module *layout.CpModule) *layout.UnrdupModuleConfig {
	offset := unsafe.Offsetof(layout.UnrdupModuleConfig{}.CpModule)
	return (*layout.UnrdupModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroy frees an unrdup configuration's classifiers and endpoints, its
// services with their peers, its header and its block.
//
// Each family's classifier goes before its endpoints, the IPv4 family
// before the IPv6 one. Every free is safe on a part left zeroed, so a
// configuration whose build failed part way takes the same walk.
func destroy(config *layout.UnrdupModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	shmalloc.ContextFree(context, unsafe.Pointer(config.AcceptedExport.Get()), uintptr(config.ExportSize))

	if classifier := config.Classifier4.Get(); classifier != nil {
		classify.FreeNet4(&classifier.SrcAttr)
		freeEndpointTables(&classifier.PortAttr, &classifier.RootJoint, &classifier.RuleMap)
		shmalloc.ContextFree(context, unsafe.Pointer(classifier), classifier4Size)
		config.Classifier4.Set(nil)
	}
	shmalloc.ContextFree(context, unsafe.Pointer(config.Endpoints4.Get()), endpointSize*uintptr(config.Endpoint4Count))
	config.Endpoints4.Set(nil)
	config.Endpoint4Count = 0

	if classifier := config.Classifier6.Get(); classifier != nil {
		classify.FreeNet6(&classifier.SrcAttr)
		freeEndpointTables(&classifier.PortAttr, &classifier.RootJoint, &classifier.RuleMap)
		shmalloc.ContextFree(context, unsafe.Pointer(classifier), classifier6Size)
		config.Classifier6.Set(nil)
	}
	shmalloc.ContextFree(context, unsafe.Pointer(config.Endpoints6.Get()), endpointSize*uintptr(config.Endpoint6Count))
	config.Endpoints6.Set(nil)
	config.Endpoint6Count = 0

	if services := config.Services.Get(); services != nil {
		built := unsafe.Slice(services, config.ServiceCount)
		for idx := range built {
			shmalloc.ContextFree(context, unsafe.Pointer(built[idx].Locals.Get()), peerSize*uintptr(built[idx].LocalCount))
			shmalloc.ContextFree(context, unsafe.Pointer(built[idx].Peers.Get()), peerSize*uintptr(built[idx].PeerCount))
		}
		shmalloc.ContextFree(context, unsafe.Pointer(services), serviceSize*uintptr(config.ServiceCount))
		config.Services.Set(nil)
		config.ServiceCount = 0
	}

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}

// freeEndpointTables frees the port attribute, the joint and the rule map
// of a family's classifier.
func freeEndpointTables(port *layout.ClassifyAttrPort, joint *layout.ValueTable, ruleMap *layout.Vline) {
	classify.FreePort(port)
	classify.FreeJoin(joint)
	classify.FreeDecode(ruleMap)
}

// FreeBatch releases a retired module under the publisher's owner hold.
func FreeBatch(batch cpconfig.Retirement, module *layout.CpModule) bool {
	if !batch.Take(&module.Entity) {
		return false
	}
	destroy(configOf(module))
	return true
}
