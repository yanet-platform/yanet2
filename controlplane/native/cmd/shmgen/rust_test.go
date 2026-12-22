package main

import (
	"crypto/sha256"
	"debug/dwarf"
	"debug/elf"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// sharedDirectory holds what the tests build once for all of them; TestMain
// removes it.
var sharedDirectory string

func TestMain(m *testing.M) {
	directory, err := os.MkdirTemp("", "shmgen-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	sharedDirectory = directory
	code := m.Run()
	os.RemoveAll(directory)
	os.Exit(code)
}

// rustCompilerCommand returns the Rust compiler the fixtures are built
// with, RUSTC or else rustc, as a command and its leading arguments.
func rustCompilerCommand() ([]string, error) {
	compiler := strings.Fields(os.Getenv("RUSTC"))
	if len(compiler) == 0 {
		compiler = []string{"rustc"}
	}
	if _, err := exec.LookPath(compiler[0]); err != nil {
		return nil, fmt.Errorf("the Rust frontend's tests build their fixtures with rustc: %w", err)
	}
	return compiler, nil
}

// rustCompiler returns the Rust compiler command; a missing compiler fails
// the test rather than skipping it, so the Rust frontend is never left
// untested.
func rustCompiler(t *testing.T) []string {
	t.Helper()
	compiler, err := rustCompilerCommand()
	require.NoError(t, err)
	return compiler
}

// compileRustFixture builds testdata/rust.rs into binary, with
// optimization, thin LTO and the given flags; its main retains the roots.
func compileRustFixture(binary string, flags ...string) error {
	compiler, err := rustCompilerCommand()
	if err != nil {
		return err
	}
	arguments := append(slices.Clone(compiler[1:]), "--edition=2024", "--crate-name", "rust_fixture", "-C", "debuginfo=2",
		"-C", "opt-level=3", "-C", "lto=thin", "-C", "panic=abort",
	)
	arguments = append(append(arguments, flags...), "testdata/rust.rs", "-o", binary)
	if output, err := exec.Command(compiler[0], arguments...).CombinedOutput(); err != nil {
		return fmt.Errorf("build testdata/rust.rs: %w\n%s", err, output)
	}
	return nil
}

// rustFixture builds testdata/rust.rs once, as a position-independent
// executable.
var rustFixture = sync.OnceValues(func() (string, error) {
	binary := filepath.Join(sharedDirectory, "rust-fixture")
	return binary, compileRustFixture(binary)
})

// buildRustFixture returns the binary of testdata/rust.rs.
func buildRustFixture(t *testing.T) string {
	t.Helper()
	binary, err := rustFixture()
	require.NoError(t, err)
	return binary
}

// Test_Rust_CompilerLayouts verifies that private members, atomics and
// generic instances retain the compiler's offsets and separate identities.
func Test_Rust_CompilerLayouts(t *testing.T) {
	binary := buildRustFixture(t)
	options := fixtureOptions(t, binary)
	options.Language = "rust"
	require.NoError(t, run(options, []string{"rust_fixture::Config=Config", "rust_fixture::AtomicArray=AtomicArray", "rust_fixture::Reordered=Reordered", "rust_fixture::RustNames=RustNames"}))
	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	checks, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	output, err := exec.Command(binary).Output()
	require.NoError(t, err)
	var size, alignment, counter, cell, pointer int
	_, err = fmt.Sscan(string(output), &size, &alignment, &counter, &cell, &pointer)
	require.NoError(t, err)
	require.Regexp(t, fmt.Sprintf(`ConfigSize\s+= %d\b`, size), string(source))
	require.Regexp(t, fmt.Sprintf(`ConfigAlign\s+= %d\b`, alignment), string(source))
	for field, offset := range map[string]int{"Counter": counter, "Cell": cell, "Pointer": pointer} {
		require.Contains(t, string(checks), fmt.Sprintf("unsafe.Offsetof(layout.Config{}.%s), %d", field, offset))
	}
	for _, pattern := range []string{`Counter\s+atomic.Uint64`, `Cell\s+uint32`, `Pointer\s+shm.Local`, `Values\s+\[2\]atomic.Uint32`, `type FirstSame struct`, `type SecondSame struct`, `Pair\s+PairU16U64\n`, `Other\s+PairU64U16\n`} {
		require.Regexp(t, pattern, string(source))
	}
	require.NotContains(t, string(source), "PhantomData")
	require.NotContains(t, string(source), "Marker ")
	runRustViewChecks(t, options, "")
}

// Test_Rust_RejectsUnsupportedStorage verifies that unsupported layouts
// fail before either generated output is replaced.
func Test_Rust_RejectsUnsupportedStorage(t *testing.T) {
	binary := buildRustFixture(t)
	for _, tc := range []struct {
		name, root string
		want       error
	}{
		{"missing root", "rust_fixture::Absent", errNoDefinition},
		{"ambiguous short name", "Config", errNoDefinition},
		{"subword atomic", "rust_fixture::SmallAtomic", errUnsupportedStorage},
		{"niche enum", "rust_fixture::Niche", errUnsupportedStorage},
		{"enum wider than a go integer", "rust_fixture::Wide", errUnsupportedStorage},
		{"enum without a tag", "rust_fixture::Tagless", errUnsupportedStorage},
		{"invalid alias", "rust_fixture::Config=not-exported", errInvalidRootName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := fixtureOptions(t, binary)
			options.Language = "rust"
			previous := []byte("previous generated file\n")
			require.NoError(t, os.WriteFile(options.Output, previous, 0o600))
			require.NoError(t, os.WriteFile(options.TestOutput, previous, 0o600))
			err := run(options, []string{tc.root})
			require.ErrorIs(t, err, tc.want)
			for _, path := range []string{options.Output, options.TestOutput} {
				contents, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, previous, contents)
			}
		})
	}
}

// Test_Rust_EnumValues verifies that enum roots retain signed and full-width
// unsigned discriminants from DWARF.
func Test_Rust_EnumValues(t *testing.T) {
	options := fixtureOptions(t, buildRustFixture(t))
	options.Language = "rust"
	options.Constants = []string{"rust_fixture::Unsigned=Unsigned"}
	require.NoError(t, run(options, []string{"rust_fixture::Signed=Signed"}))
	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	require.Contains(t, string(source), "type Signed int8")
	require.Regexp(t, `SignedNegative\s+Signed\s+= -3`, string(source))
	require.Contains(t, string(source), "type Unsigned uint64")
	require.Regexp(t, `UnsignedHigh\s+Unsigned\s+= 9223372036854775809`, string(source))
}

// Test_Rust_StaticConstants verifies that the fields of a static named as
// constants become typed constants of their names and values, strings
// read through their pointers, relocated in a position-independent
// executable and plain in a fixed one.
func Test_Rust_StaticConstants(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T) string
	}{
		{"position-independent executable", buildRustFixture},
		{"fixed-address executable", func(t *testing.T) string {
			binary := filepath.Join(t.TempDir(), "rust-fixture")
			require.NoError(t, compileRustFixture(binary, "-C", "relocation-model=static"))
			return binary
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := fixtureOptions(t, tc.build(t))
			options.Language = "rust"
			options.Constants = []string{"rust_fixture::CONSTANTS"}
			require.NoError(t, run(options, nil))
			source, err := os.ReadFile(options.Output)
			require.NoError(t, err)
			for _, pattern := range []string{
				`Name\s+string\s+= "fixture"`,
				`Empty\s+string\s+= ""`,
				`Small\s+uint8\s+= 0x7\s+// 7\n`,
				`Wide\s+uint64\s+= 0xffffffffffffffff`,
				`Negative\s+int32\s+= -5\n`,
				`Index\s+uint64\s+= 0x2a\s+// 42\n`,
			} {
				require.Regexp(t, pattern, string(source))
			}
			runRustViewChecks(t, options, "")
		})
	}
}

// Test_Rust_StaticConstantAliases verifies that typedef chains preserve
// constant values and their signedness.
func Test_Rust_StaticConstantAliases(t *testing.T) {
	file, err := elf.Open(buildRustFixture(t))
	require.NoError(t, err)
	defer file.Close()
	data, err := file.DWARF()
	require.NoError(t, err)
	frontend, err := newRustFrontend(file, data, options{})
	require.NoError(t, err)
	want, err := frontend.Load(nil, []string{"rust_fixture::CONSTANTS"})
	require.NoError(t, err)
	types, err := newRustTypes(data)
	require.NoError(t, err)
	offsets := types.Definitions["rust_fixture::Constants"]
	require.NotEmpty(t, offsets)
	for _, offset := range offsets {
		original, err := types.Read(offset)
		require.NoError(t, err)
		for _, field := range original.(*dwarf.StructType).Field {
			field.Type = &dwarf.TypedefType{Type: &dwarf.TypedefType{Type: field.Type}}
		}
	}
	got, err := frontend.Load(nil, []string{"rust_fixture::CONSTANTS"})
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// Test_Rust_StaticConstantsBesideThreadLocals verifies that the fixture's
// constants lie in the addresses of its thread-local template, whose
// zeroed part has no bytes in the image, so that the constants test reads
// them past that template.
func Test_Rust_StaticConstantsBesideThreadLocals(t *testing.T) {
	file, err := elf.Open(buildRustFixture(t))
	require.NoError(t, err)
	defer file.Close()
	template := file.Section(".tbss")
	require.NotNil(t, template)
	symbols, err := file.Symbols()
	require.NoError(t, err)
	index := slices.IndexFunc(symbols, func(symbol elf.Symbol) bool { return strings.HasSuffix(symbol.Name, "9CONSTANTS") })
	require.GreaterOrEqual(t, index, 0)
	address := symbols[index].Value
	require.True(t, address >= template.Addr && address < template.Addr+template.Size,
		"CONSTANTS at %#x, thread-local template at %#x+%#x", address, template.Addr, template.Size,
	)
}

// Test_Rust_RejectsStaticConstants verifies that a static whose fields no
// Go constant holds, or one given a Go name, fails generation.
func Test_Rust_RejectsStaticConstants(t *testing.T) {
	for _, tc := range []struct {
		name, constants string
		want            error
	}{
		{"field of no constant type", "rust_fixture::FLAGS", errUnsupportedStorage},
		{"static given a go name", "rust_fixture::CONSTANTS=Constants", errInvalidRootName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := fixtureOptions(t, buildRustFixture(t))
			options.Language = "rust"
			options.Constants = []string{tc.constants}
			require.ErrorIs(t, run(options, nil), tc.want)
			require.NoFileExists(t, options.Output)
		})
	}
}

// Test_Rust_TaggedEnum verifies that payload variants use compiler offsets
// and accessors refuse the inactive alternative.
func Test_Rust_TaggedEnum(t *testing.T) {
	options := fixtureOptions(t, buildRustFixture(t))
	options.Language = "rust"
	require.NoError(t, run(options, []string{"rust_fixture::Tagged=Tagged", "rust_fixture::TaggedSigned=TaggedSigned"}))
	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	require.Contains(t, string(source), "func (m *Tagged) AsValue() *TaggedValue")
	require.Contains(t, string(source), "m.Tag != TaggedValueTag")
	require.Regexp(t, `TaggedSignedNegativeTag\s+= -3`, string(source))
	require.Regexp(t, `TaggedValueTag\s+= 1`, string(source))
	checks, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	require.Contains(t, string(checks), "unsafe.Offsetof(layout.TaggedValue{}.X0), 4")
	runRustViewChecks(t, options, `
func Test_Tagged_ActiveVariantAddresses(t *testing.T) {
    var tagged layout.Tagged
    tagged.Tag = layout.TaggedValueTag
    if unsafe.Pointer(tagged.AsValue()) != unsafe.Pointer(&tagged) || tagged.AsEmpty() != nil {
        t.Fatal("active tagged view must begin at the enum address")
    }
    tagged.Tag = 255
    if tagged.AsValue() != nil || tagged.AsEmpty() != nil {
        t.Fatal("unknown tag must not expose a variant")
    }
    var signed layout.TaggedSigned
    signed.Tag = layout.TaggedSignedNegativeTag
    if unsafe.Pointer(signed.AsNegative()) != unsafe.Pointer(&signed) || signed.AsPositive() != nil {
        t.Fatal("negative tag must select the variant at the enum address")
    }
    signed.Tag = 0
    if signed.AsNegative() != nil || signed.AsPositive() != nil {
        t.Fatal("unknown signed tag must not expose a variant")
    }
}
`)
}

// buildRustDisagreementFixture links two versions of the same Rust crate.
func buildRustDisagreementFixture(t *testing.T) string {
	t.Helper()
	compiler := rustCompiler(t)
	directory := t.TempDir()
	var objects []string
	for _, source := range []string{"rust_align_first.rs", "rust_align_second.rs"} {
		object := filepath.Join(directory, source+".o")
		arguments := append(append([]string{}, compiler[1:]...), "--edition=2024", "--crate-name", "disagree", "--crate-type", "lib", "--emit=obj", "-g", "-C", "panic=abort", "-C", "metadata="+source, filepath.Join("testdata", source), "-o", object)
		output, err := exec.Command(compiler[0], arguments...).CombinedOutput()
		require.NoError(t, err, string(output))
		objects = append(objects, object)
	}
	main := filepath.Join(directory, "main.c")
	require.NoError(t, os.WriteFile(main, []byte("void first(void); void second(void); int main(void) { first(); second(); return 0; }\n"), 0o600))
	binary := filepath.Join(directory, "fixture")
	linker := strings.Fields(os.Getenv("CC"))
	if len(linker) == 0 {
		linker = []string{"cc"}
	}
	arguments := append(append([]string{}, linker[1:]...), main, "-o", binary)
	arguments = append(arguments, objects...)
	output, err := exec.Command(linker[0], arguments...).CombinedOutput()
	require.NoError(t, err, string(output))
	return binary
}

// Test_Rust_RejectsDefinitionDisagreement verifies that equal-sized types
// agree on alignment, payloads, discriminants and signedness across units.
func Test_Rust_RejectsDefinitionDisagreement(t *testing.T) {
	binary := buildRustDisagreementFixture(t)
	for _, tc := range []struct{ name, root string }{
		{"alignment", "Shared"},
		{"tagged discriminant", "Tagged"},
		{"variant payload", "Payload"},
		{"nested enum", "Holder"},
		{"nested signedness", "SignedHolder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := fixtureOptions(t, binary)
			options.Language = "rust"
			require.ErrorIs(t, run(options, []string{"disagree::" + tc.root}), errDefinitionsDisagree)
			require.NoFileExists(t, options.Output)
		})
	}
}

// Test_Rust_DuplicateStaticConstants verifies that matching definitions
// emit one constant set, while different values or types fail generation.
func Test_Rust_DuplicateStaticConstants(t *testing.T) {
	binary := buildRustDisagreementFixture(t)
	for _, tc := range []struct {
		name, constant string
		want           error
	}{
		{"matching definitions", "SAME", nil},
		{"different values", "DIFFERENT", errDefinitionsDisagree},
		{"different signedness", "SIGNEDNESS", errDefinitionsDisagree},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := fixtureOptions(t, binary)
			options.Language = "rust"
			options.Constants = []string{"disagree::" + tc.constant}
			err := run(options, nil)
			require.ErrorIs(t, err, tc.want)
			if tc.want != nil {
				require.NoFileExists(t, options.Output)
				return
			}
			source, err := os.ReadFile(options.Output)
			require.NoError(t, err)
			require.Regexp(t, `Value\s+uint64\s+= 0xb\s+// 11\n`, string(source))
		})
	}
}

// Test_Rust_GenericMethods verifies that method parameters do not become
// template arguments of their enclosing storage type.
func Test_Rust_GenericMethods(t *testing.T) {
	file, err := elf.Open(buildRustFixture(t))
	require.NoError(t, err)
	defer file.Close()
	data, err := file.DWARF()
	require.NoError(t, err)
	types, err := newRustTypes(data)
	require.NoError(t, err)
	definitions := types.Definitions["rust_fixture::Pair<u16, u64>"]
	require.NotEmpty(t, definitions)
	for _, offset := range definitions {
		typ, err := types.Read(offset)
		require.NoError(t, err)
		require.Len(t, types.Metadata[typ].Arguments, 2)
	}
}

// runRustViewChecks compiles the generated views and executes their assertions.
func runRustViewChecks(t *testing.T, options options, behavior string) {
	t.Helper()
	checkRustViews(t, options, behavior, runtime.GOARCH)
}

// checkRustViews compiles a view and any external views from the same
// fixture, running the checks only when the target is native.
func checkRustViews(t *testing.T, options options, behavior, arch string, externals ...options) {
	t.Helper()
	output, err := runRustViews(t, options, behavior, arch, externals...)
	require.NoError(t, err, string(output))
}

// runRustViews returns build errors on any target and runs the generated
// checks when the binary is native.
func runRustViews(t *testing.T, options options, behavior, arch string, externals ...options) ([]byte, error) {
	t.Helper()
	const module = "github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/compiled/rust"
	root, err := filepath.Abs(filepath.Join("testdata", "compiled", "rust"))
	require.NoError(t, err)
	checks, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	// The test import is redirected with the view to the overlay package.
	checks = []byte(strings.ReplaceAll(string(checks), options.ImportPath, module))
	directory := t.TempDir()
	testPath := filepath.Join(directory, "layout_test.go")
	require.NoError(t, os.WriteFile(testPath, checks, 0o600))
	replacements := map[string]string{
		filepath.Join(root, "layout.go"):      options.Output,
		filepath.Join(root, "layout_test.go"): testPath,
	}
	if len(externals) != 0 {
		view, err := os.ReadFile(options.Output)
		require.NoError(t, err)
		source := string(view)
		for _, external := range externals {
			source = strings.ReplaceAll(source, external.ImportPath, module+"/"+external.PackageName)
			replacements[filepath.Join(root, external.PackageName, "view.go")] = external.Output
		}
		path := filepath.Join(directory, "view.go")
		require.NoError(t, os.WriteFile(path, []byte(source), 0o600))
		replacements[filepath.Join(root, "layout.go")] = path
	}
	if behavior != "" {
		behaviorPath := filepath.Join(directory, "behavior_test.go")
		source := fmt.Sprintf("package %s_test\nimport (\"testing\"; \"unsafe\"; layout %q)\n%s", options.PackageName, module, behavior)
		require.NoError(t, os.WriteFile(behaviorPath, []byte(source), 0o600))
		replacements[filepath.Join(root, "behavior_test.go")] = behaviorPath
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": replacements})
	require.NoError(t, err)
	overlayPath := filepath.Join(directory, "overlay.json")
	require.NoError(t, os.WriteFile(overlayPath, overlay, 0o600))
	binary := filepath.Join(directory, "layout.test")
	build := exec.Command("go", "test", "-c", "-vet=off", "-overlay", overlayPath, "-o", binary, module)
	build.Env = append(os.Environ(), "GOARCH="+arch)
	output, err := build.CombinedOutput()
	if err != nil {
		return output, err
	}
	if arch != runtime.GOARCH {
		return nil, nil
	}
	command := exec.Command(binary, "-test.v")
	command.Dir = directory
	return command.CombinedOutput()
}

// buildSDKFixture builds testdata/rust_relptr.rs as the yanet_shm crate,
// with the given flags, and links it into testdata/rust_sdk.rs as the
// yanet_sys crate, so that the SDK's types have their paths.
func buildSDKFixture(t *testing.T, flags ...string) string {
	t.Helper()
	compiler := rustCompiler(t)
	directory := t.TempDir()
	common := []string{"--edition=2024", "-C", "debuginfo=2", "-C", "panic=abort"}
	arguments := append(append(slices.Clone(compiler[1:]), common...), "--crate-type", "lib", "--crate-name", "yanet_shm")
	arguments = append(append(arguments, flags...), "testdata/rust_relptr.rs", "--out-dir", directory)
	output, err := exec.Command(compiler[0], arguments...).CombinedOutput()
	require.NoError(t, err, string(output))
	binary := filepath.Join(directory, "sdk")
	arguments = append(slices.Clone(compiler[1:]), common...)
	arguments = append(append(arguments, flags...), "--crate-name", "yanet_sys",
		"--extern", "yanet_shm="+filepath.Join(directory, "libyanet_shm.rlib"), "testdata/rust_sdk.rs", "-o", binary,
	)
	output, err = exec.Command(compiler[0], arguments...).CombinedOutput()
	require.NoError(t, err, string(output))
	return binary
}

// Test_Rust_RelativePointers verifies that the SDK's relative pointer
// becomes a shm.Ptr of its target, to a pointer, to an array and back to
// its own structure, and that the views build and hold the DWARF layout.
func Test_Rust_RelativePointers(t *testing.T) {
	options := fixtureOptions(t, buildSDKFixture(t))
	options.Language = "rust"
	require.NoError(t, run(options, []string{"yanet_shm::Holder"}))
	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	for _, pattern := range []string{
		`Node\s+shm\.Ptr\[Node\]\n`,
		`Next\s+shm\.Ptr\[Node\]\n`,
		`Nested\s+shm\.Ptr\[shm\.Ptr\[uint32\]\]\n`,
		`Words\s+shm\.Ptr\[\[4\]uint16\]\n`,
	} {
		require.Regexp(t, pattern, string(source))
	}
	runRustViewChecks(t, options, "")
}

// Test_Rust_RelativePointerAliases verifies that typedefs preserve the
// signed offset requirement, independently of the compiler's DWARF encoding.
func Test_Rust_RelativePointerAliases(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
		want  error
	}{
		{"signed alias", nil, nil},
		{"unsigned alias", []string{"--cfg", "unsigned_offset"}, errUnsupportedStorage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := elf.Open(buildSDKFixture(t, tc.flags...))
			require.NoError(t, err)
			defer file.Close()
			data, err := file.DWARF()
			require.NoError(t, err)
			frontend, err := newRustFrontend(file, data, options{})
			require.NoError(t, err)
			types := frontend.types
			for name, offsets := range types.Definitions {
				if !strings.HasPrefix(name, "yanet_shm::rel::RelPtr<") && !strings.HasPrefix(name, ownedPath) {
					continue
				}
				for _, offset := range offsets {
					original, err := types.Read(offset)
					require.NoError(t, err)
					field := original.(*dwarf.StructType).Field[0]
					field.Type = &dwarf.TypedefType{Type: field.Type}
				}
			}
			_, err = frontend.Load([]string{"yanet_shm::Holder"}, nil)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_Rust_SDKContainers verifies that the SDK's containers become the
// shm package's containers of their elements, including the element a
// per-worker slice field names only in its type, which gets a view of its
// own, an element holding a container of itself, and the run descriptors of
// a component's record, placed per worker or not.
func Test_Rust_SDKContainers(t *testing.T) {
	options := fixtureOptions(t, buildSDKFixture(t))
	options.Language = "rust"
	require.NoError(t, run(options, []string{"yanet_shm::Holder", "yanet_sys::Workers"}))
	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	for _, pattern := range []string{
		`Boxed\s+shm\.Box\[Node\]\n`,
		`Child\s+shm\.Box\[Node\]\n`,
		`Items\s+shm\.Slice\[uint64\]\n`,
		`Fixed\s+shm\.Box\[\[4\]uint64\]\n`,
		`NestedOwned\s+shm\.Slice\[shm\.Slice\[uint32\]\]\n`,
		`RowsOwned\s+GroupShmSlice4U32\n`,
		`ScalarGroup\s+GroupShmBoxU64\n`,
		`FixedGroup\s+GroupShmBox4U64\n`,
		`SliceGroup\s+GroupShmSliceU64\n`,
		`Value\s+shm\.Slice\[\[4\]uint32\]\n`,
		`Budgets\s+shm\.PerWorker\[Budget\]\n`,
		`Fixed\s+shm\.PerWorker\[\[8\]uint64\]\n`,
		`Nested\s+Counters\n`,
		`Layout\s+shm\.PerWorker\[uint64\]\n`,
		`Slot\s+GroupPerWorkerU64\n`,
		`Region\s+GroupPerWorkerSliceU64\n`,
		`Rows\s+GroupPerWorkerSlice4U32\n`,
		`Marker\s+GroupPhantomDataU8\n`,
		`Callback\s+GroupPhantomDataShmSliceU64\n`,
		`Value\s+shm\.PerWorkerSlice\[\[4\]uint32\]\n`,
		`Buckets\s+shm\.PerWorkerSlice\[Bucket\]\n`,
		`type Bucket struct`,
		`Runs\s+shm\.PerWorker\[shm\.VSlice\[Record\]\]\n`,
		`type Record struct`,
		`Pools\s+shm\.PerWorker\[PoolStorageRecordBudget\]\n`,
		`Pool\s+PoolStorageU64U32\n`,
		`Entries\s+shm\.VSlice\[Record\]\n`,
		`Tail\s+shm\.VSlice\[Budget\]\n`,
		`Entries\s+shm\.VSlice\[uint64\]\n`,
		`Tail\s+shm\.VSlice\[uint32\]\n`,
	} {
		require.Regexp(t, pattern, string(source))
	}
	require.NotContains(t, string(source), "type ShmBox")
	require.NotContains(t, string(source), "type VMapExtent")
	runRustViewChecks(t, options, "")
}

// Test_Rust_RejectsSDKStorageOfAnotherRepresentation verifies that a
// relative pointer whose offset is not a signed word, or a container whose
// words are not where the shm package keeps them, fails generation before
// anything is written.
func Test_Rust_RejectsSDKStorageOfAnotherRepresentation(t *testing.T) {
	for _, tc := range []struct {
		name, flag, root string
	}{
		{"unsigned relative pointer", "unsigned_offset", "yanet_shm::Holder"},
		{"reordered slice", "reordered_slice", "yanet_shm::Holder"},
		{"stale slice", "stale_slice", "yanet_shm::Holder"},
		{"stale box without slices", "stale_box", "yanet_shm::Node"},
		{"single instead of slice", "single_for_slice", "yanet_shm::Holder"},
		{"unsized single", "unsized_single", "yanet_shm::Holder"},
		{"wrong slice element", "wrong_element", "yanet_shm::Holder"},
		// A slice still takes 16 bytes with the wrong alignment.
		{"overaligned box", "aligned_box", "yanet_shm::Group<yanet_shm::rel::owned::ShmBox<[u64]>>"},
		{"extra box field", "extra_box_field", "yanet_shm::Holder"},
		{"stale slot", "stale_slot", "yanet_sys::Workers"},
		{"stale region", "stale_region", "yanet_sys::Workers"},
		{"stale chunks", "stale_chunks", "yanet_sys::Workers"},
		{"stale record chunks", "stale_record_chunks", "yanet_sys::Workers"},
		{"stale record slice", "stale_record_slice", "yanet_sys::Workers"},
		{"reordered run descriptor", "reordered_vslice", "yanet_sys::Workers"},
		{"untyped back link", "untyped_back", "yanet_sys::Workers"},
		{"untyped extent table", "untyped_extents", "yanet_sys::Workers"},
		{"relative address", "relative_view", "yanet_sys::Workers"},
		// The slot stays 16 bytes even with the wrong alignment.
		{"overaligned worker field", "aligned_worker", "yanet_sys::Counters"},
		{"extra worker field", "extra_worker_field", "yanet_sys::Counters"},
		{"slice in place of a slot", "slice_as_slot", "yanet_sys::Counters"},
		{"same-size unrelated descriptor", "other_container", "yanet_sys::Workers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := buildSDKFixture(t, "--cfg", tc.flag)
			options := fixtureOptions(t, binary)
			options.Language = "rust"
			require.ErrorIs(t, run(options, []string{tc.root}), errUnsupportedStorage)
			require.NoFileExists(t, options.Output)
			require.NoFileExists(t, options.TestOutput)
			if tc.flag == "stale_box" || tc.flag == "stale_slice" {
				options = rustExternOptions(t, binary, map[string]string{oldBoxPath: "Box", oldSlicePath: "Slice"})
				require.ErrorIs(t, run(options, []string{tc.root}), errUnsupportedStorage)
				require.NoFileExists(t, options.Output)
				require.NoFileExists(t, options.TestOutput)
			}
		})
	}
}

// Test_Rust_RejectsChunkTable verifies that the per-worker chunk table of
// earlier SDKs fails generation as obsolete, placed by a worker field or
// directly, even when an external view covers the field.
func Test_Rust_RejectsChunkTable(t *testing.T) {
	for _, tc := range []struct {
		name, flag string
		externs    map[string]string
	}{
		{"worker field", "stale_table", nil},
		{"external worker field", "stale_table", map[string]string{workerPath + "PerWorker": "PerWorker"}},
		{"direct table", "direct_table", nil},
		{"external direct table", "direct_table", map[string]string{chunkTablePath: "Table"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := rustExternOptions(t, buildSDKFixture(t, "--cfg", tc.flag), tc.externs)
			err := run(options, []string{"yanet_sys::Workers"})
			require.ErrorIs(t, err, errUnsupportedStorage)
			require.ErrorContains(t, err, "obsolete "+chunkTablePath+"<")
			require.ErrorContains(t, err, "rebuild the SDK layout target")
			require.NoFileExists(t, options.Output)
			require.NoFileExists(t, options.TestOutput)
		})
	}
}

// slabMirror is the Go package of the fixture's slab component: the generic
// mirror of its record, one type argument for the element of its run.
const slabMirror = `package mirrors

import "github.com/yanet-platform/yanet2/controlplane/native/shm"

type Header struct{ Len, Free uint32 }

type Storage[E any] struct {
	Header Header
	Slots  shm.VSlice[E]
}
`

// compileMirrored compiles the test of the views of package holder against
// a source of package mirrors, returning the test binary.
func compileMirrored(t *testing.T, options options, mirror string) (string, []byte, error) {
	t.Helper()
	const module = "github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/compiled/"
	root, err := filepath.Abs(filepath.Join("testdata", "compiled"))
	require.NoError(t, err)
	directory := t.TempDir()
	mirrorPath := filepath.Join(directory, "mirrors.go")
	require.NoError(t, os.WriteFile(mirrorPath, []byte(mirror), 0o600))
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {
		filepath.Join(root, "mirrors", "mirrors.go"):    mirrorPath,
		filepath.Join(root, "holder", "holder.go"):      options.Output,
		filepath.Join(root, "holder", "holder_test.go"): options.TestOutput,
	}})
	require.NoError(t, err)
	overlayPath := filepath.Join(directory, "overlay.json")
	require.NoError(t, os.WriteFile(overlayPath, overlay, 0o600))
	binary := filepath.Join(directory, "holder.test")
	output, err := exec.Command("go", "test", "-c", "-vet=off", "-overlay", overlayPath, "-o", binary, module+"holder").CombinedOutput()
	return binary, output, err
}

// driftCase changes a mirror's source and names part of the error the
// generated views then fail to build with.
type driftCase struct{ name, from, to, want string }

// requireMirror checks that the views of package holder build and pass
// their layout test against a mirror, and that each drift of the mirror
// fails a check of the generated views at compile time.
func requireMirror(t *testing.T, options options, mirror string, drifts []driftCase) {
	t.Helper()
	binary, output, err := compileMirrored(t, options, mirror)
	require.NoError(t, err, string(output))
	output, err = exec.Command(binary, "-test.v").CombinedOutput()
	require.NoError(t, err, string(output))
	require.Contains(t, string(output), "--- PASS: Test_Layout_MatchesDWARF")
	for _, tc := range drifts {
		t.Run(tc.name, func(t *testing.T) {
			drifted := strings.Replace(mirror, tc.from, tc.to, 1)
			require.NotEqual(t, mirror, drifted)
			_, output, err := compileMirrored(t, options, drifted)
			require.Error(t, err, string(output))
			require.Contains(t, string(output), filepath.Base(options.Output)+":")
			require.Contains(t, string(output), tc.want)
		})
	}
}

// Test_Rust_GenericViews verifies that every instance of a component's
// record named by its path takes the generic view its package declares,
// with the element of its run as the type argument and a view of its
// own, placed per worker and in place. The views build and pass their
// layout test against a matching mirror, and a mirror that drifts from the
// record fails a check of the generated views at compile time. An instance
// named by its full type keeps a non-generic view with a size pin.
func Test_Rust_GenericViews(t *testing.T) {
	binary := buildSDKFixture(t)
	options := rustExternOptions(t, binary, map[string]string{"yanet_sys::slab::SlabStorage": "Storage"})
	require.NoError(t, run(options, []string{"yanet_sys::Components"}))
	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	for _, pattern := range []string{
		`Flows\s+shm\.PerWorker\[mirrors\.Storage\[SlotA\]\]\n`,
		`Peers\s+mirrors\.Storage\[SlotB\]\n`,
		`type SlotA struct`,
		`type SlotB struct`,
		`type A struct`,
		`type B struct`,
		`_ \[unsafe\.Sizeof\(mirrors\.Storage\[SlotA\]\{\}\) - 48\]struct\{\}`,
		`_ \[8 - unsafe\.Offsetof\(mirrors\.Storage\[SlotB\]\{\}\.Slots\)\]struct\{\}`,
		`_ \[unsafe\.Sizeof\(mirrors\.Storage\[SlotA\]\{\}\.Header\) - 8\]struct\{\}`,
		`var _ = func\(view \*mirrors\.Storage\[SlotB\]\) \*shm\.VSlice\[SlotB\] \{\n\s+return &view\.Slots\n\}`,
	} {
		require.Regexp(t, pattern, string(source))
	}
	for _, absent := range []string{"type Header", "type SlabStorage", "type Storage"} {
		require.NotContains(t, string(source), absent)
	}
	checks, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	require.NotContains(t, string(checks), "mirrors.")
	requireMirror(t, options, slabMirror, []driftCase{
		{"moved member", "Header Header\n\tSlots  shm.VSlice[E]", "Slots  shm.VSlice[E]\n\tHeader Header", "unsafe.Offsetof"},
		{"dropped member", "Header Header\n", "", "Header undefined"},
		{"member of another size", "Len, Free uint32", "Len uint32", "unsafe.Sizeof(mirrors.Storage[SlotA]{}.Header)"},
		{"trailing member", "Slots  shm.VSlice[E]\n", "Slots  shm.VSlice[E]\n\tExtra  uint64\n", "unsafe.Sizeof(mirrors.Storage[SlotA]{})"},
		{"wrong element", "Slots  shm.VSlice[E]", "Slots  shm.VSlice[uint64]", "cannot use &view.Slots"},
		{"wrong descriptor", "Slots  shm.VSlice[E]", "Slots  shm.Slice[E]\n\t_      [3]uint64", "cannot use &view.Slots"},
	})

	t.Run("full type name", func(t *testing.T) {
		options := rustExternOptions(t, binary, map[string]string{
			"yanet_sys::slab::SlabStorage":               "Storage",
			"yanet_sys::slab::SlabStorage<yanet_sys::B>": "PeerStorage",
		})
		require.NoError(t, run(options, []string{"yanet_sys::Components"}))
		source, err := os.ReadFile(options.Output)
		require.NoError(t, err)
		require.Regexp(t, `Flows\s+shm\.PerWorker\[mirrors\.Storage\[SlotA\]\]\n`, string(source))
		require.Regexp(t, `Peers\s+mirrors\.PeerStorage\n`, string(source))
		require.Regexp(t, `_ \[unsafe\.Sizeof\(mirrors\.PeerStorage\{\}\) - 48\]struct\{\}`, string(source))
		require.NotContains(t, string(source), "mirrors.PeerStorage{}.")
		require.NotContains(t, string(source), "SlotB")
	})
}

// poolMirror is the Go package of the fixture's pool record: the generic
// mirror of its two runs, one type argument for each element.
const poolMirror = `package mirrors

import "github.com/yanet-platform/yanet2/controlplane/native/shm"

type Pool[E, F any] struct {
	Used    uint64
	Entries shm.VSlice[E]
	Tail    shm.VSlice[F]
	Limit   uint32
}
`

// Test_Rust_GenericViewOfDescriptors verifies that a record with two run
// descriptors takes one type argument for each, in member order, and that
// the views check both descriptors of each instance.
func Test_Rust_GenericViewOfDescriptors(t *testing.T) {
	options := rustExternOptions(t, buildSDKFixture(t), map[string]string{"yanet_sys::PoolStorage": "Pool"})
	require.NoError(t, run(options, []string{"yanet_sys::Workers"}))
	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	for _, pattern := range []string{
		`Pools\s+shm\.PerWorker\[mirrors\.Pool\[Record, Budget\]\]\n`,
		`Pool\s+mirrors\.Pool\[uint64, uint32\]\n`,
		`var _ = func\(view \*mirrors\.Pool\[Record, Budget\]\) \(\*shm\.VSlice\[Record\], \*shm\.VSlice\[Budget\]\) \{\n` +
			`\s+return &view\.Entries, &view\.Tail\n\}`,
		`_ \[unsafe\.Sizeof\(mirrors\.Pool\[uint64, uint32\]\{\}\.Tail\) - 40\]struct\{\}`,
	} {
		require.Regexp(t, pattern, string(source))
	}
	require.NotContains(t, string(source), "type PoolStorage")
	requireMirror(t, options, poolMirror, []driftCase{
		{"swapped type parameters", "Entries shm.VSlice[E]\n\tTail    shm.VSlice[F]", "Entries shm.VSlice[F]\n\tTail    shm.VSlice[E]", "cannot use &view.Entries"},
		{"owned slice as a run", "Tail    shm.VSlice[F]", "Tail    shm.Slice[F]\n\t_       [3]uint64", "cannot use &view.Tail"},
	})
}

// Test_Rust_GenericViewOfOwnRun verifies that a record of no generic
// arguments named by its path takes a generic view over the run among its
// own members, its element the type argument, and that the views check the
// run's element.
func Test_Rust_GenericViewOfOwnRun(t *testing.T) {
	options := rustExternOptions(t, buildSDKFixture(t, "--cfg", "own_run"), map[string]string{
		"yanet_sys::slab::SlabStorage": "Storage",
		"yanet_sys::WheelStorage":      "Wheel",
	})
	require.NoError(t, run(options, []string{"yanet_sys::Components"}))
	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	require.Regexp(t, `Wheel\s+mirrors\.Wheel\[Budget\]\n`, string(source))
	require.Regexp(t, `type Budget struct`, string(source))
	wheel := slabMirror + `
type Wheel[E any] struct {
	Head  uint64
	Nodes shm.VSlice[E]
}
`
	requireMirror(t, options, wheel, []driftCase{
		{"wrong element", "Nodes shm.VSlice[E]", "Nodes shm.VSlice[uint32]", "cannot use &view.Nodes"},
	})
}

// Test_Rust_RejectsDeepDescriptor verifies that a descriptor below a
// generic external view's direct members, which no type argument of the
// view reaches, fails generation naming the member, whether a record, an
// array, an enum's variant or a relative pointer's target holds it. An
// enum member whose variants hold no descriptor still generates, and so
// does a non-generic record that holds one, whose view is its own.
func Test_Rust_RejectsDeepDescriptor(t *testing.T) {
	for _, cfg := range []string{"deep_descriptor", "deep_array", "deep_variant", "deep_pointer"} {
		t.Run(cfg, func(t *testing.T) {
			options := rustExternOptions(t, buildSDKFixture(t, "--cfg", cfg), map[string]string{"yanet_sys::slab::SlabStorage": "Storage"})
			err := run(options, []string{"yanet_sys::Components"})
			require.ErrorIs(t, err, errUnsupportedStorage)
			require.ErrorContains(t, err, "inside its member nested")
			require.NoFileExists(t, options.Output)
			require.NoFileExists(t, options.TestOutput)
		})
	}
	t.Run("non-generic record", func(t *testing.T) {
		options := rustExternOptions(t, buildSDKFixture(t, "--cfg", "nested_mirror"), map[string]string{
			"yanet_sys::slab::SlabStorage": "Storage",
			"yanet_sys::Classifier":        "Classifier",
		})
		require.NoError(t, run(options, []string{"yanet_sys::Components"}))
		source, err := os.ReadFile(options.Output)
		require.NoError(t, err)
		require.Regexp(t, `Classifier\s+mirrors\.Classifier\n`, string(source))
		require.Regexp(t, `_ \[unsafe\.Sizeof\(mirrors\.Classifier\{\}\) - 40\]struct\{\}`, string(source))
	})
	t.Run("plain variant", func(t *testing.T) {
		options := rustExternOptions(t, buildSDKFixture(t, "--cfg", "plain_variant"), map[string]string{"yanet_sys::slab::SlabStorage": "Storage"})
		require.NoError(t, run(options, []string{"yanet_sys::Components"}))
		source, err := os.ReadFile(options.Output)
		require.NoError(t, err)
		require.Contains(t, string(source), "unsafe.Offsetof(mirrors.Storage[SlotA]{}.Mode)")
	})
}

// Test_GenericInstances_Compare verifies that instances of a generic view
// built apart compare as the same storage, and that one argument or one
// member apart makes them differ. Two records spelled as one instance must
// agree on its layout, or the views fail to generate.
func Test_GenericInstances_Compare(t *testing.T) {
	instance := func(change func(*externalType)) *externalType {
		view := &externalType{
			Size:      48,
			Alignment: 8,
			Identity:  "slab::Storage<u64>",
			Name:      "Storage",
			Package:   "example.com/slab",
			Base:      "slab::Storage",
			Arguments: []storageType{&integerType{Size: 8, Alignment: 8}},
			Members: []externalMember{
				{Name: "header", Size: 8},
				{Name: "slots", Offset: 8, Size: 40, Container: "VSlice"},
			},
		}
		if change != nil {
			change(view)
		}
		return view
	}
	for _, tc := range []struct {
		name   string
		change func(*externalType)
		same   bool
	}{
		{"equal", nil, true},
		{"argument of another signedness", func(view *externalType) {
			view.Arguments = []storageType{&integerType{Size: 8, Alignment: 8, Signed: true}}
		}, false},
		{"member at another offset", func(view *externalType) { view.Members[1].Offset = 16 }, false},
		{"member of another container", func(view *externalType) { view.Members[1].Container = "Slice" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.same, sameStorage(instance(nil), instance(tc.change), map[storagePair]bool{}))
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*externalType)
	}{
		{"size", func(view *externalType) { view.Size = 56 }},
		{"members", func(view *externalType) { view.Members[0].Size = 4 }},
	} {
		t.Run("disagreeing "+tc.name, func(t *testing.T) {
			views, err := newGoEmitter(&typeGraph{}, "layout", "")
			require.NoError(t, err)
			_, err = views.expression(instance(nil))
			require.NoError(t, err)
			other := instance(tc.change)
			other.Identity = "other::Storage<u64>"
			_, err = views.expression(other)
			require.ErrorIs(t, err, errDefinitionsDisagree)
		})
	}
}

// Test_Rust_ExternalBox verifies that an external view stops traversal
// at the box, but does not hide a different descriptor of the same size.
func Test_Rust_ExternalBox(t *testing.T) {
	const slice = "yanet_shm::rel::owned::ShmBox<[yanet_shm::Payload]>"
	const root = "yanet_shm::Group<" + slice + ">"
	for _, tc := range []struct {
		name string
		flag string
		want error
	}{
		{"matching", "", nil},
		{"swapped words", "reordered_slice", errUnsupportedStorage},
		{"missing slice length", "unsized_single", errUnsupportedStorage},
		{"unsigned offset", "unsigned_offset", errUnsupportedStorage},
		{"wrong element", "wrong_element", errUnsupportedStorage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := []string{"--cfg", "external_payload"}
			if tc.flag != "" {
				flags = append(flags, "--cfg", tc.flag)
			}
			options := rustExternOptions(t, buildSDKFixture(t, flags...), map[string]string{slice: "Slice"})
			err := run(options, []string{root})
			require.ErrorIs(t, err, tc.want)
			if tc.want == nil {
				source, err := os.ReadFile(options.Output)
				require.NoError(t, err)
				require.Regexp(t, `Value\s+mirrors\.Slice\n`, string(source))
				return
			}
			require.NoFileExists(t, options.Output)
			require.NoFileExists(t, options.TestOutput)
		})
	}
}

// Test_Rust_OutOfTreeExample verifies that the out-of-tree example's views
// match the sizes and offsets its own binary computes on the host.
//
// The example is a module workspace outside this repository that uses the
// real yanet-shm; its test also builds a graph in place.
func Test_Rust_OutOfTreeExample(t *testing.T) {
	const module = "github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/out-of-tree/view"
	_, err := exec.LookPath("cargo")
	require.NoError(t, err, "the out-of-tree example builds with cargo")
	example, err := filepath.Abs(filepath.Join("testdata", "out-of-tree"))
	require.NoError(t, err)
	directory := t.TempDir()
	output, err := exec.Command("cargo", "build", "--locked", "--release", "--manifest-path",
		filepath.Join(example, "Cargo.toml"), "--target-dir", directory,
	).CombinedOutput()
	require.NoError(t, err, string(output))
	binary := filepath.Join(directory, "release", "layout-example")

	options := options{
		Language: "rust", Binary: binary, PackageName: "view", ImportPath: module,
		Output: filepath.Join(directory, "layout.go"), TestOutput: filepath.Join(directory, "layout_test.go"),
	}
	require.NoError(t, run(options, []string{
		"layout_example::Config=Config", "layout_example::Route=Route",
		"layout_example::Action=Action", "layout_example::Limits=Limits",
	}))
	facts, err := exec.Command(binary, "--facts").Output()
	require.NoError(t, err)
	factsPath := filepath.Join(directory, "facts.json")
	require.NoError(t, os.WriteFile(factsPath, facts, 0o600))

	// The overlay takes the names check.sh writes, so that views it left
	// for this architecture give way to these.
	view := filepath.Join(example, "view")
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {
		filepath.Join(view, "layout_"+runtime.GOARCH+".go"):      options.Output,
		filepath.Join(view, "layout_"+runtime.GOARCH+"_test.go"): options.TestOutput,
	}})
	require.NoError(t, err)
	overlayPath := filepath.Join(directory, "overlay.json")
	require.NoError(t, os.WriteFile(overlayPath, overlay, 0o600))
	command := exec.Command("go", "test", "-count=1", "-vet=off", "-v", "-overlay", overlayPath, module)
	command.Env = append(os.Environ(), "CGO_ENABLED=0", "RUST_LAYOUT_FACTS="+factsPath)
	output, err = command.CombinedOutput()
	require.NoError(t, err, string(output))
	// The facts test skips without its facts; it must have run.
	require.Contains(t, string(output), "--- PASS: Test_Config_RustCompilerFacts")
}

// rustExternOptions returns options that generate the views of the
// fixture's mirrors into package holder, with the given types viewed by
// package mirrors.
func rustExternOptions(t *testing.T, binary string, externs map[string]string) options {
	t.Helper()
	const module = "github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/compiled/"
	options := fixtureOptions(t, binary)
	options.Language = "rust"
	options.PackageName = "holder"
	options.ImportPath = module + "holder"
	options.Externs = map[string]externView{}
	for name, goName := range externs {
		options.Externs[name] = externView{Package: module + "mirrors", Name: goName}
	}
	return options
}

// Test_Rust_ExternalViews verifies that a Rust type named as external takes
// the view another package declares, by its full name before its path,
// and that the views build only against a view of the type's size.
func Test_Rust_ExternalViews(t *testing.T) {
	options := rustExternOptions(t, buildRustFixture(t), map[string]string{
		"rust_fixture::mirror::Table<4>": "Narrow",
		"rust_fixture::mirror::Table":    "Table",
	})
	require.NoError(t, run(options, []string{"rust_fixture::Mirrors"}))
	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	require.Regexp(t, `Narrow\s+mirrors\.Narrow\n`, string(source))
	require.Regexp(t, `Wide\s+mirrors\.Table\n`, string(source))
	require.NotContains(t, string(source), "type Table")

	cases := []struct {
		name   string
		mirror string
		builds bool
	}{
		{"views of the types' size", "type Narrow struct{ Words [2]uint64 }\ntype Table struct{ Words [2]uint64 }\n", true},
		{"view of another size", "type Narrow struct{ Words [2]uint64 }\ntype Table struct{ Words [3]uint64 }\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, output, err := compileMirrored(t, options, "package mirrors\n"+tc.mirror)
			if tc.builds {
				require.NoError(t, err, string(output))
			} else {
				require.Error(t, err, string(output))
			}
		})
	}
}

// Test_Rust_FailsOnBadExternals verifies that generation fails before
// anything is written when an external Rust type is a root, is reached by
// no view or has no Go name.
func Test_Rust_FailsOnBadExternals(t *testing.T) {
	cases := []struct {
		name    string
		externs map[string]string
		root    string
		want    error
	}{
		{"root", map[string]string{"rust_fixture::mirror::Table<4>": "Table"}, "rust_fixture::mirror::Table<4>", errExternalRoot},
		{"unreached", map[string]string{"rust_fixture::mirror::Table": "Table", "rust_fixture::Pair": "Pair"}, "rust_fixture::Mirrors", errExternalUnreached},
		{"no go name", map[string]string{"rust_fixture::mirror::Table": ""}, "rust_fixture::Mirrors", errExternalPackage},
	}
	binary := buildRustFixture(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := rustExternOptions(t, binary, tc.externs)

			err := run(options, []string{tc.root})
			require.ErrorIs(t, err, tc.want)
			require.NoFileExists(t, options.Output)
			require.NoFileExists(t, options.TestOutput)
		})
	}
}

// Test_RustFrontend_NameTypes verifies that a Rust type takes the last
// segment of its path and the names of its arguments, more of its path
// only where another type would take its name, a hash only once its whole
// path is taken, and that a root's command-line name is kept.
func Test_RustFrontend_NameTypes(t *testing.T) {
	cases := []struct {
		name       string
		identities []string
		fixed      map[string]string
		want       map[string]string
	}{
		{"last segment and arguments", []string{"a::Route", "s::ShmSlice<a::Route>", "s::Counter<[t::Traffic; 2]>", "l::Lpm<4>"}, nil, map[string]string{
			"a::Route":                    "Route",
			"s::ShmSlice<a::Route>":       "ShmSliceRoute",
			"s::Counter<[t::Traffic; 2]>": "Counter2Traffic",
			"l::Lpm<4>":                   "Lpm4",
		}},
		{"collision takes more of the path", []string{"a::x::Same", "b::x::Same", "s::Box<a::x::Same>"}, nil, map[string]string{
			"a::x::Same":         "AXSame",
			"b::x::Same":         "BXSame",
			"s::Box<a::x::Same>": "BoxAXSame",
		}},
		{"whole path taken", []string{"x::ab", "x::Ab"}, nil, map[string]string{
			"x::ab": "XAb" + hashSuffix("x::ab"),
			"x::Ab": "XAb" + hashSuffix("x::Ab"),
		}},
		{"aliased declaration with an owned slice", []string{"Group<yanet_shm::rel::owned::ShmBox<[u64]>>", "Outer<Group<yanet_shm::rel::owned::ShmBox<[u64]>>>"},
			map[string]string{"Group<yanet_shm::rel::owned::ShmBox<[u64]>>": "Entries"}, map[string]string{
				"Group<yanet_shm::rel::owned::ShmBox<[u64]>>":        "Entries",
				"Outer<Group<yanet_shm::rel::owned::ShmBox<[u64]>>>": "OuterEntries",
			}},
		{"unrelated paths ending in the SDK path", []string{
			"Group<other::yanet_shm::rel::owned::ShmBox<[u64]>>", "Group<other::yanet_shm::rel::ShmSlice<u64>>",
			"Marker<my_yanet_shm::rel::owned::ShmBox<[u64]>>",
		}, nil, map[string]string{
			"Group<other::yanet_shm::rel::owned::ShmBox<[u64]>>": "GroupShmBoxU64",
			"Group<other::yanet_shm::rel::ShmSlice<u64>>":        "GroupShmSliceU64",
			"Marker<my_yanet_shm::rel::owned::ShmBox<[u64]>>":    "MarkerShmBoxU64",
		}},
		{"owned slice inside an unsized marker", []string{"Group<core::marker::PhantomData<[yanet_shm::rel::owned::ShmBox<[u64]>]>>"}, nil, map[string]string{
			"Group<core::marker::PhantomData<[yanet_shm::rel::owned::ShmBox<[u64]>]>>": "GroupPhantomDataShmSliceU64",
		}},
		{"fixed array box collision", []string{"Group<yanet_shm::rel::owned::ShmBox<[u32; 12]>>", "Group<yanet_shm::rel::owned::ShmBox<[[u32; 2]; 1]>>"}, nil, map[string]string{
			"Group<yanet_shm::rel::owned::ShmBox<[u32; 12]>>":     "GroupShmBox12U32" + hashSuffix("Group<yanet_shm::rel::ShmBox<[u32; 12]>>"),
			"Group<yanet_shm::rel::owned::ShmBox<[[u32; 2]; 1]>>": "GroupShmBox12U32" + hashSuffix("Group<yanet_shm::rel::ShmBox<[[u32; 2]; 1]>>"),
		}},
		{"owned slice collision", []string{"Group<yanet_shm::rel::owned::ShmBox<[[u32; 12]]>>", "Group<yanet_shm::rel::owned::ShmBox<[[[u32; 2]; 1]]>>"}, nil, map[string]string{
			"Group<yanet_shm::rel::owned::ShmBox<[[u32; 12]]>>":     "GroupShmSlice12U32" + hashSuffix("Group<yanet_shm::rel::ShmSlice<[u32; 12]>>"),
			"Group<yanet_shm::rel::owned::ShmBox<[[[u32; 2]; 1]]>>": "GroupShmSlice12U32" + hashSuffix("Group<yanet_shm::rel::ShmSlice<[[u32; 2]; 1]>>"),
		}},
		{"root name kept", []string{"a::Root", "b::Same"}, map[string]string{"a::Root": "Same"}, map[string]string{
			"a::Root": "Same",
			"b::Same": "BSame",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frontend := &rustFrontend{symbols: map[string][]*typeSymbol{}, payloads: map[string]bool{}}
			for _, identity := range tc.identities {
				frontend.track(&typeSymbol{Identity: identity})
			}
			require.NoError(t, frontend.nameTypes(tc.fixed))
			got := map[string]string{}
			for identity, labels := range frontend.symbols {
				got[identity] = labels[0].Name
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// hashSuffix returns the hash nameTypes appends to a name whose whole path
// another type takes.
func hashSuffix(identity string) string {
	digest := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%x", digest[:4])
}
