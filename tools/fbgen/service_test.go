package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/reflection"
)

// Test_Generate_MultipleSchemas verifies that independent recursive and union
// schemas compile together when they use one Go package.
func Test_Generate_MultipleSchemas(t *testing.T) {
	temporaryDirectory := t.TempDir()
	first, err := compileSchema(t, temporaryDirectory, "first", `
namespace first.v1;

attribute "reject_unknown_fields";
table FirstSnapshot (reject_unknown_fields) { payload:FirstPayload; }
root_type FirstSnapshot;

table FirstRequest { next:FirstRequest; }
table FirstPayload { value:uint; }
union FirstResult { FirstPayload }
table FirstResponse { result:FirstResult; firstPayload:FirstPayload; }
rpc_service First { Lookup(FirstRequest):FirstResponse; }
rpc_service Other { Lookup(FirstRequest):FirstResponse; }
`)
	require.NoError(t, err)
	require.Contains(t, string(first), "const Other_BinarySchema = First_BinarySchema")
	require.Contains(t, string(first), "func VerifyFirstSnapshot(buffer []byte) bool {\n\treturn xflatbuffers.VerifyStrict(")
	require.Contains(t, string(first), "func VerifyFirstRequest(buffer []byte) bool {\n\treturn xflatbuffers.Verify(")
	require.NoError(t, os.WriteFile(filepath.Join(temporaryDirectory, "first.verify.go"), first, 0o644))
	second, err := compileSchema(t, temporaryDirectory, "second", `
namespace second.v1;

table SecondRequest { next:SecondRequest; }
table SecondPayload { value:uint; }
union SecondResult { SecondPayload }
table SecondResponse { result:SecondResult; secondPayload:SecondPayload; }
rpc_service Second { Lookup(SecondRequest):SecondResponse; }
`)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(temporaryDirectory, "second.verify.go"), second, 0o644))

	goFiles, err := filepath.Glob(filepath.Join(temporaryDirectory, "*.go"))
	require.NoError(t, err)
	require.Len(t, goFiles, 4)
	goBuild := exec.CommandContext(t.Context(), "go", append([]string{"build"}, goFiles...)...)
	output, err := goBuild.CombinedOutput()
	require.NoError(t, err, string(output))
}

// Test_Generate_SharedRoots verifies that only the defining package owns
// the common request and response verifiers.
func Test_Generate_SharedRoots(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "metrics.fbs")
	require.NoError(t, os.WriteFile(path, []byte(`
namespace shared.v1;
table Request { name:string; }
table Response { count:ulong; }
namespace owner.v1;
table Selector { config:string; }
rpc_service Metrics {
  Get(shared.v1.Request):shared.v1.Response;
  Select(Selector):shared.v1.Response;
}
`), 0o644))
	runFlatc(t, "-b", "--schema", "--bfbs-builtins", "-o", dir, path)
	data, err := os.ReadFile(filepath.Join(dir, "metrics.bfbs"))
	require.NoError(t, err)
	schema, err := readSchema(reflection.GetRootAsSchema(data, 0))
	require.NoError(t, err)
	owner, err := generate(schema, "owner", data, "shared/v1", false)
	require.NoError(t, err)
	require.Contains(t, string(owner), "type Response = shared.Response")
	require.Contains(t, string(owner), "func VerifySelector(")
	require.NotContains(t, string(owner), "func VerifyResponse(")
	shared, err := generate(schema, "shared", data, "shared/v1", true)
	require.NoError(t, err)
	require.Contains(t, string(shared), "func VerifyResponse(")
	require.NotContains(t, string(shared), "func VerifySelector(")
	require.NotContains(t, string(shared), "MetricsClient")
}

// Test_Generate_RPCMethodNames verifies that an unexported or invalid method
// name is rejected before bindings are emitted and valid paths are preserved.
func Test_Generate_RPCMethodNames(t *testing.T) {
	temporaryDirectory := t.TempDir()
	valid, err := compileSchema(t, temporaryDirectory, "valid", `
namespace valid.v1;
table ValidRequest { next:ValidRequest; }
table ValidResponse { value:uint; }
rpc_service Valid { Lookup(ValidRequest):ValidResponse; }
`)
	require.NoError(t, err)
	require.Contains(t, string(valid), `Valid_Lookup_FullMethodName = "/valid.v1.Valid/Lookup"`)

	for _, methodName := range []string{"lookup", "_Lookup", "type"} {
		_, err := compileSchema(t, temporaryDirectory, methodName, `
namespace invalid.v1;
table InvalidRequest { next:InvalidRequest; }
table InvalidResponse { value:uint; }
rpc_service Invalid { `+methodName+`(InvalidRequest):InvalidResponse; }
`)
		require.ErrorContains(t, err, methodName)
		require.ErrorContains(t, err, "exported Go identifier")
	}
}

// compileSchema returns generated RPC bindings after compiling a temporary
// schema with the same FlatBuffers compiler used by the repository.
func compileSchema(t *testing.T, temporaryDirectory, name, source string) ([]byte, error) {
	t.Helper()
	schemaPath := filepath.Join(temporaryDirectory, name+".fbs")
	require.NoError(t, os.WriteFile(schemaPath, []byte(source), 0o644))
	runFlatc(t, "--go", "--gen-onefile", "--go-namespace", "messages", "--filename-suffix", ".fb", "-o", temporaryDirectory, schemaPath)
	runFlatc(t, "-b", "--schema", "--bfbs-builtins", "-o", temporaryDirectory, schemaPath)
	bfbsPath := filepath.Join(temporaryDirectory, name+".bfbs")
	data, err := os.ReadFile(bfbsPath)
	if err != nil {
		return nil, err
	}
	schema, err := readSchema(reflection.GetRootAsSchema(data, 0))
	if err != nil {
		return nil, err
	}
	return generate(schema, "messages", data, "", false)
}

// runFlatc invokes the pinned FlatBuffers compiler for a temporary fixture.
func runFlatc(t *testing.T, arguments ...string) {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "flatc", arguments...).CombinedOutput()
	require.NoError(t, err, string(output))
}
