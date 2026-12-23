//go:build linux && (amd64 || arm64)

package aclshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeConfig frees an ACL configuration no generation holds.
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

// configOf returns the ACL configuration a module header opens.
func configOf(module *layout.CpModule) *layout.AclModuleConfig {
	offset := unsafe.Offsetof(layout.AclModuleConfig{}.CpModule)
	return (*layout.AclModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroy frees an ACL configuration's targets, filters and classifiers,
// its header and its block.
//
// The filters go before the classifiers they join. Every free is safe on
// a part left zeroed, so a configuration whose build failed part way takes
// the same walk.
func destroy(config *layout.AclModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	if targets := config.Targets.Get(); targets != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(targets), targetSize*uintptr(config.TargetCount))
		config.Targets.Set(nil)
	}

	classify.FreeDecode(&config.FilterL2.RuleMap)
	freeGraph(&config.Graph4)
	freeGraph(&config.Graph6)

	classify.FreeJoin(&config.FilterIp4.RootJoint)
	classify.FreeJoin(&config.FilterIp4.PlainProtoJoint)
	classify.FreeRuleTable(&config.FilterIp4Tcp.RootJoint)
	classify.FreeRuleTable(&config.FilterIp4Tcp.VacJoint)
	classify.FreeRuleTable(&config.FilterIp4Udp.RootJoint)
	classify.FreeDecode(&config.FilterIp4Udp.VacRuleMap)
	classify.FreeRuleTable(&config.FilterIp4Icmp.RootJoint)

	classify.FreeJoin(&config.FilterIp6.RootJoint)
	classify.FreeJoin(&config.FilterIp6.PlainProtoJoint)
	classify.FreeRuleTable(&config.FilterIp6Tcp.RootJoint)
	classify.FreeRuleTable(&config.FilterIp6Tcp.VacJoint)
	classify.FreeRuleTable(&config.FilterIp6Udp.RootJoint)
	classify.FreeDecode(&config.FilterIp6Udp.VacRuleMap)
	classify.FreeRuleTable(&config.FilterIp6Icmp.RootJoint)

	classify.FreeDevice(&config.ClassifierL2.DevAttr)

	core4 := &config.ClassifierCore4
	classify.FreeDevice(&core4.DevAttr)
	classify.FreeNet4(&core4.Net4SrcAttr)
	classify.FreeNet4(&core4.Net4DstAttr)
	classify.FreeLine(&core4.IpprotoAttr)
	classify.FreeJoin(&core4.NetsJoint)
	classify.FreeJoin(&core4.MidJoint)
	classify.FreeJoin(&core4.ProtoJoint)
	classify.FreeFragment(&config.ClassifierFrag4.FragAttr)
	classify.FreeLine(&config.ClassifierPlain4.IpprotoAttr)
	freePorts(&config.ClassifierPorts4)
	freeTCP(&config.ClassifierTcp4)
	classify.FreeLine(&config.ClassifierIcmp4.TypeAttr)

	core6 := &config.ClassifierCore6
	classify.FreeDevice(&core6.DevAttr)
	classify.FreeNet6(&core6.Net6SrcAttr)
	classify.FreeNet6(&core6.Net6DstAttr)
	classify.FreeLine(&core6.IpprotoAttr)
	classify.FreeJoin(&core6.NetsJoint)
	classify.FreeJoin(&core6.MidJoint)
	classify.FreeJoin(&core6.ProtoJoint)
	classify.FreeFragment(&config.ClassifierFrag6.FragAttr)
	classify.FreeLine(&config.ClassifierPlain6.IpprotoAttr)
	freePorts(&config.ClassifierPorts6)
	freeTCP(&config.ClassifierTcp6)
	classify.FreeLine(&config.ClassifierIcmp6.TypeAttr)

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}

// graphWords interprets the shared descriptor as a vector of graph words.
func graphWords(target *layout.ShmVmapDesc) *shm.VSlice[uint32] {
	return (*shm.VSlice[uint32])(unsafe.Pointer(target))
}

// freeGraph also handles a failed build with only a context allocated.
func freeGraph(graph *layout.AclGraphConfig) {
	context := graph.MemoryContext.Get()
	if context == nil {
		return
	}
	sdk.FreeVSlice(context, graphWords(&graph.Words))
	parent := context.Parent.Get()
	shmalloc.ContextFini(context)
	shmalloc.FreeNode(parent, context, 0)
	graph.MemoryContext.Set(nil)
}

// freePorts frees a family's ports pair and its joint.
func freePorts(ports *layout.AclClassifierPorts) {
	classify.FreePort(&ports.SrcAttr)
	classify.FreePort(&ports.DstAttr)
	classify.FreeJoin(&ports.Joint)
}

// freeTCP frees a family's TCP flags leaf and its joint.
func freeTCP(tcp *layout.AclClassifierTcp) {
	classify.FreeLine(&tcp.FlagsAttr)
	classify.FreeJoin(&tcp.FlagsJoint)
}
