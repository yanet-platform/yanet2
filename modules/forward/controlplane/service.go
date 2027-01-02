package forward

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// RuleSet holds the compiler input and the immutable response for readers.
type RuleSet struct {
	Compiled []forwardshm.ForwardRule
	Response *xgrpc.FlatBuffer[forwardfb.ShowConfigResponse]
}

// Backend abstracts shared memory operations.
type Backend interface {
	// Update builds a module config from the compiled rules and
	// publishes it to the dataplane.
	Update(name string, payload RuleSet) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
	// RuleCounters returns the dataplane counters of a module config's
	// rules, restricted to those a "counter" tag selects.
	RuleCounters(name string, tags []metrics.Label) ([]CounterView, error)
}

type ForwardService struct {
	forwardfb.UnimplementedForwardServiceServer

	backend Backend
	core    *crud.Core[RuleSet]
}

func NewForwardService(backend Backend) *ForwardService {
	return &ForwardService{
		backend: backend,
		core:    crud.NewCore(backend),
	}
}

func (m *ForwardService) ListConfigs(
	ctx context.Context,
	request *forwardfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[forwardfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish((&forwardfb.ListConfigsResponseT{Configs: m.core.List()}).Pack(builder))
	return xgrpc.TakeFlatBuffer[forwardfb.ListConfigsResponse](builder), nil
}

func (m *ForwardService) ShowConfig(
	ctx context.Context,
	request *forwardfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[forwardfb.ShowConfigResponse], error) {
	name := string(request.Name())
	rules, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}
	return rules.Response, nil
}

func (m *ForwardService) UpdateConfig(
	ctx context.Context,
	request *forwardfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[forwardfb.UpdateConfigResponse], error) {
	name := string(request.Name())
	rules, err := readRules(request)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := m.core.Replace(name, rules); err != nil {
		return nil, crud.PublishError(name, err, forwardshm.ErrInvalidRule)
	}
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&forwardfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[forwardfb.UpdateConfigResponse](builder), nil
}

func (m *ForwardService) DeleteConfig(
	ctx context.Context,
	request *forwardfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[forwardfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&forwardfb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[forwardfb.DeleteConfigResponse](builder), nil
}
