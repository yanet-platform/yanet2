//go:build linux && (amd64 || arm64)

package forwardshm

import (
	"errors"
	"fmt"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	moduleType = "forward"
	configSize = unsafe.Sizeof(layout.ForwardModuleConfig{})
	targetSize = unsafe.Sizeof(layout.ForwardTarget{})
)

// VLAN identifiers are 12 bits wide.
const vlanDomain = 4096

// A per-rule counter holds packets and bytes.
const ruleCounterSize = 2

// ErrInvalidRule marks a ruleset the configuration cannot take.
var ErrInvalidRule = errors.New("invalid forward rule")

var targetModes = map[ForwardMode]uint8{
	ModeNone: uint8(layout.ForwardModeNone),
	ModeIn:   uint8(layout.ForwardModeIn),
	ModeOut:  uint8(layout.ForwardModeOut),
}

// NewConfig builds a forward configuration of the rules in the agent's
// memory.
//
// The first rule a packet matches counts it under the rule's counter and
// sends it to the target device's output in the out mode, to its input in
// the in mode, or on through the chain in no mode; a packet no rule matches
// goes on through the chain. The module name and every rule are checked
// before anything is allocated: an empty ruleset or an unknown mode is
// refused as an invalid rule, and a module, target, counter or device name
// its field cannot hold whole as an invalid name. A later failure destroys
// what the build took, the block included, and unlinks its memory contexts;
// an exhausted agent fails with the allocator's out-of-memory error.
func NewConfig(owner *agent.Agent, name string, rules []ForwardRule) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return nil, err
	}
	if err := checkRules(rules); err != nil {
		return nil, fmt.Errorf("forward module %q: %w", name, err)
	}

	context := &owner.Agent.MemoryContext
	config := (*layout.ForwardModuleConfig)(shmalloc.ContextAlloc(context, configSize))
	if config == nil {
		return nil, fmt.Errorf("allocate forward module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*config = layout.ForwardModuleConfig{}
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
		return nil, fmt.Errorf("compile forward module %q: %w", name, err)
	}
	return &config.CpModule, nil
}

// checkRules refuses rules the build cannot take, before it allocates
// anything.
func checkRules(rules []ForwardRule) error {
	if len(rules) == 0 {
		return fmt.Errorf("%w: a forward configuration holds at least one rule", ErrInvalidRule)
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
// rule order, then builds the shared core, the l2 filter and the IPv4 and
// IPv6 filters. A failure leaves what it built for the destroy.
func compileRules(config *layout.ForwardModuleConfig, rules []ForwardRule) error {
	devices, err := buildTargets(config, rules)
	if err != nil {
		return err
	}
	set := newRuleset(rules, devices)
	context := &config.CpModule.Entity.MemoryContext

	core, err := buildCore(config, set)
	if err != nil {
		return fmt.Errorf("build the forward core: %w", err)
	}
	if err := core.Decode(set.L2, &config.FilterVlan.RuleMap, context, "l2:rules"); err != nil {
		return fmt.Errorf("init filter_vlan: %w", err)
	}
	if err := buildNet4(config, set, core); err != nil {
		return fmt.Errorf("init filter_ip4: %w", err)
	}
	if err := buildNet6(config, set, core); err != nil {
		return fmt.Errorf("init filter_ip6: %w", err)
	}
	return buildPaths(config)
}

// buildTargets writes the target of every rule and returns the indexes of
// each rule's match devices.
//
// Rule by rule, it links the target device, copies the mode, registers
// the rule's counter in the module's counter registry, an equal name
// sharing one, and links the match devices.
func buildTargets(config *layout.ForwardModuleConfig, rules []ForwardRule) ([][]uint32, error) {
	module := &config.CpModule
	size := targetSize * uintptr(len(rules))
	block := shmalloc.ContextAlloc(&module.Entity.MemoryContext, size)
	if block == nil {
		return nil, fmt.Errorf("allocate targets: %w", shmalloc.ErrNoMemory)
	}
	clear(unsafe.Slice((*byte)(block), size))
	config.Targets.Set((*layout.ForwardTarget)(block))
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
// projections the filters select, one membership flag a rule.
type ruleset struct {
	Rules []rule
	// L2 holds the rules without a network, Has4 and Has6 those with
	// networks of the family on both sides, and Any the rules of any of
	// the three.
	L2, Has4, Has6, Any []bool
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
// projections the filters select.
func newRuleset(rules []ForwardRule, devices [][]uint32) *ruleset {
	set := &ruleset{
		Rules: make([]rule, len(rules)),
		L2:    make([]bool, len(rules)),
		Has4:  make([]bool, len(rules)),
		Has6:  make([]bool, len(rules)),
		Any:   make([]bool, len(rules)),
	}
	for idx := range rules {
		source := &rules[idx]
		converted := &set.Rules[idx]
		converted.Devices = devices[idx]
		for _, vlans := range source.VlanRanges {
			converted.Vlans = append(converted.Vlans, classify.LineRange{From: uint32(vlans.From), To: uint32(vlans.To)})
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
		set.Any[idx] = set.L2[idx] || set.Has4[idx] || set.Has6[idx]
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

// buildCore builds the shared core classifier, the device attribute over
// the rules of any projection joined with their VLAN ids into the core
// classes, and returns the core's stage the l2 decode and the family root
// joints read.
//
// The join takes a column per VLAN id rather than per VLAN class, so the
// row of a device class holds the core class of every id, which the
// dataplane keeps per execution context with no VLAN line.
func buildCore(config *layout.ForwardModuleConfig, set *ruleset) (*classify.Stage, error) {
	context := &config.CpModule.Entity.MemoryContext
	classifier := &config.ClassifierCore
	device, err := classify.CompileDevice(set.Devices(set.Any))
	if err != nil {
		return nil, err
	}
	if err := device.Commit(&classifier.DevAttr, context, "l2:device"); err != nil {
		return nil, err
	}
	vlan, err := classify.CompileLine(set.Vlans(set.Any), vlanDomain)
	if err != nil {
		return nil, err
	}
	return device.Stage().Join(vlan.PointStage(), &classifier.Joint, &config.CpModule.Entity, "l2:joint")
}

// buildNet4 builds the IPv4 network pair over the IPv4 rules, joins it
// onto the core into the IPv4 filter's root and decodes the root in
// place: a lookup of the root yields the rule.
//
// The core spans the rules of every projection and the pair only the
// IPv4 ones, so a rule absent from either side keeps no class of the
// root: the rules only another projection holds never reach the filter.
func buildNet4(config *layout.ForwardModuleConfig, set *ruleset, core *classify.Stage) error {
	classifier := &config.ClassifierNet4
	src, err := classify.CompileNet4(set.Net4s(set.Has4, func(item *rule) []netip.Prefix { return item.Src4 }))
	if err != nil {
		return err
	}
	if err := src.Commit(&classifier.SrcAttr, &config.CpModule.Entity, "ip4:net4_src"); err != nil {
		return err
	}
	dst, err := classify.CompileNet4(set.Net4s(set.Has4, func(item *rule) []netip.Prefix { return item.Dst4 }))
	if err != nil {
		return err
	}
	if err := dst.Commit(&classifier.DstAttr, &config.CpModule.Entity, "ip4:net4_dst"); err != nil {
		return err
	}
	nets, err := src.Stage().Join(dst.Stage(), &classifier.Joint, &config.CpModule.Entity, "ip4:nets_joint")
	if err != nil {
		return err
	}
	root, err := core.Join(nets, &config.FilterIp4.RootJoint, &config.CpModule.Entity, "ip4:root_joint")
	if err != nil {
		return err
	}
	return root.DecodeJoint(set.Has4, &config.FilterIp4.RootJoint)
}

// buildNet6 builds the IPv6 filter in the shape of the IPv4 one.
func buildNet6(config *layout.ForwardModuleConfig, set *ruleset, core *classify.Stage) error {
	classifier := &config.ClassifierNet6
	src, err := classify.CompileNet6(
		set.Net6s(set.Has6, func(item *rule) []classify.Net6Network { return item.Src6 }),
		&classifier.SrcAttr, &config.CpModule.Entity, "ip6:net6_src",
	)
	if err != nil {
		return err
	}
	dst, err := classify.CompileNet6(
		set.Net6s(set.Has6, func(item *rule) []classify.Net6Network { return item.Dst6 }),
		&classifier.DstAttr, &config.CpModule.Entity, "ip6:net6_dst",
	)
	if err != nil {
		return err
	}
	nets, err := src.Stage().Join(dst.Stage(), &classifier.Joint, &config.CpModule.Entity, "ip6:nets_joint")
	if err != nil {
		return err
	}
	root, err := core.Join(nets, &config.FilterIp6.RootJoint, &config.CpModule.Entity, "ip6:root_joint")
	if err != nil {
		return err
	}
	return root.DecodeJoint(set.Has6, &config.FilterIp6.RootJoint)
}

// The number of network classes determines which families need address
// lookups, independently of the device.
func networkPath(config *layout.ForwardModuleConfig) layout.ForwardPath {
	net4 := config.FilterIp4.RootJoint.HDim > 1
	net6 := config.FilterIp6.RootJoint.HDim > 1
	switch {
	case net4 && net6:
		return layout.ForwardBoth
	case net4:
		return layout.ForwardNet4
	case net6:
		return layout.ForwardNet6
	default:
		return layout.ForwardNoNetworks
	}
}

// A single network column removes the address lookup, not the family
// rule. The IPv6 destination path also needs the IPv4 fallback to be L2.
func familyOverrides(config *layout.ForwardModuleConfig, rules []uint32) []bool {
	familyWins := make([]bool, len(rules))
	for _, root := range []*layout.ValueTable{&config.FilterIp4.RootJoint, &config.FilterIp6.RootJoint} {
		if root.HDim != 1 {
			continue
		}
		first := 0
		for cells := range sdk.VSliceExtents((*shm.VSlice[uint32])(unsafe.Pointer(&root.Values))) {
			for idx, rule := range cells {
				if rule < rules[first+idx] {
					familyWins[first+idx] = true
				}
			}
			first += len(cells)
		}
	}
	return familyWins
}

// buildPaths selects once per device class, before any worker is bound.
func buildPaths(config *layout.ForwardModuleConfig) error {
	joint := &config.ClassifierCore.Joint
	paths, ok := shmalloc.AllocArray[layout.ForwardPath](&config.CpModule.Entity.MemoryContext, uint64(joint.VDim))
	if !ok {
		return fmt.Errorf("allocate forward paths: %w", shmalloc.ErrNoMemory)
	}
	config.Paths.Set(&paths[0])
	config.PathCount = joint.VDim

	decoder := &config.FilterVlan.RuleMap
	rules := unsafe.Slice(decoder.Values.Get(), decoder.Size)
	base := networkPath(config)
	flat := base == layout.ForwardNoNetworks
	destination := base == layout.ForwardNet6 && config.ClassifierNet6.Joint.VDim == 1
	var overrides []bool
	if flat || destination {
		overrides = familyOverrides(config, rules)
	}

	// Start with the narrowest path valid for the first VLAN. Each
	// different class can only widen it, at most to the network path.
	// An extent boundary need not be a row boundary.
	var first uint32
	var path layout.ForwardPath
	var device, vlan int
	for cells := range sdk.VSliceExtents((*shm.VSlice[uint32])(unsafe.Pointer(&joint.Values))) {
		for len(cells) != 0 {
			if vlan == 0 {
				first = cells[0]
				switch {
				case rules[first] == 0, flat && !overrides[first]:
					path = layout.ForwardConstant
				case destination && !overrides[first]:
					path = layout.ForwardDst6
				default:
					path = base
				}
			}
			count := min(len(cells), vlanDomain-vlan)
			if path != base {
				for _, core := range cells[:count] {
					if core == first {
						continue
					}
					if !flat || overrides[core] {
						path = base
						break
					}
					if rules[core] != rules[first] {
						path = layout.ForwardL2
					}
				}
			}
			cells = cells[count:]
			vlan += count
			if vlan == vlanDomain {
				paths[device] = path
				device++
				vlan = 0
			}
		}
	}
	return nil
}
