package plain

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
)

// DevicePipelines holds the ordered bindings published for both directions.
type DevicePipelines struct {
	Input  []cpconfig.DevicePipelineConfig
	Output []cpconfig.DevicePipelineConfig
}

// Backend abstracts shared memory operations.
type Backend interface {
	// Update publishes a device config with the given pipelines to
	// the dataplane.
	Update(name string, payload DevicePipelines) (crud.Handle, error)
	// Delete removes the named device from the dataplane registry.
	Delete(name string) error
	// Device returns the named device the dataplane publishes now, and
	// whether there is one.
	Device(name string) (zone.Device, bool, error)
}

// DevicePlainService implements the DevicePlain gRPC service.
type DevicePlainService struct {
	plainfb.UnimplementedDevicePlainServiceServer

	backend Backend
	core    *crud.Core[DevicePipelines]
}

func NewDevicePlainService(backend Backend) *DevicePlainService {
	return &DevicePlainService{
		backend: backend,
		core:    crud.NewCore(backend),
	}
}

func (m *DevicePlainService) UpdateDevice(
	ctx context.Context,
	request *plainfb.UpdateDevicePlainRequest,
) (*xgrpc.FlatBuffer[plainfb.UpdateDevicePlainResponse], error) {
	name := string(request.Name())
	var pipelines DevicePipelines
	pipelines.Input, pipelines.Output = crud.DevicePipelines(request.Device(nil))

	if err := m.core.Replace(name, pipelines); err != nil {
		return nil, crud.PublishError(name, err)
	}

	return plainfb.NewUpdateDevicePlainResponse(), nil
}

// DeleteDevice unpublishes the named device, removing it from the
// dataplane registry, and releases the handle kept for it.
//
// The registry delete runs before the entry is withdrawn, so a delete the
// dataplane refuses leaves the published device and its handle in place.
func (m *DevicePlainService) DeleteDevice(name string) error {
	return m.core.Delete(name)
}

// ShowDevice reads the bindings from the current dataplane generation.
func (m *DevicePlainService) ShowDevice(
	ctx context.Context,
	request *plainfb.ShowDevicePlainRequest,
) (*xgrpc.FlatBuffer[plainfb.ShowDevicePlainResponse], error) {
	name := string(request.Name())
	device, ok, err := m.backend.Device(name)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to read plain device '%s': %v", name, err)
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "plain device '%s' not found", name)
	}

	builder := flatbuffers.NewBuilder(256)
	response := plainfb.ShowDevicePlainResponseT{Device: crud.DeviceBindings(device)}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[plainfb.ShowDevicePlainResponse](builder), nil
}
