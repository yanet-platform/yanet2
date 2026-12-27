package l3bfb

import (
	"errors"
	"fmt"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// MaxRealServerWeight is the largest supported scheduler weight.
const MaxRealServerWeight uint32 = 1000

// MaxSessionIndexSize bounds initial capacity before native rounding.
const MaxSessionIndexSize uint32 = 1 << 30

func NewCreateServiceRequest(service *VirtualServiceT) *xgrpc.FlatBuffer[CreateServiceRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&CreateServiceRequestT{Service: service}).Pack(builder))
	return xgrpc.TakeFlatBuffer[CreateServiceRequest](builder)
}

func NewUpdateServiceRequest(service *VirtualServiceT) *xgrpc.FlatBuffer[UpdateServiceRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&UpdateServiceRequestT{Service: service}).Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateServiceRequest](builder)
}

func NewDeleteServiceRequest(name string) *xgrpc.FlatBuffer[DeleteServiceRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&DeleteServiceRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[DeleteServiceRequest](builder)
}

func NewListServicesRequest() *xgrpc.FlatBuffer[ListServicesRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&ListServicesRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListServicesRequest](builder)
}

func NewUpdateModuleConfigRequest(config *ModuleConfigT) *xgrpc.FlatBuffer[UpdateModuleConfigRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&UpdateModuleConfigRequestT{Config: config}).Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateModuleConfigRequest](builder)
}

func NewListModuleConfigsRequest() *xgrpc.FlatBuffer[ListModuleConfigsRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&ListModuleConfigsRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListModuleConfigsRequest](builder)
}

func NewUpdateRealServerStateRequest(
	service string, index uint32, enabled bool,
) *xgrpc.FlatBuffer[UpdateRealServerStateRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&UpdateRealServerStateRequestT{
		Service: service, RealServerIndex: index, Enabled: enabled,
	}).Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateRealServerStateRequest](builder)
}

func NewUpdateRealServerWeightRequest(
	service string, index, weight uint32,
) *xgrpc.FlatBuffer[UpdateRealServerWeightRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&UpdateRealServerWeightRequestT{
		Service: service, RealServerIndex: index, Weight: weight,
	}).Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateRealServerWeightRequest](builder)
}

func NewListSessionsRequest(service string, cursor uint64, limit uint32) *xgrpc.FlatBuffer[ListSessionsRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&ListSessionsRequestT{Service: service, Cursor: cursor, Limit: limit}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListSessionsRequest](builder)
}

func NewGetServiceRequest(name string) *xgrpc.FlatBuffer[GetServiceRequest] {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&GetServiceRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[GetServiceRequest](builder)
}

func validateName(field string, name []byte) error {
	if len(name) == 0 {
		return errors.New(field + " is required")
	}
	if len(name) >= commonfb.MaxModuleNameLen {
		return fmt.Errorf("%s must be at most %d bytes", field, commonfb.MaxModuleNameLen-1)
	}
	if !utf8.Valid(name) {
		return fmt.Errorf("%s must be valid UTF-8", field)
	}
	for _, value := range name {
		if value < 0x20 || value == 0x7f {
			return fmt.Errorf("%s must contain only printable bytes", field)
		}
	}
	return nil
}

func (m *VirtualService) Validate() error {
	if m == nil {
		return errors.New("service is required")
	}
	if err := validateName("name", m.Name()); err != nil {
		return fmt.Errorf("service: %w", err)
	}
	return nil
}

func (m *CreateServiceRequest) Validate() error {
	if m == nil {
		return errors.New("service is required")
	}
	service := m.Service(nil)
	if err := service.Validate(); err != nil {
		return err
	}
	if service.SessionIndexSize() > MaxSessionIndexSize {
		return fmt.Errorf("service: session_index_size must be at most %d", MaxSessionIndexSize)
	}
	return nil
}

func (m *UpdateServiceRequest) Validate() error {
	if m == nil {
		return errors.New("service is required")
	}
	return m.Service(nil).Validate()
}

func (m *DeleteServiceRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return validateName("name", m.Name())
}

func (m *UpdateModuleConfigRequest) Validate() error {
	if m == nil {
		return errors.New("config is required")
	}
	config := m.Config(nil)
	if config == nil {
		return errors.New("config is required")
	}
	if err := validateName("name", config.Name()); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	var rule DestinationFilterRule
	for idx := range config.DestinationFilterRulesLength() {
		config.DestinationFilterRules(&rule, idx)
		if err := validateName("service", rule.Service()); err != nil {
			return fmt.Errorf("config: destination_filter_rules[%d]: %w", idx, err)
		}
	}
	return nil
}

func (m *UpdateRealServerStateRequest) Validate() error {
	if m == nil {
		return errors.New("service is required")
	}
	return validateName("service", m.Service())
}

func (m *UpdateRealServerWeightRequest) Validate() error {
	if m == nil {
		return errors.New("service is required")
	}
	if err := validateName("service", m.Service()); err != nil {
		return err
	}
	if m.Weight() > MaxRealServerWeight {
		return fmt.Errorf("weight %d must be in range 0..%d", m.Weight(), MaxRealServerWeight)
	}
	return nil
}

func (m *ListSessionsRequest) Validate() error {
	if m == nil {
		return errors.New("service is required")
	}
	return validateName("service", m.Service())
}

func (m *GetServiceRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return validateName("name", m.Name())
}
