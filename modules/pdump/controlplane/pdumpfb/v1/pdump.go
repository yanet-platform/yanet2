package pdumpfb

import (
	"bytes"
	"errors"
	"fmt"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
)

// MaxMode mirrors the largest bitmap accepted by the pdump dataplane.
const MaxMode = 3

// MaxRatePPS mirrors the largest capture rate accepted by the dataplane.
const MaxRatePPS = 1_000_000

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

// Patch distinguishes omitted strings from empty strings, which the
// generated object API would both encode as absent.
//
// A nil slice keeps the current value. An empty filter clears the filter
// and an empty ring name is invalid.
type Patch struct {
	Filter   []byte
	Mode     *uint32
	Snaplen  *uint32
	RingName []byte
	RatePPS  *uint64
}

func packConfig(builder *flatbuffers.Builder, patch Patch) flatbuffers.UOffsetT {
	var filter, ring flatbuffers.UOffsetT
	if patch.Filter != nil {
		filter = builder.CreateByteString(patch.Filter)
	}
	if patch.RingName != nil {
		ring = builder.CreateByteString(patch.RingName)
	}
	ConfigStart(builder)
	ConfigAddFilter(builder, filter)
	if patch.Mode != nil {
		ConfigAddMode(builder, *patch.Mode)
	}
	if patch.Snaplen != nil {
		ConfigAddSnaplen(builder, *patch.Snaplen)
	}
	ConfigAddRingName(builder, ring)
	if patch.RatePPS != nil {
		ConfigAddRatePps(builder, *patch.RatePPS)
	}
	return ConfigEnd(builder)
}

func buildRequest(name string, patch Patch) *flatbuffers.Builder {
	builder := flatbuffers.NewBuilder(128 + len(name) + len(patch.Filter) + len(patch.RingName))
	target := builder.CreateString(name)
	config := packConfig(builder, patch)
	SetConfigRequestStart(builder)
	SetConfigRequestAddName(builder, target)
	SetConfigRequestAddConfig(builder, config)
	builder.Finish(SetConfigRequestEnd(builder))
	return builder
}

func NewSetConfigRequest(name string, patch Patch) *xgrpc.FlatBuffer[SetConfigRequest] {
	return xgrpc.TakeFlatBuffer[SetConfigRequest](buildRequest(name, patch))
}

// NewShowConfigResponse captures all effective settings, including defaults.
func NewShowConfigResponse(
	filter string, mode, snaplen uint32, ringName string, ratePPS uint64,
) *xgrpc.FlatBuffer[ShowConfigResponse] {
	builder := flatbuffers.NewBuilder(96 + len(filter) + len(ringName))
	settings := Patch{
		Filter: []byte(filter), Mode: &mode, Snaplen: &snaplen,
		RingName: []byte(ringName), RatePPS: &ratePPS,
	}
	config := packConfig(builder, settings)
	ShowConfigResponseStart(builder)
	ShowConfigResponseAddConfig(builder, config)
	builder.Finish(ShowConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigResponse](builder)
}

// ReplayRequest binds a verified snapshot to its manifest name. A partial
// patch could leave a previous target setting in effect.
func (m *ShowConfigResponse) ReplayRequest(name string) ([]byte, error) {
	if err := commonfb.ValidateTargetName("name", []byte(name), commonfb.MaxModuleNameLen); err != nil {
		return nil, err
	}
	config := m.Config(nil)
	if config == nil {
		return nil, errors.New("config is required")
	}
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	patch := Patch{
		Filter: config.Filter(), Mode: config.Mode(), Snaplen: config.Snaplen(),
		RingName: config.RingName(), RatePPS: config.RatePps(),
	}
	if patch.Filter == nil || patch.Mode == nil || patch.Snaplen == nil || patch.RingName == nil || patch.RatePPS == nil {
		return nil, errors.New("incomplete pdump settings")
	}
	return buildRequest(name, patch).FinishedBytes(), nil
}

func (m *ShowConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}

func (m *SetConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	config := m.Config(nil)
	if config == nil {
		return errors.New("config is required")
	}
	if err := config.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return nil
}

func (m *Config) Validate() error {
	if mode := m.Mode(); mode != nil && *mode > MaxMode {
		return fmt.Errorf("mode %d must be in range 0..%d", *mode, MaxMode)
	}
	if snaplen := m.Snaplen(); snaplen != nil && *snaplen == 0 {
		return errors.New("snaplen must be greater than zero")
	}
	if rate := m.RatePps(); rate != nil && *rate > MaxRatePPS {
		return fmt.Errorf("rate_pps %d must be in range 0..%d", *rate, MaxRatePPS)
	}
	if name := m.RingName(); name != nil {
		if err := ringfb.ValidateRingName("ring_name", name); err != nil {
			return err
		}
	}
	filter := m.Filter()
	if !utf8.Valid(filter) {
		return errors.New("filter must be valid UTF-8")
	}
	if bytes.IndexByte(filter, 0) >= 0 {
		return errors.New("filter must not contain NUL")
	}
	return nil
}

func (m *DeleteConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}
