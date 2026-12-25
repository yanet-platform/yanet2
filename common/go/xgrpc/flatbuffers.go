package xgrpc

import (
	"context"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"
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
// snapshot can be sent concurrently after its builder has been reused.
type FlatBuffer[Root any] struct {
	data []byte
}

// TakeFlatBuffer takes ownership of a builder's finished bytes without copying.
//
// Any slices previously obtained from builder must now be treated as read-only.
// The builder is ready for reuse and will allocate a new backing buffer.
func TakeFlatBuffer[Root any](builder *flatbuffers.Builder) *FlatBuffer[Root] {
	data := builder.FinishedBytes()
	builder.Bytes = nil
	builder.Reset()
	return WrapFlatBuffer[Root](data)
}

// WrapFlatBuffer sends an immutable, complete FlatBuffer without copying it.
//
// The caller must have built or verified the message for Root and must keep
// all aliases read-only for the lifetime of the snapshot.
func WrapFlatBuffer[Root any](data []byte) *FlatBuffer[Root] {
	return &FlatBuffer[Root]{data: data}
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
