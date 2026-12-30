package yanetsnap

import (
	"bytes"
	"context"
	"fmt"
	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
	vlanfb "github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanfb/v1"
	vxlanfb "github.com/yanet-platform/yanet2/modules/vxlan/controlplane/vxlanfb/v1"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	blackholefb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholefb/v1"
	decapfb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decapfb/v1"
	dscpfb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpfb/v1"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
	mirrorfb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorfb/v1"
	nat64fb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64fb/v1"
	pdumpfb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpfb/v1"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

// FlatBuffersModule captures a verified response and decodes a file into
// a configuration that owns its bytes.
type FlatBuffersModule interface {
	Show(context.Context, grpc.ClientConnInterface, string) ([]byte, error)
	Load(name string, data []byte) (BinaryConfig, error)
}

// BinaryConfig can be replayed repeatedly without decoding its file again.
type BinaryConfig interface {
	Restore(context.Context, grpc.ClientConnInterface) error
	Equal(other BinaryConfig) bool
}

// The identical ACL read and update layouts allow replay to reuse the bytes.
type aclModule struct{}

func (m aclModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	builder := flatbuffers.NewBuilder(0)
	offset := builder.CreateString(name)
	aclfb.ShowConfigRequestStart(builder)
	aclfb.ShowConfigRequestAddName(builder, offset)
	builder.Finish(aclfb.ShowConfigRequestEnd(builder))
	response, err := aclfb.NewACLServiceClient(connection).ShowConfig(
		ctx, xgrpc.TakeFlatBuffer[aclfb.ShowConfigRequest](builder),
	)
	if err != nil {
		return nil, err
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received ACL %q, expected %q", response.Name(), name)
	}
	return response.Table().Bytes, nil
}

// ACL keeps the original update as its read response. Exact comparison
// also detects a change to the stored representation.
type aclConfig []byte

func (m aclModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request aclfb.UpdateConfigRequest
	if !request.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid ACL FlatBuffer")
	}
	if string(request.Name()) != name {
		return nil, fmt.Errorf("file contains ACL %q, expected %q", request.Name(), name)
	}
	return aclConfig(data), nil
}

func (m aclConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := aclfb.NewACLServiceClient(connection).UpdateConfig(
		ctx, xgrpc.WrapFlatBuffer[aclfb.UpdateConfigRequest](m),
	)
	return err
}

func (m aclConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(aclConfig)
	return ok && bytes.Equal(m, config)
}

type fwstateModule struct{ target fwstatefb.Target }

func (m fwstateModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := fwstatefb.NewFWStateServiceClient(connection).ShowConfig(ctx, m.target.NewShowConfigRequest(name, false))
	if err != nil {
		return nil, err
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received fwstate %q, expected %q", response.Name(), name)
	}
	return response.Table().Bytes, nil
}

// Reads have the update layout. Only a full replacement is safe to replay
// onto a target that might already have links and sync settings.
func (m fwstateModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request fwstatefb.UpdateConfigRequest
	if !request.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid fwstate FlatBuffer")
	}
	if err := request.ValidateSnapshot(); err != nil {
		return nil, err
	}
	if string(request.Name()) != name {
		return nil, fmt.Errorf("file contains fwstate %q, expected %q", request.Name(), name)
	}
	if request.Receive() != (m.target == fwstatefb.Receiver) {
		return nil, fmt.Errorf("wrong fwstate module for %q", name)
	}
	return fwstateConfig(data), nil
}

type fwstateConfig []byte

func (m fwstateConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := fwstatefb.NewFWStateServiceClient(connection).UpdateConfig(
		ctx, xgrpc.WrapFlatBuffer[fwstatefb.UpdateConfigRequest](m),
	)
	return err
}

func (m fwstateConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(fwstateConfig)
	return ok && bytes.Equal(m, config)
}

type pdumpModule struct{}

func (m pdumpModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := pdumpfb.NewPdumpServiceClient(connection).ShowConfig(ctx, pdumpfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if response.Config(nil) == nil {
		return nil, fmt.Errorf("pdump module %q has no configuration", name)
	}
	return response.Table().Bytes, nil
}

// Reads omit the name. Bind it once so repeated restores send a complete
// replacement and comparisons ignore wire layout differences.
func (m pdumpModule) Load(name string, data []byte) (BinaryConfig, error) {
	var response pdumpfb.ShowConfigResponse
	if !response.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid pdump FlatBuffer")
	}
	request, err := response.ReplayRequest(name)
	if err != nil {
		return nil, err
	}
	return pdumpConfig(request), nil
}

type pdumpConfig []byte

func (m pdumpConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := pdumpfb.NewPdumpServiceClient(connection).SetConfig(
		ctx, xgrpc.WrapFlatBuffer[pdumpfb.SetConfigRequest](m),
	)
	return err
}

func (m pdumpConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(pdumpConfig)
	return ok && bytes.Equal(m, config)
}

type blackholeModule struct{}

func (m blackholeModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := blackholefb.NewBlackholeServiceClient(connection).ShowConfig(ctx, blackholefb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received blackhole %q, expected %q", response.Name(), name)
	}
	return response.Table().Bytes, nil
}

// The read and update share a layout. Check the file against the update
// once so every replay can forward the captured bytes.
func (m blackholeModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request blackholefb.UpdateConfigRequest
	if !request.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid blackhole FlatBuffer")
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if string(request.Name()) != name {
		return nil, fmt.Errorf("file contains blackhole %q, expected %q", request.Name(), name)
	}
	return blackholeConfig(data), nil
}

type blackholeConfig []byte

func (m blackholeConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := blackholefb.NewBlackholeServiceClient(connection).UpdateConfig(
		ctx, xgrpc.WrapFlatBuffer[blackholefb.UpdateConfigRequest](m),
	)
	return err
}

func (m blackholeConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(blackholeConfig)
	return ok && bytes.Equal(m, config)
}

type forwardModule struct{}

func (m forwardModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := forwardfb.NewForwardServiceClient(connection).ShowConfig(ctx, forwardfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received forward %q, expected %q", response.Name(), name)
	}
	return response.Table().Bytes, nil
}

func (m forwardModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request forwardfb.UpdateConfigRequest
	if !request.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid forward FlatBuffer")
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if string(request.Name()) != name {
		return nil, fmt.Errorf("file contains forward %q, expected %q", request.Name(), name)
	}
	return forwardConfig(data), nil
}

type forwardConfig []byte

func (m forwardConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := forwardfb.NewForwardServiceClient(connection).UpdateConfig(
		ctx, xgrpc.WrapFlatBuffer[forwardfb.UpdateConfigRequest](m),
	)
	return err
}

func (m forwardConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(forwardConfig)
	return ok && bytes.Equal(m, config)
}

type mirrorModule struct{}

func (m mirrorModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := mirrorfb.NewMirrorServiceClient(connection).ShowConfig(ctx, mirrorfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received mirror %q, expected %q", response.Name(), name)
	}
	return response.Table().Bytes, nil
}

func (m mirrorModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request mirrorfb.UpdateConfigRequest
	if !request.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid mirror FlatBuffer")
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if string(request.Name()) != name {
		return nil, fmt.Errorf("file contains mirror %q, expected %q", request.Name(), name)
	}
	return mirrorConfig(data), nil
}

type mirrorConfig []byte

func (m mirrorConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := mirrorfb.NewMirrorServiceClient(connection).UpdateConfig(
		ctx, xgrpc.WrapFlatBuffer[mirrorfb.UpdateConfigRequest](m),
	)
	return err
}

func (m mirrorConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(mirrorConfig)
	return ok && bytes.Equal(m, config)
}

type unrdupModule struct{}

func (m unrdupModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := unrdupfb.NewUnrdupServiceClient(connection).ShowConfig(ctx, unrdupfb.NewShowConfigRequest(name, true))
	if err != nil {
		return nil, err
	}
	if response.Config(nil) == nil {
		return nil, fmt.Errorf("unrdup module %q has no configuration", name)
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received unrdup %q, expected %q", response.Name(), name)
	}
	builder := flatbuffers.NewBuilder(256)
	builder.Finish((&unrdupfb.UpdateConfigRequestT{Name: name, Config: response.Config(nil).UnPack()}).Pack(builder))
	return builder.FinishedBytes(), nil
}

func (m unrdupModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request unrdupfb.UpdateConfigRequest
	if !request.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid unrdup FlatBuffer")
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if string(request.Name()) != name {
		return nil, fmt.Errorf("file contains unrdup %q, expected %q", request.Name(), name)
	}
	if _, err := unrdupfb.ReadConfig(request.Config(nil)); err != nil {
		return nil, err
	}
	return unrdupConfig(data), nil
}

type unrdupConfig []byte

func (m unrdupConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := unrdupfb.NewUnrdupServiceClient(connection).UpdateConfig(
		ctx, xgrpc.WrapFlatBuffer[unrdupfb.UpdateConfigRequest](m),
	)
	return err
}

func (m unrdupConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(unrdupConfig)
	return ok && bytes.Equal(m, config)
}

type decapModule struct{}

func (m decapModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := decapfb.NewDecapServiceClient(connection).ShowConfig(ctx, decapfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	return response.Table().Bytes, nil
}

// The read contains only prefix sets. Bind the manifest name once and
// compare the resulting updates independently of the read's wire layout.
func (m decapModule) Load(name string, data []byte) (BinaryConfig, error) {
	var response decapfb.ShowConfigResponse
	if !response.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid decap FlatBuffer")
	}
	if err := commonfb.ValidateTargetName("name", []byte(name), commonfb.MaxModuleNameLen); err != nil {
		return nil, err
	}
	prefixes4, prefixes6, err := decapfb.ReadPrefixes(&response)
	if err != nil {
		return nil, err
	}
	request, err := decapfb.MarshalUpdateConfig(name, prefixes4, prefixes6)
	if err != nil {
		return nil, err
	}
	return decapConfig(request), nil
}

type decapConfig []byte

func (m decapConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := decapfb.NewDecapServiceClient(connection).UpdateConfig(
		ctx, xgrpc.WrapFlatBuffer[decapfb.UpdateConfigRequest](m),
	)
	return err
}

func (m decapConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(decapConfig)
	return ok && bytes.Equal(m, config)
}

type dscpModule struct{}

func (m dscpModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := dscpfb.NewDscpServiceClient(connection).ShowConfig(ctx, dscpfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if response.Config(nil) == nil {
		return nil, fmt.Errorf("DSCP module %q has no configuration", name)
	}
	return response.Table().Bytes, nil
}

// The manifest supplies the name missing from a read. Prepare a single
// validated update for all subsequent replays.
func (m dscpModule) Load(name string, data []byte) (BinaryConfig, error) {
	var response dscpfb.ShowConfigResponse
	if !response.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid DSCP FlatBuffer")
	}
	if err := commonfb.ValidateTargetName("name", []byte(name), commonfb.MaxModuleNameLen); err != nil {
		return nil, err
	}
	config := response.Config(nil)
	if err := config.Validate(); err != nil {
		return nil, err
	}
	settings, err := dscpfb.ReadConfig(config)
	if err != nil {
		return nil, err
	}
	request, err := dscpfb.MarshalUpdateConfig(name, settings)
	if err != nil {
		return nil, err
	}
	return dscpConfig(request), nil
}

type dscpConfig []byte

func (m dscpConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := dscpfb.NewDscpServiceClient(connection).UpdateConfig(ctx, xgrpc.WrapFlatBuffer[dscpfb.UpdateConfigRequest](m))
	return err
}

func (m dscpConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(dscpConfig)
	return ok && bytes.Equal(m, config)
}

type nat64Module struct{}

func (m nat64Module) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := nat64fb.NewNAT64ServiceClient(connection).ShowConfig(ctx, nat64fb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if response.Config(nil) == nil {
		return nil, fmt.Errorf("NAT64 module %q has no configuration", name)
	}
	return response.Table().Bytes, nil
}

// Reads omit the name. Bind it once and compare canonical updates, keeping
// the order of the prefixes and the mappings that reference them.
func (m nat64Module) Load(name string, data []byte) (BinaryConfig, error) {
	var response nat64fb.ShowConfigResponse
	if !response.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid NAT64 FlatBuffer")
	}
	if err := commonfb.ValidateTargetName("name", []byte(name), commonfb.MaxModuleNameLen); err != nil {
		return nil, err
	}
	config := response.Config(nil)
	if err := config.Validate(); err != nil {
		return nil, err
	}
	settings, err := nat64fb.ReadConfig(config)
	if err != nil {
		return nil, err
	}
	request, err := nat64fb.MarshalUpdateConfig(name, settings)
	if err != nil {
		return nil, err
	}
	return nat64Config(request), nil
}

type nat64Config []byte

func (m nat64Config) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := nat64fb.NewNAT64ServiceClient(connection).UpdateConfig(ctx, xgrpc.WrapFlatBuffer[nat64fb.UpdateConfigRequest](m))
	return err
}

func (m nat64Config) Equal(other BinaryConfig) bool {
	config, ok := other.(nat64Config)
	return ok && bytes.Equal(m, config)
}

type plainDevice struct{}

func (m plainDevice) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := plainfb.NewDevicePlainServiceClient(connection).ShowDevice(ctx, plainfb.NewShowDevicePlainRequest(name))
	if err != nil {
		return nil, err
	}
	if response.Device(nil) == nil {
		return nil, fmt.Errorf("plain device %q has no bindings table", name)
	}
	return response.Table().Bytes, nil
}

// The read omits the name. Bind it once on load so repeated replays
// share the same update and comparisons ignore wire layout differences.
func (m plainDevice) Load(name string, data []byte) (BinaryConfig, error) {
	var response plainfb.ShowDevicePlainResponse
	if !response.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid plain device FlatBuffer")
	}
	device, err := unpackDeviceBindings(name, response.Device(nil))
	if err != nil {
		return nil, err
	}
	builder := flatbuffers.NewBuilder(256)
	request := plainfb.UpdateDevicePlainRequestT{Name: name, Device: device}
	builder.Finish(request.Pack(builder))
	return plainConfig(builder.FinishedBytes()), nil
}

type plainConfig []byte

func (m plainConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := plainfb.NewDevicePlainServiceClient(connection).UpdateDevice(
		ctx, xgrpc.WrapFlatBuffer[plainfb.UpdateDevicePlainRequest](m),
	)
	return err
}

func (m plainConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(plainConfig)
	return ok && bytes.Equal(m, config)
}

func unpackDeviceBindings(name string, device *commonfb.Device) (*commonfb.DeviceT, error) {
	if err := commonfb.ValidateTargetName("name", []byte(name), commonfb.MaxDeviceNameLen); err != nil {
		return nil, err
	}
	if device == nil {
		return nil, fmt.Errorf("device %q has no bindings table", name)
	}
	if err := device.Validate(); err != nil {
		return nil, fmt.Errorf("device: %w", err)
	}
	return device.UnPack(), nil
}

type vlanModule struct{}

func (vlanModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := vlanfb.NewVlanServiceClient(connection).ShowConfig(ctx, vlanfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received vlan %q, expected %q", response.Name(), name)
	}
	return response.Table().Bytes, nil
}

func (vlanModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request vlanfb.UpdateConfigRequest
	if !request.InitFlatBuffer(data) || string(request.Name()) != name {
		return nil, fmt.Errorf("invalid vlan configuration for %q", name)
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	return vlanConfig(data), nil
}

// The read and update tables have identical wire layouts.
type vlanConfig []byte

func (m vlanConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := vlanfb.NewVlanServiceClient(connection).UpdateConfig(ctx, xgrpc.WrapFlatBuffer[vlanfb.UpdateConfigRequest](m))
	return err
}

func (m vlanConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(vlanConfig)
	return ok && bytes.Equal(m, config)
}

type vxlanModule struct{}

func (vxlanModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := vxlanfb.NewVxlanServiceClient(connection).ShowConfig(ctx, vxlanfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received vxlan %q, expected %q", response.Name(), name)
	}
	return response.Table().Bytes, nil
}

func (vxlanModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request vxlanfb.UpdateConfigRequest
	if !request.InitFlatBuffer(data) || string(request.Name()) != name {
		return nil, fmt.Errorf("invalid vxlan configuration for %q", name)
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	return vxlanConfig(data), nil
}

// The read and update tables have identical wire layouts.
type vxlanConfig []byte

func (m vxlanConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := vxlanfb.NewVxlanServiceClient(connection).UpdateConfig(ctx, xgrpc.WrapFlatBuffer[vxlanfb.UpdateConfigRequest](m))
	return err
}

func (m vxlanConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(vxlanConfig)
	return ok && bytes.Equal(m, config)
}

type trafgenModule struct{}

func (trafgenModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := trafgenfb.NewTrafgenServiceClient(connection).ShowConfig(ctx, trafgenfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received trafgen %q, expected %q", response.Name(), name)
	}
	return response.Table().Bytes, nil
}

func (trafgenModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request trafgenfb.UpdateConfigRequest
	if !request.InitFlatBuffer(data) || string(request.Name()) != name {
		return nil, fmt.Errorf("invalid trafgen configuration for %q", name)
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	return trafgenConfig(data), nil
}

// The read and update tables have identical wire layouts.
type trafgenConfig []byte

func (m trafgenConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := trafgenfb.NewTrafgenServiceClient(connection).UpdateConfig(ctx, xgrpc.WrapFlatBuffer[trafgenfb.UpdateConfigRequest](m))
	return err
}

func (m trafgenConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(trafgenConfig)
	return ok && bytes.Equal(m, config)
}
