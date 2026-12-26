//go:build linux && (amd64 || arm64)

package aclshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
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
	decision.FreeGraph(&config.Graph4)
	decision.FreeGraph(&config.Graph6)

	ip4, ip6 := rfcTables4(config), rfcTables6(config)
	ip4.FreeFilters()
	ip6.FreeFilters()
	ip4.FreeClassifiers()
	ip6.FreeClassifiers()

	classify.FreeDevice(&config.ClassifierL2.DevAttr)

	core4 := &config.ClassifierCore4
	classify.FreeDevice(&core4.DevAttr)
	classify.FreeNet4(&core4.Net4SrcAttr)
	classify.FreeNet4(&core4.Net4DstAttr)
	classify.FreeLine(&core4.IpprotoAttr)
	freePorts(&config.ClassifierPorts4)

	core6 := &config.ClassifierCore6
	classify.FreeDevice(&core6.DevAttr)
	classify.FreeNet6(&core6.Net6SrcAttr)
	classify.FreeNet6(&core6.Net6DstAttr)
	classify.FreeLine(&core6.IpprotoAttr)
	freePorts(&config.ClassifierPorts6)

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}

// freePorts frees a family's ports pair and its joint.
func freePorts(ports *layout.AclClassifierPorts) {
	classify.FreeJoin(&ports.Joint)
	classify.FreePort(&ports.SrcAttr)
	classify.FreePort(&ports.DstAttr)
}

// FreeFilters releases the final rule tables before their input classifiers.
func (m *rfcTables) FreeFilters() {
	classify.FreeJoin(m.Root)
	classify.FreeJoin(m.PlainMid)
	classify.FreeRuleTable(m.TCPRoot)
	classify.FreeRuleTable(m.TCPVac)
	classify.FreeRuleTable(m.UDPRoot)
	classify.FreeDecode(m.UDPVacMap)
	classify.FreeRuleTable(m.ICMPRoot)
}

// FreeClassifiers releases the joints and attributes specific to RFC.
func (m *rfcTables) FreeClassifiers() {
	if m.DstMid != nil {
		classify.FreeJoin(m.DstMid)
	}
	classify.FreeJoin(m.Proto)
	classify.FreeJoin(m.Mid)
	classify.FreeJoin(m.Nets)
	classify.FreeFragment(m.Fragment)
	classify.FreeLine(m.PlainProto)
	classify.FreeJoin(&m.TCP.FlagsJoint)
	classify.FreeLine(&m.TCP.FlagsAttr)
	classify.FreeLine(&m.ICMP.TypeAttr)
}
