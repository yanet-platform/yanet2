package operator_test

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	grpctest "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	commonoperator "github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/operators/generic/operator"
)

const (
	// The gRPC test service has a linked request with repeated nested fields.
	linkedUpdateMethod = grpctest.XdsUpdateClientConfigureService_Configure_FullMethodName

	// unlinkedUpdateMethod is the method of a module that only its
	// descriptor set describes.
	unlinkedUpdateMethod = "operators.generic.operator.unlinkedpb.UnlinkedService/UpdateConfig"
)

// unlinkedModule spells a module file that no binary links: its service,
// its request with an address and its reply exist only in a descriptor set.
func unlinkedModule() *descriptorpb.FileDescriptorProto {
	optional := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
	return &descriptorpb.FileDescriptorProto{
		Name:       new("operators/generic/operator/unlinked_test.proto"),
		Package:    new("operators.generic.operator.unlinkedpb"),
		Syntax:     new("proto3"),
		Dependency: []string{"common/commonpb/v1/ipaddr.proto", "common/commonpb/v1/ipprefix.proto"},
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: new("UpdateConfigRequest"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{
						Name:   new("name"),
						Number: proto.Int32(1),
						Label:  optional,
						Type:   descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
					},
					{
						Name:     new("source"),
						Number:   proto.Int32(2),
						Label:    optional,
						Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
						TypeName: new(".common.commonpb.v1.IPAddress"),
					},
					{
						Name:   new("hop_limit"),
						Number: proto.Int32(3),
						Label:  optional,
						Type:   descriptorpb.FieldDescriptorProto_TYPE_UINT32.Enum(),
					},
					{
						Name: new("prefix"), Number: proto.Int32(4), Label: optional,
						Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
						TypeName: new(".common.commonpb.v1.IPPrefix"),
					},
					{
						Name: new("nexthops"), Number: proto.Int32(5),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
						TypeName: new(".common.commonpb.v1.IPAddress"),
					},
				},
			},
			{Name: new("UpdateConfigResponse")},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: new("UnlinkedService"),
			Method: []*descriptorpb.MethodDescriptorProto{{
				Name:       new("UpdateConfig"),
				InputType:  new(".operators.generic.operator.unlinkedpb.UpdateConfigRequest"),
				OutputType: new(".operators.generic.operator.unlinkedpb.UpdateConfigResponse"),
			}},
		}},
	}
}

// writeDescriptorSet stores the files as one descriptor set in a fresh
// directory and returns its path.
func writeDescriptorSet(t *testing.T, files ...*descriptorpb.FileDescriptorProto) string {
	t.Helper()
	encoded, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: files})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "module.protoset")
	require.NoError(t, os.WriteFile(path, encoded, 0o644))
	return path
}

// loadDescriptorSet stores the files as one descriptor set and loads it.
func loadDescriptorSet(t *testing.T, files ...*descriptorpb.FileDescriptorProto) *protoregistry.Files {
	t.Helper()
	loaded, err := commonoperator.LoadDescriptorSet(writeDescriptorSet(t, files...))
	require.NoError(t, err)
	return loaded
}

// deterministic encodes the message in the order a byte comparison needs.
func deterministic(t *testing.T, message proto.Message) []byte {
	t.Helper()
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	require.NoError(t, err)
	return encoded
}

// writeModuleConfig stores a module config file in a fresh directory and
// returns its path.
func writeModuleConfig(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	return path
}

// Test_LoadRequest_DecodesSpelledMethodRequest verifies that the file
// decodes into the request type the spelled method takes.
func Test_LoadRequest_DecodesSpelledMethodRequest(t *testing.T) {
	path := writeModuleConfig(t, "timeout_sec: 12\nmetadata: [{key: name, value: frontend}]\n")
	request, err := operator.LoadRequest(linkedUpdateMethod, path, nil)
	require.NoError(t, err)
	update, ok := request.(*grpctest.ClientConfigureRequest)
	require.True(t, ok)
	require.Equal(t, int32(12), update.GetTimeoutSec())
	require.Len(t, update.GetMetadata(), 1)
	require.Equal(t, "frontend", update.GetMetadata()[0].GetValue())
}

// Test_LoadRequest_DescriptorSetMatchesLinkedTypes verifies that dynamic
// decoding uses the linked CIDR and address forms for members of a list.
func Test_LoadRequest_DescriptorSetMatchesLinkedTypes(t *testing.T) {
	path := writeModuleConfig(t, `
future: true
prefix: 10.0.0.0/8
nexthops: [192.0.2.1, "2001:db8::1"]
`)
	request, err := operator.LoadRequest(unlinkedUpdateMethod, path, loadDescriptorSet(t, unlinkedModule()))
	require.NoError(t, err)
	message := request.ProtoReflect()
	fields := message.Descriptor().Fields()
	prefix, err := commonpb.NewIPPrefixFromPrefix(netip.MustParsePrefix("10.0.0.0/8"))
	require.NoError(t, err)
	require.Equal(t, deterministic(t, prefix), deterministic(t, message.Get(fields.ByName("prefix")).Message().Interface()))
	addresses := message.Get(fields.ByName("nexthops")).List()
	require.Equal(t, 2, addresses.Len())
	for idx, address := range []string{"192.0.2.1", "2001:db8::1"} {
		expected := commonpb.NewIPAddressFromAddr(netip.MustParseAddr(address))
		require.Equal(t, deterministic(t, expected), deterministic(t, addresses.Get(idx).Message().Interface()))
	}
}

// Test_LoadRequest_NestedUnknownKeys verifies that linked and descriptor
// decoders ignore an unknown key without dropping its neighbouring fields.
func Test_LoadRequest_NestedUnknownKeys(t *testing.T) {
	path := writeModuleConfig(t, `
timeout_sec: 12
metadata:
  - key: name
    value: frontend
    future: true
`)
	module := protodesc.ToFileDescriptorProto(grpctest.File_grpc_testing_test_proto)
	linked, err := operator.LoadRequest(linkedUpdateMethod, path, nil)
	require.NoError(t, err)
	described, err := operator.LoadRequest(linkedUpdateMethod, path, loadDescriptorSet(t, module))
	require.NoError(t, err)
	require.IsType(t, &dynamicpb.Message{}, described)
	metadata := linked.(*grpctest.ClientConfigureRequest).GetMetadata()
	require.Len(t, metadata, 1)
	require.Equal(t, "name", metadata[0].GetKey())
	require.Equal(t, "frontend", metadata[0].GetValue())
	require.Equal(t, deterministic(t, linked), deterministic(t, described))
}

// Test_LoadRequest_DecodesRequestOfUnlinkedModule verifies that a module
// this binary does not link is decoded through its descriptor set, its
// address field read by the linked address type.
func Test_LoadRequest_DecodesRequestOfUnlinkedModule(t *testing.T) {
	path := writeModuleConfig(t, "name: tunnel0\nsource: 2001:db8::1\nhop_limit: 64\n")

	request, err := operator.LoadRequest(unlinkedUpdateMethod, path, loadDescriptorSet(t, unlinkedModule()))
	require.NoError(t, err)

	message := request.ProtoReflect()
	fields := message.Descriptor().Fields()
	require.Equal(t, "tunnel0", message.Get(fields.ByName("name")).String())
	require.Equal(t, uint64(64), message.Get(fields.ByName("hop_limit")).Uint())
	source := commonpb.NewIPAddressFromAddr(netip.MustParseAddr("2001:db8::1"))
	require.Equal(t, deterministic(t, source), deterministic(t, message.Get(fields.ByName("source")).Message().Interface()))
}

// Test_LoadRequest_RefusesWrongKindThroughDescriptorSet verifies that a
// value of the wrong kind is refused with the file and the pointer to it.
func Test_LoadRequest_RefusesWrongKindThroughDescriptorSet(t *testing.T) {
	path := writeModuleConfig(t, "hop_limit: [64]\n")

	_, err := operator.LoadRequest(unlinkedUpdateMethod, path, loadDescriptorSet(t, unlinkedModule()))

	require.ErrorContains(t, err, path)
	require.ErrorContains(t, err, `within "/hop_limit"`)
}

// Test_LoadRequest_RefusesJSONFormOlderThanTheSet verifies that a set whose
// config has a field the linked JSON form does not read, as a newer
// module's set has for an older binary, is refused with the field named
// rather than published without it.
func Test_LoadRequest_RefusesJSONFormOlderThanTheSet(t *testing.T) {
	address := protodesc.ToFileDescriptorProto((&commonpb.IPAddress{}).ProtoReflect().Descriptor().ParentFile())
	message := address.GetMessageType()[0]
	message.Field = append(message.Field, &descriptorpb.FieldDescriptorProto{
		Name:   new("zone"),
		Number: proto.Int32(99),
		Label:  descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
		Type:   descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
	})
	path := writeModuleConfig(t, "source: 192.0.2.1\n")

	_, err := operator.LoadRequest(unlinkedUpdateMethod, path, loadDescriptorSet(t, unlinkedModule(), address))

	require.ErrorContains(t, err, "the JSON form of common.commonpb.v1.IPAddress in this binary "+
		`does not read field common.commonpb.v1.IPAddress.zone of the descriptor set within "/source"`,
	)
}
