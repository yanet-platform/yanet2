package vlan

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
)

// DevicePipelines is the published payload: the input and output
// pipeline bindings of the device together with its vlan id.
type DevicePipelines struct {
	Input  []commonpb.Pipeline
	Output []commonpb.Pipeline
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
	vlanpb.UnimplementedDeviceVlanServiceServer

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
	request *vlanpb.UpdateDeviceVlanRequest,
) (*vlanpb.UpdateDeviceVlanResponse, error) {
	name := request.GetName()
	pipelines := DevicePipelines{
		Input:  commonpb.PipelinesFromProto(request.GetDevice().GetInput()),
		Output: commonpb.PipelinesFromProto(request.GetDevice().GetOutput()),
		VlanID: uint16(request.GetVlan()),
	}

	if err := m.core.Replace(name, pipelines); err != nil {
		return nil, crud.PublishError(name, err)
	}

	return &vlanpb.UpdateDeviceVlanResponse{}, nil
}

// DeleteDevice unpublishes the named device, removing it from the
// dataplane registry, and releases the handle kept for it.
//
// The registry delete runs before the entry is withdrawn, so a delete the
// dataplane refuses leaves the published device and its handle in place.
func (m *DeviceVlanService) DeleteDevice(name string) error {
	return m.core.Delete(name)
}

// ShowDevice returns the pipeline bindings and vlan id of the vlan device
// with the given name, read from one generation of the dataplane's live
// device registry rather than this service's in-memory state.
func (m *DeviceVlanService) ShowDevice(
	ctx context.Context,
	request *vlanpb.ShowDeviceVlanRequest,
) (*vlanpb.ShowDeviceVlanResponse, error) {
	name := request.GetName()
	device, vlan, ok, err := m.backend.Device(name)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to read vlan device '%s': %v", name, err)
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "vlan device '%s' not found", name)
	}

	return &vlanpb.ShowDeviceVlanResponse{Device: crud.DeviceProto(device), Vlan: uint32(vlan)}, nil
}
