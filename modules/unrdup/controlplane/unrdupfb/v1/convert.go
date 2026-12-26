package unrdupfb

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"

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
		if config.SourceV4.Addr().IsUnspecified() {
			return nil, errors.New("source_v4 address must not be unspecified")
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
		if block.Addr().Is4In6() || block.Addr().IsUnspecified() {
			return nil, errors.New("source_v6 address must not be IPv4-mapped or unspecified")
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
		peerCount += service.PeersLength()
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
		peerCount, endpointCount := service.PeersLength(), service.EndpointsLength()
		target.Peers, peers = peers[:peerCount:peerCount], peers[peerCount:]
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
	if len(target.Peers) == 0 {
		return errors.New("peers must contain at least one peer")
	}
	if len(target.Endpoints) == 0 {
		return errors.New("endpoints must contain at least one endpoint")
	}
	vip, err := source.Vip(nil).ToAddr()
	if err != nil {
		return fmt.Errorf("vip: %w", err)
	}
	target.VIP = vip.Unmap()
	if target.VIP.IsUnspecified() {
		return errors.New("vip must not be unspecified")
	}

	seen := map[netip.Addr]struct{}{}
	var peer commonfb.IPAddress
	for idx := range target.Peers {
		source.Peers(&peer, idx)
		address, err := peer.ToAddr()
		if err != nil {
			return fmt.Errorf("peers[%d]: %w", idx, err)
		}
		address = address.Unmap()
		if address.IsUnspecified() {
			return fmt.Errorf("peers[%d]: address must not be unspecified", idx)
		}
		if _, ok := seen[address]; ok {
			return fmt.Errorf("peers[%d]: peer %s is listed twice", idx, address)
		}
		seen[address] = struct{}{}
		if address.Is4() && config.SourceV4.Addr().IsUnspecified() {
			return fmt.Errorf("peers[%d]: peer %s needs source_v4 to be set", idx, address)
		}
		if address.Is6() && config.SourceV6.Addr().IsUnspecified() {
			return fmt.Errorf("peers[%d]: peer %s needs source_v6 to be set", idx, address)
		}
		target.Peers[idx] = address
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

		target.Endpoints[idx] = unrdupconfig.Endpoint{Port: port, Proto: protocol}
	}
	return nil
}

// NewShowConfigResponse returns masked sources and unmapped VIPs and peers.
func NewShowConfigResponse(name string, config *unrdupconfig.Config) *xgrpc.FlatBuffer[ShowConfigResponse] {
	// Each IPv6 address needs 16 bytes plus its vector length, table
	// and reference. Each service also has a VIP and two vectors.
	const addressSize = 16 + 4 + 8 + 4
	const serviceSize = addressSize + 16 + 4 + 2*4
	const endpointSize = 2 * flatbuffers.SizeUint32
	size := 128 + len(name) + serviceSize*len(config.Services)
	var maxPeers int
	for _, service := range config.Services {
		size += addressSize*len(service.Peers) + endpointSize*len(service.Endpoints)
		maxPeers = max(maxPeers, len(service.Peers))
	}
	builder := flatbuffers.NewBuilder(size)
	offsets := make([]flatbuffers.UOffsetT, len(config.Services)+maxPeers)
	services, peers := offsets[:len(config.Services)], offsets[len(config.Services):]
	for idx, service := range config.Services {
		vip := commonfb.PutIPAddress(builder, service.VIP)
		for index, peer := range service.Peers {
			peers[index] = commonfb.PutIPAddress(builder, peer)
		}
		peerVector := builder.CreateVectorOfTables(peers[:len(service.Peers)])
		ServiceStartEndpointsVector(builder, len(service.Endpoints))
		for _, endpoint := range slices.Backward(service.Endpoints) {
			var protocol Protocol
			switch endpoint.Proto {
			case unix.IPPROTO_TCP:
				protocol = ProtocolPROTOCOL_TCP
			case unix.IPPROTO_UDP:
				protocol = ProtocolPROTOCOL_UDP
			}
			CreateEndpoint(builder, uint32(endpoint.Port), protocol)
		}
		endpoints := builder.EndVector(len(service.Endpoints))
		ServiceStart(builder)
		ServiceAddVip(builder, vip)
		ServiceAddPeers(builder, peerVector)
		ServiceAddEndpoints(builder, endpoints)
		services[idx] = ServiceEnd(builder)
	}
	serviceVector := builder.CreateVectorOfTables(services)
	ConfigStart(builder)
	if !config.SourceV4.Addr().IsUnspecified() {
		commonfb.PutIPv4Network(builder, config.SourceV4)
		ConfigAddSourceV4(builder, builder.Offset())
	}
	if !config.SourceV6.Addr().IsUnspecified() {
		commonfb.PutIPv6Network(builder, config.SourceV6)
		ConfigAddSourceV6(builder, builder.Offset())
	}
	ConfigAddServices(builder, serviceVector)
	offset := ConfigEnd(builder)
	nameOffset := builder.CreateString(name)
	ShowConfigResponseStart(builder)
	ShowConfigResponseAddName(builder, nameOffset)
	ShowConfigResponseAddConfig(builder, offset)
	builder.Finish(ShowConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigResponse](builder)
}
