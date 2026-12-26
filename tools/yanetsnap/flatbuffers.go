package yanetsnap

import (
	"bytes"
	"context"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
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
	if err := commonfb.ValidateTargetName("name", []byte(name), commonfb.MaxDeviceNameLen); err != nil {
		return nil, err
	}
	device := response.Device(nil)
	if device == nil {
		return nil, fmt.Errorf("plain device %q has no bindings table", name)
	}
	if err := device.Validate(); err != nil {
		return nil, fmt.Errorf("device: %w", err)
	}
	builder := flatbuffers.NewBuilder(256)
	request := plainfb.UpdateDevicePlainRequestT{Name: name, Device: device.UnPack()}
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
