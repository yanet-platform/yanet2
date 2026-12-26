package builtin

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/configstore"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// DeviceOwner is the in-process control plane of one device kind, keeping
// a handle for every device it has published.
//
// An owner serves the same shared-memory dataplane as the Device service
// that routes deletes to it.
type DeviceOwner interface {
	// DeviceType returns the registry type of the devices it owns, such
	// as "plain".
	DeviceType() string
	// Dataplane returns the shared-memory path and instance the owner's
	// agents serve.
	Dataplane() (memoryPath string, instanceID uint32)
	// DeleteDevice unpublishes the named device, removing it from the
	// dataplane registry, and releases the handle kept for it.
	//
	// It also removes a device the registry holds that the owner never
	// published, and reports configstore.ErrNotFound only when the
	// registry holds nothing under the name either.
	DeleteDevice(name string) error
}

// Device is an in-process gRPC service for listing and deleting dataplane
// devices.
type Device struct {
	instance *zone.Instance
	// options reach every delete the service runs itself.
	options []cpconfig.UpdateOption

	// owners maps a registry device type to the control plane that
	// publishes devices of the type.
	owners map[string]DeviceOwner
}

// NewDevice creates a new Device service over the dataplane instance of
// the shared memory at the path.
//
// Every registered owner reclaims the handles of its devices as they are
// deleted; a device whose type has no owner is removed from the registry
// alone. An owner serving another dataplane than the one named here is
// not registered: its devices are not this service's to delete. The
// update options reach the deletes the service runs itself; a dataplane
// whose workers take their contexts themselves needs none.
func NewDevice(
	instance *zone.Instance,
	memoryPath string,
	owners []DeviceOwner,
	options ...cpconfig.UpdateOption,
) *Device {
	ownersByType := map[string]DeviceOwner{}
	for _, owner := range owners {
		ownerPath, ownerInstance := owner.Dataplane()
		if ownerPath != memoryPath || int(ownerInstance) != instance.Index {
			continue
		}
		ownersByType[owner.DeviceType()] = owner
	}

	return &Device{
		instance: instance,
		options:  options,
		owners:   ownersByType,
	}
}

// Name returns the service name.
func (m *Device) Name() string { return "device" }

// Endpoint returns empty string indicating in-process service.
func (m *Device) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names served by this service.
func (m *Device) ServicesNames() []string {
	return []string{ynfb.DeviceService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Device) RegisterService(server *grpc.Server) {
	ynfb.RegisterDeviceServiceServer(server, m)
}

// List returns all configured devices with their registry indices, read
// from one generation.
func (m *Device) List(
	ctx context.Context,
	request *ynfb.ListDevicesRequest,
) (*xgrpc.FlatBuffer[ynfb.ListDevicesResponse], error) {
	devices, err := m.devices()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	builder := flatbuffers.NewBuilder(64 + 48*len(devices))
	offsets := make([]flatbuffers.UOffsetT, len(devices))
	for idx, device := range devices {
		if !utf8.ValidString(device.Type) || !utf8.ValidString(device.Name) {
			return nil, status.Error(codes.Internal, "device type or name is not valid UTF-8")
		}
		offsets[idx] = (&ynfb.DeviceIdT{
			Type:  device.Type,
			Name:  device.Name,
			Index: uint32(device.Index),
		}).Pack(builder)
	}
	ids := builder.CreateVectorOfTables(offsets)
	ynfb.ListDevicesResponseStart(builder)
	ynfb.ListDevicesResponseAddIds(builder, ids)
	builder.Finish(ynfb.ListDevicesResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ynfb.ListDevicesResponse](builder), nil
}

// Delete removes a device by name. A predefined topology device is
// refused, a name too long for a device as an invalid argument, and an
// absent name is reported as not found.
//
// A device whose type has a registered owner is deleted through it, so
// the owner's handle for the name is released with the registry entry.
// The owner runs its registry delete under its per-name writer lock, so
// the delete cannot interleave with a concurrent update of the same name.
func (m *Device) Delete(
	ctx context.Context,
	request *ynfb.DeleteDeviceRequest,
) (*xgrpc.FlatBuffer[ynfb.DeleteDeviceResponse], error) {
	name := string(request.Name())

	owner, ok, err := m.ownerOf(name)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if ok {
		switch err := owner.DeleteDevice(name); {
		case err == nil:
			return deleteDeviceResponse(), nil
		case errors.Is(err, configstore.ErrNotFound):
			// Neither the owner nor the registry holds the name, which
			// the direct delete below reports as not found.
		default:
			return nil, deleteError(err)
		}
	}

	if err := cpconfig.DeleteDevice(m.instance, name, m.options...); err != nil {
		return nil, deleteError(fmt.Errorf("failed to delete device %q: %w", name, err))
	}

	return deleteDeviceResponse(), nil
}

func deleteDeviceResponse() *xgrpc.FlatBuffer[ynfb.DeleteDeviceResponse] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.DeleteDeviceResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.DeleteDeviceResponse](builder)
}

// devices returns the devices the dataplane publishes now.
func (m *Device) devices() ([]zone.Device, error) {
	gen, err := m.instance.Pin()
	if err != nil {
		return nil, err
	}
	defer gen.Release()
	return gen.Devices(), nil
}

// ownerOf returns the registered owner of the named device's type, when
// the device is in the registry and its type has a registered owner.
func (m *Device) ownerOf(name string) (DeviceOwner, bool, error) {
	devices, err := m.devices()
	if err != nil {
		return nil, false, err
	}
	for _, device := range devices {
		if device.Name != name {
			continue
		}
		owner, ok := m.owners[device.Type]
		return owner, ok, nil
	}

	return nil, false, nil
}

// deleteError turns a dataplane device delete failure into its gRPC
// status.
func deleteError(err error) error {
	switch {
	case errors.Is(err, cpconfig.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, cpconfig.ErrPrecondition):
		// A predefined topology device cannot be deleted.
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, cpconfig.ErrInvalidInput):
		return status.Error(codes.InvalidArgument, err.Error())
	}

	return status.Error(codes.Internal, err.Error())
}
