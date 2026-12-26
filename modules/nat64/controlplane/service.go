package nat64

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64config"
	nat64fb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64fb/v1"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64shm"
)

type NAT64Service struct {
	nat64fb.UnimplementedNAT64ServiceServer

	core *crud.Core[*nat64config.Config]
}

func NewNAT64Service(backend Backend) *NAT64Service {
	return &NAT64Service{core: crud.NewCore(backend)}
}

func (m *NAT64Service) ListConfigs(
	ctx context.Context,
	request *nat64fb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[nat64fb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish((&nat64fb.ListConfigsResponseT{Configs: m.core.List()}).Pack(builder))
	return xgrpc.TakeFlatBuffer[nat64fb.ListConfigsResponse](builder), nil
}

func (m *NAT64Service) ShowConfig(
	ctx context.Context,
	request *nat64fb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[nat64fb.ShowConfigResponse], error) {
	name := string(request.Name())
	config, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}
	response, err := nat64fb.NewShowConfigResponse(*config)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to encode config: %v", err)
	}
	return response, nil
}

// UpdateConfig replaces the entire configuration in one publication.
func (m *NAT64Service) UpdateConfig(
	ctx context.Context,
	request *nat64fb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[nat64fb.UpdateConfigResponse], error) {
	config, err := nat64fb.ReadConfig(request.Config(nil))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	name := string(request.Name())
	if err := m.core.Replace(name, &config); err != nil {
		return nil, crud.PublishError(name, err, nat64shm.ErrInvalidConfig)
	}
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&nat64fb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[nat64fb.UpdateConfigResponse](builder), nil
}

func (m *NAT64Service) DeleteConfig(
	ctx context.Context,
	request *nat64fb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[nat64fb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&nat64fb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[nat64fb.DeleteConfigResponse](builder), nil
}
