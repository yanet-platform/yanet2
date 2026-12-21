//go:build linux && (amd64 || arm64)

package aclshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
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
	entity := &config.CpModule.Entity
	if targets := config.Targets.Get(); targets != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(targets), targetSize*uintptr(config.TargetCount))
		config.Targets.Set(nil)
	}

	classify.FreeDecode(&config.FilterL2.RuleMap)

	classify.FreeJoin(&config.FilterIp4.RootJoint, entity)
	classify.FreeJoin(&config.FilterIp4.PlainProtoJoint, entity)
	classify.FreeRuleTable(&config.FilterIp4Tcp.RootJoint, entity)
	classify.FreeRuleTable(&config.FilterIp4Tcp.VacJoint, entity)
	classify.FreeRuleTable(&config.FilterIp4Udp.RootJoint, entity)
	classify.FreeDecode(&config.FilterIp4Udp.VacRuleMap)
	classify.FreeRuleTable(&config.FilterIp4Icmp.RootJoint, entity)

	classify.FreeJoin(&config.FilterIp6.RootJoint, entity)
	classify.FreeJoin(&config.FilterIp6.PlainProtoJoint, entity)
	classify.FreeRuleTable(&config.FilterIp6Tcp.RootJoint, entity)
	classify.FreeRuleTable(&config.FilterIp6Tcp.VacJoint, entity)
	classify.FreeRuleTable(&config.FilterIp6Udp.RootJoint, entity)
	classify.FreeDecode(&config.FilterIp6Udp.VacRuleMap)
	classify.FreeRuleTable(&config.FilterIp6Icmp.RootJoint, entity)

	classify.FreeDevice(&config.ClassifierL2.DevAttr)

	core4 := &config.ClassifierCore4
	classify.FreeDevice(&core4.DevAttr)
	classify.FreeNet4(&core4.Net4SrcAttr, entity)
	classify.FreeNet4(&core4.Net4DstAttr, entity)
	classify.FreeLine(&core4.IpprotoAttr)
	classify.FreeJoin(&core4.NetsJoint, entity)
	classify.FreeJoin(&core4.MidJoint, entity)
	classify.FreeJoin(&core4.ProtoJoint, entity)
	classify.FreeFragment(&config.ClassifierFrag4.FragAttr, entity)
	classify.FreeLine(&config.ClassifierPlain4.IpprotoAttr)
	freePorts(&config.ClassifierPorts4, entity)
	freeTCP(&config.ClassifierTcp4, entity)
	classify.FreeLine(&config.ClassifierIcmp4.TypeAttr)

	core6 := &config.ClassifierCore6
	classify.FreeDevice(&core6.DevAttr)
	classify.FreeNet6(&core6.Net6SrcAttr, entity)
	classify.FreeNet6(&core6.Net6DstAttr, entity)
	classify.FreeLine(&core6.IpprotoAttr)
	classify.FreeJoin(&core6.NetsJoint, entity)
	classify.FreeJoin(&core6.MidJoint, entity)
	classify.FreeJoin(&core6.ProtoJoint, entity)
	classify.FreeFragment(&config.ClassifierFrag6.FragAttr, entity)
	classify.FreeLine(&config.ClassifierPlain6.IpprotoAttr)
	freePorts(&config.ClassifierPorts6, entity)
	freeTCP(&config.ClassifierTcp6, entity)
	classify.FreeLine(&config.ClassifierIcmp6.TypeAttr)

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}

// freePorts frees a family's ports pair, its joint a virtual slice of the
// entity.
func freePorts(ports *layout.AclClassifierPorts, entity *layout.CpEntity) {
	classify.FreePort(&ports.SrcAttr)
	classify.FreePort(&ports.DstAttr)
	classify.FreeJoin(&ports.Joint, entity)
}

// freeTCP frees a family's TCP flags leaf and its joint, a virtual slice of
// the entity.
func freeTCP(tcp *layout.AclClassifierTcp, entity *layout.CpEntity) {
	classify.FreeLine(&tcp.FlagsAttr)
	classify.FreeJoin(&tcp.FlagsJoint, entity)
}
