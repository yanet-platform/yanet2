package vxlan

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	vxlanfb "github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanfb/v1"
	"github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanshm"
)

// DeviceState owns the bindings and tunnel settings of one publication.
type DeviceState struct {
	Input    []cpconfig.DevicePipelineConfig
	Output   []cpconfig.DevicePipelineConfig
	Settings vxlanshm.Settings
	// A read distinguishes omitted bindings from an explicitly empty table.
	HasDevice bool
}

// Backend abstracts shared memory operations.
type Backend interface {
	// Update publishes a device config with the given pipelines and
	// tunnel settings to the dataplane.
	Update(name string, payload DeviceState) (crud.Handle, error)
	// Delete removes the named device from the dataplane registry.
	Delete(name string) error
}

// DeviceVxlanService implements the DeviceVxlan gRPC service.
type DeviceVxlanService struct {
	vxlanfb.UnimplementedDeviceVxlanServiceServer

	core *crud.Core[DeviceState]
}

// NewDeviceVxlanService creates a service publishing devices through the
// given backend.
func NewDeviceVxlanService(backend Backend) *DeviceVxlanService {
	return &DeviceVxlanService{
		core: crud.NewCore(backend),
	}
}

// UpdateDevice publishes both pipeline directions and the tunnel atomically.
func (m *DeviceVxlanService) UpdateDevice(
	ctx context.Context,
	request *vxlanfb.UpdateDeviceVxlanRequest,
) (*xgrpc.FlatBuffer[vxlanfb.UpdateDeviceVxlanResponse], error) {
	name := string(request.Name())
	settings, err := newSettings(request)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	device := request.Device(nil)
	state := DeviceState{Settings: settings, HasDevice: device != nil}
	state.Input, state.Output = crud.DevicePipelines(device)

	if err := m.core.Replace(name, state); err != nil {
		return nil, crud.PublishError(name, err, vxlanshm.ErrInvalidDevice)
	}

	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&vxlanfb.UpdateDeviceVxlanResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[vxlanfb.UpdateDeviceVxlanResponse](builder), nil
}

// DeleteDevice forgets the configuration only after the dataplane accepts
// the deletion.
func (m *DeviceVxlanService) DeleteDevice(name string) error {
	return m.core.Delete(name)
}

// GetDevice returns the last configuration applied by this service.
func (m *DeviceVxlanService) GetDevice(
	ctx context.Context,
	request *vxlanfb.GetDeviceVxlanRequest,
) (*xgrpc.FlatBuffer[vxlanfb.GetDeviceVxlanResponse], error) {
	name := string(request.Name())
	state, ok := m.core.Get(name)
	if !ok {
		return nil, status.Error(codes.NotFound, "no config found")
	}

	response := vxlanfb.GetDeviceVxlanResponseT{
		Name:    name,
		Vni:     state.Settings.VNI,
		DstPort: uint32(state.Settings.DstPort),
		SrcMac:  net.HardwareAddr(state.Settings.SrcMAC[:]).String(),
		DstMac:  net.HardwareAddr(state.Settings.DstMAC[:]).String(),
		SrcIp:   state.Settings.SrcIP.String(),
		DstIp:   state.Settings.DstIP.String(),
	}
	if state.HasDevice {
		response.Device = &commonfb.DeviceT{
			Input:  bindings(state.Input),
			Output: bindings(state.Output),
		}
	}
	builder := flatbuffers.NewBuilder(256)
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[vxlanfb.GetDeviceVxlanResponse](builder), nil
}

func bindings(pipelines []cpconfig.DevicePipelineConfig) []*commonfb.DevicePipelineT {
	bindings := make([]*commonfb.DevicePipelineT, len(pipelines))
	for idx, pipeline := range pipelines {
		bindings[idx] = &commonfb.DevicePipelineT{Name: pipeline.Name, Weight: pipeline.Weight, BeforeSelection: pipeline.BeforeSelection}
	}
	return bindings
}

// newSettings parses the underlay addresses before publishing the tunnel.
func newSettings(request *vxlanfb.UpdateDeviceVxlanRequest) (vxlanshm.Settings, error) {
	if err := request.ValidateVNIAndPort(); err != nil {
		return vxlanshm.Settings{}, err
	}
	srcMAC, err := parseMAC(string(request.SrcMac()))
	if err != nil {
		return vxlanshm.Settings{}, fmt.Errorf("invalid source mac: %w", err)
	}
	dstMAC, err := parseMAC(string(request.DstMac()))
	if err != nil {
		return vxlanshm.Settings{}, fmt.Errorf("invalid destination mac: %w", err)
	}

	srcIP, err := netip.ParseAddr(string(request.SrcIp()))
	if err != nil {
		return vxlanshm.Settings{}, fmt.Errorf("invalid source ip: %w", err)
	}
	if !srcIP.Is4() {
		return vxlanshm.Settings{}, fmt.Errorf("source ip %q must be an IPv4 address", string(request.SrcIp()))
	}

	dstIP, err := netip.ParseAddr(string(request.DstIp()))
	if err != nil {
		return vxlanshm.Settings{}, fmt.Errorf("invalid destination ip: %w", err)
	}
	if !dstIP.Is4() {
		return vxlanshm.Settings{}, fmt.Errorf("destination ip %q must be an IPv4 address", string(request.DstIp()))
	}

	return vxlanshm.Settings{
		VNI:     request.Vni(),
		DstPort: uint16(request.DstPort()),
		SrcMAC:  srcMAC,
		DstMAC:  dstMAC,
		SrcIP:   srcIP,
		DstIP:   dstIP,
	}, nil
}

// parseMAC accepts only six-byte Ethernet addresses.
func parseMAC(value string) ([6]byte, error) {
	address, err := net.ParseMAC(value)
	if err != nil {
		return [6]byte{}, err
	}
	if len(address) != 6 {
		return [6]byte{}, fmt.Errorf("mac %q is not a 6-byte ethernet address", value)
	}

	var mac [6]byte
	copy(mac[:], address)
	return mac, nil
}
