package dscpfb

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// The dataplane accepts three marking modes and a six-bit DSCP value.
const (
	MaxFlag = 2
	MaxMark = 63
)

// Settings holds the four prefix sets and their marking independently of
// the wire buffer. The service sorts each set before publication.
type Settings struct {
	SourcePrefixes4      []netip.Prefix
	SourcePrefixes6      []netip.Prefix
	DestinationPrefixes4 []netip.Prefix
	DestinationPrefixes6 []netip.Prefix
	Flag                 uint32
	Mark                 uint32
}

func NewListConfigsRequest() *xgrpc.FlatBuffer[ListConfigsRequest] {
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&ListConfigsRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListConfigsRequest](builder)
}

func NewShowConfigRequest(name string) *xgrpc.FlatBuffer[ShowConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := ShowConfigRequestT{Name: name}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigRequest](builder)
}

func NewDeleteConfigRequest(name string) *xgrpc.FlatBuffer[DeleteConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := DeleteConfigRequestT{Name: name}
	builder.Finish(request.Pack(builder))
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

// Validate requires a whole configuration, with an optional marking.
func (m *Config) Validate() error {
	if m == nil {
		return errors.New("config is required")
	}
	if err := m.DscpConfig(nil).Validate(); err != nil {
		return fmt.Errorf("config: dscp_config: %w", err)
	}
	return nil
}

func (m *DscpConfig) Validate() error {
	if m == nil {
		return nil
	}
	if m.Flag() > MaxFlag {
		return fmt.Errorf("flag %d must be in range 0..%d", m.Flag(), MaxFlag)
	}
	if m.Mark() > MaxMark {
		return fmt.Errorf("mark %d must be in range 0..%d", m.Mark(), MaxMark)
	}
	return nil
}

// ReadConfig decodes the prefix sets from a verified request or response.
// Each slice owns its part of one array and can be compacted in place.
func ReadConfig(config *Config) (Settings, error) {
	if config == nil {
		return Settings{}, errors.New("config is required")
	}
	source4 := config.SourcePrefixes4Length()
	source6 := source4 + config.SourcePrefixes6Length()
	destination4 := source6 + config.DestinationPrefixes4Length()
	prefixes := make([]netip.Prefix, destination4+config.DestinationPrefixes6Length())
	settings := Settings{
		SourcePrefixes4:      prefixes[:source4:source4],
		SourcePrefixes6:      prefixes[source4:source6:source6],
		DestinationPrefixes4: prefixes[source6:destination4:destination4],
		DestinationPrefixes6: prefixes[destination4:],
	}
	var network4 commonfb.IPv4Prefix
	var network6 commonfb.IPv6Prefix
	if err := readPrefixes("source_prefixes4", settings.SourcePrefixes4, &network4, config.SourcePrefixes4); err != nil {
		return Settings{}, err
	}
	if err := readPrefixes("source_prefixes6", settings.SourcePrefixes6, &network6, config.SourcePrefixes6); err != nil {
		return Settings{}, err
	}
	if err := readPrefixes("destination_prefixes4", settings.DestinationPrefixes4, &network4, config.DestinationPrefixes4); err != nil {
		return Settings{}, err
	}
	if err := readPrefixes("destination_prefixes6", settings.DestinationPrefixes6, &network6, config.DestinationPrefixes6); err != nil {
		return Settings{}, err
	}
	if marking := config.DscpConfig(nil); marking != nil {
		settings.Flag, settings.Mark = marking.Flag(), marking.Mark()
	}
	return settings, nil
}

func readPrefixes[Network interface{ ToPrefix() (netip.Prefix, error) }](
	field string, prefixes []netip.Prefix, network Network, read func(Network, int) bool,
) error {
	for idx := range prefixes {
		read(network, idx)
		prefix, err := network.ToPrefix()
		if err != nil {
			return fmt.Errorf("%s[%d]: %w", field, idx, err)
		}
		prefixes[idx] = prefix
	}
	return nil
}

func writePrefixes(
	builder *flatbuffers.Builder, field string, prefixes []netip.Prefix,
	put func(*flatbuffers.Builder, netip.Prefix) error,
) (flatbuffers.UOffsetT, error) {
	for idx, prefix := range slices.Backward(prefixes) {
		if err := put(builder, prefix); err != nil {
			return 0, fmt.Errorf("%s[%d]: %w", field, idx, err)
		}
	}
	return builder.EndVector(len(prefixes)), nil
}

// The three tables and vtables, vector lengths, root, string framing and
// alignment fit in 128 bytes. Only the name and prefix counts vary.
func buildConfig(name string, settings Settings) (*flatbuffers.Builder, flatbuffers.UOffsetT, error) {
	count4 := len(settings.SourcePrefixes4) + len(settings.DestinationPrefixes4)
	count6 := len(settings.SourcePrefixes6) + len(settings.DestinationPrefixes6)
	builder := flatbuffers.NewBuilder(128 + len(name) + commonfb.IPv4PrefixSize*count4 + commonfb.IPv6PrefixSize*count6)

	ConfigStartSourcePrefixes4Vector(builder, len(settings.SourcePrefixes4))
	source4, err := writePrefixes(builder, "source_prefixes4", settings.SourcePrefixes4, commonfb.PutIPv4Prefix)
	if err != nil {
		return nil, 0, err
	}
	ConfigStartSourcePrefixes6Vector(builder, len(settings.SourcePrefixes6))
	source6, err := writePrefixes(builder, "source_prefixes6", settings.SourcePrefixes6, commonfb.PutIPv6Prefix)
	if err != nil {
		return nil, 0, err
	}
	ConfigStartDestinationPrefixes4Vector(builder, len(settings.DestinationPrefixes4))
	destination4, err := writePrefixes(builder, "destination_prefixes4", settings.DestinationPrefixes4, commonfb.PutIPv4Prefix)
	if err != nil {
		return nil, 0, err
	}
	ConfigStartDestinationPrefixes6Vector(builder, len(settings.DestinationPrefixes6))
	destination6, err := writePrefixes(builder, "destination_prefixes6", settings.DestinationPrefixes6, commonfb.PutIPv6Prefix)
	if err != nil {
		return nil, 0, err
	}

	marking := (&DscpConfigT{Flag: settings.Flag, Mark: settings.Mark}).Pack(builder)
	ConfigStart(builder)
	ConfigAddSourcePrefixes4(builder, source4)
	ConfigAddSourcePrefixes6(builder, source6)
	ConfigAddDestinationPrefixes4(builder, destination4)
	ConfigAddDestinationPrefixes6(builder, destination6)
	ConfigAddDscpConfig(builder, marking)
	return builder, ConfigEnd(builder), nil
}

func NewShowConfigResponse(settings Settings) (*xgrpc.FlatBuffer[ShowConfigResponse], error) {
	builder, config, err := buildConfig("", settings)
	if err != nil {
		return nil, err
	}
	ShowConfigResponseStart(builder)
	ShowConfigResponseAddConfig(builder, config)
	builder.Finish(ShowConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigResponse](builder), nil
}

// MarshalUpdateConfig binds a manifest name to a configuration for repeated replay.
func MarshalUpdateConfig(name string, settings Settings) ([]byte, error) {
	builder, config, err := buildConfig(name, settings)
	if err != nil {
		return nil, err
	}
	nameOffset := builder.CreateString(name)
	UpdateConfigRequestStart(builder)
	UpdateConfigRequestAddName(builder, nameOffset)
	UpdateConfigRequestAddConfig(builder, config)
	builder.Finish(UpdateConfigRequestEnd(builder))
	return builder.FinishedBytes(), nil
}

func NewUpdateConfigRequest(name string, settings Settings) (*xgrpc.FlatBuffer[UpdateConfigRequest], error) {
	data, err := MarshalUpdateConfig(name, settings)
	if err != nil {
		return nil, err
	}
	return xgrpc.WrapFlatBuffer[UpdateConfigRequest](data), nil
}
