//go:build linux && (amd64 || arm64)

package mirrorshm

import (
	"errors"
	"fmt"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	moduleType = "mirror"
	configSize = unsafe.Sizeof(layout.MirrorModuleConfig{})
	targetSize = unsafe.Sizeof(layout.MirrorTarget{})
)

// VLAN identifiers are 12 bits wide.
const vlanDomain = 4096

// A per-rule counter holds packets and bytes.
const ruleCounterSize = 2

// ErrInvalidRule marks a ruleset the configuration cannot take.
var ErrInvalidRule = errors.New("invalid mirror rule")

var targetModes = map[MirrorMode]uint8{
	ModeNone: uint8(layout.MirrorModeNone),
	ModeIn:   uint8(layout.MirrorModeIn),
	ModeOut:  uint8(layout.MirrorModeOut),
}

// NewConfig builds a mirror configuration of the rules in the agent's
// memory.
//
// The first rule a packet matches counts it under the rule's counter and
// sends a copy to the target device's output in the out mode or to its
// input in the in mode, and none in no mode; the packet itself passes on.
// The module name and every rule are checked before anything is allocated:
// an empty ruleset or an unknown mode is refused as an invalid rule, and a
// module, target, counter or device name its field cannot hold whole as an
// invalid name. A later failure destroys what the build took, the block
// included, and unlinks its memory contexts; an exhausted agent fails with
// the allocator's out-of-memory error.
func NewConfig(owner *agent.Agent, name string, rules []MirrorRule) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return nil, err
	}
	if err := checkRules(rules); err != nil {
		return nil, fmt.Errorf("mirror module %q: %w", name, err)
	}

	context := &owner.Agent.MemoryContext
	config := (*layout.MirrorModuleConfig)(shmalloc.ContextAlloc(context, configSize))
	if config == nil {
		return nil, fmt.Errorf("allocate mirror module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*config = layout.MirrorModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, moduleType, name); err != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(config), configSize)
		return nil, err
	}
	// No registry or generation has seen the module, so a failure
	// destroys it at once: every free of the walk is safe on a part the
	// build left zeroed.
	defer func() {
		if err != nil {
			destroy(config)
		}
	}()

	if err := compileRules(config, rules); err != nil {
		return nil, fmt.Errorf("compile mirror module %q: %w", name, err)
	}
	return &config.CpModule, nil
}

// checkRules refuses rules the build cannot take, before it allocates
// anything.
func checkRules(rules []MirrorRule) error {
	if len(rules) == 0 {
		return fmt.Errorf("%w: a mirror configuration holds at least one rule", ErrInvalidRule)
	}
	for idx := range rules {
		rule := &rules[idx]
		if _, ok := targetModes[rule.Mode]; !ok {
			return fmt.Errorf("%w: rule %d: unknown mode %d", ErrInvalidRule, idx, rule.Mode)
		}
		if err := cpconfig.CheckDeviceName(rule.Target); err != nil {
			return fmt.Errorf("rule %d target: %w", idx, err)
		}
		if err := cpconfig.CheckCounterName(rule.Counter); err != nil {
			return fmt.Errorf("rule %d: %w", idx, err)
		}
		for _, device := range rule.Devices {
			if err := cpconfig.CheckDeviceName(device.Name); err != nil {
				return fmt.Errorf("rule %d: %w", idx, err)
			}
		}
	}
	return nil
}

// compileRules compiles checked rules into a configuration with its
// header initialised.
//
// It writes the targets, links the devices and registers the counters in
// rule order, then builds the l2, IPv4 and IPv6 classifiers. A failure
// leaves what it built for the destroy.
func compileRules(config *layout.MirrorModuleConfig, rules []MirrorRule) error {
	devices, err := buildTargets(config, rules)
	if err != nil {
		return err
	}
	set := newRuleset(rules, devices)
	if err := buildL2(config, set); err != nil {
		return fmt.Errorf("init filter_vlan: %w", err)
	}
	if err := buildIP4(config, set); err != nil {
		return fmt.Errorf("init filter_ip4: %w", err)
	}
	if err := buildIP6(config, set); err != nil {
		return fmt.Errorf("init filter_ip6: %w", err)
	}
	return nil
}

// buildTargets writes the target of every rule and returns the indexes of
// each rule's match devices.
//
// Rule by rule, it links the target device, copies the mode, registers
// the rule's counter in the module's counter registry, an equal name
// sharing one, and links the match devices.
func buildTargets(config *layout.MirrorModuleConfig, rules []MirrorRule) ([][]uint32, error) {
	module := &config.CpModule
	size := targetSize * uintptr(len(rules))
	block := shmalloc.ContextAlloc(&module.Entity.MemoryContext, size)
	if block == nil {
		return nil, fmt.Errorf("allocate targets: %w", shmalloc.ErrNoMemory)
	}
	clear(unsafe.Slice((*byte)(block), size))
	config.Targets.Set((*layout.MirrorTarget)(block))
	config.TargetCount = uint64(len(rules))

	targets := unsafe.Slice(config.Targets.Get(), len(rules))
	devices := make([][]uint32, len(rules))
	for idx := range rules {
		rule := &rules[idx]
		target := &targets[idx]
		var err error
		if target.DeviceId, err = cpconfig.LinkDevice(module, rule.Target); err != nil {
			return nil, fmt.Errorf("link target %q of rule %d: %w", rule.Target, idx, err)
		}
		target.Mode = targetModes[rule.Mode]
		if target.CounterId, err = cpconfig.RegisterCounter(&module.CounterRegistry, rule.Counter, ruleCounterSize); err != nil {
			return nil, fmt.Errorf("register counter %q of rule %d: %w", rule.Counter, idx, err)
		}
		for _, device := range rule.Devices {
			id, err := cpconfig.LinkDevice(module, device.Name)
			if err != nil {
				return nil, fmt.Errorf("link device %q of rule %d: %w", device.Name, idx, err)
			}
			devices[idx] = append(devices[idx], uint32(id))
		}
	}
	return devices, nil
}

// ruleset is the rules as the classifier attributes read them, with the
// projections the classifiers select, one membership flag a rule.
type ruleset struct {
	Rules []rule
	// L2 holds the rules without a network, Has4 and Has6 those with
	// networks of the family on both sides.
	L2, Has4, Has6 []bool
}

// rule holds a rule's match sets in the classifier's types.
type rule struct {
	Devices    []uint32
	Vlans      []classify.LineRange
	Src4, Dst4 []netip.Prefix
	Src6, Dst6 []classify.Net6Network
}

// newRuleset converts the rules, with the indexes of their linked match
// devices, into the attributes the classifiers compile and the
// projections they select.
func newRuleset(rules []MirrorRule, devices [][]uint32) *ruleset {
	set := &ruleset{
		Rules: make([]rule, len(rules)),
		L2:    make([]bool, len(rules)),
		Has4:  make([]bool, len(rules)),
		Has6:  make([]bool, len(rules)),
	}
	// The wildcard spelling of the vlan condition a rule leaves
	// absent: an empty condition set matches nothing, so the boundary
	// hands the compile the explicit whole domain instead. A family of
	// a rule still participates only when both of its sides are
	// authored: a rule naming one side alone matches nothing.
	anyVlans := []classify.LineRange{{From: 0, To: 4095}}
	for idx := range rules {
		source := &rules[idx]
		converted := &set.Rules[idx]
		converted.Devices = devices[idx]
		for _, vlans := range source.VlanRanges {
			converted.Vlans = append(converted.Vlans, classify.LineRange{From: uint32(vlans.From), To: uint32(vlans.To)})
		}
		if len(converted.Vlans) == 0 {
			converted.Vlans = anyVlans
		}
		for _, network := range source.Src4s {
			converted.Src4 = append(converted.Src4, network.Prefix())
		}
		for _, network := range source.Dst4s {
			converted.Dst4 = append(converted.Dst4, network.Prefix())
		}
		for _, network := range source.Src6s {
			converted.Src6 = append(converted.Src6, classify.Net6Network{Addr: network.Network().Addr().As16(), Mask: network.Network().Mask().As16()})
		}
		for _, network := range source.Dst6s {
			converted.Dst6 = append(converted.Dst6, classify.Net6Network{Addr: network.Network().Addr().As16(), Mask: network.Network().Mask().As16()})
		}
		set.L2[idx] = len(converted.Src4) == 0 && len(converted.Dst4) == 0 && len(converted.Src6) == 0 && len(converted.Dst6) == 0
		set.Has4[idx] = len(converted.Src4) > 0 && len(converted.Dst4) > 0
		set.Has6[idx] = len(converted.Src6) > 0 && len(converted.Dst6) > 0
	}
	return set
}

func (m *ruleset) Devices(members []bool) []classify.DeviceRule {
	out := make([]classify.DeviceRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.DeviceRule{IDs: m.Rules[idx].Devices, Absent: !members[idx]}
	}
	return out
}

func (m *ruleset) Vlans(members []bool) []classify.LineRule {
	out := make([]classify.LineRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.LineRule{Ranges: m.Rules[idx].Vlans, Absent: !members[idx]}
	}
	return out
}

func (m *ruleset) Net4s(members []bool, side func(*rule) []netip.Prefix) []classify.Net4Rule {
	out := make([]classify.Net4Rule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.Net4Rule{Prefixes: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

func (m *ruleset) Net6s(members []bool, side func(*rule) []classify.Net6Network) []classify.Net6Rule {
	out := make([]classify.Net6Rule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.Net6Rule{Networks: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

// devVlan is where a projection's device and vlan attributes and their
// joint go.
type devVlan struct {
	// Prefix names the projection's memory contexts, Joint its joint's.
	Prefix, Joint string
	Members       []bool
	DevAttr       *layout.ClassifyAttrDevice
	VlanAttr      *layout.ClassifyAttrLine
	Table         *layout.ValueTable
}

// buildDevVlan builds a projection's device and vlan attributes and joins
// them into a table of the entity, returning the joint's stage.
func buildDevVlan(context *layout.MemoryContext, entity *layout.CpEntity, set *ruleset, tables devVlan) (*classify.Stage, error) {
	device, err := classify.CompileDevice(set.Devices(tables.Members))
	if err != nil {
		return nil, err
	}
	if err := device.Commit(tables.DevAttr, context, tables.Prefix+":device"); err != nil {
		return nil, err
	}
	vlan, err := classify.CompileLine(set.Vlans(tables.Members), vlanDomain)
	if err != nil {
		return nil, err
	}
	if err := vlan.Commit(tables.VlanAttr, context, tables.Prefix+":vlan"); err != nil {
		return nil, err
	}
	return device.Stage().Join(vlan.Stage(), tables.Table, entity, tables.Prefix+":"+tables.Joint)
}

// buildL2 builds the l2 classifier: the device and vlan attributes over
// the rules without networks, joined and decoded into the rule map.
func buildL2(config *layout.MirrorModuleConfig, set *ruleset) error {
	context := &config.CpModule.Entity.MemoryContext
	classifier := &config.ClassifierVlan
	l2, err := buildDevVlan(context, &config.CpModule.Entity, set, devVlan{
		Prefix: "l2", Joint: "joint", Members: set.L2,
		DevAttr: &classifier.DevAttr, VlanAttr: &classifier.VlanAttr, Table: &classifier.Joint,
	})
	if err != nil {
		return err
	}
	return l2.Decode(set.L2, &classifier.RuleMap, context, "l2:rules")
}

// buildIP4 builds the IPv4 classifier over the IPv4 rules: the device
// with the vlan, the network pair, the two joined into the root, decoded
// into the rule map.
func buildIP4(config *layout.MirrorModuleConfig, set *ruleset) error {
	context := &config.CpModule.Entity.MemoryContext
	classifier := &config.ClassifierIp4
	devices, err := buildDevVlan(context, &config.CpModule.Entity, set, devVlan{
		Prefix: "ip4", Joint: "dev_vlan_joint", Members: set.Has4,
		DevAttr: &classifier.DevAttr, VlanAttr: &classifier.VlanAttr, Table: &classifier.DevVlanJoint,
	})
	if err != nil {
		return err
	}
	src, err := classify.CompileNet4(set.Net4s(set.Has4, func(item *rule) []netip.Prefix { return item.Src4 }))
	if err != nil {
		return err
	}
	if err := src.Commit(&classifier.Net4SrcAttr, &config.CpModule.Entity, "ip4:net4_src"); err != nil {
		return err
	}
	dst, err := classify.CompileNet4(set.Net4s(set.Has4, func(item *rule) []netip.Prefix { return item.Dst4 }))
	if err != nil {
		return err
	}
	if err := dst.Commit(&classifier.Net4DstAttr, &config.CpModule.Entity, "ip4:net4_dst"); err != nil {
		return err
	}
	nets, err := src.Stage().Join(dst.Stage(), &classifier.NetsJoint, &config.CpModule.Entity, "ip4:nets_joint")
	if err != nil {
		return err
	}
	root, err := devices.Join(nets, &classifier.RootJoint, &config.CpModule.Entity, "ip4:root_joint")
	if err != nil {
		return err
	}
	return root.Decode(set.Has4, &classifier.RuleMap, context, "ip4:rules")
}

// buildIP6 builds the IPv6 classifier in the shape of the IPv4 one.
func buildIP6(config *layout.MirrorModuleConfig, set *ruleset) error {
	context := &config.CpModule.Entity.MemoryContext
	classifier := &config.ClassifierIp6
	devices, err := buildDevVlan(context, &config.CpModule.Entity, set, devVlan{
		Prefix: "ip6", Joint: "dev_vlan_joint", Members: set.Has6,
		DevAttr: &classifier.DevAttr, VlanAttr: &classifier.VlanAttr, Table: &classifier.DevVlanJoint,
	})
	if err != nil {
		return err
	}
	src, err := classify.CompileNet6(
		set.Net6s(set.Has6, func(item *rule) []classify.Net6Network { return item.Src6 }),
		&classifier.Net6SrcAttr, &config.CpModule.Entity, "ip6:net6_src",
	)
	if err != nil {
		return err
	}
	dst, err := classify.CompileNet6(
		set.Net6s(set.Has6, func(item *rule) []classify.Net6Network { return item.Dst6 }),
		&classifier.Net6DstAttr, &config.CpModule.Entity, "ip6:net6_dst",
	)
	if err != nil {
		return err
	}
	nets, err := src.Stage().Join(dst.Stage(), &classifier.NetsJoint, &config.CpModule.Entity, "ip6:nets_joint")
	if err != nil {
		return err
	}
	root, err := devices.Join(nets, &classifier.RootJoint, &config.CpModule.Entity, "ip6:root_joint")
	if err != nil {
		return err
	}
	return root.Decode(set.Has6, &classifier.RuleMap, context, "ip6:rules")
}
