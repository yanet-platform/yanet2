//go:build linux && (amd64 || arm64)

package aclshm

import (
	"fmt"
	"net/netip"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// A family shares the device and address stages between both build paths.
// The classifier determines which rules split the port and protocol lines.
type family struct {
	Entity    *layout.CpEntity
	Set       *ruleset
	Members   []bool
	Prefix    string
	ICMPProto uint8

	Device, Source, Destination *classify.Stage
	SourceRuns, DestinationRuns *classify.Net6Runs
	IPProto                     *layout.ClassifyAttrLine
	Ports                       *layout.AclClassifierPorts
}

// An empty remap keeps the original address classes used by the graph.
type addressRemap struct {
	Source, Destination []uint32
}

// Build selects how the family's address and transport classes are combined.
func (m *family) Build(classifier Classifier, graph *layout.AclGraphConfig, tables rfcTables) (addressRemap, error) {
	if classifier == "" || classifier == ClassifierRFC {
		return m.buildRFC(&tables)
	}
	compiled, err := m.buildDAG()
	if err != nil {
		return addressRemap{}, err
	}
	if classifier == ClassifierFieldmark {
		compiled, err = compiled.Fieldmark()
		if err == nil && m.SourceRuns != nil {
			compiled, err = compiled.WithNet6(m.SourceRuns, m.DestinationRuns)
		}
		if err != nil {
			return addressRemap{}, fmt.Errorf("%s fieldmark: %w: %w", m.Prefix, ErrInvalidRule, err)
		}
	}
	return addressRemap{}, compiled.Commit(graph, m.Entity, m.Prefix+":graph")
}

// buildDevice stores the lookup and returns the stage for the same projection.
func buildDevice(
	rules []classify.DeviceRule,
	target *layout.ClassifyAttrDevice,
	context *layout.MemoryContext,
	name string,
) (*classify.Stage, error) {
	device, err := classify.CompileDevice(rules)
	if err != nil {
		return nil, err
	}
	if err := device.Commit(target, context, name); err != nil {
		return nil, err
	}
	return device.Stage(), nil
}

// buildL2 decodes device classes directly into the L2 rule map.
func buildL2(config *layout.AclModuleConfig, set *ruleset) error {
	context := &config.CpModule.Entity.MemoryContext
	device, err := buildDevice(set.Devices(set.L2.Members), &config.ClassifierL2.DevAttr, context, "l2:device")
	if err != nil {
		return err
	}
	return device.Decode(set.L2.Members, &config.FilterL2.RuleMap, context, "l2:rules")
}

// buildIP4 commits the IPv4 lookups once every path has contributed.
func buildIP4(config *layout.AclModuleConfig, set *ruleset, classifier Classifier) error {
	entity := &config.CpModule.Entity
	core := &config.ClassifierCore4
	members := set.Has4.Members
	device, err := buildDevice(set.Devices(members), &core.DevAttr, &entity.MemoryContext, "ip4:device")
	if err != nil {
		return err
	}
	source, err := classify.CompileNet4(set.Net4s(members, func(item *rule) []netip.Prefix { return item.Src4 }))
	if err != nil {
		return err
	}
	destination, err := classify.CompileNet4(set.Net4s(members, func(item *rule) []netip.Prefix { return item.Dst4 }))
	if err != nil {
		return err
	}
	inputs := family{
		Entity:      entity,
		Set:         set,
		Members:     members,
		Prefix:      "ip4",
		ICMPProto:   ipProtoICMPv4,
		Device:      device,
		Source:      source.Stage(),
		Destination: destination.Stage(),
		IPProto:     &core.IpprotoAttr,
		Ports:       &config.ClassifierPorts4,
	}
	remap, err := inputs.Build(classifier, &config.Graph4, rfcTables4(config))
	if err != nil {
		return err
	}
	if err := source.CommitMerged(&core.Net4SrcAttr, entity, "ip4:net4_src", remap.Source); err != nil {
		return err
	}
	return destination.CommitMerged(&core.Net4DstAttr, entity, "ip4:net4_dst", remap.Destination)
}

// buildIP6 commits the IPv6 lookups once every path has contributed.
func buildIP6(config *layout.AclModuleConfig, set *ruleset, classifier Classifier) error {
	entity := &config.CpModule.Entity
	core := &config.ClassifierCore6
	members := set.Has6.Members
	device, err := buildDevice(set.Devices(members), &core.DevAttr, &entity.MemoryContext, "ip6:device")
	if err != nil {
		return err
	}
	inputs := family{
		Entity:    entity,
		Set:       set,
		Members:   members,
		Prefix:    "ip6",
		ICMPProto: ipProtoICMPv6,
		Device:    device,
		IPProto:   &core.IpprotoAttr,
		Ports:     &config.ClassifierPorts6,
	}
	src := set.Net6s(members, func(item *rule) []classify.Net6Network { return item.Src6 })
	dst := set.Net6s(members, func(item *rule) []classify.Net6Network { return item.Dst6 })
	if classifier == ClassifierFieldmark {
		inputs.Source, inputs.SourceRuns, err = classify.ProjectNet6(src)
		if err != nil {
			return err
		}
		inputs.Destination, inputs.DestinationRuns, err = classify.ProjectNet6(dst)
		if err != nil {
			return err
		}
		_, err = inputs.Build(classifier, &config.Graph6, rfcTables6(config))
		return err
	}
	source, err := classify.PrepareNet6(src, &core.Net6SrcAttr, entity, "ip6:net6_src")
	if err != nil {
		return err
	}
	destination, err := classify.PrepareNet6(dst, &core.Net6DstAttr, entity, "ip6:net6_dst")
	if err != nil {
		return err
	}
	inputs.Source, inputs.Destination = source.Stage(), destination.Stage()
	remap, err := inputs.Build(classifier, &config.Graph6, rfcTables6(config))
	if err != nil {
		return err
	}
	if err := source.Commit(remap.Source); err != nil {
		return err
	}
	return destination.Commit(remap.Destination)
}

// membersOf excludes rules from the other family before they can split
// a port or TCP flag class.
func (m *family) membersOf(path projection) []bool {
	members := make([]bool, len(m.Members))
	for idx, member := range m.Members {
		members[idx] = member && path.Members[idx]
	}
	return members
}

// buildPorts commits the two port lines and returns their class sets.
func (m *family) buildPorts() (*classify.Stage, *classify.Stage, error) {
	members := m.membersOf(m.Set.PortsRestricted)
	context := &m.Entity.MemoryContext
	source := classify.CompilePort(m.Set.Ports(members, func(item *rule) []classify.PortRange { return item.SrcPorts }))
	if err := source.Commit(&m.Ports.SrcAttr, context, m.Prefix+":src_port"); err != nil {
		return nil, nil, err
	}
	destination := classify.CompilePort(m.Set.Ports(members, func(item *rule) []classify.PortRange { return item.DstPorts }))
	if err := destination.Commit(&m.Ports.DstAttr, context, m.Prefix+":dst_port"); err != nil {
		return nil, nil, err
	}
	return source.Stage(), destination.Stage(), nil
}
