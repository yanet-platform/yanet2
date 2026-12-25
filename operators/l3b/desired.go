package l3boperator

import (
	"fmt"
	"math"
	"net/netip"
	"slices"

	"gopkg.in/yaml.v3"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

type desiredService struct {
	Descriptor *pb.VirtualService
	Initial    *uint32
	Reals      []desiredReal
}

type desiredReal struct {
	Enabled bool
	Weight  *uint64
	Source  *QuorumSource
}

type desiredModule struct {
	Order    []string
	Metadata string
}

func (m desiredModule) MetadataPointer() *string {
	if m.Metadata == "" {
		return nil
	}
	return new(m.Metadata)
}

// Consume fields once so a typo cannot turn an omitted setting into a default.
type fields map[string]*yaml.Node

func (m fields) take(name string) *yaml.Node {
	node := m[name]
	delete(m, name)
	return node
}

func scalar[T any](m fields, name, tag string, dest *T) error {
	node := m.take(name)
	if node == nil || (name == "metadata" && node.Tag == "!!null") {
		return nil
	}
	if node.Kind != yaml.ScalarNode || node.Tag != tag || node.Decode(dest) != nil {
		return fmt.Errorf("invalid %s at line %d", name, node.Line)
	}
	return nil
}

func (m fields) Address(name string, size int, dest *[]byte) error {
	node := m.take(name)
	if node == nil {
		return nil
	}
	address, err := netip.ParseAddr(node.Value)
	if node.Tag != "!!str" || err != nil || address.Zone() != "" || address.Is4In6() || size != 0 && address.BitLen() != size {
		return fmt.Errorf("invalid %s at line %d", name, node.Line)
	}
	*dest = address.AsSlice()
	return nil
}

func (m fields) Real() (*pb.Real, desiredReal, error) {
	real := &pb.Real{Key: &pb.RealKey{}}
	var enabled *bool
	var state desiredReal
	if m.Address("address", 0, &real.Key.DestinationAddress) != nil ||
		scalar(m, "port", "!!int", &real.Key.Port) != nil ||
		scalar(m, "enabled", "!!bool", &enabled) != nil || enabled == nil ||
		scalar(m, "metadata", "!!str", &real.Metadata) != nil ||
		scalar(m, "weight", "!!int", &real.InitialWeight) != nil || real.InitialWeight == nil ||
		scalar(m, "quorum_weight", "!!int", &state.Weight) != nil {
		return nil, state, errIncomplete
	}
	state.Enabled = *enabled
	if node := m.take("quorum_source"); node != nil {
		source := snapshotFields(node)
		for _, key := range []string{"assignment", "revision", "checker"} {
			if source[key] == nil || source[key].Tag != "!!str" || source[key].Value == "" {
				return nil, state, errIncomplete
			}
		}
		if len(source) != 3 || node.Decode(&state.Source) != nil {
			return nil, state, errIncomplete
		}
	}
	if len(m) != 0 || (state.Weight == nil) == (state.Source == nil) {
		return nil, state, errIncomplete
	}
	return real, state, real.Validate()
}

func (m fields) Service(name string) (*desiredService, error) {
	parent := m.take("parent")
	reals := m.take("reals")
	scheduler := m.take("scheduler")
	if parent == nil || parent.Tag != "!!str" || reals == nil || reals.Kind != yaml.SequenceNode || scheduler == nil || scheduler.Tag != "!!str" {
		return nil, errIncomplete
	}
	service := &pb.VirtualService{Name: name, Parent: &pb.ObjectRef{Name: parent.Value}, Key: &pb.VsKey{}}
	out := &desiredService{Descriptor: service}
	service.Scheduler = map[string]pb.Scheduler{"hash": pb.Scheduler_SCHEDULER_HASH, "wrr": pb.Scheduler_SCHEDULER_WRR, "wlc": pb.Scheduler_SCHEDULER_WLC}[scheduler.Value].Enum()
	if protocol := m.take("protocol"); protocol != nil {
		service.Key.Protocol = map[string]pb.Transport{"tcp": pb.Transport_TRANSPORT_TCP, "udp": pb.Transport_TRANSPORT_UDP}[protocol.Value].Enum()
	}
	if encapsulation := m.take("encapsulation"); encapsulation != nil {
		service.Encapsulation = map[string]pb.Encapsulation{"gre": pb.Encapsulation_ENCAPSULATION_GRE, "ipip": pb.Encapsulation_ENCAPSULATION_IPIP}[encapsulation.Value].Enum()
	}
	if m.Address("vip", 0, &service.Key.Vip) != nil || m.Address("source_base_ipv4", 32, &service.SourceBaseIpv4) != nil ||
		m.Address("source_base_ipv6", 128, &service.SourceBaseIpv6) != nil || m.Address("source_override_ipv4", 32, &service.SourceOverrideIpv4) != nil ||
		scalar(m, "port", "!!int", &service.Key.Port) != nil || scalar(m, "ops", "!!bool", &service.Ops) != nil ||
		scalar(m, "wlc_power", "!!int", &service.WlcPower) != nil || scalar(m, "metadata", "!!str", &service.Metadata) != nil ||
		scalar(m, "initial_session_slots", "!!int", &out.Initial) != nil ||
		scalar(m, "max_session_slots", "!!int", &service.MaxSessionSlots) != nil || service.MaxSessionSlots == nil {
		return nil, errIncomplete
	}
	if template := m.take("source_template_ipv6"); template != nil {
		values := fields(snapshotFields(template))
		service.SourceTemplateIpv6 = &pb.Ipv6SourceTemplate{}
		if values.Address("address", 128, &service.SourceTemplateIpv6.Address) != nil || scalar(values, "prefix_length", "!!int", &service.SourceTemplateIpv6.PrefixLength) != nil || len(values) != 0 {
			return nil, errIncomplete
		}
	}
	if timeouts := m.take("session_timeouts"); timeouts != nil {
		values := fields(snapshotFields(timeouts))
		if values == nil {
			return nil, errIncomplete
		}
		settings := &pb.SessionTimeouts{}
		for key, dest := range map[string]**uint32{"tcp": &settings.Tcp, "tcp_syn": &settings.TcpSyn, "tcp_established": &settings.TcpEstablished, "tcp_time_wait": &settings.TcpTimeWait, "udp": &settings.Udp, "other": &settings.Other} {
			if err := scalar(values, key, "!!int", dest); err != nil {
				return nil, err
			}
		}
		if len(values) != 0 {
			return nil, errIncomplete
		}
		service.SessionTimeouts = settings
	}
	var weight, quorum uint64
	members := make([]*pb.Real, 0, len(reals.Content))
	for idx, node := range reals.Content {
		real, state, err := fields(snapshotFields(node)).Real()
		if err != nil {
			return nil, fmt.Errorf("real %d: %w", idx, err)
		}
		if state.Enabled {
			weight += uint64(real.GetInitialWeight())
		}
		if state.Weight != nil {
			if *state.Weight > math.MaxUint64-quorum {
				return nil, errIncomplete
			}
			quorum += *state.Weight
		}
		members = append(members, real)
		out.Reals = append(out.Reals, state)
	}
	service.Reals = &pb.RealList{Members: members}
	service.NormalizeMetadata()
	if len(m) != 0 || service.GetScheduler() != pb.Scheduler_SCHEDULER_WLC && weight > 100*uint64(len(out.Reals)) {
		return nil, errIncomplete
	}
	// Validate the create shape before a parent incarnation exists.
	service.Parent.Incarnation = []byte{1}
	err := (&pb.CreateVirtualServiceRequest{Vs: service, InitialSessionSlots: out.Initial, Permit: []byte{1}}).Validate()
	service.Parent.Incarnation = nil
	return out, err
}

func (m *ServicesSnapshot) LoadInventory(virtual, modules *yaml.Node, orders map[string][]string) error {
	if virtual == nil || modules == nil || m.Parents == nil || virtual.Kind != yaml.MappingNode || modules.Kind != yaml.MappingNode {
		return errIncomplete
	}
	m.virtual = map[string]*desiredService{}
	m.modules = map[string]desiredModule{}
	for name, node := range snapshotFields(virtual) {
		service, err := fields(snapshotFields(node)).Service(name)
		if err != nil {
			return fmt.Errorf("virtual_services.%s: %w", name, err)
		}
		if !m.Parents[service.Descriptor.Parent.Name] {
			return errIncomplete
		}
		m.virtual[name] = service
	}
	groups := map[netip.Addr][]string{}
	owners := map[netip.Addr]string{}
	type selector struct {
		vip      netip.Addr
		protocol pb.Transport
		port     int64
	}
	seen := map[selector]bool{}
	for name, node := range snapshotFields(modules) {
		order, ok := orders[name]
		values := fields(snapshotFields(node))
		var metadata string
		if !ok || values == nil || scalar(values, "metadata", "!!str", &metadata) != nil || len(values) != 0 {
			return errIncomplete
		}
		module := &pb.ModuleConfig{Name: name, Metadata: new(metadata), Services: &pb.ServiceList{}}
		if err := module.Validate(); err != nil {
			return err
		}
		m.modules[name] = desiredModule{Order: order, Metadata: metadata}
		parents := map[string]bool{}
		var previous, lastParent string
		for _, member := range order {
			service := m.virtual[member]
			if service == nil {
				return errIncomplete
			}
			// A binding expands once per parent, in lexical child order.
			parent := service.Descriptor.Parent.Name
			if parent == lastParent && member <= previous || parent != lastParent && parents[parent] {
				return fmt.Errorf("unrepresentable binding order for %s: %w", member, errIncomplete)
			}
			parents[parent] = true
			lastParent, previous = parent, member
			vip, _ := netip.AddrFromSlice(service.Descriptor.Key.Vip)
			if owners[vip] != "" && owners[vip] != name {
				return errIncomplete
			}
			owners[vip] = name
			key := service.Descriptor.Key
			protocols := []pb.Transport{key.GetProtocol()}
			if key.Protocol == nil {
				protocols = []pb.Transport{pb.Transport_TRANSPORT_TCP, pb.Transport_TRANSPORT_UDP}
			}
			for _, protocol := range protocols {
				all := selector{vip, protocol, -1}
				anyPort := selector{vip, protocol, -2}
				one := selector{vip, protocol, int64(key.GetPort())}
				if seen[all] || seen[one] || key.Port == nil && seen[anyPort] {
					return fmt.Errorf("overlapping selector: %s", member)
				}
				seen[anyPort] = true
				if key.Port == nil {
					seen[all] = true
				} else {
					seen[one] = true
				}
			}
			groups[vip] = append(groups[vip], member)
		}
	}
	if len(orders) != len(m.modules) {
		return errIncomplete
	}
	for idx := range m.Services {
		row := &m.Services[idx]
		row.Inventory = m.virtual
		if !slices.Equal(row.VirtualServices, groups[row.VIP]) {
			return errIncomplete
		}
	}
	return nil
}
