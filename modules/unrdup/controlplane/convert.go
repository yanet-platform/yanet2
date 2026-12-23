package unrdup

import (
	"errors"
	"fmt"
	"net/netip"

	"github.com/yanet-platform/xnetip"
	"golang.org/x/sys/unix"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

func sourceIsSet(source xnetip.Network) bool {
	addr := source.Addr()
	return addr.IsValid() && !addr.IsUnspecified()
}

func configFromProto(request *unrduppb.Config) (*ModuleConfig, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	sourceV4, err := sourceV4FromProto(request.GetSourceV4())
	if err != nil {
		return nil, err
	}

	sourceV6, err := sourceV6FromProto(request.GetSourceV6())
	if err != nil {
		return nil, err
	}

	services := make([]unrdupshm.Service, 0, len(request.GetServices()))
	for idx, service := range request.GetServices() {
		converted, err := serviceFromProto(service)
		if err != nil {
			return nil, fmt.Errorf("service %d: %w", idx, err)
		}

		services = append(services, converted)
	}
	if err := unrdupshm.ValidateProjection(services); err != nil {
		return nil, err
	}

	return &ModuleConfig{
		SourceV4: sourceV4,
		SourceV6: sourceV6,
		Services: services,
	}, nil
}

func serviceFromProto(
	service *unrduppb.Service,
) (unrdupshm.Service, error) {
	vip, err := service.GetVip().ToAddr()
	if err != nil {
		return unrdupshm.Service{}, fmt.Errorf("vip: %w", err)
	}

	var lists [2][]netip.Addr
	for idx, list := range []*unrduppb.AddressList{service.Peers, service.Locals} {
		lists[idx] = make([]netip.Addr, len(list.Members))
		for pos, member := range list.Members {
			address, err := member.ToAddr()
			if err != nil {
				return unrdupshm.Service{}, err
			}
			lists[idx][pos] = address
		}
	}

	endpoints := make([]unrdupshm.Endpoint, 0, len(service.GetEndpoints()))
	for _, endpoint := range service.GetEndpoints() {
		converted := endpointFromProto(endpoint)
		endpoints = append(endpoints, converted)
	}

	return unrdupshm.Service{
		VIP:   vip,
		Peers: lists[0], Locals: lists[1], Ingress: service.Ingress,
		Incarnation: [32]byte(service.Incarnation), ModuleIncarnation: [32]byte(service.ModuleIncarnation),
		FanoutRate: service.FanoutRate, FanoutBurst: service.FanoutBurst,
		Endpoints: endpoints,
	}, nil
}

func endpointFromProto(endpoint *unrduppb.Endpoint) unrdupshm.Endpoint {
	var proto uint8
	switch endpoint.GetProtocol() {
	case unrduppb.Protocol_PROTOCOL_TCP:
		proto = unix.IPPROTO_TCP
	case unrduppb.Protocol_PROTOCOL_UDP:
		proto = unix.IPPROTO_UDP
	}

	return unrdupshm.Endpoint{
		VSIncarnation: [32]byte(endpoint.VsIncarnation),
		Port:          uint16(endpoint.GetPort()),
		Proto:         proto,
	}
}

func sourceV4FromProto(source *commonpb.IPv4Network) (xnetip.Network, error) {
	if source == nil {
		return xnetip.Network{}, nil
	}

	net, err := source.ToNetwork4()
	if err != nil {
		return xnetip.Network{}, fmt.Errorf("source: %w", err)
	}

	return checkSource(xnetip.NetworkFrom4(net))
}

func sourceV6FromProto(source *commonpb.IPv6Network) (xnetip.Network, error) {
	if source == nil {
		return xnetip.Network{}, nil
	}

	net, err := source.ToNetwork6()
	if err != nil {
		return xnetip.Network{}, fmt.Errorf("source: %w", err)
	}
	if net.Addr().Is4In6() {
		return xnetip.Network{}, fmt.Errorf("source %s must not be IPv4-mapped", net)
	}

	return checkSource(xnetip.NetworkFrom6(net))
}

func checkSource(source xnetip.Network) (xnetip.Network, error) {
	prefix, ok := source.Prefix()
	if !ok || prefix.Bits() != source.Addr().BitLen() || !unrdupshm.ValidSource(source.Addr()) {
		return xnetip.Network{}, errors.New("invalid fixed source address or mask")
	}

	return source, nil
}

func (m *ModuleConfig) ToProto() *unrduppb.Config {
	services := make([]*unrduppb.Service, 0, len(m.Services))
	for idx := range m.Services {
		services = append(services, serviceToProto(&m.Services[idx]))
	}

	return &unrduppb.Config{
		SourceV4: sourceV4ToProto(m.SourceV4),
		SourceV6: sourceV6ToProto(m.SourceV6),
		Services: services,
	}
}

func serviceToProto(service *unrdupshm.Service) *unrduppb.Service {
	addresses := func(members []netip.Addr) *unrduppb.AddressList {
		list := &unrduppb.AddressList{}
		for _, member := range members {
			list.Members = append(list.Members, commonpb.NewIPAddressFromAddr(member))
		}
		return list
	}

	endpoints := make([]*unrduppb.Endpoint, 0, len(service.Endpoints))
	for _, endpoint := range service.Endpoints {
		protocol := unrduppb.Protocol_PROTOCOL_UNSPECIFIED
		switch endpoint.Proto {
		case unix.IPPROTO_TCP:
			protocol = unrduppb.Protocol_PROTOCOL_TCP
		case unix.IPPROTO_UDP:
			protocol = unrduppb.Protocol_PROTOCOL_UDP
		}

		endpoints = append(endpoints, &unrduppb.Endpoint{
			VsIncarnation: endpoint.VSIncarnation[:],
			Port:          uint32(endpoint.Port),
			Protocol:      protocol,
		})
	}

	return &unrduppb.Service{
		Vip:   commonpb.NewIPAddressFromAddr(service.VIP),
		Peers: addresses(service.Peers), Locals: addresses(service.Locals), Ingress: service.Ingress,
		Incarnation: service.Incarnation[:], ModuleIncarnation: service.ModuleIncarnation[:],
		FanoutRate: service.FanoutRate, FanoutBurst: service.FanoutBurst,
		Endpoints: endpoints,
	}
}

func sourceV4ToProto(source xnetip.Network) *commonpb.IPv4Network {
	net, ok := source.IPv4()
	if !ok || !sourceIsSet(source) {
		return nil
	}

	return commonpb.NewIPv4NetworkFrom4(net)
}

func sourceV6ToProto(source xnetip.Network) *commonpb.IPv6Network {
	net, ok := source.IPv6()
	if !ok || !sourceIsSet(source) {
		return nil
	}

	return commonpb.NewIPv6NetworkFrom6(net)
}
