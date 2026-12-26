//go:build linux && (amd64 || arm64)

// Package l3bshm builds L3B module configurations without cgo.
package l3bshm

import (
	"context"
	"fmt"
	"math"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// DestinationFilterRule selects the first matching service in rule order.
type DestinationFilterRule struct {
	Net6s          []xnetip.BiContiguous
	Net4s          []xnetip.Contiguous[xnetip.Network4]
	ProtoRanges    filter.ProtoRanges
	VirtualService string
	VIP            netip.Addr
	Protocol       uint8
	Port           *uint32
}

// NewConfig constructs an immutable module with borrowed named service links.
func NewConfig(owner *agent.Agent, name string, rules []DestinationFilterRule) (*layout.CpModule, error) {
	return NewConfigContext(context.Background(), owner, name, rules)
}

// NewConfigContext permits cancellation while pinning the service counters.
func NewConfigContext(ctx context.Context, owner *agent.Agent, name string, rules []DestinationFilterRule) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames("l3b", name); err != nil {
		return nil, err
	}
	if len(rules) > math.MaxUint32 {
		return nil, fmt.Errorf("too many destination rules")
	}
	names := make([]string, len(rules))
	for idx, rule := range rules {
		if err := cpconfig.CheckLinkedObjectNames(objectshm.VirtualServiceObjectType, rule.VirtualService); err != nil {
			return nil, err
		}
		names[idx] = rule.VirtualService
	}
	config := (*layout.ModuleConfig)(shmalloc.ContextAlloc(&owner.Agent.MemoryContext, unsafe.Sizeof(layout.ModuleConfig{})))
	if config == nil {
		return nil, shmalloc.ErrNoMemory
	}
	*config = layout.ModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, "l3b", name); err != nil {
		shmalloc.ContextFree(&owner.Agent.MemoryContext, unsafe.Pointer(config), unsafe.Sizeof(*config))
		return nil, err
	}
	defer func() {
		if err != nil {
			destroy(config)
		}
	}()
	context := &config.CpModule.Entity.MemoryContext
	indexes, err := cpconfig.LinkObjects(&config.CpModule, objectshm.VirtualServiceObjectType, names)
	if err != nil {
		return nil, err
	}
	config.DestinationFilterRuleCount = uint32(len(rules))
	if err := buildBindings(config, rules); err != nil {
		return nil, err
	}
	if len(rules) != 0 {
		links, ok := shmalloc.AllocArray[uint64](context, uint64(len(rules)))
		if !ok {
			return nil, shmalloc.ErrNoMemory
		}
		copy(links, indexes)
		config.RuleObjectLinks.Set(&links[0])
		counters, ok := shmalloc.AllocArray[uint64](context, uint64(len(rules)))
		if !ok {
			return nil, shmalloc.ErrNoMemory
		}
		config.RuleLinkCounterIds.Set(&counters[0])
		generation, err := owner.Instance.PinContext(ctx)
		if err != nil {
			return nil, err
		}
		for idx, rule := range rules {
			counters[idx] = layout.CounterInvalid
			if object := generation.LookupObject(objectshm.VirtualServiceObjectType, rule.VirtualService); object != nil {
				counters[idx] = cpconfig.LookupCounter(&object.LinkCounterRegistry, "packets")
			}
		}
		generation.ReleaseContext(ctx)
		if err := buildDestination(config, rules); err != nil {
			return nil, err
		}
	}
	return &config.CpModule, nil
}

// Free preserves ownership while a published generation references the module.
func Free(instance *zone.Instance, module *layout.CpModule) error {
	return FreeContext(context.Background(), instance, module)
}

// FreeContext leaves the module for a later sweep if the caller stops waiting.
func FreeContext(ctx context.Context, instance *zone.Instance, module *layout.CpModule) error {
	if module == nil {
		return nil
	}
	if err := cpconfig.TryDestroyEntityContext(ctx, instance, &module.Entity); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	destroy((*layout.ModuleConfig)(unsafe.Pointer(module)))
	cpconfig.DestroyReleasedContext(ctx, instance, owner)
	return nil
}

func destroy(config *layout.ModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	if pointer := config.Bindings.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, config.DestinationFilterRuleCount))
	}
	if pointer := config.EchoGroups.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, config.EchoGroupCount))
	}
	classify.FreeNet4(&config.ClassifierIp4.DstAttr)
	classify.FreePort(&config.ClassifierIp4.ProtoAttr)
	classify.FreeJoin(&config.ClassifierIp4.RootJoint)
	classify.FreeDecode(&config.ClassifierIp4.RuleMap)
	classify.FreeNet6(&config.ClassifierIp6.DstAttr)
	classify.FreePort(&config.ClassifierIp6.ProtoAttr)
	classify.FreeJoin(&config.ClassifierIp6.RootJoint)
	classify.FreeDecode(&config.ClassifierIp6.RuleMap)
	if pointer := config.RuleObjectLinks.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, config.DestinationFilterRuleCount))
	}
	if pointer := config.RuleLinkCounterIds.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, config.DestinationFilterRuleCount))
	}
	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), unsafe.Sizeof(*config))
}

// EchoCounter names the reply series independently of the binding order.
func EchoCounter(address []byte) string {
	return fmt.Sprintf("echo/%x", address)
}

type moduleReason struct {
	Name  string
	Index *uint64
}

func moduleReasons(config *layout.ModuleConfig) []moduleReason {
	reasons := []moduleReason{
		{"malformed_ip", &config.MalformedIp}, {"malformed_icmp", &config.MalformedIcmp},
		{"malformed_transport", &config.MalformedTransport}, {"ipv4_checksum", &config.Ipv4Checksum},
		{"fragment", &config.Fragment}, {"unsupported_protocol", &config.UnsupportedProtocol},
		{"unsupported_ah", &config.UnsupportedAh}, {"unsupported_esp", &config.UnsupportedEsp},
		{"no_next_header", &config.NoNextHeader}, {"malformed_option", &config.MalformedOption},
		{"malformed_route", &config.MalformedRoute}, {"remaining_route", &config.RemainingRoute},
		{"extension_length", &config.ExtensionLength}, {"extension_limit", &config.ExtensionLimit},
		{"misplaced_hbh", &config.MisplacedHbh}, {"repeated_hbh", &config.RepeatedHbh},
		{"malformed_tlv", &config.MalformedTlv}, {"segments_left", &config.SegmentsLeft},
		{"option_action_01", &config.OptionAction01}, {"option_action_10", &config.OptionAction10},
		{"option_action_11", &config.OptionAction11},
		{"icmp_envelope_checksum", &config.IcmpEnvelopeChecksum}, {"icmp4_checksum", &config.Icmp4Checksum},
		{"icmp6_checksum", &config.Icmp6Checksum}, {"unsupported_icmp", &config.UnsupportedIcmp},
		{"no_match", &config.CounterNoMatch}, {"acquisition", &config.CounterAcquisition},
		{"policy_denied", &config.CounterPolicyDenied},
		{"preparation", &config.CounterPreparation}, {"echo_inactive", &config.CounterEchoInactive},
		{"echo_vip", &config.CounterEchoVip}, {"echo_client", &config.CounterEchoClient},
	}
	for idx, name := range objectshm.ForwardingErrors() {
		metric := moduleReason{Name: name}
		if idx == 0 {
			metric.Index = &config.CounterForwardingErrors
		}
		reasons = append(reasons, metric)
	}
	return reasons
}

// ReasonNames returns the registered drop reasons in observation order.
func ReasonNames(config *layout.ModuleConfig) []string {
	reasons := moduleReasons(config)
	names := make([]string, len(reasons))
	for idx, reason := range reasons {
		names[idx] = reason.Name
	}
	return names
}

func buildBindings(config *layout.ModuleConfig, rules []DestinationFilterRule) error {
	registry := &config.CpModule.CounterRegistry
	for _, metric := range append(moduleReasons(config), moduleReason{"echo_replied", &config.CounterEchoReplied}) {
		index, err := cpconfig.RegisterCounter(registry, metric.Name, 2)
		if err != nil {
			return err
		}
		if metric.Index != nil {
			*metric.Index = index
		}
	}
	if len(rules) == 0 {
		return nil
	}
	context := &config.CpModule.Entity.MemoryContext
	bindings, ok := shmalloc.AllocArray[layout.L3bBinding](context, uint64(len(rules)))
	if !ok {
		return shmalloc.ErrNoMemory
	}
	config.Bindings.Set(&bindings[0])
	last := map[netip.Addr]int{}
	var groups []layout.L3bEchoGroup
	for idx, rule := range rules {
		binding := &bindings[idx]
		*binding = layout.L3bBinding{Next: math.MaxUint32, Group: math.MaxUint32, Protocol: rule.Protocol}
		if !rule.VIP.IsValid() {
			continue
		}
		if rule.Port != nil {
			if *rule.Port > math.MaxUint16 {
				return fmt.Errorf("invalid binding port %d", *rule.Port)
			}
			binding.Port, binding.PortPresent = uint16(*rule.Port), 1
		}
		if previous, found := last[rule.VIP]; found {
			bindings[previous].Next = uint32(idx)
			binding.Group = bindings[previous].Group
		} else {
			address := rule.VIP.AsSlice()
			counter, err := cpconfig.RegisterCounter(registry, EchoCounter(address), 2)
			if err != nil {
				return err
			}
			group := layout.L3bEchoGroup{Family: 6, Replied: counter}
			if rule.VIP.Is4() {
				group.Family = 4
			}
			copy(group.Address[:], address)
			binding.Group = uint32(len(groups))
			groups = append(groups, group)
		}
		last[rule.VIP] = idx
	}
	if len(groups) != 0 {
		stored, ok := shmalloc.AllocArray[layout.L3bEchoGroup](context, uint64(len(groups)))
		if !ok {
			return shmalloc.ErrNoMemory
		}
		copy(stored, groups)
		config.EchoGroups.Set(&stored[0])
		config.EchoGroupCount = uint32(len(groups))
	}
	return nil
}

func buildDestination(config *layout.ModuleConfig, rules []DestinationFilterRule) error {
	context := &config.CpModule.Entity.MemoryContext
	for _, family := range []bool{true, false} {
		members := make([]bool, len(rules))
		protocols := make([]classify.PortRule, len(rules))
		for idx, rule := range rules {
			members[idx] = len(rule.ProtoRanges) != 0 && (family && len(rule.Net4s) != 0 || !family && len(rule.Net6s) != 0)
			protocols[idx].Absent = !members[idx]
			for _, span := range rule.ProtoRanges {
				protocols[idx].Ranges = append(protocols[idx].Ranges, classify.PortRange{From: span.From, To: span.To})
			}
		}
		var stage *classify.Stage
		var port *layout.ClassifyAttrPort
		var joint *layout.ValueTable
		var decoded *layout.Vline
		if family {
			networks := make([]classify.Net4Rule, len(rules))
			for idx, rule := range rules {
				networks[idx].Absent = !members[idx]
				for _, network := range rule.Net4s {
					networks[idx].Prefixes = append(networks[idx].Prefixes, network.Prefix())
				}
			}
			compiled, err := classify.CompileNet4(networks)
			if err != nil {
				return err
			}
			if err := compiled.Commit(&config.ClassifierIp4.DstAttr, &config.CpModule.Entity, "ip4:net4_dst"); err != nil {
				return err
			}
			stage = compiled.Stage()
			port, joint, decoded = &config.ClassifierIp4.ProtoAttr, &config.ClassifierIp4.RootJoint, &config.ClassifierIp4.RuleMap
		} else {
			networks := make([]classify.Net6Rule, len(rules))
			for idx, rule := range rules {
				networks[idx].Absent = !members[idx]
				for _, network := range rule.Net6s {
					networks[idx].Networks = append(networks[idx].Networks, classify.Net6Network{Addr: network.Network().Addr().As16(), Mask: network.Network().Mask().As16()})
				}
			}
			compiled, err := classify.CompileNet6(networks, &config.ClassifierIp6.DstAttr, &config.CpModule.Entity, "ip6:net6_dst")
			if err != nil {
				return err
			}
			stage = compiled.Stage()
			port, joint, decoded = &config.ClassifierIp6.ProtoAttr, &config.ClassifierIp6.RootJoint, &config.ClassifierIp6.RuleMap
		}
		// A context name is part of its memory metric's path, so each family
		// keeps the names the C build gave it.
		familyName := "ip6"
		if family {
			familyName = "ip4"
		}
		compiled := classify.CompilePort(protocols)
		if err := compiled.Commit(port, context, familyName+":ipproto"); err != nil {
			return err
		}
		joined, err := stage.Join(compiled.Stage(), joint, &config.CpModule.Entity, familyName+":root_joint")
		if err != nil {
			return err
		}
		if err := joined.Decode(members, decoded, context, familyName+":rules"); err != nil {
			return err
		}
	}
	return nil
}

// FreeBatch releases a retired module under the publisher's owner hold.
func FreeBatch(batch cpconfig.Retirement, module *layout.CpModule) bool {
	if !batch.Take(&module.Entity) {
		return false
	}
	destroy((*layout.ModuleConfig)(unsafe.Pointer(module)))
	return true
}
