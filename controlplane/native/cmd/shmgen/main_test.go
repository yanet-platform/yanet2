package main

import (
	"debug/dwarf"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// buildFixture compiles the C sources under testdata into one binary with
// the debug information the build gives the views' translation unit, and
// returns its path.
func buildFixture(t *testing.T, sources ...string) string {
	t.Helper()
	return buildFixtureWithFlags(t, nil, sources...)
}

// buildFixtureWithFlags compiles the C sources under testdata with extra
// compiler flags into one binary and returns its path.
func buildFixtureWithFlags(t *testing.T, flags []string, sources ...string) string {
	t.Helper()
	compiler := strings.Fields(os.Getenv("CC"))
	if len(compiler) == 0 {
		compiler = []string{"cc"}
	}
	binary := filepath.Join(t.TempDir(), "fixture")
	arguments := append(slices.Clone(compiler[1:]), flags...)
	arguments = append(arguments, "-g", "-fno-eliminate-unused-debug-types", "-o", binary)
	for _, source := range sources {
		arguments = append(arguments, filepath.Join("testdata", source))
	}
	output, err := exec.Command(compiler[0], arguments...).CombinedOutput()
	require.NoError(t, err, string(output))
	return binary
}

// fixtureOptions returns the options that generate the views of a fixture
// binary into a fresh directory.
func fixtureOptions(t *testing.T, binary string) options {
	t.Helper()
	directory := t.TempDir()
	return options{
		Binary:      binary,
		PackageName: "layout",
		ImportPath:  "example.com/layout",
		Output:      filepath.Join(directory, "layout.go"),
		TestOutput:  filepath.Join(directory, "layout_test.go"),
		Locals:      map[string]bool{},
		Relatives:   map[string]bool{},
	}
}

// Test_Shmgen_FailsOnDisagreeingUnits verifies that a structure two
// compilation units lay out differently fails generation, naming it.
func Test_Shmgen_FailsOnDisagreeingUnits(t *testing.T) {
	for _, order := range [][]string{
		{"disagree_first.c", "disagree_second.c"},
		{"disagree_second.c", "disagree_first.c"},
	} {
		binary := buildFixtureWithFlags(t, []string{"-fsigned-char"}, order...)
		for _, root := range []string{"fixture_shared", "fixture_aliased", "fixture_character"} {
			t.Run(order[0]+"/"+root, func(t *testing.T) {
				options := fixtureOptions(t, binary)
				err := run(options, []string{root})
				require.ErrorContains(t, err, "struct "+root+": definitions disagree")
				require.NoFileExists(t, options.Output)
			})
		}
	}
}

// Test_Shmgen_PreservesBitFieldStorage verifies that both DWARF offset
// encodings expose all bytes occupied by the named bit-fields.
func Test_Shmgen_PreservesBitFieldStorage(t *testing.T) {
	for _, flag := range []string{"-gdwarf-4", "-gdwarf-5"} {
		t.Run(flag, func(t *testing.T) {
			options := fixtureOptions(t, buildFixtureWithFlags(t, []string{flag}, "view.c"))
			require.NoError(t, run(options, []string{"fixture_bits", "fixture_high_bits"}))

			source, err := os.ReadFile(options.Output)
			require.NoError(t, err)
			require.Regexp(t, `Bits1\s+\[2\]byte // bit-fields first, second, last`, string(source))
			require.Regexp(t, `Bits3\s+\[1\]byte // bit-fields high`, string(source))
		})
	}
}

// Test_Shmgen_KeepsUnchangedOutput verifies that generating the same
// views again leaves the files, their modification times included, as
// they were.
func Test_Shmgen_KeepsUnchangedOutput(t *testing.T) {
	binary := buildFixture(t, "view.c")
	options := fixtureOptions(t, binary)
	require.NoError(t, run(options, []string{"fixture_view"}))
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, path := range []string{options.Output, options.TestOutput} {
		require.NoError(t, os.Chtimes(path, past, past))
	}

	require.NoError(t, run(options, []string{"fixture_view"}))

	for _, path := range []string{options.Output, options.TestOutput} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, past, info.ModTime(), path)
	}
}

// Test_Shmgen_RestoresViewsOnTestWriteFailure verifies that a failure to
// publish the test preserves the previous view, including its absence.
func Test_Shmgen_RestoresViewsOnTestWriteFailure(t *testing.T) {
	binary := buildFixture(t, "view.c")
	for _, tc := range []struct {
		name     string
		existing bool
	}{
		{"first generation", false},
		{"existing view", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := fixtureOptions(t, binary)
			if tc.existing {
				require.NoError(t, os.WriteFile(options.Output, []byte("previous view"), 0o644))
			}
			require.NoError(t, os.Mkdir(options.TestOutput, 0o755))

			require.Error(t, run(options, []string{"fixture_view"}))

			if tc.existing {
				content, err := os.ReadFile(options.Output)
				require.NoError(t, err)
				require.Equal(t, "previous view", string(content))
			} else {
				require.NoFileExists(t, options.Output)
			}
			temporary, err := filepath.Glob(filepath.Join(filepath.Dir(options.Output), ".*"))
			require.NoError(t, err)
			require.Empty(t, temporary)
		})
	}
}

// Test_Shmgen_EmitsUnsignedConstants verifies that the enumerators of an
// enumeration named as constants become unsigned constants as wide as
// their enumeration, a 64-bit value with its top bit set included.
func Test_Shmgen_EmitsUnsignedConstants(t *testing.T) {
	binary := buildFixture(t, "constants.c")
	options := fixtureOptions(t, binary)
	options.Constants = []string{"fixture_u64", "fixture_u32"}

	require.NoError(t, run(options, nil))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	cases := []struct {
		name string
		want string
	}{
		{"64-bit magic", `\bMagic\s+uint64 = 0xdead10cc0000000f\b`},
		{"32-bit version", `\bABIVersion\s+uint32 = 0x34\b`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Regexp(t, tc.want, string(source))
		})
	}
}

// Test_Shmgen_EmitsUnsignedEnumViews verifies that a view of a 64-bit
// unsigned enumeration stays unsigned when a value has its top bit set.
func Test_Shmgen_EmitsUnsignedEnumViews(t *testing.T) {
	binary := buildFixture(t, "constants.c")
	options := fixtureOptions(t, binary)

	require.NoError(t, run(options, []string{"fixture_flagged"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	cases := []struct {
		name string
		want string
	}{
		{"enumeration type", `\btype FixtureFlags uint64\n`},
		{"enumerator value", `\bFixtureFlagTop\s+FixtureFlags = 9223372036854775808\n`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Regexp(t, tc.want, string(source))
		})
	}
}

// Test_Shmgen_TypesPointersByRole verifies that abs_ and local pointers
// become opaque words, a relative pointer to pointers keeps its targets
// absolute, and a flexible array member becomes an accessor.
func Test_Shmgen_TypesPointersByRole(t *testing.T) {
	binary := buildFixture(t, "pointers.c")
	options := fixtureOptions(t, binary)
	options.Locals["fixture_pointers.resolved"] = true
	options.Relatives["fixture_pointers.abs_relative_targets"] = true

	require.NoError(t, run(options, []string{"fixture_pointers"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	cases := []struct {
		name string
		want string
	}{
		{"abs_ pointer", `\bAbsTarget\s+shm\.Local\n`},
		{"local pointer", `\bResolved\s+shm\.Local\n`},
		{"relative pointer to pointers", `\bAbsRelativeTargets\s+shm\.Ptr\[shm\.Local\]\n`},
		{"flexible array accessor", `func \(m \*FixturePointers\) Items\(count int\) \[\]FixtureTarget \{`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Regexp(t, tc.want, string(source))
		})
	}
}

// Test_Shmgen_ChecksFlexibleArrayAddress verifies that the generated test
// compares the address a flexible array accessor returns with the offset
// the DWARF gives the member.
func Test_Shmgen_ChecksFlexibleArrayAddress(t *testing.T) {
	binary := buildFixture(t, "pointers.c")
	options := fixtureOptions(t, binary)
	options.Locals["fixture_pointers.resolved"] = true
	options.Relatives["fixture_pointers.abs_relative_targets"] = true

	require.NoError(t, run(options, []string{"fixture_pointers"}))

	test, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	require.Regexp(t, `(?s)\{"FixturePointers\.Items address", func\(\) uintptr \{.*&view\.Items\(1\)\[0\].*\}\(\), 32\}`, string(test))
}

// Test_Shmgen_FailsOnUnmatchedKeys verifies that a local or relative key
// no field of the views takes fails generation, naming the key.
func Test_Shmgen_FailsOnUnmatchedKeys(t *testing.T) {
	cases := []struct {
		name      string
		locals    []string
		relatives []string
		want      string
	}{
		{"unknown local field", []string{"fixture_pointers.missing"}, nil, "-local fixture_pointers.missing"},
		{"unknown relative structure", nil, []string{"fixture_other.abs_targets"}, "-relative fixture_other.abs_targets"},
	}
	binary := buildFixture(t, "pointers.c")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := fixtureOptions(t, binary)
			for _, key := range tc.locals {
				options.Locals[key] = true
			}
			for _, key := range tc.relatives {
				options.Relatives[key] = true
			}

			err := run(options, []string{"fixture_pointers"})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// Test_Shmgen_TypesRelativeKeyWithoutPrefix verifies that a relative key
// makes a pointer to pointers without the abs_ prefix a relative pointer
// to opaque words.
func Test_Shmgen_TypesRelativeKeyWithoutPrefix(t *testing.T) {
	binary := buildFixture(t, "pointers.c")
	options := fixtureOptions(t, binary)
	options.Relatives["fixture_table.targets"] = true

	require.NoError(t, run(options, []string{"fixture_table"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	require.Regexp(t, `\bTargets\s+shm\.Ptr\[shm\.Local\]\n`, string(source))
}

// Test_Shmgen_SkipsLocalFlexibleArrays verifies that a local key naming a
// flexible array of pointers takes it and leaves it without an accessor.
func Test_Shmgen_SkipsLocalFlexibleArrays(t *testing.T) {
	binary := buildFixture(t, "pointers.c")
	options := fixtureOptions(t, binary)
	options.Locals["fixture_table.slots"] = true

	require.NoError(t, run(options, []string{"fixture_table"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	cases := []struct {
		name    string
		pattern string
		present bool
	}{
		{"dataplane-owned comment", `// slots: dataplane-owned flexible array at offset 16\.`, true},
		{"no accessor", `\) Slots\(`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.present {
				require.Regexp(t, tc.pattern, string(source))
			} else {
				require.NotRegexp(t, tc.pattern, string(source))
			}
		})
	}
}

// Test_Shmgen_FailsOnMistypedKeys verifies that a local or relative key
// naming a field of another shape fails generation, naming the field.
func Test_Shmgen_FailsOnMistypedKeys(t *testing.T) {
	cases := []struct {
		name     string
		root     string
		local    string
		relative string
		want     string
	}{
		{
			"local scalar", "fixture_pointers", "fixture_pointers.count", "",
			"struct fixture_pointers: field count is local or relative but no 8-byte pointer",
		},
		{
			"local flexible array of structures", "fixture_pointers", "fixture_pointers.items", "",
			"struct fixture_pointers: field items is local but no flexible array of 8-byte pointers",
		},
		{
			"local and relative flexible array", "fixture_table", "fixture_table.slots", "fixture_table.slots",
			"struct fixture_table: field slots is both local and relative",
		},
		{
			"relative flexible array of pointers", "fixture_table", "", "fixture_table.slots",
			"struct fixture_table: field slots is a flexible array but -relative requires a pointer to 8-byte pointers",
		},
		{
			"local and relative pointer", "fixture_table", "fixture_table.targets", "fixture_table.targets",
			"struct fixture_table: field targets is both local and relative",
		},
		{
			"relative pointer to a structure", "fixture_pointers", "", "fixture_pointers.resolved",
			"struct fixture_pointers: field resolved is relative but no pointer to 8-byte pointers",
		},
	}
	binary := buildFixture(t, "pointers.c")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := fixtureOptions(t, binary)
			if tc.local != "" {
				options.Locals[tc.local] = true
			}
			if tc.relative != "" {
				options.Relatives[tc.relative] = true
			}

			err := run(options, []string{tc.root})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// Test_Shmgen_RejectsImplicitTailPadding verifies that generation fails
// before writing a view whose Go size would change the C array stride.
func Test_Shmgen_RejectsImplicitTailPadding(t *testing.T) {
	binary := buildFixture(t, "packed.c")
	cases := []struct {
		root string
		want string
	}{
		{"fixture_short_tail", "struct fixture_short_tail: size 9 is not a multiple of Go alignment 8"},
		{"fixture_tail_array", "struct fixture_short_tail: size 9 is not a multiple of Go alignment 8"},
		{"fixture_empty_tail", "struct fixture_empty_tail: trailing zero-sized field End would add Go padding"},
	}
	for _, tc := range cases {
		t.Run(tc.root, func(t *testing.T) {
			options := fixtureOptions(t, binary)

			err := run(options, []string{tc.root})
			require.ErrorContains(t, err, tc.want)
			require.NoFileExists(t, options.Output)
			require.NoFileExists(t, options.TestOutput)
		})
	}
}

// Test_Shmgen_PreservesPackedFields verifies that byte storage and a
// flexible array accessor impose no alignment on the enclosing view.
func Test_Shmgen_PreservesPackedFields(t *testing.T) {
	binary := buildFixture(t, "packed.c")
	options := fixtureOptions(t, binary)
	require.NoError(t, run(options, []string{"fixture_packed"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	cases := []struct {
		name string
		want string
	}{
		{"opaque scalar", `\bSample\s+\[16\]byte\b`},
		{"misaligned integer", `\bWord\s+\[4\]byte\b`},
		{"nested flexible array header", `\bHeader\s+FixtureHeader\b`},
		{"flexible array accessor", `func \(m \*FixtureHeader\) Values\(count int\) \[\]uint64`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Regexp(t, tc.want, string(source))
		})
	}
}

// Test_Shmgen_MapsScalarsByEncoding verifies that a scalar becomes the Go
// type of its encoding and size, or raw bytes when Go has none.
func Test_Shmgen_MapsScalarsByEncoding(t *testing.T) {
	binary := buildFixture(t, "scalars.c")
	options := fixtureOptions(t, binary)

	require.NoError(t, run(options, []string{"fixture_scalars"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	cases := []struct {
		name string
		want string
	}{
		{"signed char", `\bExplicitlySigned\s+int8\n`},
		{"plain char", `\bPlain\s+byte\n`},
		{"unsigned char", `\bExplicitlyUnsigned\s+byte\n`},
		{"unsigned anonymous enum", `\bAnonymous\s+uint32\n`},
		{"128-bit integer", `\bWide\s+\[16\]byte\n`},
		{"long double", `\bExtended\s+\[16\]byte\n`},
		{"half float", `\bHalf\s+\[2\]byte\n`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Regexp(t, tc.want, string(source))
		})
	}
}

// Test_Shmgen_FailsOnDisagreeingPointerTargets verifies that a structure
// reached through a pointer, which compilation units define differently,
// fails generation, naming it.
func Test_Shmgen_FailsOnDisagreeingPointerTargets(t *testing.T) {
	binary := buildFixture(t, "reach_first.c", "reach_second.c", "reach_third.c")
	options := fixtureOptions(t, binary)

	err := run(options, []string{"fixture_outer"})
	require.ErrorContains(t, err, "struct fixture_inner: definitions disagree")
}

// Test_Shmgen_KeepsOpaqueStructuresBytes verifies that a pointer to a
// structure the binary never defines points at bytes, while one the
// binary defines once points at its view.
func Test_Shmgen_KeepsOpaqueStructuresBytes(t *testing.T) {
	binary := buildFixture(t, "reach_first.c", "reach_second.c")
	options := fixtureOptions(t, binary)

	require.NoError(t, run(options, []string{"fixture_outer"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	cases := []struct {
		name string
		want string
	}{
		{"defined target", `\bInner\s+shm\.Ptr\[FixtureInner\]\n`},
		{"opaque target", `\bOpaque\s+shm\.Ptr\[byte\]\n`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Regexp(t, tc.want, string(source))
		})
	}
}

// Test_Shmgen_FailsOnNameCollisions verifies that declarations generated
// under one Go name fail generation instead of compiling badly or one of
// them being dropped.
func Test_Shmgen_FailsOnNameCollisions(t *testing.T) {
	cases := []struct {
		name string
		root string
		want string
	}{
		{"accessor and field", "fixture_accessor", "struct FixtureAccessor: the accessor of a flexible array takes the field name Items"},
		{"constant and view", "fixture_named", "enumerator constants take view names: FixtureNode"},
		{"two enumerators", "fixture_twinned", "enum fixture_twins: enumerator fixture_twin: constant FixtureTwin is taken"},
		{"distinct enum tags", "fixture_tag_collision", "enum FixtureTag: definitions disagree"},
	}
	binary := buildFixtureWithFlags(t, []string{"-std=c2x"}, "collisions.c")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := fixtureOptions(t, binary)

			err := run(options, []string{tc.root})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// Test_Shmgen_FailsOnSignedConstants verifies that an enumeration named
// as constants that is signed fails generation, naming it.
func Test_Shmgen_FailsOnSignedConstants(t *testing.T) {
	binary := buildFixture(t, "constants.c")
	options := fixtureOptions(t, binary)
	options.Constants = []string{"fixture_signed"}

	err := run(options, nil)
	require.ErrorContains(t, err, "enum fixture_signed: signed")
}

// Test_Shmgen_RejectsIncompatibleEnums verifies that width or signedness
// conflicts fail generation regardless of which unit is read first.
func Test_Shmgen_RejectsIncompatibleEnums(t *testing.T) {
	cases := []struct {
		name      string
		roots     []string
		constants []string
		want      string
	}{
		{"constants", nil, []string{"fixture_sign"}, "enum fixture_sign: definitions disagree"},
		{"view field", []string{"fixture_sign_holder"}, nil, "enum fixture_sign: definitions disagree"},
		{"typedef field", []string{"fixture_alias_holder"}, nil, "struct fixture_alias_holder: definitions disagree"},
		{"array elements", []string{"fixture_alias_array"}, nil, "struct fixture_alias_array: definitions disagree"},
		{"nested named structure", []string{"fixture_envelope"}, nil, "struct fixture_alias_array: definitions disagree"},
		{"nested anonymous structure", []string{"fixture_anonymous_holder"}, nil, "struct fixture_anonymous_holder: definitions disagree"},
		{"pointer target", []string{"fixture_alias_indirect"}, nil, "struct fixture_alias_indirect: definitions disagree"},
		{"forward width for constants", nil, []string{"fixture_width"}, "enum fixture_width: definitions disagree"},
		{"forward width for a field", []string{"fixture_width_holder"}, nil, "enum fixture_width: definitions disagree"},
	}
	for _, order := range [][]string{
		{"enum_sign_first.c", "enum_sign_second.c"},
		{"enum_sign_second.c", "enum_sign_first.c"},
	} {
		t.Run(order[0], func(t *testing.T) {
			binary := buildFixtureWithFlags(t, []string{"-std=c2x"}, order...)
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					options := fixtureOptions(t, binary)
					options.Constants = tc.constants

					err := run(options, tc.roots)
					require.ErrorContains(t, err, tc.want)
					require.NoFileExists(t, options.Output)
				})
			}
		})
	}
}

// Test_Shmgen_ChecksForwardEnumSignedness verifies that a declaration
// constrains signedness only when its debug information records it.
func Test_Shmgen_ChecksForwardEnumSignedness(t *testing.T) {
	cases := []struct {
		name  string
		known bool
	}{
		{"unsigned declaration conflicts with signed definition", true},
		{"unspecified declaration accepts signed definition", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := dwarf.CommonType{ByteSize: 4}
			forward := &dwarf.EnumType{CommonType: base, EnumName: "state"}
			complete := &dwarf.EnumType{
				CommonType: base,
				EnumName:   "state",
				Val:        []*dwarf.EnumValue{{Name: "one", Val: 1}},
			}
			signs := map[*dwarf.EnumType]bool{complete: true}
			if tc.known {
				signs[forward] = false
			}
			m := generator{enums: map[string][]*dwarf.EnumType{"state": {forward, complete}}, signedEnums: signs}

			got, err := m.enumDefinition("state")
			if tc.known {
				require.ErrorContains(t, err, "enum state: definitions disagree")
				return
			}
			require.NoError(t, err)
			require.Same(t, complete, got)
		})
	}
}

// Test_Shmgen_UsesRecordedEnumSignedness verifies that an explicit
// integer type also governs units whose DWARF records only enumerators.
func Test_Shmgen_UsesRecordedEnumSignedness(t *testing.T) {
	cases := []struct {
		name   string
		value  int64
		signed bool
	}{
		{"signed enum with positive values", 1, true},
		{"unsigned enum with its high bit set", -1 << 63, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			legacy := &dwarf.EnumType{
				ByteSize: 8,
				Val:      []*dwarf.EnumValue{{Name: "flag", Val: tc.value}},
			}
			explicit := *legacy
			entries := []*dwarf.EnumType{legacy, &explicit}
			for range 2 {
				m := generator{signedEnums: map[*dwarf.EnumType]bool{&explicit: tc.signed}}
				_, err := m.reconcileEnums("", entries)
				require.NoError(t, err)
				require.Equal(t, tc.signed, m.enumSigned(legacy))
				slices.Reverse(entries)
			}
		})
	}
}

// Test_Shmgen_ResolvesForwardEnum verifies that a forward declaration
// takes its signedness and enumerators from the unit that defines it.
func Test_Shmgen_ResolvesForwardEnum(t *testing.T) {
	binary := buildFixtureWithFlags(t, []string{"-std=c2x"}, "enum_sign_first.c", "enum_sign_second.c")
	options := fixtureOptions(t, binary)
	require.NoError(t, run(options, []string{"fixture_forward_holder"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	require.Regexp(t, `\btype FixtureForward int32\b`, string(source))
	require.Regexp(t, `\bFixtureForwardOne\s+FixtureForward = 1\b`, string(source))
}

// Test_Shmgen_ImportsCustomPackage verifies that generated checks can
// refer to views declared under a caller-selected package name.
func Test_Shmgen_ImportsCustomPackage(t *testing.T) {
	options := fixtureOptions(t, buildFixture(t, "view.c"))
	options.PackageName = "wire"
	options.ImportPath = "example.com/views"
	require.NoError(t, run(options, []string{"fixture_view"}))

	test, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	require.Contains(t, string(test), `layout "example.com/views"`)
}

// Test_Shmgen_RequiresImportForTest verifies that a test file without the
// import path of its package fails before anything is written.
func Test_Shmgen_RequiresImportForTest(t *testing.T) {
	binary := buildFixture(t, "view.c")
	options := fixtureOptions(t, binary)
	options.ImportPath = ""

	err := run(options, []string{"fixture_view"})
	require.ErrorContains(t, err, "-test needs -import")
	require.NoFileExists(t, options.Output)
}

// Test_Shmgen_ImportsUnsafeOnlyForLayoutChecks verifies that the test of
// constants alone does not import a package it does not use.
func Test_Shmgen_ImportsUnsafeOnlyForLayoutChecks(t *testing.T) {
	binary := buildFixture(t, "constants.c")
	options := fixtureOptions(t, binary)
	options.Constants = []string{"fixture_u64"}

	require.NoError(t, run(options, nil))

	test, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	require.NotContains(t, string(test), `"unsafe"`)
}

// externalOptions returns the options that generate the views of the
// external fixture into a package other than the one that declares the
// external view.
func externalOptions(t *testing.T, binary string, externs ...string) options {
	t.Helper()
	options := fixtureOptions(t, binary)
	options.PackageName = "holder"
	options.ImportPath = "example.com/holder"
	options.Externs = map[string]string{}
	for _, name := range externs {
		options.Externs[name] = "example.com/shared/layout"
	}
	return options
}

// Test_Shmgen_RendersExternalViews verifies that a field holding an
// external structure, by value, through a pointer or inside an anonymous
// structure, takes the other package's view, and that neither the external
// structure nor what only it reaches gets a view.
func Test_Shmgen_RendersExternalViews(t *testing.T) {
	binary := buildFixture(t, "extern.c")
	options := externalOptions(t, binary, "fixture_header")

	require.NoError(t, run(options, []string{"fixture_holder"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	cases := []struct {
		name    string
		pattern string
		present bool
	}{
		{"by value", `\bHeader\s+layout\.FixtureHeader\n`, true},
		{"through a pointer", `\bNext\s+shm\.Ptr\[layout\.FixtureHeader\]\n`, true},
		{"inside an anonymous structure", `\bNested\s+layout\.FixtureHeader\n`, true},
		{"package import", `\blayout "example.com/shared/layout"\n`, true},
		{"other structures keep their views", `\btype FixtureItem struct\b`, true},
		{"no view of the external structure", `\btype FixtureHeader\b`, false},
		{"no view of its members", `\bFixtureMember\b`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.present {
				require.Regexp(t, tc.pattern, string(source))
			} else {
				require.NotRegexp(t, tc.pattern, string(source))
			}
		})
	}
}

// Test_Shmgen_KeepsExternalImportOfPackedField verifies that an external
// structure a packed field holds as raw bytes keeps its package imported
// and used.
func Test_Shmgen_KeepsExternalImportOfPackedField(t *testing.T) {
	binary := buildFixture(t, "extern.c")
	options := externalOptions(t, binary, "fixture_header")

	require.NoError(t, run(options, []string{"fixture_packed_holder"}))

	source, err := os.ReadFile(options.Output)
	require.NoError(t, err)
	cases := []struct {
		name string
		want string
	}{
		{"raw bytes", `\bHeader\s+\[16\]byte // packed header layout\.FixtureHeader\n`},
		{"package import", `\blayout "example.com/shared/layout"\n`},
		{"use of the import", `\b_ layout\.FixtureHeader\n`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Regexp(t, tc.want, string(source))
		})
	}
}

// Test_Shmgen_PinsExternalViews verifies that the generated test pins the
// size, alignment and field offsets of an external view, and of the views
// of that package it reaches, against the binary's definition, and names
// the generated package after itself when the external package takes the
// name it gives it otherwise.
func Test_Shmgen_PinsExternalViews(t *testing.T) {
	binary := buildFixture(t, "extern.c")
	options := externalOptions(t, binary, "fixture_header")

	require.NoError(t, run(options, []string{"fixture_holder"}))

	test, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	cases := []struct {
		name string
		want string
	}{
		{"size", `\{"layout\.FixtureHeader size", unsafe\.Sizeof\(layout\.FixtureHeader\{\}\), 16\}`},
		{"alignment", `\{"layout\.FixtureHeader align", unsafe\.Alignof\(layout\.FixtureHeader\{\}\), 8\}`},
		{"field", `\{"layout\.FixtureHeader\.Flags offset", unsafe\.Offsetof\(layout\.FixtureHeader\{\}\.Flags\), 8\}`},
		{"field of one size", `\{"layout\.FixtureHeader\.Mask offset", unsafe\.Offsetof\(layout\.FixtureHeader\{\}\.Mask\), 12\}`},
		{"reached view", `\{"layout\.FixtureMember\.Word offset", unsafe\.Offsetof\(layout\.FixtureMember\{\}\.Word\), 0\}`},
		{"reached view size", `\{"layout\.FixtureMember size", unsafe\.Sizeof\(layout\.FixtureMember\{\}\), 8\}`},
		{"external package import", `\blayout "example.com/shared/layout"\n`},
		{"generated package import", `\bholder "example.com/holder"\n`},
		{"generated view", `unsafe\.Offsetof\(holder\.FixtureHolder\{\}\.Items\), 48\}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Regexp(t, tc.want, string(test))
		})
	}
}

// Test_Shmgen_PinsExternalViewsOfThirdPackage verifies that a structure
// an external view holds, named as external to a third package, is pinned
// through that package and counts as reached.
func Test_Shmgen_PinsExternalViewsOfThirdPackage(t *testing.T) {
	binary := buildFixture(t, "extern.c")
	options := externalOptions(t, binary, "fixture_header", "fixture_member")
	options.Externs["fixture_member"] = "example.com/third/member"

	require.NoError(t, run(options, []string{"fixture_holder"}))

	test, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	cases := []struct {
		name    string
		pattern string
		present bool
	}{
		{"holding view", `\{"layout\.FixtureHeader\.Member offset", unsafe\.Offsetof\(layout\.FixtureHeader\{\}\.Member\), 0\}`, true},
		{"third package view", `\{"member\.FixtureMember\.Word offset", unsafe\.Offsetof\(member\.FixtureMember\{\}\.Word\), 0\}`, true},
		{"third package import", `\bmember "example.com/third/member"\n`, true},
		{"no view of the holding package", `\blayout\.FixtureMember\b`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.present {
				require.Regexp(t, tc.pattern, string(test))
			} else {
				require.NotRegexp(t, tc.pattern, string(test))
			}
		})
	}
}

// Test_Shmgen_PinsNoExternalPointerTarget verifies that the generated test
// pins the pointer of an external view but no view of its target, which
// the other package's own flags may leave without one.
func Test_Shmgen_PinsNoExternalPointerTarget(t *testing.T) {
	binary := buildFixture(t, "extern.c")
	options := externalOptions(t, binary, "fixture_linked")

	require.NoError(t, run(options, []string{"fixture_link_holder"}))

	test, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	require.Regexp(t, `\{"layout\.FixtureLinked\.Target offset", unsafe\.Offsetof\(layout\.FixtureLinked\{\}\.Target\), 8\}`, string(test))
	require.NotContains(t, string(test), "FixtureTarget")
}

// runHolderTest generates the views of the external fixture's structures
// into one package and those of their holders, compiled with flags, into
// another that takes those views, then builds and runs the generated test
// of the holders.
//
// An overlay places both packages inside the module without writing to it,
// so the test binary runs outside their missing directories.
func runHolderTest(t *testing.T, flags []string) (string, error) {
	t.Helper()
	const module = "github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/compiled/"
	root, err := filepath.Abs(filepath.Join("testdata", "compiled"))
	require.NoError(t, err)

	shared := fixtureOptions(t, buildFixture(t, "extern.c"))
	shared.TestOutput = ""
	require.NoError(t, run(shared, []string{"fixture_header", "fixture_varied"}))
	holder := externalOptions(t, buildFixtureWithFlags(t, flags, "extern.c"), "fixture_header", "fixture_varied")
	holder.ImportPath = module + "holder"
	for name := range holder.Externs {
		holder.Externs[name] = module + "layout"
	}
	require.NoError(t, run(holder, []string{"fixture_holder", "fixture_varied_holder"}))

	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {
		filepath.Join(root, "layout", "layout.go"):      shared.Output,
		filepath.Join(root, "holder", "holder.go"):      holder.Output,
		filepath.Join(root, "holder", "holder_test.go"): holder.TestOutput,
	}})
	require.NoError(t, err)
	directory := t.TempDir()
	overlayPath := filepath.Join(directory, "overlay.json")
	require.NoError(t, os.WriteFile(overlayPath, overlay, 0o644))
	binary := filepath.Join(directory, "holder.test")
	output, err := exec.Command(
		"go", "test", "-c", "-vet=off", "-overlay", overlayPath, "-o", binary, module+"holder",
	).CombinedOutput()
	if err != nil {
		return string(output), err
	}

	test := exec.Command(binary, "-test.v")
	test.Dir = directory
	output, err = test.CombinedOutput()
	return string(output), err
}

// Test_Shmgen_ExternalViewFailsOnChangedFields verifies that the generated
// test of a package passes against the views another package generated
// from the same definitions, fails on the fields of one size that the
// binary of the package swapped in its definition and on the enumerator it
// gave another value, and does not build on the field and the enumeration
// it gave another type of the same size.
func Test_Shmgen_ExternalViewFailsOnChangedFields(t *testing.T) {
	t.Run("same definition", func(t *testing.T) {
		output, err := runHolderTest(t, nil)
		require.NoError(t, err, output)
	})
	t.Run("swapped fields", func(t *testing.T) {
		output, err := runHolderTest(t, []string{"-DFIXTURE_SWAPPED"})
		require.Error(t, err, output)
		for _, field := range []string{"Flags", "Mask"} {
			require.Contains(t, output, "--- FAIL: Test_Layout_MatchesDWARF/layout.FixtureHeader."+field+"_offset")
		}
		require.NotContains(t, output, "--- FAIL: Test_Layout_MatchesDWARF/layout.FixtureHeader_size")
	})
	t.Run("signed field", func(t *testing.T) {
		output, err := runHolderTest(t, []string{"-DFIXTURE_SIGNED"})
		require.Error(t, err, output)
		require.Contains(t, output, "layout.FixtureHeader{}.Mask")
		require.Contains(t, output, "(*layout.FixtureKind)(nil)")
		require.NotContains(t, output, "layout.FixtureHeader{}.Flags")
	})
	t.Run("renumbered enumerator", func(t *testing.T) {
		output, err := runHolderTest(t, []string{"-DFIXTURE_RENUMBERED"})
		require.Error(t, err, output)
		require.Contains(t, output, "--- FAIL: Test_Layout_EnumeratorsMatchDWARF/layout.FixtureKindFirst")
	})
}

// Test_Shmgen_PinsExternalFieldTypes verifies that the generated test pins
// the Go type of every field of an external view, packed fields, flexible
// arrays and enumerations included, and of no pointer or array of them,
// whose type the other package's flags choose, and the value of each
// enumerator of an enumeration it holds.
func Test_Shmgen_PinsExternalFieldTypes(t *testing.T) {
	binary := buildFixture(t, "extern.c")
	options := externalOptions(t, binary, "fixture_varied", "fixture_linked")

	require.NoError(t, run(options, []string{"fixture_varied_holder", "fixture_link_holder"}))

	test, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	cases := []struct {
		name    string
		pattern string
		present bool
	}{
		{"array", `\b_ \[2\]uint16\s+= layout\.FixtureVaried\{\}\.Pairs\n`, true},
		{"atomic", `\b_ uint32\s+= layout\.FixtureVaried\{\}\.Counter\n`, true},
		{"view", `\b_ layout\.FixtureRecord\s+= layout\.FixtureVaried\{\}\.Record\n`, true},
		{"flexible array", `\b_ func\(\*layout\.FixtureVaried, int\) \[\]uint64\s+= \(\*layout\.FixtureVaried\)\.Values\n`, true},
		{"packed", `\b_ \[4\]byte\s+= layout\.FixtureRecord\{\}\.Word\n`, true},
		{"enumeration field", `\b_ layout\.FixtureKind\s+= layout\.FixtureVaried\{\}\.Kind\n`, true},
		{"enumeration", `\b_\s+= \(\*uint32\)\(\(\*layout\.FixtureKind\)\(nil\)\)\n`, true},
		{"enumerator", `\{"layout\.FixtureKindFirst", layout\.FixtureKindFirst, layout\.FixtureKind\(1\)\},\n`, true},
		{"scalar", `\b_ uint32\s+= layout\.FixtureLinked\{\}\.Value\n`, true},
		{"no pointer", `= layout\.FixtureLinked\{\}\.Target\n`, false},
		{"no array of pointers", `= layout\.FixtureLinked\{\}\.Targets\n`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.present {
				require.Regexp(t, tc.pattern, string(test))
			} else {
				require.NotRegexp(t, tc.pattern, string(test))
			}
		})
	}
}

// Test_Shmgen_ReachesNestedExternalOfSamePackage verifies that an external
// structure that only another external view of the same package holds
// counts as reached and is pinned once through that package.
func Test_Shmgen_ReachesNestedExternalOfSamePackage(t *testing.T) {
	binary := buildFixture(t, "extern.c")
	options := externalOptions(t, binary, "fixture_header", "fixture_member")

	require.NoError(t, run(options, []string{"fixture_holder"}))

	test, err := os.ReadFile(options.TestOutput)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(test), `{"layout.FixtureMember.Word offset"`))
	require.Regexp(t, `\b_ layout\.FixtureMember\s+= layout\.FixtureHeader\{\}\.Member\n`, string(test))
}

// Test_Shmgen_RequiresTestForExternals verifies that external views without
// the test that pins them fail generation before anything is written.
func Test_Shmgen_RequiresTestForExternals(t *testing.T) {
	options := externalOptions(t, buildFixture(t, "extern.c"), "fixture_header")
	options.TestOutput = ""

	err := run(options, []string{"fixture_holder"})
	require.ErrorIs(t, err, errExternalUntested)
	require.NoFileExists(t, options.Output)
}

// Test_Shmgen_FailsOnBadExternals verifies that generation fails before
// anything is written when an external structure has no single definition
// in the binary, is named as a root or is reached by no view, or when an
// external package takes the name of another import.
func Test_Shmgen_FailsOnBadExternals(t *testing.T) {
	cases := []struct {
		name    string
		sources []string
		externs []string
		path    string
		root    string
		want    error
	}{
		{"absent", []string{"extern.c"}, []string{"fixture_header", "fixture_absent"}, "", "fixture_holder", errExternalUndefined},
		{"disagreeing", []string{"extern.c", "extern_disagree.c"}, []string{"fixture_header"}, "", "fixture_holder", errDisagree},
		{"root", []string{"extern.c"}, []string{"fixture_header"}, "", "fixture_header", errExternalRoot},
		{"unreached", []string{"extern.c"}, []string{"fixture_header", "fixture_target"}, "", "fixture_holder", errExternalUnreached},
		{"package named as the generated one", []string{"extern.c"}, []string{"fixture_header"}, "example.com/holder", "fixture_holder", errExternalPackage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := externalOptions(t, buildFixture(t, tc.sources...), tc.externs...)
			if tc.path != "" {
				for _, name := range tc.externs {
					options.Externs[name] = tc.path
				}
			}

			err := run(options, []string{tc.root})
			require.ErrorIs(t, err, tc.want)
			require.NoFileExists(t, options.Output)
			require.NoFileExists(t, options.TestOutput)
		})
	}
}

// Test_Shmgen_ParsesExternFlag verifies that each value of the external
// flag names one package and its structures, and that a malformed value or
// a structure named twice is refused.
func Test_Shmgen_ParsesExternFlag(t *testing.T) {
	cases := []struct {
		name   string
		values []string
		want   map[string]string
		err    error
	}{
		{"two packages", []string{"example.com/a:one,two", "example.com/b:three"}, map[string]string{
			"one": "example.com/a", "two": "example.com/a", "three": "example.com/b",
		}, nil},
		{"no separator", []string{"example.com/a"}, nil, errExternalPackage},
		{"no structures", []string{"example.com/a:"}, nil, errExternalPackage},
		{"no package", []string{":one"}, nil, errExternalPackage},
		{"empty structure", []string{"example.com/a:one,,two"}, nil, errExternalPackage},
		{"structure named twice", []string{"example.com/a:one", "example.com/b:one"}, nil, errExternalPackage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			externs := map[string]string{}
			var err error
			for _, value := range tc.values {
				if err = addExterns(externs, value); err != nil {
					break
				}
			}
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, externs)
		})
	}
}
