// Command shmgen generates Go views of the C and Rust types YANET keeps in
// shared memory, from the DWARF of a built binary.
//
// The layout is read from what the compiler emitted for the binary: each
// field of a view sits at the offset the compiler chose, gaps become
// explicit padding, and every definition the binary carries of one
// structure must agree. Generated checks pin the source sizes and offsets,
// including the boundary before any Go-only extension. For C, the
// native-layout target compiles a binary from the structures' headers with
// the project's arguments. The structures reach DPDK through pointers
// only, which the views keep opaque, so DPDK's headers take no part in
// their layouts.
//
// The enumerators of the enumerations named as constants become typed
// unsigned Go constants as wide as their enumeration, so values the headers
// define come from the same compilation as the views. A Rust static named
// as constants gives one constant per field of its structure.
//
// A structure named as external is one another package already has a view
// of: fields of its type take that view, named after the last element of
// the package's import path, and what only it reaches gets no view here.
// The other package's own test pins a C view against its definition; a
// Rust type mirroring a C structure has no definition there, so the
// generated views pin each external view's size at compile time instead.
// A Rust record named by its path, whose direct members include chunk,
// slice or owned slice (ShmBox<[T]>) descriptors, takes a generic view, one
// type argument per descriptor's element, and the views check each
// instance's members too.
//
// Rust inputs use -language rust and qualified roots such as
// example::Config=Config. See README.md for layout targets and SDK mappings.
//
// Usage:
//
//	shmgen -binary build/controlplane/native/layout/native-layout-types \
//		-package layout -import <package path> -out layout.go \
//		-test layout_test.go -local dp_worker.rx_count \
//		-relative module_ectx.abs_runtime_counter_storages \
//		-constants native_layout_u64 cp_config dp_config ...
package main

import (
	"bytes"
	"debug/elf"
	"errors"
	"flag"
	"fmt"
	"go/build/constraint"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

func main() {
	binary := flag.String("binary", "", "ELF file with DWARF")
	language := flag.String("language", "c", "source language: c or rust")
	packageName := flag.String("package", "layout", "Go package name")
	importPath := flag.String("import", "", "import path of the package, for the test")
	output := flag.String("out", "", "Go file to write")
	testOutput := flag.String("test", "", "Go test file to write")
	locals := flag.String("local", "",
		"comma-separated struct.field pointers that hold a process-local address")
	relatives := flag.String("relative", "",
		"comma-separated struct.field pointers to pointers that C stores relative to absolute elements")
	constants := flag.String("constants", "",
		"comma-separated enums whose enumerators become typed constants, or Rust statics whose fields do")
	tag := flag.String("tag", "", "additional Go build tag of the package defining the roots' cleanup methods")
	bindings := map[string]bindingRequest{}
	for _, kind := range []string{"Module", "Object"} {
		flag.Func(strings.ToLower(kind), "FIELD=Root[,Handle] Rust registration, Go root and optional owner alias; repeatable",
			func(value string) error { return addBinding(bindings, kind, value) },
		)
	}
	flag.Func("suffix", "FIELD=GoType[,plain|release] control-plane extension of a module or object registration; repeatable",
		func(value string) error { return addSuffix(bindings, value) },
	)
	flag.Func("release", "FIELD generate resource cleanup for this Rust registration; repeatable",
		func(value string) error { return addRelease(bindings, value) },
	)
	binders := map[string]externView{}
	flag.Func("bind", "PACKAGE:RUST_TYPE=BindFunc release one concrete external descriptor, or by its path every instance of a generic view; repeatable",
		func(value string) error { return addBinder(binders, value) },
	)
	externs := map[string]externView{}
	flag.Func("extern", "PACKAGE:TYPE[=NAME],... types whose views that package declares as NAME, generic over the elements of a record's chunks, slices and owned slices; repeatable",
		func(value string) error {
			return addExterns(externs, value)
		},
	)
	flag.Parse()

	if *binary == "" || *output == "" || (flag.NArg() == 0 && *constants == "") {
		fmt.Fprintln(os.Stderr, "usage: shmgen -binary FILE -out FILE [-test FILE -import PATH] "+
			"[-language c|rust] [-local STRUCT.FIELD,...] [-relative STRUCT.FIELD,...] [-extern PACKAGE:STRUCT,...] "+
			"[-constants ENUM,...] [-module FIELD=Root[,Handle]] [-object FIELD=Root[,Handle]] [-suffix FIELD=GoType[,plain|release]] "+
			"[-release FIELD] [-bind PACKAGE:RUST_TYPE=BindFunc] [-tag TAG] [STRUCT...]",
		)
		os.Exit(2)
	}
	options := options{
		Binary:      *binary,
		Language:    *language,
		PackageName: *packageName,
		ImportPath:  *importPath,
		Output:      *output,
		TestOutput:  *testOutput,
		Locals:      map[string]bool{},
		Relatives:   map[string]bool{},
		Externs:     externs,
		Bindings:    bindings,
		Binders:     binders,
		Tag:         *tag,
	}
	for local := range strings.SplitSeq(*locals, ",") {
		if local != "" {
			options.Locals[local] = true
		}
	}
	for relative := range strings.SplitSeq(*relatives, ",") {
		if relative != "" {
			options.Relatives[relative] = true
		}
	}
	for constant := range strings.SplitSeq(*constants, ",") {
		if constant != "" {
			options.Constants = append(options.Constants, constant)
		}
	}
	if err := run(options, flag.Args()); err != nil {
		fmt.Fprintf(os.Stderr, "shmgen: %v\n", err)
		os.Exit(1)
	}
}

// options holds the command line.
type options struct {
	Language    string
	Binary      string
	PackageName string
	ImportPath  string
	Output      string
	TestOutput  string
	// Locals holds the struct.field pointers that hold an address only
	// the writing process can use.
	Locals map[string]bool
	// Relatives holds the struct.field pointers to pointers C stores
	// relative while their elements stay absolute.
	Relatives map[string]bool
	// Constants holds the enumerations whose enumerators become typed
	// constants, and the Rust statics whose fields do.
	Constants []string
	// Bindings maps fields of Rust constants statics to nominal Go roots.
	Bindings map[string]bindingRequest
	Binders  map[string]externView
	Tag      string
	// Externs maps each type another package has a view of to that view.
	Externs map[string]externView
}

type bindingRequest struct {
	Kind, Root, Handle, Suffix string
	Release                    bool
	SuffixMode                 string
}

func addBinding(bindings map[string]bindingRequest, kind, value string) error {
	field, names, ok := strings.Cut(value, "=")
	root, handle, alias := strings.Cut(names, ",")
	binding := bindings[field]
	if !ok || field == "" || binding.Root != "" || !token.IsIdentifier(root) || !token.IsExported(root) ||
		alias && (!token.IsIdentifier(handle) || !token.IsExported(handle)) {
		return fmt.Errorf("%w: expected a unique FIELD=Root[,Handle], got %q", errInvalidRootName, value)
	}
	binding.Kind, binding.Root, binding.Handle = kind, root, handle
	bindings[field] = binding
	return nil
}

// The suffix can precede its registration on the command line.
func addSuffix(bindings map[string]bindingRequest, value string) error {
	field, suffix, ok := strings.Cut(value, "=")
	name, mode, explicit := strings.Cut(suffix, ",")
	binding := bindings[field]
	if !ok || field == "" || !token.IsIdentifier(name) || name == "_" || binding.Suffix != "" ||
		explicit && mode != "plain" && mode != "release" {
		return fmt.Errorf("%w: expected a unique -suffix FIELD=GoType[,plain|release], got %q", errInvalidRootName, value)
	}
	binding.Suffix, binding.SuffixMode = name, mode
	bindings[field] = binding
	return nil
}

func addRelease(bindings map[string]bindingRequest, field string) error {
	binding := bindings[field]
	if field == "" || binding.Release {
		return fmt.Errorf("%w: expected a unique -release FIELD, got %q", errInvalidRootName, field)
	}
	binding.Release = true
	bindings[field] = binding
	return nil
}

// Unlike an external view, a binder applies only to one concrete type,
// except that the binder of a generic view's path covers its instances.
func addBinder(binders map[string]externView, value string) error {
	path, entry, _ := strings.Cut(value, ":")
	identity, name, _ := cutTopLevel(entry, '=')
	if path == "" || identity == "" || !token.IsIdentifier(name) || !token.IsExported(name) || binders[identity].Name != "" {
		return fmt.Errorf("%w: expected a unique -bind PACKAGE:RUST_TYPE=BindFunc, got %q", errExternalPackage, value)
	}
	binders[identity] = externView{Package: path, Name: name}
	return nil
}

// externView is the view another package declares of a type.
type externView struct {
	// Package is the import path of the package.
	Package string
	// Name is the Go name of the view; empty takes the C structure's name.
	Name string
}

var (
	// errDefinitionsDisagree marks a type or static whose definitions
	// disagree across compilation units.
	errDefinitionsDisagree = errors.New("definitions disagree")

	errExternalPackage   = errors.New("external package")
	errExternalRoot      = errors.New("external structure named as a root")
	errExternalUnreached = errors.New("external structures no view reaches")
)

// addExterns records the types of one PACKAGE:TYPE[=NAME],... value.
//
// The list splits at commas outside angle brackets, so a Rust type may
// carry generic arguments.
func addExterns(externs map[string]externView, value string) error {
	path, names, ok := strings.Cut(value, ":")
	if !ok || path == "" || names == "" {
		return fmt.Errorf("%w: %q is no PACKAGE:TYPE,... list", errExternalPackage, value)
	}
	for _, entry := range splitTopLevel(names) {
		name, goName, renamed := strings.Cut(entry, "=")
		if name == "" {
			return fmt.Errorf("%w: %q names an empty type", errExternalPackage, value)
		}
		if renamed && (!token.IsIdentifier(goName) || !token.IsExported(goName)) {
			return fmt.Errorf("%w: %q is no exported Go name", errExternalPackage, goName)
		}
		if previous, ok := externs[name]; ok {
			return fmt.Errorf("%w: type %s is named for %s and %s", errExternalPackage, name, previous.Package, path)
		}
		externs[name] = externView{Package: path, Name: goName}
	}
	return nil
}

// splitTopLevel splits a comma-separated list outside brackets.
func splitTopLevel(list string) []string {
	var parts []string
	for {
		first, rest, more := cutTopLevel(list, ',')
		parts = append(parts, first)
		if !more {
			return parts
		}
		list = rest
	}
}

// cutTopLevel ignores separators inside Rust generic arguments, arrays and tuples.
func cutTopLevel(list string, separator rune) (string, string, bool) {
	depth := 0
	for idx, letter := range list {
		if depth == 0 && letter == separator {
			return list[:idx], list[idx+1:], true
		}
		switch letter {
		case '<', '(', '[':
			depth++
		case ')', ']':
			depth--
		case '>':
			// The arrow of a function type closes nothing.
			if idx == 0 || list[idx-1] != '-' {
				depth--
			}
		}
	}
	return list, "", false
}

// packageNames names each package of external views after the last
// element of its import path.
//
// The generated file imports them beside its own imports, so no name may
// repeat another import or the generated package's name, or shadow a
// predeclared identifier.
func packageNames(packageName, importPath string, externs map[string]string) (map[string]string, error) {
	taken := map[string]string{
		packageName: "the generated package",
		"shm":       "the shared memory package",
		"unsafe":    "unsafe",
	}
	names := map[string]string{}
	paths := slices.Sorted(maps.Values(externs))
	for _, path := range slices.Compact(paths) {
		if path == importPath {
			return nil, fmt.Errorf("%w: %s is the generated package", errExternalPackage, path)
		}
		name := path[strings.LastIndexByte(path, '/')+1:]
		if !token.IsIdentifier(name) || name == "_" || name == "init" {
			return nil, fmt.Errorf("%w: %s has no usable Go import name", errExternalPackage, path)
		}
		if types.Universe.Lookup(name) != nil {
			return nil, fmt.Errorf("%w: %s takes the predeclared name %s", errExternalPackage, path, name)
		}
		if owner, ok := taken[name]; ok {
			return nil, fmt.Errorf("%w: %s takes the name %s of %s", errExternalPackage, path, name, owner)
		}
		taken[name] = path
		names[path] = name
	}
	return names, nil
}

// frontend resolves and validates source definitions before storage lowering.
type frontend interface {
	Load(roots, constants []string) (*typeGraph, error)
}

// run generates the views of the roots from the binary's DWARF and writes
// them, leaving the previous outputs on any failure.
func run(options options, roots []string) error {
	binary, packageName, importPath := options.Binary, options.PackageName, options.ImportPath
	output, testOutput := options.Output, options.TestOutput
	if testOutput != "" && importPath == "" {
		return fmt.Errorf("-test needs -import")
	}
	for field, binding := range options.Bindings {
		if binding.Release && binding.Root == "" {
			return fmt.Errorf("%w: -release %s needs a registration", errInvalidRootName, field)
		}
		if binding.Suffix == "" {
			continue
		}
		if binding.Root == "" || testOutput == "" {
			return fmt.Errorf("%w: -suffix %s needs a registration and -test", errInvalidRootName, field)
		}
		if binding.Release != (binding.SuffixMode != "") {
			return fmt.Errorf("%w: -suffix %s needs a plain or release mode exactly when using -release", errInvalidRootName, field)
		}
	}
	file, err := elf.Open(binary)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := file.DWARF()
	if err != nil {
		return fmt.Errorf("read DWARF of %s: %w", binary, err)
	}
	// The layout depends on the target (cache-line size, alignment), so
	// views apply only to the architecture of the binary they come from.
	goarch, ok := map[elf.Machine]string{
		elf.EM_X86_64:  "amd64",
		elf.EM_AARCH64: "arm64",
	}[file.Machine]
	if !ok {
		return fmt.Errorf("%s: unsupported machine %v", binary, file.Machine)
	}
	buildConstraint := "//go:build linux && " + goarch
	if options.Tag != "" {
		expr, err := constraint.Parse("//go:build " + options.Tag)
		tag, ok := expr.(*constraint.TagExpr)
		if err != nil || !ok || tag.Tag != options.Tag {
			return fmt.Errorf("invalid Go build tag %q", options.Tag)
		}
		buildConstraint += " && " + options.Tag
	}

	var input frontend
	switch options.Language {
	case "", "c":
		if len(options.Bindings) != 0 || len(options.Binders) != 0 {
			return fmt.Errorf("-module, -object, -release and -bind require -language rust")
		}
		input, err = newCFrontend(data, file.ByteOrder, options)
	case "rust":
		input, err = newRustFrontend(file, data, options)
	default:
		return fmt.Errorf("unsupported language %q", options.Language)
	}
	if err != nil {
		return err
	}
	schema, err := input.Load(roots, options.Constants)
	if err != nil {
		return err
	}
	schema.Binders = options.Binders
	emitter, err := newGoEmitter(schema, packageName, importPath)
	if err != nil {
		return err
	}
	source, test, err := emitter.Generate(packageName, importPath, filepath.Base(binary), buildConstraint, testOutput != "")
	if err != nil {
		return err
	}
	return writeOutputs(output, source, testOutput, test)
}

// writeOutputs restores the previous view if replacing its test fails.
func writeOutputs(output string, source []byte, testOutput string, test []byte) error {
	directory, err := os.Open(filepath.Dir(output))
	if err != nil {
		return err
	}
	defer directory.Close()
	// Concurrent generators for the same view must finish or roll back
	// their writes before another one takes a snapshot.
	if err := syscall.Flock(int(directory.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if testOutput != "" && filepath.Base(output) == filepath.Base(testOutput) {
		viewDir, err := directory.Stat()
		if err != nil {
			return err
		}
		testDir, err := os.Stat(filepath.Dir(testOutput))
		if err != nil {
			return err
		}
		if os.SameFile(viewDir, testDir) {
			return fmt.Errorf("-out and -test name the same file: %s", output)
		}
	}
	viewTemp, err := stageFile(output, source)
	if err != nil {
		return err
	}
	if viewTemp != "" {
		defer os.Remove(viewTemp)
	}
	testTemp, err := stageFile(testOutput, test)
	if err != nil {
		return err
	}
	if testTemp == "" {
		if viewTemp == "" {
			return nil
		}
		return os.Rename(viewTemp, output)
	}
	defer os.Remove(testTemp)
	if viewTemp == "" {
		return os.Rename(testTemp, testOutput)
	}

	backup := viewTemp + ".old"
	err = os.Link(output, backup)
	existed := err == nil
	if !existed && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(viewTemp, output); err != nil {
		if existed {
			os.Remove(backup)
		}
		return err
	}
	if err := os.Rename(testTemp, testOutput); err != nil {
		if existed {
			return errors.Join(err, os.Rename(backup, output))
		}
		return errors.Join(err, os.Remove(output))
	}
	if existed {
		return os.Remove(backup)
	}
	return nil
}

// stageFile prepares a complete replacement next to its destination.
// An omitted or unchanged output needs no temporary file.
func stageFile(path string, data []byte) (name string, err error) {
	if path == "" {
		return "", nil
	}
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, data) {
			return "", nil
		}
	}
	// A dot-prefixed temporary file is one the Go tools never read.
	temporary, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.Remove(temporary.Name())
		}
	}()
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return "", err
	}
	if err := temporary.Chmod(0o644); err != nil {
		temporary.Close()
		return "", err
	}
	if err := temporary.Close(); err != nil {
		return "", err
	}
	return temporary.Name(), nil
}
