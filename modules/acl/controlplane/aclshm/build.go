//go:build linux && (amd64 || arm64)

package aclshm

import (
	"errors"
	"fmt"
	"net/netip"
	"time"
	"unsafe"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// moduleType is the dataplane module an ACL configuration configures.
const moduleType = "acl"

// configSize is the size of the block an ACL configuration takes from its
// agent.
const configSize = unsafe.Sizeof(layout.AclModuleConfig{})

// targetSize is the size of one rule's target.
const targetSize = unsafe.Sizeof(layout.AclTarget{})

// maxActions is the count of actions a target holds (ACL_MAX_ACTIONS).
const maxActions = len(layout.AclTarget{}.Actions)

// The object types of the fwstate maps a configuration links.
const (
	fwstateMapV4 = "fwstate_map_v4"
	fwstateMapV6 = "fwstate_map_v6"
)

// The plain classifier expands each IP protocol number across all 256 low bytes.
// The other line attributes each span one byte.
const (
	lineDomain  = 0x100
	plainDomain = 0x10000
)

// rulesRegistry is the tag of the runtime counter registry the per-rule
// counters live in.
const rulesRegistry = "rules"

// ruleCounterSize is the count of values a per-rule counter holds.
const ruleCounterSize = 2

// ErrInvalidRule marks a rule the configuration cannot take.
var ErrInvalidRule = errors.New("invalid acl rule")

// ModuleCounter is a counter every ACL configuration registers in its
// module counter registry.
type ModuleCounter struct {
	Name string
	// Size is the count of values the counter holds.
	Size uint64
}

// ModuleCounters are the counters every ACL configuration registers in its
// module counter registry, in registration order.
var ModuleCounters = []ModuleCounter{
	{Name: "acl_no_match", Size: 1},
	{Name: "acl_action_allow", Size: 1},
	{Name: "acl_action_deny", Size: 1},
	{Name: "acl_action_check_pass", Size: 1},
	{Name: "acl_action_check_miss", Size: 1},
	{Name: "acl_action_create_state", Size: 1},
	{Name: "acl_action_invalid", Size: 1},
	{Name: "acl_action_non_term", Size: 1},
	{Name: "acl_sync_sent", Size: 2},
	{Name: "acl_sync_overflow", Size: 1},
}

// moduleCounterIDs returns where a configuration keeps the index of each
// module counter, in the order of the module counters.
func moduleCounterIDs(config *layout.AclModuleConfig) []*uint64 {
	return []*uint64{
		&config.NoMatchCounterId,
		&config.ActionAllowCounterId,
		&config.ActionDenyCounterId,
		&config.ActionCheckPassCounterId,
		&config.ActionCheckMissCounterId,
		&config.ActionCreateStateCounterId,
		&config.ActionInvalidCounterId,
		&config.ActionNonTermCounterId,
		&config.SyncSentCounterId,
		&config.SyncOverflowCounterId,
	}
}

// targetActions are the actions the dataplane runs, by the rule action
// kind they come from.
var targetActions = map[uint32]uint64{
	ActionAllow:       layout.AclActionAllow,
	ActionDeny:        layout.AclActionDeny,
	ActionCount:       layout.AclActionCount,
	ActionCheckState:  layout.AclActionCheckState,
	ActionCreateState: layout.AclActionCreateState,
	ActionLog:         layout.AclActionLog,
}

// NewConfig builds an ACL configuration of the rules in the agent's
// memory.
//
// The configuration matches packets against the rules, first match
// winning, and links the fwstate maps of the names given, none for an
// empty name.
// The module name and every rule are checked before anything is
// allocated: a rule with too many actions or an unknown action kind is
// refused as an invalid rule, and a module, counter, device or map name
// its field cannot hold whole as an invalid name. A later failure destroys
// what the build took, the block included, and unlinks its memory
// contexts; an exhausted agent fails with the allocator's out-of-memory
// error.
func NewConfig(owner *agent.Agent, name string, rules []ACLRule, fw4MapName, fw6MapName string) (_ *layout.CpModule, err error) {
	return newConfig(owner, moduleType, name, rules, fw4MapName, fw6MapName)
}

// NewPolicy compiles a private classifier without requiring a standalone ACL module.
func NewPolicy(owner *agent.Agent, parentType, name string, rules []ACLRule) (*layout.CpModule, error) {
	return newConfig(owner, parentType, name, rules, "", "")
}

func newConfig(owner *agent.Agent, ownerType, name string, rules []ACLRule, fw4MapName, fw6MapName string) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames(ownerType, name); err != nil {
		return nil, err
	}
	if err := CheckRequest(rules, fw4MapName, fw6MapName); err != nil {
		return nil, fmt.Errorf("acl module %q: %w", name, err)
	}

	context := &owner.Agent.MemoryContext
	config := (*layout.AclModuleConfig)(shmalloc.ContextAlloc(context, configSize))
	if config == nil {
		return nil, fmt.Errorf("allocate acl module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*config = layout.AclModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, ownerType, name); err != nil {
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

	if ownerType != moduleType {
		// Embedded policies have no independent dataplane mount.
		config.CpModule.Entity.Vmaps.PageSize = 0
	}
	config.V4ObjectLinkIdx = layout.AclObjectLinkNone
	config.V6ObjectLinkIdx = layout.AclObjectLinkNone
	ids := moduleCounterIDs(config)
	for idx, counter := range ModuleCounters {
		id, err := cpconfig.RegisterCounter(&config.CpModule.CounterRegistry, counter.Name, counter.Size)
		if err != nil {
			return nil, fmt.Errorf("register counter %q of acl module %q: %w", counter.Name, name, err)
		}
		*ids[idx] = id
	}

	if err := compileRules(config, rules, fw4MapName, fw6MapName); err != nil {
		return nil, fmt.Errorf("compile acl module %q: %w", name, err)
	}
	return &config.CpModule, nil
}

// CheckActionCount checks the target capacity before allocating action storage.
func CheckActionCount(ruleIndex, count int) error {
	if count > maxActions {
		return fmt.Errorf("%w: rule %d holds %d actions, at most %d", ErrInvalidRule, ruleIndex, count, maxActions)
	}
	return nil
}

// CheckRequest refuses rules and map names the build cannot take, before
// it allocates anything.
func CheckRequest(rules []ACLRule, fw4MapName, fw6MapName string) error {
	for idx := range rules {
		rule := &rules[idx]
		if err := CheckActionCount(idx, len(rule.Actions)); err != nil {
			return err
		}
		for _, action := range rule.Actions {
			if _, ok := targetActions[action.Kind]; !ok {
				return fmt.Errorf("%w: rule %d: unknown action kind %d", ErrInvalidRule, idx, action.Kind)
			}
		}
		if err := rule.ValidateKind(); err != nil {
			return fmt.Errorf("%w: rules[%d]: %w", ErrInvalidRule, idx, err)
		}
		if err := validateTransports(rule.Transports); err != nil {
			return fmt.Errorf("%w: rules[%d]: %w", ErrInvalidRule, idx, err)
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
	if err := cpconfig.CheckLinkedObjectNames(fwstateMapV4, fw4MapName); err != nil {
		return err
	}
	return cpconfig.CheckLinkedObjectNames(fwstateMapV6, fw6MapName)
}

// compileRules compiles the rules into a configuration with its module
// counters registered.
//
// It links the devices of the rules in rule order, writes the targets and
// their counters, builds the l2, IPv4 and IPv6 classifiers and filters
// within the timed span, and links the fwstate maps last. A failure
// leaves what it built for the destroy.
func compileRules(config *layout.AclModuleConfig, rules []ACLRule, fw4MapName, fw6MapName string) error {
	module := &config.CpModule
	devices, err := linkDevices(module, rules)
	if err != nil {
		return err
	}
	if err := buildTargets(config, rules); err != nil {
		return err
	}

	set := newRuleset(rules, devices)
	start := time.Now()
	pruneShadowed(set.Rules, &set.Has4, func(item *rule) ([]netip.Prefix, []netip.Prefix) {
		return item.Dst4, item.Src4
	}, network4)
	pruneShadowed(set.Rules, &set.Has6, func(item *rule) ([]classify.Net6Network, []classify.Net6Network) {
		return item.Dst6, item.Src6
	}, network6)
	if err := buildL2(config, set); err != nil {
		return fmt.Errorf("init filter_l2: %w", err)
	}
	if err := buildIP4(config, set); err != nil {
		return fmt.Errorf("init filter_ip4: %w", err)
	}
	if err := buildIP6(config, set); err != nil {
		return fmt.Errorf("init filter_ip6: %w", err)
	}
	config.CompilationTimeNs = uint64(time.Since(start).Nanoseconds())

	if fw4MapName != "" {
		if config.V4ObjectLinkIdx, err = cpconfig.LinkObject(module, fwstateMapV4, fw4MapName); err != nil {
			return fmt.Errorf("link %s %q: %w", fwstateMapV4, fw4MapName, err)
		}
	}
	if fw6MapName != "" {
		if config.V6ObjectLinkIdx, err = cpconfig.LinkObject(module, fwstateMapV6, fw6MapName); err != nil {
			return fmt.Errorf("link %s %q: %w", fwstateMapV6, fw6MapName, err)
		}
	}
	return nil
}

// linkDevices links every device a rule names to the module, in rule
// order, and returns the indexes of each rule's devices.
func linkDevices(module *layout.CpModule, rules []ACLRule) ([][]uint32, error) {
	devices := make([][]uint32, len(rules))
	count := 0
	for idx := range rules {
		count += len(rules[idx].Devices)
	}
	ids := make([]uint32, count)
	for idx := range rules {
		devices[idx] = takeValues(&ids, len(rules[idx].Devices))
		for pos, device := range rules[idx].Devices {
			id, err := cpconfig.LinkDevice(module, device.Name)
			if err != nil {
				return nil, fmt.Errorf("link device %q of rule %d: %w", device.Name, idx, err)
			}
			devices[idx][pos] = uint32(id)
		}
	}
	return devices, nil
}

// buildTargets writes the target of every checked rule: its actions and
// its counter in the module's runtime registry of per-rule counters.
//
// A rule without a counter name counts under "rule <index>".
func buildTargets(config *layout.AclModuleConfig, rules []ACLRule) error {
	module := &config.CpModule
	context := &module.Entity.MemoryContext
	if len(rules) > 0 {
		size := targetSize * uintptr(len(rules))
		block := shmalloc.ContextAlloc(context, size)
		if block == nil {
			return fmt.Errorf("allocate targets: %w", shmalloc.ErrNoMemory)
		}
		clear(unsafe.Slice((*byte)(block), size))
		config.Targets.Set((*layout.AclTarget)(block))
	}
	config.TargetCount = uint64(len(rules))

	registry, index, err := cpconfig.ModuleCounterRegistry(module, rulesRegistry)
	if err != nil {
		return err
	}
	config.RulesRegistryIdx = index

	targets := unsafe.Slice(config.Targets.Get(), len(rules))
	for idx := range rules {
		rule := &rules[idx]
		for action, item := range rule.Actions {
			targets[idx].Actions[action] = targetActions[item.Kind]
		}
		targets[idx].ActionCount = uint64(len(rule.Actions))

		counter := rule.Counter
		if counter == "" {
			counter = fmt.Sprintf("rule %d", idx)
		}
		if targets[idx].CounterId, err = cpconfig.RegisterCounter(registry, counter, ruleCounterSize); err != nil {
			return fmt.Errorf("register counter %q of rule %d: %w", counter, idx, err)
		}
	}
	return nil
}

// ruleset is the rules as the classifier attributes read them, with the
// projections the paths select.
type ruleset struct {
	Rules []rule
	// Only declared L2 rules bypass network matching. IP projections
	// require both address sets of the same family.
	L2, Has4, Has6 projection
	// Plain, TCP, UDP and ICMP hold the rules of each path.
	Plain, TCP, UDP, ICMP projection
	// PortsRestricted holds the TCP and UDP rules restricting a port
	// side; TCPVacuous and UDPVacuous the rest of each path.
	PortsRestricted, TCPVacuous, UDPVacuous projection
}

// projection is the rules of a ruleset a path selects, one membership flag
// a rule, and how many it holds.
type projection struct {
	Members []bool
	Count   uint64
}

// Set records whether a rule belongs to the projection.
func (m *projection) Set(idx int, member bool) {
	m.Members[idx] = member
	if member {
		m.Count++
	}
}

// rule is one rule as the classifier attributes read it.
type rule struct {
	Devices            []uint32
	Src4, Dst4         []netip.Prefix
	Src6, Dst6         []classify.Net6Network
	IPProto            []classify.LineRange
	PlainIPProto       []classify.LineRange
	TCPFlags           []classify.LineRange
	ICMPv4Types        []classify.LineRange
	ICMPv6Types        []classify.LineRange
	SrcPorts, DstPorts []classify.PortRange
	Fragment           classify.Fragment
}

// takeValues gives one rule a disjoint part of a ruleset's storage.
func takeValues[T any](storage *[]T, count int) []T {
	values := (*storage)[:count:count]
	*storage = (*storage)[count:]
	return values
}

// newRuleset converts the rules, with the indexes of their linked
// devices, into the attributes the classifiers compile and the projections
// the paths select.
func newRuleset(rules []ACLRule, devices [][]uint32) *ruleset {
	set := &ruleset{Rules: make([]rule, len(rules))}
	for _, item := range []*projection{
		&set.L2, &set.Has4, &set.Has6, &set.Plain, &set.TCP, &set.UDP, &set.ICMP,
		&set.PortsRestricted, &set.TCPVacuous, &set.UDPVacuous,
	} {
		item.Members = make([]bool, len(rules))
	}
	var prefixes, networks, ports int
	for idx := range rules {
		source := &rules[idx]
		prefixes += len(source.Src4s) + len(source.Dst4s)
		networks += len(source.Src6s) + len(source.Dst6s)
		ports += len(source.SrcPortRanges) + len(source.DstPortRanges)
	}
	ip4 := make([]netip.Prefix, prefixes)
	ip6 := make([]classify.Net6Network, networks)
	ranges := make([]classify.PortRange, ports)
	var lines []classify.LineRange
	for idx := range rules {
		source := &rules[idx]
		converted := &set.Rules[idx]
		converted.Devices = devices[idx]
		converted.Src4 = takeValues(&ip4, len(source.Src4s))
		for pos, network := range source.Src4s {
			converted.Src4[pos] = network.Prefix()
		}
		converted.Dst4 = takeValues(&ip4, len(source.Dst4s))
		for pos, network := range source.Dst4s {
			converted.Dst4[pos] = network.Prefix()
		}
		converted.Src6 = takeValues(&ip6, len(source.Src6s))
		for pos, network := range source.Src6s {
			converted.Src6[pos] = classify.Net6Network{Addr: network.Network().Addr().As16(), Mask: network.Network().Mask().As16()}
		}
		converted.Dst6 = takeValues(&ip6, len(source.Dst6s))
		for pos, network := range source.Dst6s {
			converted.Dst6[pos] = classify.Net6Network{Addr: network.Network().Addr().As16(), Mask: network.Network().Mask().As16()}
		}
		converted.SrcPorts = portRanges(&ranges, source.SrcPortRanges)
		converted.DstPorts = portRanges(&ranges, source.DstPortRanges)
		converted.Fragment = fragment(source.Fragment)
		restricted := !portSideAny(converted.SrcPorts) || !portSideAny(converted.DstPorts)

		flags := converted.SetTransport(source, &lines)
		set.L2.Set(idx, source.Kind == RuleKindL2)
		set.Has4.Set(idx, len(converted.Src4) > 0 && len(converted.Dst4) > 0)
		set.Has6.Set(idx, len(converted.Src6) > 0 && len(converted.Dst6) > 0)
		set.Plain.Set(idx, flags.Plain)
		set.TCP.Set(idx, flags.TCP)
		set.UDP.Set(idx, flags.UDP)
		set.ICMP.Set(idx, flags.ICMP)
		set.PortsRestricted.Set(idx, (flags.TCP || flags.UDP) && restricted)
		set.TCPVacuous.Set(idx, flags.TCP && !restricted)
		set.UDPVacuous.Set(idx, flags.UDP && !restricted)
	}
	return set
}

// L3 uses the plain classifier even for TCP and UDP. L4 always goes
// through the header-specific paths, including when both ports are wildcards.
func (m *rule) SetTransport(source *ACLRule, lines *[]classify.LineRange) pathFlags {
	switch source.Kind {
	case RuleKindL3:
		for _, span := range source.ProtoRanges {
			m.IPProto = append(m.IPProto, classify.LineRange{From: uint32(span.From), To: uint32(span.To)})
		}
		m.PlainIPProto = wholeByteSpans(m.IPProto)
		return pathFlags{Plain: len(m.IPProto) != 0}
	case RuleKindL4:
		// Four protocols and three byte sets with alternating bits are
		// the most ranges one rule can produce. Keep earlier rules in
		// their blocks instead of copying them on each growth.
		const maxRanges = 4 + 3*len(byteSet{})/2
		const rangesPerBlock = 1024
		if cap(*lines)-len(*lines) < maxRanges {
			*lines = make([]classify.LineRange, 0, rangesPerBlock)
		}
		set := collectTransports(source.Transports)
		m.IPProto = set.Protocols(lines)
		m.TCPFlags = set.TCPFlags.Ranges(lines)
		m.ICMPv4Types = set.ICMPv4Types.Ranges(lines)
		m.ICMPv6Types = set.ICMPv6Types.Ranges(lines)
		ports := len(m.SrcPorts) != 0 && len(m.DstPorts) != 0
		return pathFlags{
			TCP:  ports && len(m.TCPFlags) != 0,
			UDP:  ports && set.UDP,
			ICMP: len(m.ICMPv4Types)+len(m.ICMPv6Types) != 0,
		}
	default:
		return pathFlags{}
	}
}

// wholeByteSpans returns the whole transport byte spans of the
// protocol byte intervals: every protocol of the span with its byte
// unconstrained, the encoding the plain path resolves fragments
// through.
func wholeByteSpans(spans []classify.LineRange) []classify.LineRange {
	out := make([]classify.LineRange, len(spans))
	for idx, span := range spans {
		out[idx] = classify.LineRange{
			From: span.From << 8,
			To:   span.To<<8 | 0xff,
		}
	}
	return out
}

// portRanges returns port ranges as the port compile takes them.
func portRanges(storage *[]classify.PortRange, ranges filter.PortRanges) []classify.PortRange {
	out := takeValues(storage, len(ranges))
	for idx, span := range ranges {
		out[idx] = classify.PortRange(span)
	}
	return out
}

// fragment returns the fragment constraint the fragment compile takes; a
// value outside the known ones matches any packet.
func fragment(value filter.Fragment) classify.Fragment {
	switch value {
	case filter.FragmentNone:
		return classify.FragmentNone
	case filter.FragmentFrag:
		return classify.FragmentFrag
	default:
		return classify.FragmentAny
	}
}

// portSideAny reports whether a port side is vacuous: a first range
// spanning the whole domain, as the port compile judges it. An empty
// side matches nothing, so it always counts as restricted.
func portSideAny(ranges []classify.PortRange) bool {
	return len(ranges) > 0 && ranges[0].To-ranges[0].From == 65535
}

// Devices returns the device attribute rules of a projection.
func (m *ruleset) Devices(members []bool) []classify.DeviceRule {
	out := make([]classify.DeviceRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.DeviceRule{IDs: m.Rules[idx].Devices, Absent: !members[idx]}
	}
	return out
}

// Net4s returns one side's IPv4 network rules of a projection.
func (m *ruleset) Net4s(members []bool, side func(*rule) []netip.Prefix) []classify.Net4Rule {
	out := make([]classify.Net4Rule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.Net4Rule{Prefixes: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

// Net6s returns one side's IPv6 network rules of a projection.
func (m *ruleset) Net6s(members []bool, side func(*rule) []classify.Net6Network) []classify.Net6Rule {
	out := make([]classify.Net6Rule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.Net6Rule{Networks: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

// Lines returns the line attribute rules of a projection.
func (m *ruleset) Lines(members []bool, side func(*rule) []classify.LineRange) []classify.LineRule {
	out := make([]classify.LineRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.LineRule{Ranges: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

// ICMPLines returns the rules for one ICMP protocol. It marks rules without
// a type range as absent because the family has no applicable type condition.
func (m *ruleset) ICMPLines(protocol uint8) []classify.LineRule {
	lines := make([]classify.LineRule, len(m.Rules))
	for idx := range m.Rules {
		var types []classify.LineRange
		switch protocol {
		case ipProtoICMPv4:
			types = m.Rules[idx].ICMPv4Types
		case ipProtoICMPv6:
			types = m.Rules[idx].ICMPv6Types
		}
		lines[idx] = classify.LineRule{Ranges: types, Absent: len(types) == 0}
	}
	return lines
}

// Ports returns one side's port rules of a projection.
func (m *ruleset) Ports(members []bool, side func(*rule) []classify.PortRange) []classify.PortRule {
	out := make([]classify.PortRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.PortRule{Ranges: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

// Fragments returns the fragment attribute rules of a projection.
func (m *ruleset) Fragments(members []bool) []classify.FragmentRule {
	out := make([]classify.FragmentRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.FragmentRule{Fragment: m.Rules[idx].Fragment, Absent: !members[idx]}
	}
	return out
}

// buildL2 builds the l2 classifier and filter: the device attribute over
// the rules without networks, decoded straight into the rule map.
func buildL2(config *layout.AclModuleConfig, set *ruleset) error {
	context := &config.CpModule.Entity.MemoryContext
	device, err := classify.CompileDevice(set.Devices(set.L2.Members))
	if err != nil {
		return err
	}
	if err := device.Commit(&config.ClassifierL2.DevAttr, context, "l2:device"); err != nil {
		return err
	}
	config.FilterRuleCountL2 = set.L2.Count
	return device.Stage().Decode(set.L2.Members, &config.FilterL2.RuleMap, context, "l2:rules")
}

// buildIP4 commits the IPv4 lookups once every path has contributed.
func buildIP4(config *layout.AclModuleConfig, set *ruleset) error {
	context := &config.CpModule.Entity.MemoryContext
	classifier := &config.ClassifierCore4
	device, err := classify.CompileDevice(set.Devices(set.Has4.Members))
	if err != nil {
		return err
	}
	if err := device.Commit(&classifier.DevAttr, context, "ip4:device"); err != nil {
		return err
	}
	src, err := classify.CompileNet4(set.Net4s(set.Has4.Members, func(item *rule) []netip.Prefix { return item.Src4 }))
	if err != nil {
		return err
	}
	dst, err := classify.CompileNet4(set.Net4s(set.Has4.Members, func(item *rule) []netip.Prefix { return item.Dst4 }))
	if err != nil {
		return err
	}
	source, destination, err := buildFamily(&config.CpModule, set, device.Stage(), src.Stage(), dst.Stage(), paths4(config), coreTables{
		Prefix:     "ip4",
		Members:    set.Has4.Members,
		IPProto:    &classifier.IpprotoAttr,
		Nets:       &classifier.NetsJoint,
		Mid:        &classifier.MidJoint,
		Proto:      &classifier.ProtoJoint,
		Fragment:   &config.ClassifierFrag4.FragAttr,
		PlainProto: &config.ClassifierPlain4.IpprotoAttr,
		PlainMid:   &config.FilterIp4.PlainProtoJoint,
		Root:       &config.FilterIp4.RootJoint,
		PlainCount: &config.FilterRuleCountIp4,
	})
	if err != nil {
		return err
	}
	if err := src.CommitMerged(&classifier.Net4SrcAttr, &config.CpModule.Entity, "ip4:net4_src", source); err != nil {
		return err
	}
	return dst.CommitMerged(&classifier.Net4DstAttr, &config.CpModule.Entity, "ip4:net4_dst", destination)
}

// buildIP6 commits the IPv6 lookups once every path has contributed.
func buildIP6(config *layout.AclModuleConfig, set *ruleset) error {
	context := &config.CpModule.Entity.MemoryContext
	classifier := &config.ClassifierCore6
	device, err := classify.CompileDevice(set.Devices(set.Has6.Members))
	if err != nil {
		return err
	}
	if err := device.Commit(&classifier.DevAttr, context, "ip6:device"); err != nil {
		return err
	}
	src, err := classify.PrepareNet6(
		set.Net6s(set.Has6.Members, func(item *rule) []classify.Net6Network { return item.Src6 }),
		&classifier.Net6SrcAttr, &config.CpModule.Entity, "ip6:net6_src",
	)
	if err != nil {
		return err
	}
	dst, err := classify.PrepareNet6(
		set.Net6s(set.Has6.Members, func(item *rule) []classify.Net6Network { return item.Dst6 }),
		&classifier.Net6DstAttr, &config.CpModule.Entity, "ip6:net6_dst",
	)
	if err != nil {
		return err
	}
	source, destination, err := buildFamily(&config.CpModule, set, device.Stage(), src.Stage(), dst.Stage(), paths6(config), coreTables{
		Prefix:     "ip6",
		Members:    set.Has6.Members,
		IPProto:    &classifier.IpprotoAttr,
		Nets:       &classifier.NetsJoint,
		Mid:        &classifier.MidJoint,
		Proto:      &classifier.ProtoJoint,
		Fragment:   &config.ClassifierFrag6.FragAttr,
		PlainProto: &config.ClassifierPlain6.IpprotoAttr,
		PlainMid:   &config.FilterIp6.PlainProtoJoint,
		Root:       &config.FilterIp6.RootJoint,
		PlainCount: &config.FilterRuleCountIp6,
	})
	if err != nil {
		return err
	}
	if err := src.Commit(source); err != nil {
		return err
	}
	if err := dst.Commit(destination); err != nil {
		return err
	}
	return classify.ProjectColumns(&classifier.NetsJoint, &classifier.MidJoint,
		&classifier.DstMid, &config.CpModule.Entity, "ip6:dst_mid")
}

// coreTables are where a family's core classifier and plain filter go.
type coreTables struct {
	Prefix     string
	Members    []bool
	IPProto    *layout.ClassifyAttrLine
	Nets       *layout.ValueTable
	Mid        *layout.ValueTable
	Proto      *layout.ValueTable
	Fragment   *layout.ClassifyAttrIpfrag
	PlainProto *layout.ClassifyAttrLine
	PlainMid   *layout.ValueTable
	Root       *layout.ValueTable
	PlainCount *uint64
}

// buildFamily determines which addresses are interchangeable after
// first-match priority has been resolved on every path.
func buildFamily(
	module *layout.CpModule, set *ruleset, device, src, dst *classify.Stage, paths pathTables, tables coreTables,
) ([]uint32, []uint32, error) {
	core, err := buildCore(&module.Entity.MemoryContext, &module.Entity, set, device, src, dst, tables)
	if err != nil {
		return nil, nil, err
	}
	if err := buildPaths(module, set, core, tables.Members, paths); err != nil {
		return nil, nil, fmt.Errorf("init the %s paths: %w", tables.Prefix, err)
	}

	// Keep original representatives so the downstream joints and rule
	// tables remain valid for every protocol and every device.
	representatives := coreRepresentatives(tables, paths)
	protocols := classify.RowRepresentatives(tables.Proto, representatives)
	networks := classify.ColumnRepresentatives(tables.Mid, protocols)
	source, destination := classify.MergeJoint(tables.Nets, networks)
	return source, destination, nil
}

// coreRepresentatives groups core values by the first rules they yield
// across every path, including misses.
//
// Each transport table already stores identical rows once. On the plain
// path each whole-byte protocol selects a row of fragment results.
func coreRepresentatives(tables coreTables, paths pathTables) []uint32 {
	fragments := classify.RowRepresentatives(tables.Root, nil)
	plain := classify.RowRepresentatives(tables.PlainMid, fragments)
	return classify.IntersectClasses(
		plain,
		classify.RuleClasses(paths.TCPRoot),
		classify.RuleClasses(paths.UDPRoot),
		classify.RuleClasses(paths.ICMPRoot),
		classify.RuleClasses(paths.TCPVac),
		unsafe.Slice(paths.UDPVacMap.Values.Get(), paths.UDPVacMap.Size),
	)
}

// buildCore builds a family's core and its plain filter, and returns the
// core's stage.
//
// The core joins the devices, the networks and the protocols. The plain
// rules' whole byte protocols join onto it, the fragment attribute of the
// plain rules onto that into the plain filter's root, which is decoded in
// place over the plain rules, so a lookup of the root yields the rule.
// The joints' cells are virtual slices of the entity.
func buildCore(context *layout.MemoryContext, entity *layout.CpEntity, set *ruleset, device, src, dst *classify.Stage, tables coreTables) (*classify.Stage, error) {
	nets, err := src.Join(dst, tables.Nets, entity, tables.Prefix+":nets_joint")
	if err != nil {
		return nil, err
	}
	mid, err := device.Join(nets, tables.Mid, entity, tables.Prefix+":mid_joint")
	if err != nil {
		return nil, err
	}
	ipproto, err := classify.CompileLine(set.Lines(tables.Members, func(item *rule) []classify.LineRange { return item.IPProto }), lineDomain)
	if err != nil {
		return nil, err
	}
	if err := ipproto.Commit(tables.IPProto, context, tables.Prefix+":ipproto"); err != nil {
		return nil, err
	}
	core, err := mid.Join(ipproto.Stage(), tables.Proto, entity, tables.Prefix+":proto_joint")
	if err != nil {
		return nil, err
	}

	plainProto, err := classify.CompileLine(set.Lines(set.Plain.Members, func(item *rule) []classify.LineRange { return item.PlainIPProto }), plainDomain)
	if err != nil {
		return nil, err
	}
	if err := plainProto.Commit(tables.PlainProto, context, tables.Prefix+":plain_ipproto"); err != nil {
		return nil, err
	}
	plainMid, err := core.Join(plainProto.Stage(), tables.PlainMid, entity, tables.Prefix+":plain_proto_joint")
	if err != nil {
		return nil, err
	}
	fragment, err := classify.CompileFragment(set.Fragments(set.Plain.Members))
	if err != nil {
		return nil, err
	}
	if err := fragment.Commit(tables.Fragment, entity, tables.Prefix+":ipfrag"); err != nil {
		return nil, err
	}
	root, err := plainMid.Join(fragment.Stage(), tables.Root, entity, tables.Prefix+":root_joint")
	if err != nil {
		return nil, err
	}
	*tables.PlainCount = set.Plain.Count
	if err := root.DecodeJoint(set.Plain.Members, tables.Root); err != nil {
		return nil, err
	}
	return core, nil
}

// pathTables are where a family's protocol paths go.
type pathTables struct {
	Prefix    string
	Ports     *layout.AclClassifierPorts
	TCP       *layout.AclClassifierTcp
	ICMP      *layout.AclClassifierIcmp
	ICMPProto uint8
	TCPRoot   *layout.RuleTable
	TCPCount  *uint64
	UDPRoot   *layout.RuleTable
	UDPCount  *uint64
	ICMPRoot  *layout.RuleTable
	ICMPCount *uint64
	TCPVac    *layout.RuleTable
	UDPVacMap *layout.Vline
}

// paths4 returns where the IPv4 protocol paths go.
func paths4(config *layout.AclModuleConfig) pathTables {
	return pathTables{
		Prefix:    "ip4",
		Ports:     &config.ClassifierPorts4,
		TCP:       &config.ClassifierTcp4,
		ICMP:      &config.ClassifierIcmp4,
		ICMPProto: ipProtoICMPv4,
		TCPRoot:   &config.FilterIp4Tcp.RootJoint,
		TCPCount:  &config.FilterRuleCountIp4Tcp,
		UDPRoot:   &config.FilterIp4Udp.RootJoint,
		UDPCount:  &config.FilterRuleCountIp4Udp,
		ICMPRoot:  &config.FilterIp4Icmp.RootJoint,
		ICMPCount: &config.FilterRuleCountIp4Icmp,
		TCPVac:    &config.FilterIp4Tcp.VacJoint,
		UDPVacMap: &config.FilterIp4Udp.VacRuleMap,
	}
}

// paths6 returns where the IPv6 protocol paths go.
func paths6(config *layout.AclModuleConfig) pathTables {
	return pathTables{
		Prefix:    "ip6",
		Ports:     &config.ClassifierPorts6,
		TCP:       &config.ClassifierTcp6,
		ICMP:      &config.ClassifierIcmp6,
		ICMPProto: ipProtoICMPv6,
		TCPRoot:   &config.FilterIp6Tcp.RootJoint,
		TCPCount:  &config.FilterRuleCountIp6Tcp,
		UDPRoot:   &config.FilterIp6Udp.RootJoint,
		UDPCount:  &config.FilterRuleCountIp6Udp,
		ICMPRoot:  &config.FilterIp6Icmp.RootJoint,
		ICMPCount: &config.FilterRuleCountIp6Icmp,
		TCPVac:    &config.FilterIp6Tcp.VacJoint,
		UDPVacMap: &config.FilterIp6Udp.VacRuleMap,
	}
}

// buildPaths compiles the local transport attributes, then combines
// them with the network core in original rule order.
func buildPaths(module *layout.CpModule, set *ruleset, core *classify.Stage, family []bool, tables pathTables) error {
	context := &module.Entity.MemoryContext
	name := func(role string) string { return tables.Prefix + ":" + role }

	// Rules absent from this family cannot distinguish its ports or flags.
	restricted := make([]bool, len(set.Rules))
	tcp := make([]bool, len(set.Rules))
	for idx, present := range family {
		restricted[idx] = present && set.PortsRestricted.Members[idx]
		tcp[idx] = present && set.TCP.Members[idx]
	}
	src := classify.CompilePort(set.Ports(restricted, func(item *rule) []classify.PortRange { return item.SrcPorts }))
	if err := src.Commit(&tables.Ports.SrcAttr, context, name("src_port")); err != nil {
		return err
	}
	dst := classify.CompilePort(set.Ports(restricted, func(item *rule) []classify.PortRange { return item.DstPorts }))
	if err := dst.Commit(&tables.Ports.DstAttr, context, name("dst_port")); err != nil {
		return err
	}
	ports, err := src.Stage().Join(dst.Stage(), &tables.Ports.Joint, &module.Entity, name("ports_joint"))
	if err != nil {
		return err
	}

	flags, err := classify.CompileLine(set.Lines(tcp, func(item *rule) []classify.LineRange { return item.TCPFlags }), lineDomain)
	if err != nil {
		return err
	}
	if err := flags.Commit(&tables.TCP.FlagsAttr, context, name("tcp_flags")); err != nil {
		return err
	}
	types, err := classify.CompileLine(set.ICMPLines(tables.ICMPProto), lineDomain)
	if err != nil {
		return err
	}
	if err := types.Commit(&tables.ICMP.TypeAttr, context, name("icmp_type")); err != nil {
		return err
	}
	*tables.ICMPCount = set.ICMP.Count
	*tables.TCPCount = set.TCP.Count
	*tables.UDPCount = set.UDP.Count

	// At offset zero the core has already matched the entire plain
	// protocol range. Later fragments use the plain filter alone.
	plain := make([]bool, len(family))
	tcpAny := make([]bool, len(family))
	var whole, tcpPorts, tcpFlags, udpPorts, icmp, tcpVac []uint32
	for idx, present := range family {
		if !present {
			continue
		}
		item := &set.Rules[idx]
		id := uint32(idx)
		if set.Plain.Members[idx] && item.Fragment != classify.FragmentFrag {
			whole = append(whole, id)
			plain[idx] = true
		}
		allFlags := len(item.TCPFlags) == 1 && item.TCPFlags[0].From == 0 && item.TCPFlags[0].To == 255
		if tcp[idx] && restricted[idx] {
			if allFlags {
				tcpPorts = append(tcpPorts, id)
			} else {
				tcpFlags = append(tcpFlags, id)
			}
		}
		if set.TCPVacuous.Members[idx] {
			tcpVac = append(tcpVac, id)
			tcpAny[idx] = allFlags
		}
		if set.UDP.Members[idx] && restricted[idx] {
			udpPorts = append(udpPorts, id)
		}
		if set.ICMP.Members[idx] {
			icmp = append(icmp, id)
		}
	}

	// Separate port-independent rules so each network fallback can
	// share the same wide row of port decisions.
	const (
		networkNode = iota
		portNode
		flagNode
		udpNode
		icmpNode
		flagOnlyNode
	)
	tree, err := classify.CompileTree([]classify.TreeNode{
		networkNode:  {Parent: -1, Stage: core, Ends: whole},
		portNode:     {Parent: networkNode, Stage: ports, Ends: tcpPorts, Before: tcpAny},
		flagNode:     {Parent: portNode, Stage: flags.Stage(), Ends: tcpFlags},
		udpNode:      {Parent: networkNode, Stage: ports, Ends: udpPorts, Before: set.UDPVacuous.Members},
		icmpNode:     {Parent: networkNode, Stage: types.Stage(), Ends: icmp},
		flagOnlyNode: {Parent: networkNode, Stage: flags.Stage(), Ends: tcpVac},
	})
	if err != nil {
		return err
	}
	paths := []classify.TreePath{
		{
			Kind: flagNode, Root: tables.TCPRoot, Name: name("tcp_root_joint"),
			Leaf: &tables.TCP.FlagsJoint, LeafName: name("flags_joint"),
		},
		{Kind: udpNode, Root: tables.UDPRoot, Name: name("udp_root_joint")},
		{Kind: icmpNode, Root: tables.ICMPRoot, Name: name("icmp_root_joint")},
	}
	if set.TCPVacuous.Count > 0 {
		paths = append(paths, classify.TreePath{
			Kind: flagOnlyNode, Root: tables.TCPVac, Name: name("tcp_vac_joint"), Bounded: true,
		})
	}
	if err := tree.CommitPaths(&module.Entity, paths...); err != nil {
		return err
	}
	if set.UDPVacuous.Count > 0 {
		transport, err := core.Before(plain)
		if err != nil {
			return err
		}
		return transport.Decode(set.UDPVacuous.Members, tables.UDPVacMap, context, name("udp_vac_rules"))
	}
	return nil
}
