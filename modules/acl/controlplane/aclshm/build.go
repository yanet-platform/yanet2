//go:build linux && (amd64 || arm64)

package aclshm

import (
	"errors"
	"fmt"
	"net/netip"
	"time"
	"unsafe"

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
const maxActions = int(layout.AclMaxActions)

// The object types of the fwstate maps a configuration links.
const (
	fwstateMapV4 = "fwstate_map_v4"
	fwstateMapV6 = "fwstate_map_v6"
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

// NewConfig builds an ACL in the agent's memory. It uses RFC tables by
// default.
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
func NewConfig(
	owner *agent.Agent,
	name string,
	rules []ACLRule,
	fw4MapName, fw6MapName string,
	options ...Option,
) (_ *layout.CpModule, err error) {
	settings := buildOptions{Classifier: ClassifierRFC}
	for _, option := range options {
		option(&settings)
	}
	if err := settings.Classifier.Validate(); err != nil {
		return nil, err
	}
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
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

	if err := compileRules(config, rules, fw4MapName, fw6MapName, settings.Classifier); err != nil {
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
func compileRules(config *layout.AclModuleConfig, rules []ACLRule, fw4MapName, fw6MapName string, classifier Classifier) error {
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
	if err := buildIP4(config, set, classifier); err != nil {
		return fmt.Errorf("init filter_ip4: %w", err)
	}
	if err := buildIP6(config, set, classifier); err != nil {
		return fmt.Errorf("init filter_ip6: %w", err)
	}
	config.CompilationTimeNs = uint64(time.Since(start).Nanoseconds())
	setRuleCounts(config, set)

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
			opcode := uint32(targetActions[item.Kind]) + 1
			targets[idx].Program |= opcode << (action * int(layout.AclActionBits))
		}

		counter := rule.Counter
		if counter == "" {
			counter = fmt.Sprintf("rule %d", idx)
		}
		id, err := cpconfig.RegisterCounter(registry, counter, ruleCounterSize)
		if err != nil {
			return fmt.Errorf("register counter %q of rule %d: %w", counter, idx, err)
		}
		// The registry allocates 32-bit indices.
		targets[idx].CounterId = uint32(id)
	}
	return nil
}
