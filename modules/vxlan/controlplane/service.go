package vxlan

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	vxlanfb "github.com/yanet-platform/yanet2/modules/vxlan/controlplane/vxlanfb/v1"
)

type Backend interface {
	Update(name string, payload vxlanfb.SettingsT) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
}

type VxlanService struct {
	vxlanfb.UnimplementedVxlanServiceServer

	core *crud.Core[vxlanfb.SettingsT]
}

func NewVxlanService(backend Backend) *VxlanService {
	return &VxlanService{
		core: crud.NewCore[vxlanfb.SettingsT](backend),
	}
}

// ListConfigs returns the names published through this service.
func (m *VxlanService) ListConfigs(
	ctx context.Context,
	request *vxlanfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[vxlanfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	response := vxlanfb.ListConfigsResponseT{Configs: m.core.List()}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[vxlanfb.ListConfigsResponse](builder), nil
}

// ShowConfig returns the named config when it exists.
func (m *VxlanService) ShowConfig(
	ctx context.Context,
	request *vxlanfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[vxlanfb.ShowConfigResponse], error) {
	name := string(request.Name())
	settings, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	builder := flatbuffers.NewBuilder(64)
	response := vxlanfb.ShowConfigResponseT{Name: name, Settings: &settings}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[vxlanfb.ShowConfigResponse](builder), nil
}

// UpdateConfig creates or replaces the named config and publishes it to the
// dataplane.
func (m *VxlanService) UpdateConfig(
	ctx context.Context,
	request *vxlanfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[vxlanfb.UpdateConfigResponse], error) {
	name := string(request.Name())
	settings := request.Settings(nil).UnPack()
	if settings == nil {
		return nil, status.Error(codes.InvalidArgument, "settings are required")
	}
	if err := m.core.Replace(name, *settings); err != nil {
		return nil, crud.PublishError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&vxlanfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[vxlanfb.UpdateConfigResponse](builder), nil
}

// DeleteConfig removes the named config if it is not referenced by any
// pipeline.
func (m *VxlanService) DeleteConfig(
	ctx context.Context,
	request *vxlanfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[vxlanfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&vxlanfb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[vxlanfb.DeleteConfigResponse](builder), nil
}
