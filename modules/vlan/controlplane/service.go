package vlan

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	vlanfb "github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanfb/v1"
)

type Backend interface {
	// Update publishes the outer tag control field. Zero removes the tag.
	Update(name string, payload uint16) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
}

type VlanService struct {
	vlanfb.UnimplementedVlanServiceServer

	core *crud.Core[uint16]
}

func NewVlanService(backend Backend) *VlanService {
	return &VlanService{
		core: crud.NewCore[uint16](backend),
	}
}

// ListConfigs returns the names published through this service.
func (m *VlanService) ListConfigs(
	ctx context.Context,
	request *vlanfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[vlanfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	response := vlanfb.ListConfigsResponseT{Configs: m.core.List()}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[vlanfb.ListConfigsResponse](builder), nil
}

// ShowConfig returns the named config when it exists.
func (m *VlanService) ShowConfig(
	ctx context.Context,
	request *vlanfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[vlanfb.ShowConfigResponse], error) {
	name := string(request.Name())
	tci, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	builder := flatbuffers.NewBuilder(64)
	response := vlanfb.ShowConfigResponseT{Name: name, Tci: tci}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[vlanfb.ShowConfigResponse](builder), nil
}

// UpdateConfig creates or replaces the named config and publishes it to the
// dataplane.
func (m *VlanService) UpdateConfig(
	ctx context.Context,
	request *vlanfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[vlanfb.UpdateConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Replace(name, request.Tci()); err != nil {
		return nil, crud.PublishError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&vlanfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[vlanfb.UpdateConfigResponse](builder), nil
}

// DeleteConfig removes the named config if it is not referenced by any
// pipeline.
func (m *VlanService) DeleteConfig(
	ctx context.Context,
	request *vlanfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[vlanfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&vlanfb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[vlanfb.DeleteConfigResponse](builder), nil
}
