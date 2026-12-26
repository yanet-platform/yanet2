package l3bfb

import (
	"bytes"
	"context"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"google.golang.org/grpc"
)

type Packable interface {
	Pack(*flatbuffers.Builder) flatbuffers.UOffsetT
}

func Pack(value Packable) []byte {
	builder := flatbuffers.NewBuilder(128)
	root := value.Pack(builder)
	if root == 0 {
		return nil
	}
	builder.Finish(root)
	return builder.FinishedBytes()
}

func Size(value Packable) int              { return len(Pack(value)) }
func Equal[T Packable](left, right T) bool { return bytes.Equal(Pack(left), Pack(right)) }
func Value[T any](p *T) (v T) {
	if p != nil {
		return *p
	}
	return v
}

func Clone[T any, V interface{ UnPack() *T }](value Packable, root func([]byte, flatbuffers.UOffsetT) V) *T {
	body := Pack(value)
	if body == nil {
		return nil
	}
	return root(body, 0).UnPack()
}

// Call keeps the generated method's request type and forwards per-call limits.
func Call[Req, Resp any, V interface{ UnPack() *Resp }](ctx context.Context, method func(context.Context, *xgrpc.FlatBuffer[Req], ...grpc.CallOption) (V, error), request Packable, options ...grpc.CallOption) (*Resp, error) {
	response, err := method(ctx, xgrpc.WrapFlatBuffer[Req](Pack(request)), options...)
	if err != nil {
		return nil, err
	}
	return response.UnPack(), nil
}
