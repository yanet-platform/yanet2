package blackhole

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	blackholefb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholefb/v1"
)

// Backend abstracts shared memory operations.
type Backend interface {
	// Update creates a module config, which carries no fields, and
	// publishes it to the dataplane.
	Update(name string, payload struct{}) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
}

// BlackholeService implements the BlackholeService gRPC server.
type BlackholeService struct {
	blackholefb.UnimplementedBlackholeServiceServer

	core *crud.Core[struct{}]
}

// NewBlackholeService constructs a BlackholeService backed by the given Backend.
func NewBlackholeService(backend Backend) *BlackholeService {
	return &BlackholeService{
		core: crud.NewCore[struct{}](backend),
	}
}

// ListConfigs returns all known config names across all dataplane instances.
func (m *BlackholeService) ListConfigs(
	ctx context.Context,
	request *blackholefb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[blackholefb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	response := blackholefb.ListConfigsResponseT{Configs: m.core.List()}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[blackholefb.ListConfigsResponse](builder), nil
}

// ShowConfig returns the named config when it exists.
func (m *BlackholeService) ShowConfig(
	ctx context.Context,
	request *blackholefb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[blackholefb.ShowConfigResponse], error) {
	name := string(request.Name())
	if _, ok := m.core.Get(name); !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	builder := flatbuffers.NewBuilder(64)
	response := blackholefb.ShowConfigResponseT{Name: name}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[blackholefb.ShowConfigResponse](builder), nil
}

// UpdateConfig creates or replaces the named config and publishes it to the
// dataplane.
func (m *BlackholeService) UpdateConfig(
	ctx context.Context,
	request *blackholefb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[blackholefb.UpdateConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Replace(name, struct{}{}); err != nil {
		return nil, crud.PublishError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&blackholefb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[blackholefb.UpdateConfigResponse](builder), nil
}

// DeleteConfig removes the named config if it is not referenced by any
// pipeline.
func (m *BlackholeService) DeleteConfig(
	ctx context.Context,
	request *blackholefb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[blackholefb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&blackholefb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[blackholefb.DeleteConfigResponse](builder), nil
}
