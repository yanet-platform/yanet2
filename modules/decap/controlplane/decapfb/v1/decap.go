package decapfb

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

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

func (m *UpdateConfigRequest) Validate() error {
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

// ReadPrefixes decodes a verified update or read response into owned slices.
// The caller may sort and compact them in place.
func ReadPrefixes(message interface {
	Prefixes4Length() int
	Prefixes4(*commonfb.IPv4Prefix, int) bool
	Prefixes6Length() int
	Prefixes6(*commonfb.IPv6Prefix, int) bool
}) ([]netip.Prefix, []netip.Prefix, error) {
	count4, count6 := message.Prefixes4Length(), message.Prefixes6Length()
	prefixes := make([]netip.Prefix, count4+count6)
	prefixes4, prefixes6 := prefixes[:count4:count4], prefixes[count4:]
	var network4 commonfb.IPv4Prefix
	for idx := range prefixes4 {
		message.Prefixes4(&network4, idx)
		prefix, err := network4.ToPrefix()
		if err != nil {
			return nil, nil, fmt.Errorf("prefixes4[%d]: %w", idx, err)
		}
		prefixes4[idx] = prefix
	}
	var network6 commonfb.IPv6Prefix
	for idx := range prefixes6 {
		message.Prefixes6(&network6, idx)
		prefix, err := network6.ToPrefix()
		if err != nil {
			return nil, nil, fmt.Errorf("prefixes6[%d]: %w", idx, err)
		}
		prefixes6[idx] = prefix
	}
	return prefixes4, prefixes6, nil
}

// Allow one cache line for the root, table, vtable, lengths and alignment.
// Both RPCs carry the same fixed-width vectors.
func prefixBuilder(name string, prefixes4, prefixes6 []netip.Prefix) *flatbuffers.Builder {
	return flatbuffers.NewBuilder(64 + len(name) + commonfb.IPv4PrefixSize*len(prefixes4) + commonfb.IPv6PrefixSize*len(prefixes6))
}

func buildPrefixes(builder *flatbuffers.Builder, prefixes4, prefixes6 []netip.Prefix) (flatbuffers.UOffsetT, flatbuffers.UOffsetT, error) {
	ShowConfigResponseStartPrefixes4Vector(builder, len(prefixes4))
	for idx, prefix := range slices.Backward(prefixes4) {
		if err := commonfb.PutIPv4Prefix(builder, prefix); err != nil {
			return 0, 0, fmt.Errorf("prefixes4[%d]: %w", idx, err)
		}
	}
	offset4 := builder.EndVector(len(prefixes4))
	ShowConfigResponseStartPrefixes6Vector(builder, len(prefixes6))
	for idx, prefix := range slices.Backward(prefixes6) {
		if err := commonfb.PutIPv6Prefix(builder, prefix); err != nil {
			return 0, 0, fmt.Errorf("prefixes6[%d]: %w", idx, err)
		}
	}
	return offset4, builder.EndVector(len(prefixes6)), nil
}

func NewShowConfigResponse(prefixes4, prefixes6 []netip.Prefix) (*xgrpc.FlatBuffer[ShowConfigResponse], error) {
	builder := prefixBuilder("", prefixes4, prefixes6)
	offset4, offset6, err := buildPrefixes(builder, prefixes4, prefixes6)
	if err != nil {
		return nil, err
	}
	ShowConfigResponseStart(builder)
	ShowConfigResponseAddPrefixes4(builder, offset4)
	ShowConfigResponseAddPrefixes6(builder, offset6)
	builder.Finish(ShowConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigResponse](builder), nil
}

// MarshalUpdateConfig binds a name to both prefix sets for repeated replay.
func MarshalUpdateConfig(name string, prefixes4, prefixes6 []netip.Prefix) ([]byte, error) {
	builder := prefixBuilder(name, prefixes4, prefixes6)
	offset4, offset6, err := buildPrefixes(builder, prefixes4, prefixes6)
	if err != nil {
		return nil, err
	}
	nameOffset := builder.CreateString(name)
	UpdateConfigRequestStart(builder)
	UpdateConfigRequestAddName(builder, nameOffset)
	UpdateConfigRequestAddPrefixes4(builder, offset4)
	UpdateConfigRequestAddPrefixes6(builder, offset6)
	builder.Finish(UpdateConfigRequestEnd(builder))
	return builder.FinishedBytes(), nil
}

func NewUpdateConfigRequest(name string, prefixes4, prefixes6 []netip.Prefix) (*xgrpc.FlatBuffer[UpdateConfigRequest], error) {
	data, err := MarshalUpdateConfig(name, prefixes4, prefixes6)
	if err != nil {
		return nil, err
	}
	return xgrpc.WrapFlatBuffer[UpdateConfigRequest](data), nil
}
