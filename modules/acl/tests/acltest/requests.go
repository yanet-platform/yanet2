// Package acltest builds requests for direct calls to ACL handlers.
package acltest

import (
	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/encoding"

	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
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

// Update builds a fresh request with no state map links.
func Update(name string, rules []aclshm.ACLRule) *aclfb.UpdateConfigRequest {
	snapshot := xerror.Unwrap(aclsnapshot.Build(flatbuffers.NewBuilder(0), name, rules, "", ""))
	return Receive(snapshot.UpdateConfig())
}

// Counters selects every configuration when the name is empty.
func Counters(name string) *aclfb.GetRulesCountersRequest {
	builder := flatbuffers.NewBuilder(0)
	offset := builder.CreateString(name)
	aclfb.GetRulesCountersRequestStart(builder)
	aclfb.GetRulesCountersRequestAddName(builder, offset)
	builder.Finish(aclfb.GetRulesCountersRequestEnd(builder))
	return aclfb.GetRootAsGetRulesCountersRequest(builder.FinishedBytes(), 0)
}
