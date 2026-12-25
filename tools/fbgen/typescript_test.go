package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/reflection"
)

// Test_GenerateTypeScript_BrowserMethods verifies that browser bindings use
// the compiler's paths for acronym-heavy names and only take one request.
func Test_GenerateTypeScript_BrowserMethods(t *testing.T) {
	directory := t.TempDir()
	input := filepath.Join(directory, "routes.fbs")
	const source = `
namespace route_mpls.v1;
table ListFIBRequest {}
table GetIPv6RoutesResponse { count:ulong; }
rpc_service Routes {
  List(ListFIBRequest):GetIPv6RoutesResponse;
  Watch(ListFIBRequest):GetIPv6RoutesResponse (streaming: "server");
  Write(ListFIBRequest):GetIPv6RoutesResponse (streaming: "client");
  Exchange(ListFIBRequest):GetIPv6RoutesResponse (streaming: "bidi");
}
`
	require.NoError(t, os.WriteFile(input, []byte(source), 0o644))
	runFlatc(t, "--ts", "-b", "--schema", "--bfbs-builtins", "-o", directory, input)
	data, err := os.ReadFile(filepath.Join(directory, "routes.bfbs"))
	require.NoError(t, err)
	schema, err := readSchema(reflection.GetRootAsSchema(data, 0))
	require.NoError(t, err)
	output, err := generateTypeScript(schema)
	require.NoError(t, err)
	for _, root := range schema.Roots {
		path := typeScriptPath(root.FullName)
		require.FileExists(t, filepath.Join(directory, path+".ts"))
		require.Contains(t, string(output), "from './"+path+"'")
	}
	require.Contains(t, string(output),
		"path: 'route_mpls.v1.Routes/List', streaming: false, decode: decodeGetIPv6RoutesResponse",
	)
	require.Contains(t, string(output),
		"path: 'route_mpls.v1.Routes/Watch', streaming: true, decode: decodeGetIPv6RoutesResponse",
	)
	require.NotContains(t, string(output), "Routes/Write")
	require.NotContains(t, string(output), "Routes/Exchange")
}
