package unrdupfb

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/yanet-platform/xnetip"
	"golang.org/x/sys/unix"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
)

// ReadConfig decodes verified bytes into owned services and checks the
// source networks, peer families and ownership of each VIP and port.
func ReadConfig(source *Config) (*unrdupconfig.Config, error) {
	if source == nil {
		return nil, errors.New("config is required")
	}
	config := &unrdupconfig.Config{}
	if network := source.SourceV4(nil); network != nil {
		block, err := network.ToContiguous()
		if err != nil {
			return nil, fmt.Errorf("source_v4: %w", err)
		}
		config.SourceV4 = block.Network()
		if bits, _ := config.SourceV4.PrefixLen(); bits != 32 || !unrdupconfig.ValidSource(config.SourceV4.Addr()) {
			return nil, errors.New("invalid source_v4 address or mask")
		}
	}
	if network := source.SourceV6(nil); network != nil {
		block, err := xnetip.Network6From(network.Addr(nil).ToAddr(), network.Mask(nil).ToAddr())
		if err != nil {
			return nil, fmt.Errorf("source_v6: %w", err)
		}
		if _, ok := block.PrefixLen(); !ok {
			return nil, errors.New("source_v6 mask must be contiguous")
		}
		if bits, _ := block.PrefixLen(); bits != 128 || !unrdupconfig.ValidSource(block.Addr()) {
			return nil, errors.New("invalid source_v6 address or mask (IPv4-mapped or unspecified)")
		}
		config.SourceV6 = block
	}

	// Bound expansion of shared vectors before allocating one backing
	// slice per element type for the entire configuration.
	budget := len(source.Table().Bytes) / flatbuffers.SizeUint32
	var service Service
	var peerCount, endpointCount int
	for idx := range source.ServicesLength() {
		source.Services(&service, idx)
		peerCount += service.PeersLength() + service.LocalsLength()
		endpointCount += service.EndpointsLength()
		if peerCount+endpointCount > budget {
			return nil, fmt.Errorf("services[%d]: expanded vectors exceed the message size", idx)
		}
	}
	peers := make([]netip.Addr, peerCount)
	endpoints := make([]unrdupconfig.Endpoint, endpointCount)
	served := make(map[netip.AddrPort]portOwner, endpointCount)
	config.Services = make([]unrdupconfig.Service, source.ServicesLength())
	for idx := range config.Services {
		source.Services(&service, idx)
		target := &config.Services[idx]
		peerCount, endpointCount := service.PeersLength()+service.LocalsLength(), service.EndpointsLength()
		n := service.PeersLength()
		target.Peers, target.Locals, peers = peers[:n:n], peers[n:peerCount:peerCount], peers[peerCount:]
		target.Endpoints, endpoints = endpoints[:endpointCount:endpointCount], endpoints[endpointCount:]
		if err := readService(&service, config, idx, served); err != nil {
			return nil, fmt.Errorf("config: services[%d]: %w", idx, err)
		}
	}
	return config, nil
}

type portOwner struct {
	Service   int
	Protocols uint8
}

func readService(source *Service, config *unrdupconfig.Config, index int, served map[netip.AddrPort]portOwner) error {
	target := &config.Services[index]
	// FlatBuffers lengths alone cannot distinguish absent and empty lists.
	table := source.Table()
	if table.Offset(6) == 0 {
		return errors.New("peers are required")
	}
	if table.Offset(10) == 0 || len(source.Ingress()) == 0 || len(source.Ingress()) > 79 || !utf8.Valid(source.Ingress()) || source.FanoutRate() == 0 || source.FanoutBurst() == 0 {
		return errors.New("locals, ingress and positive rate and burst are required")
	}
	if !validIdentity(source.ModuleIncarnationBytes()) {
		return errors.New("invalid module incarnation")
	}
	target.Ingress = string(source.Ingress())
	target.ModuleIncarnation = [32]byte(source.ModuleIncarnationBytes())
	target.FanoutRate, target.FanoutBurst = source.FanoutRate(), source.FanoutBurst()
	if len(target.Endpoints) == 0 {
		return errors.New("endpoints must contain at least one endpoint")
	}
	vip, err := source.Vip(nil).ToAddr()
	if err != nil {
		return fmt.Errorf("vip: %w", err)
	}
	if vip.Is4In6() {
		return errors.New("vip must not be IPv4-mapped")
	}
	target.VIP = vip
	target.Incarnation = sha256.Sum256(vip.AsSlice())
	if target.VIP.IsUnspecified() {
		return errors.New("vip must not be unspecified")
	}

	var member commonfb.IPAddress
	for _, list := range []struct {
		Name      string
		Addresses []netip.Addr
		Read      func(*commonfb.IPAddress, int) bool
	}{{"peers", target.Peers, source.Peers}, {"locals", target.Locals, source.Locals}} {
		for idx := range list.Addresses {
			list.Read(&member, idx)
			address, err := member.ToAddr()
			if err != nil {
				return fmt.Errorf("%s[%d]: %w", list.Name, idx, err)
			}
			if address.Is4In6() || address.IsUnspecified() {
				return fmt.Errorf("%s[%d]: address must not be unspecified or IPv4-mapped", list.Name, idx)
			}
			list.Addresses[idx] = address
		}
	}
	var endpoint Endpoint
	for idx := range target.Endpoints {
		source.Endpoints(&endpoint, idx)
		if port := endpoint.Port(); port == 0 || port > math.MaxUint16 {
			return fmt.Errorf("endpoints[%d]: port %d must be in range 1..%d", idx, port, math.MaxUint16)
		}
		var protocol uint8
		switch endpoint.Protocol() {
		case ProtocolPROTOCOL_TCP:
			protocol = unix.IPPROTO_TCP
		case ProtocolPROTOCOL_UDP:
			protocol = unix.IPPROTO_UDP
		default:
			return fmt.Errorf("endpoints[%d]: protocol unknown value %d", idx, endpoint.Protocol())
		}
		port := uint16(endpoint.Port())
		key := netip.AddrPortFrom(target.VIP, port)
		owner, present := served[key]
		if present && owner.Service != index {
			return fmt.Errorf("%s is already served by service %d", key, owner.Service)
		}
		bit := uint8(1 << endpoint.Protocol())
		if owner.Protocols&bit != 0 {
			return fmt.Errorf("endpoints[%d]: endpoint %d is listed twice", idx, port)
		}
		served[key] = portOwner{Service: index, Protocols: owner.Protocols | bit}

		if !validIdentity(endpoint.VsIncarnationBytes()) {
			return fmt.Errorf("endpoints[%d]: invalid VS incarnation", idx)
		}
		target.Endpoints[idx] = unrdupconfig.Endpoint{VSIncarnation: [32]byte(endpoint.VsIncarnationBytes()), Port: port, Proto: protocol}
	}
	return nil
}

func NewShowConfigResponse(name string, config *unrdupconfig.Config) *xgrpc.FlatBuffer[ShowConfigResponse] {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish((&ShowConfigResponseT{Name: name, Config: ConfigObject(config)}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigResponse](builder)
}

func ConfigObject(m *unrdupconfig.Config) *ConfigT {
	services := make([]*ServiceT, 0, len(m.Services))
	for idx := range m.Services {
		services = append(services, serviceObject(&m.Services[idx]))
	}

	config := &ConfigT{Services: services}
	if !m.SourceV4.Addr().IsUnspecified() {
		config.SourceV4 = commonfb.NewIPv4Network(m.SourceV4)
	}
	if !m.SourceV6.Addr().IsUnspecified() {
		config.SourceV6 = commonfb.NewIPv6Network(m.SourceV6)
	}
	return config
}

func serviceObject(service *unrdupconfig.Service) *ServiceT {
	addresses := func(members []netip.Addr) []*commonfb.IPAddressT {
		list := make([]*commonfb.IPAddressT, 0, len(members))
		for _, member := range members {
			list = append(list, commonfb.NewIPAddressFromAddr(member))
		}
		return list
	}

	endpoints := make([]*EndpointT, 0, len(service.Endpoints))
	for _, endpoint := range service.Endpoints {
		protocol := ProtocolPROTOCOL_UNSPECIFIED
		switch endpoint.Proto {
		case unix.IPPROTO_TCP:
			protocol = ProtocolPROTOCOL_TCP
		case unix.IPPROTO_UDP:
			protocol = ProtocolPROTOCOL_UDP
		}

		endpoints = append(endpoints, &EndpointT{
			VsIncarnation: endpoint.VSIncarnation[:],
			Port:          uint32(endpoint.Port),
			Protocol:      protocol,
		})
	}

	return &ServiceT{
		Vip:   commonfb.NewIPAddressFromAddr(service.VIP),
		Peers: addresses(service.Peers), Locals: addresses(service.Locals), Ingress: service.Ingress,
		ModuleIncarnation: service.ModuleIncarnation[:],
		FanoutRate:        service.FanoutRate, FanoutBurst: service.FanoutBurst,
		Endpoints: endpoints,
	}
}
