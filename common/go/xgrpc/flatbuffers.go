package xgrpc

import (
	"bytes"
	"context"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// FlatBuffersName is the gRPC content subtype for FlatBuffers calls.
const FlatBuffersName = "flatbuffers"

func init() {
	encoding.RegisterCodecV2(flatBuffersCodec{})
}

// FlatBuffer owns a finished message for one RPC root type. The same
// snapshot can be sent concurrently, including after its builder is reset.
type FlatBuffer[Root any] struct {
	data []byte
}

// NewFlatBuffer copies a finished buffer once. The receiver verifies the
// message against its own schema before handing it to the application.
func NewFlatBuffer[Root any](data []byte) *FlatBuffer[Root] {
	return &FlatBuffer[Root]{data: bytes.Clone(data)}
}

func (m *FlatBuffer[Root]) payload() []byte {
	if m == nil {
		return nil
	}
	return m.data
}

type flatBuffersCodec struct{}

func (flatBuffersCodec) Name() string { return FlatBuffersName }

func (flatBuffersCodec) Marshal(value any) (mem.BufferSlice, error) {
	m, ok := value.(interface{ payload() []byte })
	if !ok {
		return nil, fmt.Errorf("expected a FlatBuffers snapshot, got %T", value)
	}
	data := m.payload()
	if len(data) == 0 {
		return nil, fmt.Errorf("empty FlatBuffers snapshot")
	}
	return mem.BufferSlice{mem.SliceBuffer(data)}, nil
}

func (flatBuffersCodec) Unmarshal(data mem.BufferSlice, value any) error {
	root, ok := value.(interface{ InitFlatBuffer([]byte) bool })
	if !ok {
		return fmt.Errorf("expected a FlatBuffers root, got %T", value)
	}
	// gRPC releases its buffers on return, even for a single fragment.
	if !root.InitFlatBuffer(data.Materialize()) {
		return fmt.Errorf("invalid FlatBuffers message for %T", value)
	}
	return nil
}

// CheckFlatBuffersSubtype rejects a different wire format at the service
// boundary, including empty streams that never invoke the decoder.
func CheckFlatBuffersSubtype(ctx context.Context) error {
	values := metadata.ValueFromIncomingContext(ctx, "content-type")
	if len(values) != 1 || values[0] != "application/grpc+"+FlatBuffersName {
		return status.Error(codes.InvalidArgument, "expected a FlatBuffers gRPC request")
	}
	return nil
}
