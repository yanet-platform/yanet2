package nat64fb

import (
	"errors"
	"fmt"
	"math"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64config"
)

const (
	// MaxMTU is the largest MTU accepted by the NAT64 dataplane.
	MaxMTU = math.MaxUint16

	prefixBits  = 96
	prefixBytes = prefixBits / 8

	// Each IPv6 address is flanked by a uint32 and four bytes of padding.
	mappingSize = 32
)

func NewListConfigsRequest() *xgrpc.FlatBuffer[ListConfigsRequest] {
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&ListConfigsRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListConfigsRequest](builder)
}

func NewShowConfigRequest(name string) *xgrpc.FlatBuffer[ShowConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&ShowConfigRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigRequest](builder)
}

func NewDeleteConfigRequest(name string) *xgrpc.FlatBuffer[DeleteConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&DeleteConfigRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[DeleteConfigRequest](builder)
}

func (m *ShowConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}

func (m *DeleteConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}

func (m *UpdateConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	return m.Config(nil).Validate()
}

func (m *Config) Validate() error {
	if m == nil {
		return errors.New("config is required")
	}
	if mtu := m.Mtu(nil); mtu != nil {
		if mtu.Ipv4Mtu() > MaxMTU {
			return fmt.Errorf("config: mtu: ipv4_mtu %d must be in range 0..%d", mtu.Ipv4Mtu(), MaxMTU)
		}
		if mtu.Ipv6Mtu() > MaxMTU {
			return fmt.Errorf("config: mtu: ipv6_mtu %d must be in range 0..%d", mtu.Ipv6Mtu(), MaxMTU)
		}
	}
	return nil
}

// ReadConfig decodes verified input into owned storage. Prefix positions
// select the synthesis network and the last mapping of a shared IPv6 wins.
func ReadConfig(source *Config) (nat64config.Config, error) {
	if source == nil {
		return nat64config.Config{}, errors.New("config is required")
	}
	config := nat64config.Config{
		Prefixes:           make([][prefixBytes]byte, source.PrefixesLength()),
		Mappings:           make([]nat64config.Mapping, source.MappingsLength()),
		IPv4MTU:            1450,
		IPv6MTU:            1280,
		DropUnknownPrefix:  source.DropUnknownPrefix(),
		DropUnknownMapping: source.DropUnknownMapping(),
	}
	if mtu := source.Mtu(nil); mtu != nil {
		config.IPv4MTU, config.IPv6MTU = mtu.Ipv4Mtu(), mtu.Ipv6Mtu()
	}

	seen := make(map[[prefixBytes]byte]struct{}, len(config.Prefixes))
	var prefix commonfb.IPv6Prefix
	for idx := range config.Prefixes {
		source.Prefixes(&prefix, idx)
		if prefix.PrefixLen() != prefixBits {
			return nat64config.Config{}, fmt.Errorf("prefixes[%d]: prefix must be a /%d, got /%d", idx, prefixBits, prefix.PrefixLen())
		}
		address := prefix.Addr(nil).ToAddr().As16()
		network := [prefixBytes]byte(address[:prefixBytes])
		if _, ok := seen[network]; ok {
			return nat64config.Config{}, fmt.Errorf("prefixes[%d]: prefix is listed twice", idx)
		}
		seen[network] = struct{}{}
		config.Prefixes[idx] = network
	}

	mapped := make(map[uint32]struct{}, len(config.Mappings))
	var mapping Mapping
	for idx := range config.Mappings {
		source.Mappings(&mapping, idx)
		ipv4, ipv6 := mapping.Ipv4(nil), mapping.Ipv6(nil).ToAddr()
		if ipv6.Is4In6() {
			return nat64config.Config{}, fmt.Errorf("mappings[%d]: ipv6 %q is not a pure IPv6 address", idx, ipv6)
		}
		if mapping.PrefixIndex() >= uint32(len(config.Prefixes)) {
			return nat64config.Config{}, fmt.Errorf(
				"mappings[%d]: invalid prefix index: got %d, prefixes count %d",
				idx, mapping.PrefixIndex(), len(config.Prefixes),
			)
		}
		if _, ok := mapped[ipv4.Addr()]; ok {
			return nat64config.Config{}, fmt.Errorf("mappings[%d]: ipv4 %s is listed twice", idx, ipv4.ToAddr())
		}
		mapped[ipv4.Addr()] = struct{}{}
		config.Mappings[idx] = nat64config.Mapping{
			IPv4: ipv4.ToAddr(), IPv6: ipv6, PrefixIndex: mapping.PrefixIndex(),
		}
	}
	return config, nil
}

// Both envelopes fit their root, tables, vtables, MTUs, string framing,
// vector lengths and alignment in 128 bytes alongside the variable data.
func buildConfig(name string, config nat64config.Config) (*flatbuffers.Builder, flatbuffers.UOffsetT, error) {
	builder := flatbuffers.NewBuilder(128 + len(name) + commonfb.IPv6PrefixSize*len(config.Prefixes) + mappingSize*len(config.Mappings))
	ConfigStartPrefixesVector(builder, len(config.Prefixes))
	for _, prefix := range slices.Backward(config.Prefixes) {
		var address [16]byte
		copy(address[:], prefix[:])
		ipv6 := commonfb.NewIPv6Address(address)
		commonfb.CreateIPv6Prefix(builder, ipv6.Hi, ipv6.Lo, prefixBits)
	}
	prefixes := builder.EndVector(len(config.Prefixes))

	ConfigStartMappingsVector(builder, len(config.Mappings))
	for idx, mapping := range slices.Backward(config.Mappings) {
		if !mapping.IPv4.Is4() || !mapping.IPv6.Is6() || mapping.IPv6.Zone() != "" {
			return nil, 0, fmt.Errorf("mappings[%d]: expected an IPv4 and an unzoned IPv6 address", idx)
		}
		ipv4 := commonfb.NewIPv4Address(mapping.IPv4.As4())
		ipv6 := commonfb.NewIPv6Address(mapping.IPv6.As16())
		CreateMapping(builder, ipv4.Addr, ipv6.Hi, ipv6.Lo, mapping.PrefixIndex)
	}
	mappings := builder.EndVector(len(config.Mappings))

	ConfigStart(builder)
	ConfigAddPrefixes(builder, prefixes)
	ConfigAddMappings(builder, mappings)
	ConfigAddMtu(builder, CreateMTUConfig(builder, config.IPv4MTU, config.IPv6MTU))
	ConfigAddDropUnknownPrefix(builder, config.DropUnknownPrefix)
	ConfigAddDropUnknownMapping(builder, config.DropUnknownMapping)
	return builder, ConfigEnd(builder), nil
}

func NewShowConfigResponse(config nat64config.Config) (*xgrpc.FlatBuffer[ShowConfigResponse], error) {
	builder, offset, err := buildConfig("", config)
	if err != nil {
		return nil, err
	}
	ShowConfigResponseStart(builder)
	ShowConfigResponseAddConfig(builder, offset)
	builder.Finish(ShowConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigResponse](builder), nil
}

// MarshalUpdateConfig binds a manifest name to the captured settings for replay.
func MarshalUpdateConfig(name string, config nat64config.Config) ([]byte, error) {
	builder, offset, err := buildConfig(name, config)
	if err != nil {
		return nil, err
	}
	nameOffset := builder.CreateString(name)
	UpdateConfigRequestStart(builder)
	UpdateConfigRequestAddName(builder, nameOffset)
	UpdateConfigRequestAddConfig(builder, offset)
	builder.Finish(UpdateConfigRequestEnd(builder))
	return builder.FinishedBytes(), nil
}

// NewUpdateConfigRequest sends both MTUs explicitly, including zeroes.
func NewUpdateConfigRequest(name string, config nat64config.Config) (*xgrpc.FlatBuffer[UpdateConfigRequest], error) {
	data, err := MarshalUpdateConfig(name, config)
	if err != nil {
		return nil, err
	}
	return xgrpc.WrapFlatBuffer[UpdateConfigRequest](data), nil
}
