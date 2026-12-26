package vlan

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	vlanfb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanfb/v1"
)

// DevicePipelines holds the VLAN ID and the bindings published with it.
type DevicePipelines struct {
	Input  []cpconfig.DevicePipelineConfig
	Output []cpconfig.DevicePipelineConfig
	VlanID uint16
}

// Backend abstracts shared memory operations.
type Backend interface {
	// Update publishes a device config with the given pipelines and
	// vlan id to the dataplane.
	Update(name string, payload DevicePipelines) (crud.Handle, error)
	// Delete removes the named device from the dataplane registry.
	Delete(name string) error
	// Device returns the named device the dataplane publishes now with
	// its vlan id, both from one generation, and whether there is one.
	Device(name string) (zone.Device, uint16, bool, error)
}

// DeviceVlanService implements the DeviceVlan gRPC service.
type DeviceVlanService struct {
	vlanfb.UnimplementedDeviceVlanServiceServer

	backend Backend
	core    *crud.Core[DevicePipelines]
}

func NewDeviceVlanService(backend Backend) *DeviceVlanService {
	return &DeviceVlanService{
		backend: backend,
		core:    crud.NewCore(backend),
	}
}

func (m *DeviceVlanService) UpdateDevice(
	ctx context.Context,
	request *vlanfb.UpdateDeviceVlanRequest,
) (*xgrpc.FlatBuffer[vlanfb.UpdateDeviceVlanResponse], error) {
	name := string(request.Name())
	pipelines := DevicePipelines{VlanID: uint16(request.Vlan())}
	pipelines.Input, pipelines.Output = crud.DevicePipelines(request.Device(nil))

	if err := m.core.Replace(name, pipelines); err != nil {
		return nil, crud.PublishError(name, err)
	}

	return vlanfb.NewUpdateDeviceVlanResponse(), nil
}

// DeleteDevice unpublishes the named device, removing it from the
// dataplane registry, and releases the handle kept for it.
//
// The registry delete runs before the entry is withdrawn, so a delete the
// dataplane refuses leaves the published device and its handle in place.
func (m *DeviceVlanService) DeleteDevice(name string) error {
	return m.core.Delete(name)
}

// ShowDevice reads the VLAN ID and bindings from one dataplane generation.
func (m *DeviceVlanService) ShowDevice(
	ctx context.Context,
	request *vlanfb.ShowDeviceVlanRequest,
) (*xgrpc.FlatBuffer[vlanfb.ShowDeviceVlanResponse], error) {
	name := string(request.Name())
	device, vlan, ok, err := m.backend.Device(name)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to read vlan device '%s': %v", name, err)
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "vlan device '%s' not found", name)
	}

	builder := flatbuffers.NewBuilder(256)
	response := vlanfb.ShowDeviceVlanResponseT{Device: crud.DeviceBindings(device), Vlan: uint32(vlan)}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[vlanfb.ShowDeviceVlanResponse](builder), nil
}
