//go:build linux && (amd64 || arm64)

package aclshm

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// The plain classifier expands each IP protocol number across all 256 low bytes.
// The other line attributes each span one byte.
const (
	lineDomain  = 1 << 8
	plainDomain = lineDomain * lineDomain
)

// rfcTables groups the joints and filters used only by the RFC classifier.
type rfcTables struct {
	Nets       *layout.ValueTable
	Mid        *layout.ValueTable
	Proto      *layout.ValueTable
	Fragment   *layout.ClassifyAttrIpfrag
	PlainProto *layout.ClassifyAttrLine
	PlainMid   *layout.ValueTable
	Root       *layout.ValueTable
	TCP        *layout.AclClassifierTcp
	ICMP       *layout.AclClassifierIcmp
	TCPRoot    *layout.RuleTable
	UDPRoot    *layout.RuleTable
	ICMPRoot   *layout.RuleTable
	TCPVac     *layout.RuleTable
	UDPVacMap  *layout.Vline
}

func rfcTables4(config *layout.AclModuleConfig) rfcTables {
	core := &config.ClassifierCore4
	return rfcTables{
		Nets:       &core.NetsJoint,
		Mid:        &core.MidJoint,
		Proto:      &core.ProtoJoint,
		Fragment:   &config.ClassifierFrag4.FragAttr,
		PlainProto: &config.ClassifierPlain4.IpprotoAttr,
		PlainMid:   &config.FilterIp4.PlainProtoJoint,
		Root:       &config.FilterIp4.RootJoint,
		TCP:        &config.ClassifierTcp4,
		ICMP:       &config.ClassifierIcmp4,
		TCPRoot:    &config.FilterIp4Tcp.RootJoint,
		UDPRoot:    &config.FilterIp4Udp.RootJoint,
		ICMPRoot:   &config.FilterIp4Icmp.RootJoint,
		TCPVac:     &config.FilterIp4Tcp.VacJoint,
		UDPVacMap:  &config.FilterIp4Udp.VacRuleMap,
	}
}

func rfcTables6(config *layout.AclModuleConfig) rfcTables {
	core := &config.ClassifierCore6
	return rfcTables{
		Nets:       &core.NetsJoint,
		Mid:        &core.MidJoint,
		Proto:      &core.ProtoJoint,
		Fragment:   &config.ClassifierFrag6.FragAttr,
		PlainProto: &config.ClassifierPlain6.IpprotoAttr,
		PlainMid:   &config.FilterIp6.PlainProtoJoint,
		Root:       &config.FilterIp6.RootJoint,
		TCP:        &config.ClassifierTcp6,
		ICMP:       &config.ClassifierIcmp6,
		TCPRoot:    &config.FilterIp6Tcp.RootJoint,
		UDPRoot:    &config.FilterIp6Udp.RootJoint,
		ICMPRoot:   &config.FilterIp6Icmp.RootJoint,
		TCPVac:     &config.FilterIp6Tcp.VacJoint,
		UDPVacMap:  &config.FilterIp6Udp.VacRuleMap,
	}
}

// buildRFC merges address classes only after all paths have contributed.
func (m *family) buildRFC(tables *rfcTables) (addressRemap, error) {
	core, err := m.buildCore(tables)
	if err != nil {
		return addressRemap{}, err
	}
	if err := m.buildPaths(core, tables); err != nil {
		return addressRemap{}, fmt.Errorf("init the %s paths: %w", m.Prefix, err)
	}

	// Keep original representatives so the downstream joints and rule
	// tables remain valid for every protocol and every device.
	representatives := coreRepresentatives(tables)
	protocols := classify.RowRepresentatives(tables.Proto, representatives)
	networks := classify.ColumnRepresentatives(tables.Mid, protocols)
	source, destination := classify.MergeJoint(tables.Nets, networks)
	return addressRemap{Source: source, Destination: destination}, nil
}

// coreRepresentatives groups core values by the first rules they yield
// across every path, including misses.
//
// Each transport table already stores identical rows once. On the plain
// path each whole-byte protocol selects a row of fragment results.
func coreRepresentatives(tables *rfcTables) []uint32 {
	fragments := classify.RowRepresentatives(tables.Root, nil)
	plain := classify.RowRepresentatives(tables.PlainMid, fragments)
	return classify.IntersectClasses(
		plain,
		classify.RuleClasses(tables.TCPRoot),
		classify.RuleClasses(tables.UDPRoot),
		classify.RuleClasses(tables.ICMPRoot),
		classify.RuleClasses(tables.TCPVac),
		unsafe.Slice(tables.UDPVacMap.Values.Get(), tables.UDPVacMap.Size),
	)
}

// buildCore joins the addresses, device and IP protocol for all paths.
// The plain path decodes the fragment lookup directly into rule indices.
func (m *family) buildCore(tables *rfcTables) (*classify.Stage, error) {
	entity := m.Entity
	context := &entity.MemoryContext
	set := m.Set
	prefix := m.Prefix
	nets, err := m.Source.Join(m.Destination, tables.Nets, entity, prefix+":nets_joint")
	if err != nil {
		return nil, err
	}
	mid, err := m.Device.Join(nets, tables.Mid, entity, prefix+":mid_joint")
	if err != nil {
		return nil, err
	}
	protocols := set.Lines(m.Members, func(item *rule) []classify.LineRange { return item.IPProto })
	protocol, err := classify.CompileLine(protocols, lineDomain)
	if err != nil {
		return nil, err
	}
	if err := protocol.Commit(m.IPProto, context, prefix+":ipproto"); err != nil {
		return nil, err
	}
	core, err := mid.Join(protocol.Stage(), tables.Proto, entity, prefix+":proto_joint")
	if err != nil {
		return nil, err
	}

	plain := set.Lines(set.Plain.Members, func(item *rule) []classify.LineRange { return item.PlainIPProto })
	plainProto, err := classify.CompileLine(plain, plainDomain)
	if err != nil {
		return nil, err
	}
	if err := plainProto.Commit(tables.PlainProto, context, prefix+":plain_ipproto"); err != nil {
		return nil, err
	}
	plainMid, err := core.Join(plainProto.Stage(), tables.PlainMid, entity, prefix+":plain_proto_joint")
	if err != nil {
		return nil, err
	}
	fragment, err := classify.CompileFragment(set.Fragments(set.Plain.Members))
	if err != nil {
		return nil, err
	}
	if err := fragment.Commit(tables.Fragment, entity, prefix+":ipfrag"); err != nil {
		return nil, err
	}
	root, err := plainMid.Join(fragment.Stage(), tables.Root, entity, prefix+":root_joint")
	if err != nil {
		return nil, err
	}
	if err := root.DecodeJoint(set.Plain.Members, tables.Root); err != nil {
		return nil, err
	}
	return core, nil
}

// buildPaths joins TCP, UDP and ICMP conditions to the shared core.
// Unrestricted TCP and UDP rules also get a lookup that skips the ports.
func (m *family) buildPaths(core *classify.Stage, tables *rfcTables) error {
	set := m.Set
	context := &m.Entity.MemoryContext
	name := func(role string) string { return m.Prefix + ":" + role }

	// Rules absent from this family cannot distinguish its ports or flags.
	restricted := make([]bool, len(m.Members))
	tcp := make([]bool, len(m.Members))
	for idx, present := range m.Members {
		restricted[idx] = present && set.PortsRestricted.Members[idx]
		tcp[idx] = present && set.TCP.Members[idx]
	}
	source, destination, err := m.buildPorts(restricted)
	if err != nil {
		return err
	}
	ports, err := source.Join(destination, &m.Ports.Joint, m.Entity, name("ports_joint"))
	if err != nil {
		return err
	}

	// Only packets at fragment offset zero take a transport path. The
	// core already matched device, addresses and protocol, so every
	// plain rule left after excluding later fragments is a candidate.
	// A later transport rule can never change that packet's winner.
	whole := make([]bool, len(set.Rules))
	for idx := range set.Rules {
		whole[idx] = set.Plain.Members[idx] && set.Rules[idx].Fragment != classify.FragmentFrag
	}
	transport, err := core.Before(whole)
	if err != nil {
		return err
	}

	if err := transport.JoinRules(ports, set.UDP.Members, tables.UDPRoot, m.Entity, name("udp_root_joint")); err != nil {
		return err
	}

	tcpFlags := set.Lines(tcp, func(item *rule) []classify.LineRange { return item.TCPFlags })
	flags, err := classify.CompileLine(tcpFlags, lineDomain)
	if err != nil {
		return err
	}
	if err := flags.Commit(&tables.TCP.FlagsAttr, context, name("tcp_flags")); err != nil {
		return err
	}
	tcpMid, err := ports.Join(flags.Stage(), &tables.TCP.FlagsJoint, m.Entity, name("flags_joint"))
	if err != nil {
		return err
	}
	if err := transport.JoinRules(tcpMid, set.TCP.Members, tables.TCPRoot, m.Entity, name("tcp_root_joint")); err != nil {
		return err
	}

	types, err := classify.CompileLine(set.ICMPLines(m.ICMPProto), lineDomain)
	if err != nil {
		return err
	}
	if err := types.Commit(&tables.ICMP.TypeAttr, context, name("icmp_type")); err != nil {
		return err
	}
	if err := transport.JoinRules(types.Stage(), set.ICMP.Members, tables.ICMPRoot, m.Entity, name("icmp_root_joint")); err != nil {
		return err
	}

	if set.TCPVacuous.Count > 0 {
		if err := transport.JoinRules(flags.Stage(), set.TCPVacuous.Members, tables.TCPVac, m.Entity, name("tcp_vac_joint")); err != nil {
			return err
		}
	}
	if set.UDPVacuous.Count > 0 {
		if err := transport.Decode(set.UDPVacuous.Members, tables.UDPVacMap, context, name("udp_vac_rules")); err != nil {
			return err
		}
	}
	return nil
}
