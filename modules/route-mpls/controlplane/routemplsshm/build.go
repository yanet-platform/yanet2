//go:build linux && (amd64 || arm64)

package routemplsshm

import (
	"errors"
	"fmt"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// moduleType is the dataplane module a route-mpls configuration
// configures.
const moduleType = "route-mpls"

const (
	configSize  = unsafe.Sizeof(layout.RouteMplsModuleConfig{})
	targetSize  = unsafe.Sizeof(layout.RouteMplsTarget{})
	nexthopSize = unsafe.Sizeof(layout.RouteMplsNexthop{})
	slotSize    = unsafe.Sizeof(uint64(0))
)

// MaxMapSlots is the most slots one rule's selection map holds: a target
// and its map share one allocator block.
const MaxMapSlots = (uint64(layout.MemoryBlockAllocatorMaxSize) - uint64(targetSize)) / uint64(slotSize)

// routesRegistry is the tag of the runtime counter registry the
// per-nexthop counters live in, apart from the module's own counters.
const routesRegistry = "routes"

// A per-nexthop counter holds packets and bytes.
const nexthopCounterSize = 2

// ErrInvalidRule marks a ruleset the configuration cannot take.
var ErrInvalidRule = errors.New("invalid route-mpls rule")

// NewConfig builds a route-mpls configuration of the rules in the agent's
// memory.
//
// The first rule whose destination networks cover a packet's destination
// selects a nexthop by the packet hash over the rule's weighted selection
// map; the nexthop counts the packet and encapsulates it in its tunnel,
// or passes it on with no tunnel. The module name and every rule are
// checked before anything is allocated: an empty ruleset, a rule without
// nexthops, an unknown nexthop kind, a tunnel whose ends differ in family
// and weights over the selection map's slots are refused as an invalid
// rule, and a module or counter name its field cannot hold whole as an
// invalid name. A later failure destroys what the build took, the block
// included, and unlinks its memory contexts; an exhausted agent fails
// with the allocator's out-of-memory error.
func NewConfig(owner *agent.Agent, name string, rules []Rule) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return nil, err
	}
	if err := checkRules(rules); err != nil {
		return nil, fmt.Errorf("route-mpls module %q: %w", name, err)
	}

	context := &owner.Agent.MemoryContext
	config := (*layout.RouteMplsModuleConfig)(shmalloc.ContextAlloc(context, configSize))
	if config == nil {
		return nil, fmt.Errorf("allocate route-mpls module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*config = layout.RouteMplsModuleConfig{}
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
		return nil, fmt.Errorf("compile route-mpls module %q: %w", name, err)
	}
	return &config.CpModule, nil
}

// checkRules refuses rules the build cannot take, before it allocates
// anything.
//
// The weight sum is bounded as it grows, so a sum that would wrap is
// refused as one over the map's slots.
func checkRules(rules []Rule) error {
	if len(rules) == 0 {
		return fmt.Errorf("%w: no rules to install", ErrInvalidRule)
	}
	for idx := range rules {
		rule := &rules[idx]
		if len(rule.Nexthops) == 0 {
			return fmt.Errorf("%w: rule %d has no nexthops", ErrInvalidRule, idx)
		}
		var slots uint64
		for nexthopIdx := range rule.Nexthops {
			nexthop := &rule.Nexthops[nexthopIdx]
			if err := checkNexthop(nexthop); err != nil {
				return fmt.Errorf("rule %d nexthop %d: %w", idx, nexthopIdx, err)
			}
			if nexthop.Weight > MaxMapSlots-slots {
				return fmt.Errorf(
					"%w: nexthop weights of rule %d exceed the %d slots one selection map holds",
					ErrInvalidRule, idx, MaxMapSlots,
				)
			}
			slots += nexthop.Weight
		}
	}
	return nil
}

// checkNexthop refuses a nexthop of an unknown kind, a tunnel whose ends
// are not addresses of one family and a counter name a counter registry
// cannot hold whole.
func checkNexthop(nexthop *Nexthop) error {
	switch nexthop.Kind {
	case KindNone:
	case KindTun:
		source, destination := nexthop.Source, nexthop.Destination
		if !(source.Is4() && destination.Is4()) && !(source.Is6() && destination.Is6()) {
			return fmt.Errorf(
				"%w: tunnel source %v and destination %v are not addresses of one family",
				ErrInvalidRule, source, destination,
			)
		}
	default:
		return fmt.Errorf("%w: unknown nexthop kind %d", ErrInvalidRule, nexthop.Kind)
	}
	return cpconfig.CheckCounterName(nexthop.Counter)
}

// compileRules compiles checked rules into a configuration with its
// header initialised.
//
// It takes the "routes" counter registry, writes the targets in rule
// order, then builds the IPv4 and the IPv6 destination classifiers. A
// failure leaves what it built for the destroy.
func compileRules(config *layout.RouteMplsModuleConfig, rules []Rule) error {
	module := &config.CpModule
	registry, index, err := cpconfig.ModuleCounterRegistry(module, routesRegistry)
	if err != nil {
		return err
	}
	config.RoutesRegistryIdx = index

	context := &module.Entity.MemoryContext
	targets, ok := shmalloc.AllocArray[shm.Ptr[layout.RouteMplsTarget]](context, uint64(len(rules)))
	if !ok {
		return fmt.Errorf("allocate %d rule targets: %w", len(rules), shmalloc.ErrNoMemory)
	}
	clear(targets)
	config.Targets.Set(&targets[0])
	config.TargetCount = uint64(len(rules))

	for idx := range rules {
		if err := buildTarget(context, registry, &targets[idx], &rules[idx]); err != nil {
			return fmt.Errorf("rule %d: %w", idx, err)
		}
	}

	if err := buildIP4(config, rules); err != nil {
		return fmt.Errorf("compile the ip4 classifier: %w", err)
	}
	if err := buildIP6(config, rules); err != nil {
		return fmt.Errorf("compile the ip6 classifier: %w", err)
	}
	return nil
}

// targetBlockSize is the size of the block a target takes with its
// selection map of that many slots.
func targetBlockSize(slots uint64) uintptr {
	return targetSize + slotSize*uintptr(slots)
}

// buildTarget writes a rule's target into its slot: the selection map one
// slot per unit of weight, in nexthop order, and the nexthops, each with
// its counter in the "routes" registry, an equal name sharing one.
//
// The target and its nexthops are linked as soon as they are allocated,
// so a failure leaves them for the destroy.
func buildTarget(context *layout.MemoryContext, registry *layout.CounterRegistry, slot *shm.Ptr[layout.RouteMplsTarget], rule *Rule) error {
	var slots uint64
	for _, nexthop := range rule.Nexthops {
		slots += nexthop.Weight
	}
	size := targetBlockSize(slots)
	target := (*layout.RouteMplsTarget)(shmalloc.ContextAlloc(context, size))
	if target == nil {
		return fmt.Errorf("allocate a selection map of %d slots: %w", slots, shmalloc.ErrNoMemory)
	}
	clear(unsafe.Slice((*byte)(unsafe.Pointer(target)), size))
	target.NexthopMapSize = slots
	slot.Set(target)

	nexthops, ok := shmalloc.AllocArray[layout.RouteMplsNexthop](context, uint64(len(rule.Nexthops)))
	if !ok {
		return fmt.Errorf("allocate %d nexthops: %w", len(rule.Nexthops), shmalloc.ErrNoMemory)
	}
	clear(nexthops)
	target.Nexthops.Set(&nexthops[0])
	target.NexthopCount = uint64(len(rule.Nexthops))

	selection := target.NexthopMap(int(slots))
	position := 0
	for idx := range rule.Nexthops {
		source := &rule.Nexthops[idx]
		id, err := cpconfig.RegisterCounter(registry, source.Counter, nexthopCounterSize)
		if err != nil {
			return fmt.Errorf("register counter %q of nexthop %d: %w", source.Counter, idx, err)
		}
		nexthops[idx].CounterId = id
		writeTunnel(&nexthops[idx], source)
		for range source.Weight {
			selection[position] = uint64(idx)
			position++
		}
	}
	return nil
}

// writeTunnel writes a checked nexthop's type, tunnel ends and label.
//
// The IPv4 tunnel's source and destination take four bytes each of the
// nexthop's tunnel union, the IPv6 one's sixteen. A nexthop without a
// tunnel carries no label.
func writeTunnel(nexthop *layout.RouteMplsNexthop, source *Nexthop) {
	if source.Kind == KindNone {
		nexthop.Type = uint16(layout.RouteMplsNexthopTypeNone)
		return
	}
	tunnel := unsafe.Slice((*byte)(unsafe.Pointer(&nexthop.Anonymous8)), unsafe.Sizeof(nexthop.Anonymous8))
	if source.Source.Is4() {
		nexthop.Type = uint16(layout.RouteMplsNexthopTypeV4)
		copy(tunnel[0:4], source.Source.AsSlice())
		copy(tunnel[4:8], source.Destination.AsSlice())
	} else {
		nexthop.Type = uint16(layout.RouteMplsNexthopTypeV6)
		copy(tunnel[0:16], source.Source.AsSlice())
		copy(tunnel[16:32], source.Destination.AsSlice())
	}
	nexthop.MplsLabel = source.MPLSLabel
}

// buildIP4 compiles the IPv4 destination classifier: the network classes
// of the rules with IPv4 destinations, decoded into the first such rule
// covering each class.
//
// The rules without IPv4 destinations are absent from the projection and
// keep their rule indices, so the rule map holds indices into the
// targets.
func buildIP4(config *layout.RouteMplsModuleConfig, rules []Rule) error {
	context := &config.CpModule.Entity.MemoryContext
	classifier := &config.ClassifierIp4
	members := make([]bool, len(rules))
	net4s := make([]classify.Net4Rule, len(rules))
	for idx := range rules {
		members[idx] = len(rules[idx].Dst4s) > 0
		prefixes := make([]netip.Prefix, 0, len(rules[idx].Dst4s))
		for _, network := range rules[idx].Dst4s {
			prefixes = append(prefixes, network.Prefix())
		}
		net4s[idx] = classify.Net4Rule{Prefixes: prefixes, Absent: !members[idx]}
	}
	dst, err := classify.CompileNet4(net4s)
	if err != nil {
		return err
	}
	if err := dst.Commit(&classifier.DstAttr, context, &config.CpModule.Entity, "ip4:net4_dst"); err != nil {
		return err
	}
	return dst.Stage().Decode(members, &classifier.RuleMap, context, "ip4:rules")
}

// buildIP6 compiles the IPv6 destination classifier in the shape of the
// IPv4 one.
func buildIP6(config *layout.RouteMplsModuleConfig, rules []Rule) error {
	context := &config.CpModule.Entity.MemoryContext
	classifier := &config.ClassifierIp6
	members := make([]bool, len(rules))
	net6s := make([]classify.Net6Rule, len(rules))
	for idx := range rules {
		members[idx] = len(rules[idx].Dst6s) > 0
		networks := make([]classify.Net6Network, 0, len(rules[idx].Dst6s))
		for _, network := range rules[idx].Dst6s {
			networks = append(networks, classify.Net6Network{
				Addr: network.Network().Addr().As16(),
				Mask: network.Network().Mask().As16(),
			})
		}
		net6s[idx] = classify.Net6Rule{Networks: networks, Absent: !members[idx]}
	}
	dst, err := classify.CompileNet6(net6s, &classifier.DstAttr, context, &config.CpModule.Entity, "ip6:net6_dst")
	if err != nil {
		return err
	}
	return dst.Stage().Decode(members, &classifier.RuleMap, context, "ip6:rules")
}
