//go:build linux && (amd64 || arm64)

// Package l3bshm builds l3b configurations and their service links natively.
package l3bshm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm"
)

// ErrInvalidConfig marks a refused destination rule.
var ErrInvalidConfig = errors.New("invalid l3b configuration")

// DestinationFilterRule selects the named service for matching traffic.
type DestinationFilterRule struct {
	Net6s          []xnetip.BiContiguous
	Net4s          []xnetip.Contiguous[xnetip.Network4]
	ProtoRanges    filter.ProtoRanges
	VirtualService string
}

// NewModule builds a fresh immutable configuration with deduplicated links.
//
// Link counter ids come from one pinned published generation.
func NewModule(owner *agent.Agent, name string, rules []DestinationFilterRule) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames("l3b", name); err != nil {
		return nil, err
	}
	for idx, rule := range rules {
		if rule.VirtualService == "" {
			return nil, fmt.Errorf("%w: rule %d names no virtual service", ErrInvalidConfig, idx)
		}
		if err := cpconfig.CheckObjectNames(l3bobjectshm.VirtualServiceObjectType, rule.VirtualService); err != nil {
			return nil, fmt.Errorf("%w: rule %d: %w", ErrInvalidConfig, idx, err)
		}
	}
	config := (*layout.L3bModuleConfig)(shmalloc.ContextAlloc(&owner.Agent.MemoryContext, unsafe.Sizeof(layout.L3bModuleConfig{})))
	if config == nil {
		return nil, shmalloc.ErrNoMemory
	}
	*config = layout.L3bModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, "l3b", name); err != nil {
		shmalloc.ContextFree(&owner.Agent.MemoryContext, unsafe.Pointer(config), unsafe.Sizeof(*config))
		return nil, err
	}
	defer func() {
		if err != nil {
			destroy(config)
		}
	}()
	if len(rules) == 0 {
		return &config.CpModule, nil
	}
	context := &config.CpModule.Entity.MemoryContext
	config.DestinationFilterRuleCount = uint32(len(rules))
	links, ok := shmalloc.AllocArray[uint64](context, uint64(len(rules)))
	if !ok {
		return nil, shmalloc.ErrNoMemory
	}
	config.RuleObjectLinks.Set(&links[0])
	counters, ok := shmalloc.AllocArray[uint64](context, uint64(len(rules)))
	if !ok {
		return nil, shmalloc.ErrNoMemory
	}
	config.RuleLinkCounterIds.Set(&counters[0])
	generation, err := owner.Instance.Pin()
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	for idx, rule := range rules {
		if links[idx], err = cpconfig.LinkObject(&config.CpModule, l3bobjectshm.VirtualServiceObjectType, rule.VirtualService); err != nil {
			return nil, err
		}
		counters[idx] = uint64(layout.CounterInvalid)
		if object := generation.LookupObject(l3bobjectshm.VirtualServiceObjectType, rule.VirtualService); object != nil {
			counters[idx] = cpconfig.LookupCounter(&object.LinkCounterRegistry, "packets")
		}
	}
	generation.Release()
	if err := buildDestination(config, context, rules); err != nil {
		return nil, err
	}
	return &config.CpModule, nil
}

// FreeModule releases a configuration once no generation holds it.
func FreeModule(module *layout.CpModule) error {
	if err := cpconfig.TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	destroy((*layout.L3bModuleConfig)(unsafe.Pointer(module)))
	cpconfig.DestroyReleased(owner)
	return nil
}

func destroy(config *layout.L3bModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	if pointer := config.RuleObjectLinks.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, config.DestinationFilterRuleCount))
	}
	if pointer := config.RuleLinkCounterIds.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, config.DestinationFilterRuleCount))
	}
	classify.FreeNet4(&config.ClassifierIp4.DstAttr)
	classify.FreePort(&config.ClassifierIp4.ProtoAttr)
	classify.FreeJoin(&config.ClassifierIp4.RootJoint)
	classify.FreeDecode(&config.ClassifierIp4.RuleMap)
	classify.FreeNet6(&config.ClassifierIp6.DstAttr)
	classify.FreePort(&config.ClassifierIp6.ProtoAttr)
	classify.FreeJoin(&config.ClassifierIp6.RootJoint)
	classify.FreeDecode(&config.ClassifierIp6.RuleMap)
	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), unsafe.Sizeof(*config))
}
