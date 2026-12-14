package main

import (
	"debug/elf"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	opts.Bindings = map[string]bindingRequest{
		"first_type": {Kind: "Module", Root: "FirstModule"}, "second_type": {Kind: "Module", Root: "SecondModule"},
	}
	opts.Externs = map[string]externView{moduleHeader: {Package: nativeLayout, Name: "CpModule"}}
	one := opts
	one.Constants = []string{"yanet_sdk::layout::ONE"}
	one.Bindings = map[string]bindingRequest{"first_type": {Kind: "Module", Root: "FirstModule"}}
	require.NoError(t, run(one, nil))
	tagged := one
	tagged.Tag = "amd64.v3"
	require.NoError(t, run(tagged, nil))
	tagged.Tag = "linux || windows"
	require.Error(t, run(tagged, nil))
	objects := map[string]bindingRequest{
		"left_type": {Kind: "Object", Root: "LeftObject"}, "right_type": {Kind: "Object", Root: "RightObject"},
	}
	opts.Constants = append(opts.Constants, "yanet_sdk::layout::OBJECTS")
	maps.Copy(opts.Bindings, objects)
	opts.Externs[objectHeader] = externView{Package: nativeLayout, Name: "CpObject"}
	require.NoError(t, run(opts, nil))

	// Pin the generated registrations against the fixture's own header,
	// not against a production C build of a different size.
	header := fixtureOptions(t, binary)
	header.Language = "rust"
	header.ImportPath = opts.Externs[moduleHeader].Package
	header.TestOutput = ""
	require.NoError(t, run(header, []string{"yanet_sys::bindings::cp_module=CpModule", "yanet_sys::bindings::cp_object=CpObject"}))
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
	if first.ModuleHeader() != &first.Header || (*layout.FirstModule)(nil).ModuleKey() != "first" {
		t.Fatal("wrong first module registration")
	}
	if second.ModuleHeader() != &second.Header || second.ModuleKey() != "second" {
		t.Fatal("wrong second module registration")
	}
	var left layout.LeftObject
	var right layout.RightObject
	if _, alias := any(&left).(*layout.RightObject); alias {
		t.Fatal("object registrations collapsed")
	}
	if left.ObjectHeader() != &left.Header || (*layout.LeftObject)(nil).ObjectKey() != "first" {
		t.Fatal("module and object with the same name must be independent")
	}
	if right.ObjectHeader() != &right.Header || right.ObjectKey() != "right" {
		t.Fatal("wrong right object registration")
	}
	if first.ConfigBody() != &first.Body || right.ConfigBody() != &right.Body || unsafe.Offsetof(left.Body) != 64 {
		t.Fatal("wrong body loan")
	}
	if unsafe.Offsetof(first.Body) != 64 || unsafe.Offsetof(second.Body) != 64 || unsafe.Sizeof(first) != 128 {
		t.Fatal("lost body alignment or tail padding")
	}
}`, arch, header)
	t.Run("control-plane extensions", func(t *testing.T) {
		extended := opts
		extended.Constants = []string{"yanet_sdk::layout::GOOD", "yanet_sdk::layout::PADDED"}
		extended.Bindings = maps.Clone(opts.Bindings)
		delete(extended.Bindings, "second_type")
		require.NoError(t, addSuffix(extended.Bindings, "second_type=metadata"))
		require.NoError(t, addBinding(extended.Bindings, "Module", "second_type=SecondModule"))
		require.ErrorIs(t, addBinding(extended.Bindings, "Object", "second_type=Other"), errInvalidRootName)
		require.NoError(t, addSuffix(extended.Bindings, "left_type=capacity"))
		require.ErrorIs(t, addSuffix(extended.Bindings, "left_type=other"), errInvalidRootName)
		require.ErrorIs(t, addSuffix(extended.Bindings, "right_type=[]byte"), errInvalidRootName)
		require.NoError(t, run(extended, nil))
		view, err := os.ReadFile(extended.Output)
		require.NoError(t, err)
		local := `
type metadata struct { ids shm.Slice[uint32]; next uint32 }
type capacity struct { sizes [4]uint32 }
`
		require.NoError(t, os.WriteFile(extended.Output, append(view, local...), 0o600))
		checkRustViews(t, extended, `
func TestExtensions(t *testing.T) {
	var plain layout.FirstModule
	var module layout.SecondModule
	var object layout.LeftObject
	if unsafe.Offsetof(module.Suffix) != unsafe.Sizeof(plain) || layout.SecondModulePrefixSize != 128 ||
		layout.SecondModuleSize != 152 || unsafe.Sizeof(module) != 152 || layout.FirstModuleSize != 128 {
		t.Fatal("extension displaced a shared module layout")
	}
	if unsafe.Offsetof(object.Suffix) != unsafe.Sizeof(layout.RightObject{}) || layout.LeftObjectPrefixSize != 48 ||
		layout.LeftObjectSize != 64 || unsafe.Sizeof(object) != 64 || layout.RightObjectSize != 48 {
		t.Fatal("object extension did not follow its padded prefix")
	}
}`, arch, header)
		if arch == runtime.GOARCH {
			bad := `
type metadata struct { entries [2]struct { name string; address shm.Local; bytes []byte } }
type capacity struct { hook *uint64; raw unsafe.Pointer; index map[int]int; callback func(); queue chan int; value any }
`
			require.NoError(t, os.WriteFile(extended.Output, append(view, bad...), 0o600))
			output, err := runRustViews(t, extended, "", arch, header)
			require.Error(t, err)
			for _, field := range []string{"entries[].name", "entries[].address", "entries[].bytes", "hook", "raw", "index", "callback", "queue", "value"} {
				require.Contains(t, string(output), ".Suffix."+field+": process-local type")
			}
		}
		require.NoError(t, run(opts, nil))
	})
	// Both object registrations share all their bytes. Only the generic
	// argument distinguishes which registered object a link must resolve.
	for _, tc := range []struct{ constant, field string }{{"UNBOUND", "State"}, {"DIRECT", ""}} {
		t.Run(tc.constant, func(t *testing.T) {
			linked := opts
			linked.Bindings = maps.Clone(one.Bindings)
			maps.Copy(linked.Bindings, objects)
			linked.Constants = []string{"yanet_sdk::layout::" + tc.constant, "yanet_sdk::layout::OBJECTS"}
			data, err := file.DWARF()
			require.NoError(t, err)
			frontend, err := newRustFrontend(file, data, linked)
			require.NoError(t, err)
			graph, err := frontend.Load(nil, linked.Constants)
			require.NoError(t, err)
			links := graph.Roots[0].(*recordType).Registration.Links
			require.Equal(t, []objectLink{{Field: tc.field, Target: "RightType"}}, links)

			delete(linked.Bindings, "right_type")
			linked.Constants[1] = "yanet_sdk::layout::LEFT"
			require.ErrorIs(t, run(linked, nil), errNoDefinition)
		})
	}
	for _, path := range []string{"yanet_sys::dp::fields::ObjectLink", "yanet_sdk::layout::Linked"} {
		hidden := one
		hidden.Constants = []string{"yanet_sdk::layout::UNBOUND"}
		hidden.Externs = map[string]externView{moduleHeader: opts.Externs[moduleHeader], path: {Package: "example.com/hidden", Name: "Hidden"}}
		require.ErrorIs(t, run(hidden, nil), errExternalPackage, path)
	}
	view, err := os.ReadFile(opts.Output)
	require.NoError(t, err)
	checks, err := os.ReadFile(opts.TestOutput)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		suffixes []string
		omitTest bool
		want     error
	}{
		{"unbound", []string{"unknown=metadata"}, false, errInvalidRootName},
		{"no layout test", []string{"left_type=metadata"}, true, errInvalidRootName},
		{"recursive", []string{"left_type=LeftObject"}, false, errNameTaken},
		{"cycle", []string{"first_type=SecondModule", "second_type=FirstModule"}, false, errNameTaken},
		{"size", []string{"first_type=FirstModuleSize"}, false, errNameTaken},
		{"another prefix", []string{"first_type=LeftObjectPrefixSize", "left_type=metadata"}, false, errNameTaken},
		{"registration", []string{"first_type=RightType"}, false, errNameTaken},
		{"import", []string{"left_type=shm"}, false, errNameTaken},
		{"external import", []string{"left_type=layout"}, false, errNameTaken},
	} {
		t.Run("suffix/"+tc.name, func(t *testing.T) {
			bad := opts
			bad.Bindings = maps.Clone(opts.Bindings)
			for _, suffix := range tc.suffixes {
				require.NoError(t, addSuffix(bad.Bindings, suffix))
			}
			if tc.omitTest {
				bad.TestOutput = ""
			}
			require.ErrorIs(t, run(bad, nil), tc.want)
			for path, want := range map[string][]byte{opts.Output: view, opts.TestOutput: checks} {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		})
	}
	packed := opts
	packed.Binary = buildModuleFixture(t, "--cfg", "packed_header")
	require.ErrorIs(t, run(packed, nil), errUnsupportedStorage)
	for _, tc := range []struct {
		name, constant string
		want           error
	}{
		{"duplicate object identity", "REPEATED", errDefinitionsDisagree},
		{"duplicate object name", "CLASH", errDefinitionsDisagree},
		{"module as object", "WRONG_KIND", errUnsupportedStorage},
		{"wrong object root", "WRONG_ROOT", errUnsupportedStorage},
		{"missing link target", "UNBOUND", errNoDefinition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := opts
			bad.Constants = []string{"yanet_sdk::layout::" + tc.constant}
			bad.Bindings = objects
			if tc.constant == "UNBOUND" {
				bad.Bindings = one.Bindings
			}
			require.ErrorIs(t, run(bad, nil), tc.want)
			for path, want := range map[string][]byte{opts.Output: view, opts.TestOutput: checks} {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		})
	}
	alias := opts
	alias.Bindings = map[string]bindingRequest{"first_type": {Kind: "Module", Root: "FirstModule", Handle: "FirstModule"}}
	alias.Constants = one.Constants
	alias.Externs = map[string]externView{moduleHeader: opts.Externs[moduleHeader]}
	require.ErrorIs(t, run(alias, nil), errNameTaken)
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
			bad.Bindings = map[string]bindingRequest{"first_type": {Kind: "Module", Root: "FirstModule"}}
			if tc.second != "" {
				bad.Bindings["second_type"] = bindingRequest{Kind: "Module", Root: tc.second}
			}
			bad.Externs = map[string]externView{moduleHeader: opts.Externs[moduleHeader]}
			require.ErrorIs(t, run(bad, nil), tc.want)
			for path, want := range map[string][]byte{opts.Output: view, opts.TestOutput: checks} {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		})
	}
}
