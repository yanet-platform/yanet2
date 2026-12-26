//go:build linux && (amd64 || arm64)

// Package unrdupshm builds unrdup configurations in shared memory without cgo.
package unrdupshm

import (
	"errors"
	"fmt"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/xnetip"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
)

const (
	moduleType      = "unrdup"
	configSize      = unsafe.Sizeof(layout.UnrdupModuleConfig{})
	serviceSize     = unsafe.Sizeof(layout.UnrdupService{})
	peerSize        = unsafe.Sizeof(layout.UnrdupPeer{})
	endpointSize    = unsafe.Sizeof(layout.UnrdupEndpoint{})
	classifier4Size = unsafe.Sizeof(layout.UnrdupClassifierIp4{})
	classifier6Size = unsafe.Sizeof(layout.UnrdupClassifierIp6{})
)

// ErrInvalidService marks a service the configuration cannot take.
var ErrInvalidService = errors.New("invalid unrdup service")

// moduleCounter is a counter every unrdup configuration registers in its
// module counter registry.
type moduleCounter struct {
	Name string
	// Size is the count of values the counter holds.
	Size uint64
}

// moduleCounters are the counters every unrdup configuration registers,
// in registration order.
var moduleCounters = []moduleCounter{
	{Name: "unrdup_redistributed", Size: 2},
	{Name: "unrdup_tunneled_received", Size: 2},
	{Name: "unrdup_clones_sent", Size: 2},
	{Name: "unrdup_clone_failed", Size: 1},
	{Name: "unrdup_encap_failed", Size: 1},
	{Name: "unrdup_peer_no_source", Size: 1},
	{Name: "unrdup_unserved", Size: 1},
	{Name: "unrdup_misaddressed", Size: 1},
	{Name: "unrdup_malformed", Size: 1},
}

// moduleCounterIDs returns where a configuration keeps the index of each
// module counter, in the order of the module counters.
func moduleCounterIDs(config *layout.UnrdupModuleConfig) []*uint64 {
	return []*uint64{
		&config.RedistributedCounterId,
		&config.TunneledReceivedCounterId,
		&config.ClonesSentCounterId,
		&config.CloneFailedCounterId,
		&config.EncapFailedCounterId,
		&config.PeerNoSourceCounterId,
		&config.UnservedCounterId,
		&config.MisaddressedCounterId,
		&config.MalformedCounterId,
	}
}

// NewConfig builds an unrdup configuration of the sources and services in
// the agent's memory.
//
// An ICMP error to a VIP quoting one of its endpoints is cloned to every
// peer of the service, tunnelled from the source of the peer's family; a
// zero source leaves its family's peers unreached. A VIP or a peer of no
// family is refused as an invalid service, a module name its field cannot
// hold whole as an invalid name, both before anything is allocated. A
// later failure frees what the build took and unlinks its memory contexts;
// an exhausted agent fails with the allocator's out-of-memory error.
func NewConfig(owner *agent.Agent, name string, settings unrdupconfig.Config) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return nil, err
	}
	services := settings.Services
	if err := checkServices(services); err != nil {
		return nil, fmt.Errorf("unrdup module %q: %w", name, err)
	}

	context := &owner.Agent.MemoryContext
	config := (*layout.UnrdupModuleConfig)(shmalloc.ContextAlloc(context, configSize))
	if config == nil {
		return nil, fmt.Errorf("allocate unrdup module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*config = layout.UnrdupModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, moduleType, name); err != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(config), configSize)
		return nil, err
	}
	// No registry or generation has seen the module, so a failure destroys
	// it at once.
	//
	// Every free of the walk is safe on a part the build left zeroed.
	defer func() {
		if err != nil {
			destroy(config)
		}
	}()

	ids := moduleCounterIDs(config)
	for idx, counter := range moduleCounters {
		id, err := cpconfig.RegisterCounter(&config.CpModule.CounterRegistry, counter.Name, counter.Size)
		if err != nil {
			return nil, fmt.Errorf("register counter %q of unrdup module %q: %w", counter.Name, name, err)
		}
		*ids[idx] = id
	}
	setSources(config, settings.SourceV4, settings.SourceV6)

	if err := buildServices(config, services); err != nil {
		return nil, fmt.Errorf("unrdup module %q: %w", name, err)
	}
	if err := buildFamily4(config, familyRules(services, true)); err != nil {
		return nil, fmt.Errorf("unrdup module %q: build the ip4 endpoints: %w", name, err)
	}
	if err := buildFamily6(config, familyRules(services, false)); err != nil {
		return nil, fmt.Errorf("unrdup module %q: build the ip6 endpoints: %w", name, err)
	}
	return &config.CpModule, nil
}

// checkServices refuses services the build cannot take, before it
// allocates anything.
func checkServices(services []unrdupconfig.Service) error {
	for idx := range services {
		service := &services[idx]
		if !service.VIP.IsValid() {
			return fmt.Errorf("%w: service %d: the vip is no ipv4 or ipv6 address", ErrInvalidService, idx)
		}
		for peer, addr := range service.Peers {
			if !addr.IsValid() {
				return fmt.Errorf("%w: service %d: peer %d is no ipv4 or ipv6 address", ErrInvalidService, idx, peer)
			}
		}
	}
	return nil
}

// setSources writes the outer tunnel source of each family, address and
// mask, as the dataplane reads them.
func setSources(config *layout.UnrdupModuleConfig, source4 xnetip.Network4, source6 xnetip.Network6) {
	addr4, mask4 := source4.Addr().As4(), source4.Mask().As4()
	net4 := unsafe.Slice((*byte)(unsafe.Pointer(&config.Source4)), unsafe.Sizeof(config.Source4))
	copy(net4, addr4[:])
	copy(net4[len(addr4):], mask4[:])

	addr6, mask6 := source6.Addr().As16(), source6.Mask().As16()
	net6 := unsafe.Slice((*byte)(unsafe.Pointer(&config.Source6)), unsafe.Sizeof(config.Source6))
	copy(net6, addr6[:])
	copy(net6[len(addr6):], mask6[:])
}

// setAddr writes an address into the address field of a peer and returns
// its family; an IPv4-mapped IPv6 address is an IPv4 one.
func setAddr(dst *layout.NetAddr, addr netip.Addr) layout.IpFamily {
	field := unsafe.Slice((*byte)(unsafe.Pointer(dst)), unsafe.Sizeof(*dst))
	copy(field, addr.Unmap().AsSlice())
	if addr.Unmap().Is4() {
		return layout.IpFamilyIp4
	}
	return layout.IpFamilyIp6
}

// buildServices writes the services and the peers of each, a service
// without peers holding none.
func buildServices(config *layout.UnrdupModuleConfig, services []unrdupconfig.Service) error {
	if len(services) == 0 {
		return nil
	}
	context := &config.CpModule.Entity.MemoryContext
	size := serviceSize * uintptr(len(services))
	block := shmalloc.ContextAlloc(context, size)
	if block == nil {
		return fmt.Errorf("allocate services: %w", shmalloc.ErrNoMemory)
	}
	clear(unsafe.Slice((*byte)(block), size))
	config.Services.Set((*layout.UnrdupService)(block))
	config.ServiceCount = uint64(len(services))

	built := unsafe.Slice(config.Services.Get(), len(services))
	for idx := range services {
		peers := services[idx].Peers
		if len(peers) == 0 {
			continue
		}
		size := peerSize * uintptr(len(peers))
		block := shmalloc.ContextAlloc(context, size)
		if block == nil {
			return fmt.Errorf("allocate the peers of service %d: %w", idx, shmalloc.ErrNoMemory)
		}
		clear(unsafe.Slice((*byte)(block), size))
		built[idx].Peers.Set((*layout.UnrdupPeer)(block))
		built[idx].PeerCount = uint64(len(peers))
		written := unsafe.Slice(built[idx].Peers.Get(), len(peers))
		for peer := range written {
			written[peer].Family = setAddr(&written[peer].Addr, peers[peer])
		}
	}
	return nil
}

// endpointRule is one rule of a family's classifier: the VIP and the port
// it matches and the endpoint a match names.
type endpointRule struct {
	VIP      netip.Addr
	Port     uint16
	Endpoint layout.UnrdupEndpoint
}

// protoBit returns the transport bit of an endpoint's protocol, zero for
// a protocol other than TCP and UDP.
func protoBit(proto uint8) uint32 {
	switch proto {
	case unix.IPPROTO_TCP:
		return uint32(layout.UnrdupProtoTcpBit)
	case unix.IPPROTO_UDP:
		return uint32(layout.UnrdupProtoUdpBit)
	default:
		return 0
	}
}

// familyRules returns the classifier rules of the services of a family,
// in service and endpoint order.
//
// Endpoints of one VIP and port share a rule, the first service's, so a
// port served over both transports stays one match carrying both bits;
// an endpoint of another transport makes no rule.
func familyRules(services []unrdupconfig.Service, is4 bool) []endpointRule {
	type key struct {
		VIP  netip.Addr
		Port uint16
	}
	var rules []endpointRule
	index := map[key]int{}
	for idx := range services {
		vip := services[idx].VIP.Unmap()
		if vip.Is4() != is4 {
			continue
		}
		for _, endpoint := range services[idx].Endpoints {
			bit := protoBit(endpoint.Proto)
			if bit == 0 {
				continue
			}
			at := key{VIP: vip, Port: endpoint.Port}
			if rule, ok := index[at]; ok {
				rules[rule].Endpoint.ProtoMask |= bit
				continue
			}
			index[at] = len(rules)
			rules = append(rules, endpointRule{
				VIP:      vip,
				Port:     endpoint.Port,
				Endpoint: layout.UnrdupEndpoint{ServiceIdx: uint64(idx), ProtoMask: bit},
			})
		}
	}
	return rules
}

// newEndpoints writes the endpoint of every rule, in rule order, the
// index a classifier match names.
func newEndpoints(context *layout.MemoryContext, rules []endpointRule) (*layout.UnrdupEndpoint, error) {
	size := endpointSize * uintptr(len(rules))
	block := shmalloc.ContextAlloc(context, size)
	if block == nil {
		return nil, fmt.Errorf("allocate endpoints: %w", shmalloc.ErrNoMemory)
	}
	clear(unsafe.Slice((*byte)(block), size))
	endpoints := (*layout.UnrdupEndpoint)(block)
	written := unsafe.Slice(endpoints, len(rules))
	for idx := range rules {
		written[idx].ServiceIdx = rules[idx].Endpoint.ServiceIdx
		written[idx].ProtoMask = rules[idx].Endpoint.ProtoMask
	}
	return endpoints, nil
}

// buildFamily4 writes the IPv4 endpoints and their classifier: the VIP
// and the port of every rule, joined and decoded into the rule's index.
//
// A family without rules gets neither and is never queried.
func buildFamily4(config *layout.UnrdupModuleConfig, rules []endpointRule) error {
	if len(rules) == 0 {
		return nil
	}
	context := &config.CpModule.Entity.MemoryContext
	endpoints, err := newEndpoints(context, rules)
	if err != nil {
		return err
	}
	config.Endpoints4.Set(endpoints)
	config.Endpoint4Count = uint64(len(rules))

	block := shmalloc.ContextAlloc(context, classifier4Size)
	if block == nil {
		return fmt.Errorf("allocate the classifier: %w", shmalloc.ErrNoMemory)
	}
	classifier := (*layout.UnrdupClassifierIp4)(block)
	*classifier = layout.UnrdupClassifierIp4{}
	config.Classifier4.Set(classifier)

	nets := make([]classify.Net4Rule, len(rules))
	for idx := range rules {
		nets[idx] = classify.Net4Rule{Prefixes: []netip.Prefix{netip.PrefixFrom(rules[idx].VIP, 32)}}
	}
	net, err := classify.CompileNet4(nets)
	if err != nil {
		return err
	}
	if err := net.Commit(&classifier.SrcAttr, &config.CpModule.Entity, "ip4:net4_src"); err != nil {
		return err
	}
	return joinPorts(context, &config.CpModule.Entity, net.Stage(), rules, endpointTables{
		Prefix:    "ip4",
		PortAttr:  &classifier.PortAttr,
		RootJoint: &classifier.RootJoint,
		RuleMap:   &classifier.RuleMap,
	})
}

// buildFamily6 writes the IPv6 endpoints and their classifier in the
// shape of the IPv4 ones.
func buildFamily6(config *layout.UnrdupModuleConfig, rules []endpointRule) error {
	if len(rules) == 0 {
		return nil
	}
	context := &config.CpModule.Entity.MemoryContext
	endpoints, err := newEndpoints(context, rules)
	if err != nil {
		return err
	}
	config.Endpoints6.Set(endpoints)
	config.Endpoint6Count = uint64(len(rules))

	block := shmalloc.ContextAlloc(context, classifier6Size)
	if block == nil {
		return fmt.Errorf("allocate the classifier: %w", shmalloc.ErrNoMemory)
	}
	classifier := (*layout.UnrdupClassifierIp6)(block)
	*classifier = layout.UnrdupClassifierIp6{}
	config.Classifier6.Set(classifier)

	full := [16]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	nets := make([]classify.Net6Rule, len(rules))
	for idx := range rules {
		nets[idx] = classify.Net6Rule{Networks: []classify.Net6Network{{Addr: rules[idx].VIP.As16(), Mask: full}}}
	}
	net, err := classify.CompileNet6(nets, &classifier.SrcAttr, &config.CpModule.Entity, "ip6:net6_src")
	if err != nil {
		return err
	}
	return joinPorts(context, &config.CpModule.Entity, net.Stage(), rules, endpointTables{
		Prefix:    "ip6",
		PortAttr:  &classifier.PortAttr,
		RootJoint: &classifier.RootJoint,
		RuleMap:   &classifier.RuleMap,
	})
}

// endpointTables are where a family's classifier keeps its port attribute,
// its joint and its rule map.
type endpointTables struct {
	Prefix    string
	PortAttr  *layout.ClassifyAttrPort
	RootJoint *layout.ValueTable
	RuleMap   *layout.Vline
}

// joinPorts compiles the port attribute of the rules, joins the VIP stage
// with it into a table of the entity and decodes the joint into the rule
// map.
func joinPorts(context *layout.MemoryContext, entity *layout.CpEntity, vips *classify.Stage, rules []endpointRule, tables endpointTables) error {
	ports := make([]classify.PortRule, len(rules))
	members := make([]bool, len(rules))
	for idx := range rules {
		ports[idx] = classify.PortRule{Ranges: []classify.PortRange{{From: rules[idx].Port, To: rules[idx].Port}}}
		members[idx] = true
	}
	port := classify.CompilePort(ports)
	if err := port.Commit(tables.PortAttr, context, tables.Prefix+":port_src"); err != nil {
		return err
	}
	joint, err := vips.Join(port.Stage(), tables.RootJoint, entity, tables.Prefix+":root_joint")
	if err != nil {
		return err
	}
	return joint.Decode(members, tables.RuleMap, context, tables.Prefix+":rules")
}
