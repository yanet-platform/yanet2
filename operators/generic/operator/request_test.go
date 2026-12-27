package operator_test

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	commonoperator "github.com/yanet-platform/yanet2/common/go/operator"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	"github.com/yanet-platform/yanet2/operators/generic/operator"
	operatorpb "github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
)

const (
	insertRouteMethod = operatorpb.RouteService_InsertRoute_FullMethodName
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
		Dependency: []string{"common/commonpb/v1/ipaddr.proto"},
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
	path := writeModuleConfig(t, `
name: tunnel0
prefix: 10.0.0.0/8
`)

	request, err := operator.LoadRequest(insertRouteMethod, path, nil)
	require.NoError(t, err)

	route, ok := request.(*operatorpb.InsertRouteRequest)
	require.True(t, ok)
	require.Equal(t, "tunnel0", route.GetName())
	require.Equal(t, "10.0.0.0/8", route.GetPrefix().AsLogValue())
}

// Test_LoadRequest_DescriptorSetMatchesLinkedTypes verifies that both
// decoders preserve CIDR strings and address lists and ignore unknown keys.
func Test_LoadRequest_DescriptorSetMatchesLinkedTypes(t *testing.T) {
	path := writeModuleConfig(t, `
name: tunnel0
future: true
prefix: 10.0.0.0/8
nexthop_addrs: [192.0.2.1, "2001:db8::1"]
`)
	module := protodesc.ToFileDescriptorProto((&operatorpb.InsertRouteRequest{}).ProtoReflect().Descriptor().ParentFile())
	linked, err := operator.LoadRequest(insertRouteMethod, path, nil)
	require.NoError(t, err)
	described, err := operator.LoadRequest(insertRouteMethod, path, loadDescriptorSet(t, module))
	require.NoError(t, err)

	require.IsType(t, &dynamicpb.Message{}, described)
	require.Equal(t, deterministic(t, linked), deterministic(t, described))
}

// Test_LoadRequest_NestedUnknownKeys verifies that linked and descriptor
// decoders ignore an unknown key without dropping its neighbouring fields.
func Test_LoadRequest_NestedUnknownKeys(t *testing.T) {
	path := writeModuleConfig(t, `
config:
  name: local
  destination_filter_rules:
    - net4s: [192.0.2.0/24]
      future: true
      service: frontend
`)
	const method = l3bpb.L3BService_UpdateModuleConfig_FullMethodName
	module := protodesc.ToFileDescriptorProto((&l3bpb.UpdateModuleConfigRequest{}).ProtoReflect().Descriptor().ParentFile())
	linked, err := operator.LoadRequest(method, path, nil)
	require.NoError(t, err)
	described, err := operator.LoadRequest(method, path, loadDescriptorSet(t, module))
	require.NoError(t, err)

	rules := linked.(*l3bpb.UpdateModuleConfigRequest).GetConfig().GetDestinationFilterRules()
	require.Len(t, rules, 1)
	require.Len(t, rules[0].GetNet4S(), 1)
	require.Equal(t, "192.0.2.0/24", rules[0].GetNet4S()[0].AsLogValue())
	require.Equal(t, "frontend", rules[0].GetService())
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
