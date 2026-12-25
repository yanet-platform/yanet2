// Package fbtest passes test fixtures through the FlatBuffers gRPC codec.
package fbtest

import (
	"google.golang.org/grpc/encoding"

	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// Receive transfers a valid fixture through the gRPC codec, giving the
// receiving side a private buffer even when callers reuse the fixture.
func Receive[Root any](message *xgrpc.FlatBuffer[Root]) *Root {
	codec := encoding.GetCodecV2(xgrpc.FlatBuffersName)
	data := xerror.Unwrap(codec.Marshal(message))
	defer data.Free()
	root := new(Root)
	if err := codec.Unmarshal(data, root); err != nil {
		panic(err)
	}
	return root
}
