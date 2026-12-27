package dynamic_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/dynamic"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/testdata/messages"
)

// Test_Method_Build verifies that generated readers see recursive tables,
// inline structs and scalar and string vectors in the original order.
func Test_Method_Build(t *testing.T) {
	schema, err := dynamic.Parse([]byte(messages.Probe_BinarySchema))
	require.NoError(t, err)
	method, err := schema.Lookup(messages.Probe_Lookup_FullMethodName)
	require.NoError(t, err)
	require.NotNil(t, method)
	values := map[string]any{
		"root":      map[string]any{"name": "edge", "children": []any{map[string]any{"name": "west"}}},
		"labels":    []any{"primary", "backup"},
		"ports":     []any{1, 443, 65535},
		"addresses": []any{map[string]any{"addr": 0xc0000201}, map[string]any{"addr": 0xc0000202}},
	}
	builder, err := method.Build(values)
	require.NoError(t, err)
	var request messages.Request
	require.True(t, request.InitFlatBuffer(builder.FinishedBytes()))
	var child messages.Node
	require.True(t, request.Root(nil).Children(&child, 0))
	require.Equal(t, "west", string(child.Name()))
	require.Equal(t, "primary", string(request.Labels(0)))
	require.Equal(t, "backup", string(request.Labels(1)))
	require.Equal(t, uint16(65535), request.Ports(2))
	var address commonfb.IPv4Address
	require.True(t, request.Addresses(&address, 1))
	require.Equal(t, uint32(0xc0000202), address.Addr())
	for _, tc := range []struct {
		name  string
		key   string
		value any
	}{
		{"missing required table", "root", nil},
		{"missing required name", "root", map[string]any{}},
		{"floating point port", "ports", []any{float64(1)}},
		{"negative unsigned value", "ports", []any{-1}},
		{"oversized unsigned value", "ports", []any{65536}},
		{"wrong string type", "labels", []any{12}},
		{"wrong struct type", "addresses", []any{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := values[tc.key]
			values[tc.key] = tc.value
			_, err := method.Build(values)
			values[tc.key] = original
			require.ErrorContains(t, err, tc.key)
		})
	}
}

// Test_Method_Scalars verifies that a separately compiled schema preserves
// the full integer range, optional false and the selected union member.
func Test_Method_Scalars(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "values.fbs")
	const source = `
namespace values.v1;
enum Mask:ulong { None=0, High=9223372036854775808 }
struct Pair { low:short; high:ulong; }
table Item { value:string (required); }
union Selection { Item }
table Config {
  mask:Mask;
  enabled:bool = null;
  delta:long;
  ratio:float;
  pairs:[Pair];
  choice:Selection;
}
root_type Config;
rpc_service Values { Store(Config):Config; }
`
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	compile := exec.CommandContext(t.Context(), "flatc", "-b", "--schema", "--bfbs-builtins", "-o", directory, path)
	output, err := compile.CombinedOutput()
	require.NoError(t, err, string(output))
	data, err := os.ReadFile(filepath.Join(directory, "values.bfbs"))
	require.NoError(t, err)
	schema, err := dynamic.Parse(data)
	require.NoError(t, err)
	method, err := schema.Lookup("values.v1.Values/Store")
	require.NoError(t, err)
	require.NotNil(t, method)
	document, err := xcfg.DecodeDocument([]byte(`
mask: High
enabled: false
delta: -9223372036854775808
ratio: 1.25
pairs: [{low: -32768, high: 18446744073709551615}]
choice_type: Item
choice: {value: example}
`))
	require.NoError(t, err)
	values := document.(map[string]any)
	builder, err := method.Build(values)
	require.NoError(t, err)
	message := filepath.Join(directory, "request.bin")
	require.NoError(t, os.WriteFile(message, builder.FinishedBytes(), 0o600))
	decode := exec.CommandContext(t.Context(), "flatc", "--json", "--strict-json", "--raw-binary", "-o", directory, path, "--", message)
	output, err = decode.CombinedOutput()
	require.NoError(t, err, string(output))
	encoded, err := os.ReadFile(filepath.Join(directory, "request.json"))
	require.NoError(t, err)
	decoded, err := xcfg.DecodeDocument(encoded)
	require.NoError(t, err)
	require.Equal(t, document, decoded)

	values["mask"] = uint64(1) << 63
	numeric, err := method.Build(values)
	require.NoError(t, err)
	require.Equal(t, builder.FinishedBytes(), numeric.FinishedBytes())

	none, err := method.Build(map[string]any{"choice_type": "NONE"})
	require.NoError(t, err)
	empty, err := method.Build(nil)
	require.NoError(t, err)
	require.Equal(t, empty.FinishedBytes(), none.FinishedBytes())
	_, err = method.Build(map[string]any{"choice_type": "Item"})
	require.Error(t, err)
	_, err = method.Build(map[string]any{"choice": map[string]any{"value": "missing type"}})
	require.Error(t, err)
}

// Test_Method_PrefixTable verifies that a CIDR string obeys the external
// table's required fields and counts toward the nesting limit.
func Test_Method_PrefixTable(t *testing.T) {
	const source = `
namespace common.commonfb.v1;
attribute "yaml_network_string";
struct IPv4Prefix { addr:uint; prefix_len:uint; }
struct IPv6Prefix { hi:ulong; lo:ulong; prefix_len:uint; }
table IPPrefix { v4:IPv4Prefix (required); v6:IPv6Prefix; }
table Node { child:Node; prefix:IPPrefix (yaml_network_string); }
rpc_service Prefixes { Store(Node):Node; }
`
	directory := t.TempDir()
	path := filepath.Join(directory, "prefix.fbs")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
	compile := exec.CommandContext(t.Context(), "flatc", "-b", "--schema", "--bfbs-builtins", "-o", directory, path)
	output, err := compile.CombinedOutput()
	require.NoError(t, err, string(output))
	data, err := os.ReadFile(filepath.Join(directory, "prefix.bfbs"))
	require.NoError(t, err)
	schema, err := dynamic.Parse(data)
	require.NoError(t, err)
	method, err := schema.Lookup("common.commonfb.v1.Prefixes/Store")
	require.NoError(t, err)
	require.NotNil(t, method)

	_, err = method.Build(map[string]any{"prefix": map[string]any{"v4": "192.0.2.0/24"}})
	require.ErrorContains(t, err, "expected a CIDR string")
	_, err = method.Build(map[string]any{"prefix": "2001:db8::/32"})
	require.ErrorContains(t, err, "v4 is required")

	root := map[string]any{"prefix": "192.0.2.0/24"}
	// The leaf Node and its IPPrefix occupy the last two levels.
	for range xflatbuffers.MaxTableDepth - 2 {
		root = map[string]any{"child": root}
	}
	builder, err := method.Build(root)
	require.NoError(t, err)
	require.True(t, method.InitFlatBuffer(builder.FinishedBytes()))
	_, err = method.Build(map[string]any{"child": root})
	require.ErrorContains(t, err, "table nesting")
}

// Test_Method_TableDepth verifies that recursive input stays within the
// receiving verifier's limit before a new request replaces the last one.
func Test_Method_TableDepth(t *testing.T) {
	schema, err := dynamic.Parse([]byte(messages.Probe_BinarySchema))
	require.NoError(t, err)
	method, err := schema.Lookup(messages.Probe_Lookup_FullMethodName)
	require.NoError(t, err)
	require.NotNil(t, method)
	root := map[string]any{"name": "leaf"}
	// Both the request and its leaf count toward the limit.
	for range xflatbuffers.MaxTableDepth - 2 {
		root = map[string]any{"name": "branch", "children": []any{root}}
	}
	builder, err := method.Build(map[string]any{"root": root})
	require.NoError(t, err)
	require.True(t, messages.VerifyRequest(builder.FinishedBytes()))
	root = map[string]any{"name": "branch", "children": []any{root}}
	_, err = method.Build(map[string]any{"root": root})
	require.ErrorContains(t, err, "table nesting")
}
