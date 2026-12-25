package aclsnapshot

import (
	"encoding/binary"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Build writes a configuration and transfers the finished buffer to the
// snapshot.
//
// Any slices previously obtained from builder must now be treated as read-only.
func Build(
	builder *flatbuffers.Builder,
	name string,
	rules []aclshm.ACLRule,
	mapName4, mapName6 string,
) (*Snapshot, error) {
	if err := checkConfig(name, rules, mapName4, mapName6); err != nil {
		return nil, err
	}
	builder.Reset()
	writer := ruleWriter{
		builder:   builder,
		networks4: map[string]flatbuffers.UOffsetT{},
		networks6: map[string]flatbuffers.UOffsetT{},
	}
	offsets := make([]flatbuffers.UOffsetT, len(rules))
	for idx := range rules {
		offsets[idx] = writer.Write(&rules[idx])
	}
	vector := builder.CreateVectorOfTables(offsets)
	module := builder.CreateString(name)
	map4 := builder.CreateString(mapName4)
	map6 := builder.CreateString(mapName6)
	aclfb.UpdateConfigRequestStart(builder)
	aclfb.UpdateConfigRequestAddName(builder, module)
	aclfb.UpdateConfigRequestAddRules(builder, vector)
	aclfb.UpdateConfigRequestAddFwtableNameV4(builder, map4)
	aclfb.UpdateConfigRequestAddFwtableNameV6(builder, map6)
	builder.Finish(aclfb.UpdateConfigRequestEnd(builder))

	root := aclfb.GetRootAsUpdateConfigRequest(builder.FinishedBytes(), 0)
	builder.Bytes = nil
	builder.Reset()
	return &Snapshot{root: *root}, nil
}

type ruleWriter struct {
	builder    *flatbuffers.Builder
	offsets    []flatbuffers.UOffsetT
	key        []byte
	keyStorage stringArena
	networks4  map[string]flatbuffers.UOffsetT
	networks6  map[string]flatbuffers.UOffsetT
}

var actionKinds = [...]aclfb.ActionKind{
	aclshm.ActionAllow:       aclfb.ActionKindPass,
	aclshm.ActionDeny:        aclfb.ActionKindDeny,
	aclshm.ActionCount:       aclfb.ActionKindCount,
	aclshm.ActionCheckState:  aclfb.ActionKindCheckState,
	aclshm.ActionCreateState: aclfb.ActionKindCreateState,
	aclshm.ActionLog:         aclfb.ActionKindLog,
}

func (m *ruleWriter) Write(rule *aclshm.ACLRule) flatbuffers.UOffsetT {
	builder := m.builder
	var actions, counter, devices, protocols, transports flatbuffers.UOffsetT
	if len(rule.Actions) != 0 {
		aclfb.RuleStartActionsVector(builder, len(rule.Actions))
		for _, action := range slices.Backward(rule.Actions) {
			aclfb.CreateAction(builder, actionKinds[action.Kind])
		}
		actions = builder.EndVector(len(rule.Actions))
	}
	if rule.Counter != "" {
		counter = builder.CreateString(rule.Counter)
	}
	if len(rule.Devices) != 0 {
		m.offsets = m.offsets[:0]
		for _, device := range rule.Devices {
			name := builder.CreateSharedString(device.Name)
			filterfb.DeviceStart(builder)
			filterfb.DeviceAddName(builder, name)
			m.offsets = append(m.offsets, filterfb.DeviceEnd(builder))
		}
		devices = builder.CreateVectorOfTables(m.offsets)
	}
	if len(rule.ProtoRanges) != 0 {
		aclfb.RuleStartProtoRangesVector(builder, len(rule.ProtoRanges))
		for _, span := range slices.Backward(rule.ProtoRanges) {
			filterfb.CreateProtoRange(builder, uint32(span.From), uint32(span.To))
		}
		protocols = builder.EndVector(len(rule.ProtoRanges))
	}
	if len(rule.Transports) != 0 {
		m.offsets = m.offsets[:0]
		for _, transport := range rule.Transports {
			m.offsets = append(m.offsets, writeTransport(builder, transport))
		}
		transports = builder.CreateVectorOfTables(m.offsets)
	}
	sources4 := m.ipv4(rule.Src4s)
	destinations4 := m.ipv4(rule.Dst4s)
	sources6 := m.ipv6(rule.Src6s)
	destinations6 := m.ipv6(rule.Dst6s)
	sourcePorts := writePorts(builder, rule.SrcPortRanges)
	destinationPorts := writePorts(builder, rule.DstPortRanges)

	aclfb.RuleStart(builder)
	aclfb.RuleAddActions(builder, actions)
	aclfb.RuleAddCounter(builder, counter)
	aclfb.RuleAddDevices(builder, devices)
	aclfb.RuleAddSources4(builder, sources4)
	aclfb.RuleAddSources6(builder, sources6)
	aclfb.RuleAddDestinations4(builder, destinations4)
	aclfb.RuleAddDestinations6(builder, destinations6)
	aclfb.RuleAddProtoRanges(builder, protocols)
	aclfb.RuleAddTransports(builder, transports)
	aclfb.RuleAddSrcPortRanges(builder, sourcePorts)
	aclfb.RuleAddDstPortRanges(builder, destinationPorts)
	if rule.Fragment != filter.FragmentAny {
		aclfb.RuleAddFragment(builder, filterfb.CreateFragment(builder, filterfb.FragmentKind(rule.Fragment)))
	}
	aclfb.RuleAddKind(builder, aclfb.RuleKind(rule.Kind))
	return aclfb.RuleEnd(builder)
}

func writePorts(builder *flatbuffers.Builder, ports filter.PortRanges) flatbuffers.UOffsetT {
	if len(ports) == 0 {
		return 0
	}
	aclfb.RuleStartSrcPortRangesVector(builder, len(ports))
	for _, span := range slices.Backward(ports) {
		filterfb.CreatePortRange(builder, uint32(span.From), uint32(span.To))
	}
	return builder.EndVector(len(ports))
}

// Fixed-width address and mask pairs form an exact key, including order and
// repetitions. Both sides of a rule use the same per-family index.
func (m *ruleWriter) ipv4(networks []xnetip.Contiguous[xnetip.Network4]) flatbuffers.UOffsetT {
	if len(networks) == 0 {
		return 0
	}
	m.key = m.key[:0]
	for _, block := range networks {
		network := block.Network()
		address, mask := network.Addr().As4(), network.Mask().As4()
		m.key = append(m.key, address[:]...)
		m.key = append(m.key, mask[:]...)
	}
	if offset, ok := m.networks4[string(m.key)]; ok {
		return offset
	}
	aclfb.RuleStartSources4Vector(m.builder, len(networks))
	for _, block := range slices.Backward(networks) {
		network := block.Network()
		address, mask := network.Addr().As4(), network.Mask().As4()
		commonfb.CreateIPv4Network(m.builder, binary.BigEndian.Uint32(address[:]), binary.BigEndian.Uint32(mask[:]))
	}
	offset := m.builder.EndVector(len(networks))
	m.networks4[m.keyStorage.Store(m.key)] = offset
	return offset
}

func (m *ruleWriter) ipv6(networks []xnetip.BiContiguous) flatbuffers.UOffsetT {
	if len(networks) == 0 {
		return 0
	}
	m.key = m.key[:0]
	for _, block := range networks {
		network := block.Network()
		address, mask := network.Addr().As16(), network.Mask().As16()
		m.key = append(m.key, address[:]...)
		m.key = append(m.key, mask[:]...)
	}
	if offset, ok := m.networks6[string(m.key)]; ok {
		return offset
	}
	aclfb.RuleStartSources6Vector(m.builder, len(networks))
	for _, block := range slices.Backward(networks) {
		network := block.Network()
		address, mask := network.Addr().As16(), network.Mask().As16()
		commonfb.CreateIPv6Network(
			m.builder,
			binary.BigEndian.Uint64(address[:]), binary.BigEndian.Uint64(address[8:]),
			binary.BigEndian.Uint64(mask[:]), binary.BigEndian.Uint64(mask[8:]),
		)
	}
	offset := m.builder.EndVector(len(networks))
	m.networks6[m.keyStorage.Store(m.key)] = offset
	return offset
}
