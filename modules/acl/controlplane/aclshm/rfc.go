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
	DstMid     *layout.ValueTable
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
		DstMid:     &core.DstMid,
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
	if tables.DstMid != nil {
		if err := classify.ProjectColumns(tables.Nets, tables.Mid, tables.DstMid, m.Entity, m.Prefix+":dst_mid"); err != nil {
			return addressRemap{}, err
		}
	}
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

// buildPaths compiles the local transport attributes, then combines
// them with the network core in original rule order.
func (m *family) buildPaths(core *classify.Stage, tables *rfcTables) error {
	set := m.Set
	context := &m.Entity.MemoryContext
	name := func(role string) string { return m.Prefix + ":" + role }

	source, destination, err := m.buildPorts()
	if err != nil {
		return err
	}
	ports, err := source.Join(destination, &m.Ports.Joint, m.Entity, name("ports_joint"))
	if err != nil {
		return err
	}

	tcp := m.membersOf(set.TCP)
	lines := set.Lines(tcp, func(item *rule) []classify.LineRange { return item.TCPFlags })
	flags, err := classify.CompileLine(lines, lineDomain)
	if err != nil {
		return err
	}
	if err := flags.Commit(&tables.TCP.FlagsAttr, context, name("tcp_flags")); err != nil {
		return err
	}
	types, err := classify.CompileLine(set.ICMPLines(m.ICMPProto), lineDomain)
	if err != nil {
		return err
	}
	if err := types.Commit(&tables.ICMP.TypeAttr, context, name("icmp_type")); err != nil {
		return err
	}

	// At offset zero the core has already matched the entire plain
	// protocol range. Later fragments use the plain filter alone.
	plain := make([]bool, len(m.Members))
	tcpAny := make([]bool, len(m.Members))
	var whole, tcpPorts, tcpFlags, udpPorts, icmp, tcpVac []uint32
	for idx, present := range m.Members {
		if !present {
			continue
		}
		item := &set.Rules[idx]
		index := uint32(idx)
		if set.Plain.Members[idx] && item.Fragment != classify.FragmentFrag {
			whole = append(whole, index)
			plain[idx] = true
		}
		allFlags := len(item.TCPFlags) == 1 && item.TCPFlags[0].From == 0 && item.TCPFlags[0].To == lineDomain-1
		if tcp[idx] && set.PortsRestricted.Members[idx] {
			if allFlags {
				tcpPorts = append(tcpPorts, index)
			} else {
				tcpFlags = append(tcpFlags, index)
			}
		}
		if set.TCPVacuous.Members[idx] {
			tcpVac = append(tcpVac, index)
			tcpAny[idx] = allFlags
		}
		if set.UDP.Members[idx] && set.PortsRestricted.Members[idx] {
			udpPorts = append(udpPorts, index)
		}
		if set.ICMP.Members[idx] {
			icmp = append(icmp, index)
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
	if err := tree.CommitPaths(m.Entity, paths...); err != nil {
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
