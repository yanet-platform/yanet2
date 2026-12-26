package mirror

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	mirrorfb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorfb/v1"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
)

// RuleSet holds the compiler input and the immutable response for readers.
type RuleSet struct {
	Compiled []mirrorshm.MirrorRule
	Response *xgrpc.FlatBuffer[mirrorfb.ShowConfigResponse]
}

// Backend abstracts shared memory operations.
type Backend interface {
	// Update builds a module config from the compiled rules and
	// publishes it to the dataplane.
	Update(name string, payload RuleSet) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
}

type MirrorService struct {
	mirrorfb.UnimplementedMirrorServiceServer

	core *crud.Core[RuleSet]
}

func NewMirrorService(backend Backend) *MirrorService {
	return &MirrorService{
		core: crud.NewCore(backend),
	}
}

func (m *MirrorService) ListConfigs(
	ctx context.Context,
	request *mirrorfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[mirrorfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish((&mirrorfb.ListConfigsResponseT{Configs: m.core.List()}).Pack(builder))
	return xgrpc.TakeFlatBuffer[mirrorfb.ListConfigsResponse](builder), nil
}

func (m *MirrorService) ShowConfig(
	ctx context.Context,
	request *mirrorfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[mirrorfb.ShowConfigResponse], error) {
	name := string(request.Name())
	rules, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}
	return rules.Response, nil
}

func (m *MirrorService) UpdateConfig(
	ctx context.Context,
	request *mirrorfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[mirrorfb.UpdateConfigResponse], error) {
	name := string(request.Name())
	rules, err := readRules(request)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := m.core.Replace(name, rules); err != nil {
		return nil, crud.PublishError(name, err, mirrorshm.ErrInvalidRule)
	}
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&mirrorfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[mirrorfb.UpdateConfigResponse](builder), nil
}

func (m *MirrorService) DeleteConfig(
	ctx context.Context,
	request *mirrorfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[mirrorfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&mirrorfb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[mirrorfb.DeleteConfigResponse](builder), nil
}
