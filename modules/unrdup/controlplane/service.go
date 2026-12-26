package unrdup

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

// Backend abstracts shared memory operations.
type Backend interface {
	// Update builds a module config from the sources and services and
	// publishes it to the dataplane.
	Update(name string, payload *unrdupconfig.Config) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
}

type UnrdupService struct {
	unrdupfb.UnimplementedUnrdupServiceServer

	core *crud.Core[*unrdupconfig.Config]
}

func NewUnrdupService(backend Backend) *UnrdupService {
	return &UnrdupService{
		core: crud.NewCore(backend),
	}
}

func (m *UnrdupService) ListConfigs(
	ctx context.Context,
	request *unrdupfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[unrdupfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish((&unrdupfb.ListConfigsResponseT{Configs: m.core.List()}).Pack(builder))
	return xgrpc.TakeFlatBuffer[unrdupfb.ListConfigsResponse](builder), nil
}

func (m *UnrdupService) ShowConfig(
	ctx context.Context,
	request *unrdupfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[unrdupfb.ShowConfigResponse], error) {
	name := string(request.Name())
	config, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}
	return unrdupfb.NewShowConfigResponse(name, config), nil
}

func (m *UnrdupService) UpdateConfig(
	ctx context.Context,
	request *unrdupfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[unrdupfb.UpdateConfigResponse], error) {
	name := string(request.Name())
	config, err := unrdupfb.ReadConfig(request.Config(nil))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := m.core.Replace(name, config); err != nil {
		return nil, crud.PublishError(name, err, unrdupshm.ErrInvalidService)
	}
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&unrdupfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[unrdupfb.UpdateConfigResponse](builder), nil
}

func (m *UnrdupService) DeleteConfig(
	ctx context.Context,
	request *unrdupfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[unrdupfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&unrdupfb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[unrdupfb.DeleteConfigResponse](builder), nil
}
