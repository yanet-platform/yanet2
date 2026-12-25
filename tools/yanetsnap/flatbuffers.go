package yanetsnap

import (
	"bytes"
	"context"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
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

// FlatBuffersACL uses the identical layouts of the ACL read response and
// update request so replay can submit the captured bytes unchanged.
func FlatBuffersACL() Module {
	return Module{
		Service:     aclfb.ACLService_ServiceDesc.ServiceName,
		Order:       orderACL,
		FlatBuffers: aclModule{},
	}
}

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
