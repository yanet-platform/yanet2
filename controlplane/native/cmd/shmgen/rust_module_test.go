package main

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// buildModuleFixture links a freestanding ELF. RUSTC may select a foreign
// target; neither a target sysroot for C nor an emulator is required.
func buildModuleFixture(t *testing.T, cfgs ...string) string {
	t.Helper()
	compiler := rustCompiler(t)
	dir := t.TempDir()
	compile := func(crate, cfg string, args ...string) {
		t.Helper()
		flags := append(slices.Clone(compiler[1:]), "--edition=2024", "--crate-name", crate, "--cfg", cfg,
			"-Cdebuginfo=2", "-Cpanic=abort", "-Copt-level=3", "-L", dir, "--out-dir", dir, "testdata/rust_module.rs")
		flags = append(flags, cfgs...)
		output, err := exec.Command(compiler[0], append(flags, args...)...).CombinedOutput()
		require.NoError(t, err, string(output))
	}
	compile("yanet_shm", "shm", "--crate-type=rlib")
	compile("yanet_sys", "sys", "--crate-type=rlib", "--extern", "yanet_shm")
	compile("yanet_sdk", "sdk", "--crate-type=cdylib", "--extern", "yanet_sys", "-Clto=thin", "-Clinker=rust-lld")
	return filepath.Join(dir, "libyanet_sdk.so")
}

// Test_Rust_ModuleBindings verifies that a shared body does not collapse
// registrations and that invalid evidence leaves both previous outputs intact.
func Test_Rust_ModuleBindings(t *testing.T) {
	binary := buildModuleFixture(t)
	opts := fixtureOptions(t, binary)
	opts.PackageName = "view"
	opts.ImportPath = "example.com/view"
	opts.Language = "rust"
	opts.Constants = []string{"yanet_sdk::layout::GOOD"}
	opts.Modules = map[string]string{"first_type": "FirstModule", "second_type": "SecondModule"}
	opts.Externs = map[string]externView{moduleHeader: {Package: "github.com/yanet-platform/yanet2/controlplane/native/layout", Name: "CpModule"}}
	one := opts
	one.Constants = []string{"yanet_sdk::layout::ONE"}
	one.Modules = map[string]string{"first_type": "FirstModule"}
	require.NoError(t, run(one, nil))
	require.NoError(t, run(opts, nil))

	// Pin the generated registrations against the fixture's own header,
	// not against a production C build of a different size.
	header := fixtureOptions(t, binary)
	header.Language = "rust"
	header.ImportPath = opts.Externs[moduleHeader].Package
	header.TestOutput = ""
	require.NoError(t, run(header, []string{"yanet_sys::bindings::cp_module=CpModule"}))
	file, err := elf.Open(binary)
	require.NoError(t, err)
	defer file.Close()
	arch := map[elf.Machine]string{elf.EM_X86_64: "amd64", elf.EM_AARCH64: "arm64"}[file.Machine]
	checkRustViews(t, opts, `
func TestRegistrations(t *testing.T) {
	var first layout.FirstModule
	var second layout.SecondModule
	if _, alias := any(&first).(*layout.SecondModule); alias {
		t.Fatal("two registrations became aliases")
	}
	if header, name := first.ModuleHeader(); header != &first.Header || name != "first" {
		t.Fatal("wrong first module registration")
	}
	if header, name := second.ModuleHeader(); header != &second.Header || name != "second" {
		t.Fatal("wrong second module registration")
	}
	if unsafe.Offsetof(first.Body) != 64 || unsafe.Offsetof(second.Body) != 64 || unsafe.Sizeof(first) != 128 {
		t.Fatal("lost body alignment or tail padding")
	}
}`, arch, header)
	view, err := os.ReadFile(opts.Output)
	require.NoError(t, err)
	checks, err := os.ReadFile(opts.TestOutput)
	require.NoError(t, err)
	packed := opts
	packed.Binary = buildModuleFixture(t, "--cfg", "packed_header")
	require.ErrorIs(t, run(packed, nil), errUnsupportedStorage)
	for _, tc := range []struct {
		name, constant, second string
		want                   error
	}{
		{"absent", "ONE", "Other", errNoDefinition},
		{"same Go name", "GOOD", "FirstModule", errInvalidRootName},
		{"same registered name", "DUPLICATE", "SecondModule", errDefinitionsDisagree},
		{"bare string", "BARE", "", errUnsupportedStorage},
		{"body alone", "WRONG", "", errUnsupportedStorage},
		{"embedded NUL", "INVALID", "", errUnsupportedStorage},
		{"unsupported facts", "UNKNOWN", "", errUnsupportedStorage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := opts
			bad.Constants = []string{"yanet_sdk::layout::" + tc.constant}
			bad.Modules = map[string]string{"first_type": "FirstModule"}
			if tc.second != "" {
				bad.Modules["second_type"] = tc.second
			}
			require.ErrorIs(t, run(bad, nil), tc.want)
			for path, want := range map[string][]byte{opts.Output: view, opts.TestOutput: checks} {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		})
	}
}
