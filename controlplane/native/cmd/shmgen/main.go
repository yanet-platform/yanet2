// Command shmgen generates Go views of the C structures YANET keeps in
// shared memory, from the DWARF of a built binary.
//
// The layout is read from what the compiler emitted for the binary: each
// field of a view sits at the offset the C compiler chose, gaps become
// explicit padding, and every definition the binary carries of one
// structure must agree. A generated test pins each size and offset, so a
// view the Go compiler lays out differently fails before it touches
// shared memory. The build runs it on a binary the meson target
// native-layout compiles from the structures' headers with the project's
// arguments. The structures reach DPDK through pointers only, which the
// views keep opaque, so DPDK's headers take no part in their layouts.
//
// The enumerators of the enumerations named as constants become typed
// unsigned Go constants as wide as their enumeration, so values the headers
// define come from the same compilation as the views.
//
// A structure named as external is one another package already has a view
// of: fields of its type take that view, named after the last element of
// the package's import path, and what only it reaches gets no view here.
// The generated test pins that view, and each view of that package it
// holds, field by field against the binary's definition, as it pins its
// own views, and pins the Go type of each such field but a pointer, and
// the type and the enumerator values of each enumeration it holds, so
// -extern needs -test.
//
// Usage:
//
//	shmgen -binary build/controlplane/native/layout/native-layout-types \
//		-package layout -import <package path> -out layout.go \
//		-test layout_test.go -local dp_worker.rx_count \
//		-relative module_ectx.abs_runtime_counter_storages \
//		-extern <package path>:cp_module,lpm \
//		-constants native_layout_u64 cp_config dp_config ...
package main

import (
	"bytes"
	"debug/dwarf"
	"debug/elf"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

func main() {
	binary := flag.String("binary", "", "ELF file with DWARF")
	packageName := flag.String("package", "layout", "Go package name")
	importPath := flag.String("import", "", "import path of the package, for the test")
	output := flag.String("out", "", "Go file to write")
	testOutput := flag.String("test", "", "Go test file to write")
	locals := flag.String("local", "",
		"comma-separated struct.field pointers that hold a process-local address")
	relatives := flag.String("relative", "",
		"comma-separated struct.field pointers to pointers that C stores relative to absolute elements")
	constants := flag.String("constants", "",
		"comma-separated enums whose enumerators become typed unsigned constants")
	externs := map[string]string{}
	flag.Func("extern", "PACKAGE:STRUCT,... structures whose views that package declares; repeatable",
		func(value string) error {
			return addExterns(externs, value)
		},
	)
	flag.Parse()

	if *binary == "" || *output == "" || (flag.NArg() == 0 && *constants == "") {
		fmt.Fprintln(os.Stderr, "usage: shmgen -binary FILE -out FILE [-test FILE -import PATH] "+
			"[-local STRUCT.FIELD,...] [-relative STRUCT.FIELD,...] [-extern PACKAGE:STRUCT,...] "+
			"[-constants ENUM,...] [STRUCT...]",
		)
		os.Exit(2)
	}
	options := options{
		Binary:      *binary,
		PackageName: *packageName,
		ImportPath:  *importPath,
		Output:      *output,
		TestOutput:  *testOutput,
		Locals:      map[string]bool{},
		Relatives:   map[string]bool{},
		Externs:     externs,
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
	// constants.
	Constants []string
	// Externs maps each structure another package has a view of to that
	// package's import path.
	Externs map[string]string
}

var (
	errDisagree          = errors.New("definitions disagree")
	errExternalPackage   = errors.New("external package")
	errExternalUndefined = errors.New("external structure without a definition")
	errExternalRoot      = errors.New("external structure named as a root")
	errExternalUnreached = errors.New("external structures no view reaches")
	errExternalUntested  = errors.New("external views without a layout test")
)

// addExterns records the structures of one PACKAGE:STRUCT,... value.
func addExterns(externs map[string]string, value string) error {
	path, names, ok := strings.Cut(value, ":")
	if !ok || path == "" || names == "" {
		return fmt.Errorf("%w: %q is no PACKAGE:STRUCT,... list", errExternalPackage, value)
	}
	for name := range strings.SplitSeq(names, ",") {
		if name == "" {
			return fmt.Errorf("%w: %q names an empty structure", errExternalPackage, value)
		}
		if previous, ok := externs[name]; ok {
			return fmt.Errorf("%w: struct %s is named for %s and %s", errExternalPackage, name, previous, path)
		}
		externs[name] = path
	}
	return nil
}

// packageNames names each package of external views after the last
// element of its import path, and returns the name the generated test
// gives the generated package.
//
// No two packages either generated file imports may share a name, so the
// test names the generated package after itself when an external package
// takes the name it gives it otherwise.
func packageNames(packageName string, externs map[string]string) (map[string]string, string, error) {
	taken := map[string]string{
		packageName: "the generated package",
		"shm":       "the shared memory package",
		"unsafe":    "unsafe",
		"testing":   "testing",
		"require":   "require",
	}
	names := map[string]string{}
	paths := slices.Sorted(maps.Values(externs))
	for _, path := range slices.Compact(paths) {
		name := path[strings.LastIndexByte(path, '/')+1:]
		if !token.IsIdentifier(name) {
			return nil, "", fmt.Errorf("%w: %s ends in no Go name", errExternalPackage, path)
		}
		if owner, ok := taken[name]; ok {
			return nil, "", fmt.Errorf("%w: %s takes the name %s of %s", errExternalPackage, path, name, owner)
		}
		taken[name] = path
		names[path] = name
	}
	self := "layout"
	if _, ok := taken[self]; ok && packageName != self {
		self = packageName
	}
	return names, self, nil
}

func run(options options, roots []string) error {
	binary, packageName, importPath := options.Binary, options.PackageName, options.ImportPath
	output, testOutput := options.Output, options.TestOutput
	if testOutput != "" && importPath == "" {
		return fmt.Errorf("-test needs -import")
	}
	// Only the test pins an external view against the binary.
	if len(options.Externs) > 0 && testOutput == "" {
		return fmt.Errorf("%w: -extern needs -test", errExternalUntested)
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
	constraint := "//go:build linux && " + goarch

	m, err := newGenerator(data, file.ByteOrder, options.Locals, options.Relatives)
	if err != nil {
		return err
	}
	m.externs = options.Externs
	m.packages, m.self, err = packageNames(packageName, options.Externs)
	if err != nil {
		return err
	}
	if err := m.addExterns(); err != nil {
		return err
	}
	for _, root := range roots {
		if err := m.addRoot(root); err != nil {
			return err
		}
	}
	if err := m.drain(); err != nil {
		return err
	}
	if err := m.checkKeys(); err != nil {
		return err
	}
	if err := m.checkExterns(); err != nil {
		return err
	}
	for _, constant := range options.Constants {
		if err := m.addConstants(constant); err != nil {
			return err
		}
	}

	if err := m.checkNames(); err != nil {
		return err
	}

	source, err := m.render(packageName, filepath.Base(binary), constraint)
	if err != nil {
		return err
	}
	var test []byte
	if testOutput != "" {
		test, err = m.renderTest(packageName, importPath, filepath.Base(binary), constraint)
		if err != nil {
			return err
		}
	}
	return writeOutputs(output, source, testOutput, test)
}

// checkNames fails on an enumerator constant that takes the name of a
// view; two Go declarations of one name would not compile.
func (m *generator) checkNames() error {
	var collisions []string
	for _, name := range sortedKeys(m.constants) {
		if _, ok := m.views[name]; ok {
			collisions = append(collisions, name)
		}
	}
	if len(collisions) > 0 {
		return fmt.Errorf("enumerator constants take view names: %s", strings.Join(collisions, ", "))
	}
	return nil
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

// check is one size or offset the generated test pins.
type check struct {
	Name       string
	Expression string
	Want       int64
}

// typedConstant is one enumerator generated as a typed unsigned constant.
type typedConstant struct {
	Name  string
	Type  string
	Value uint64
}

// enumerator is one enumerator of an external enumeration the generated
// test pins: the constant of the other package and the value the binary
// gave it, converted to that package's enumeration.
type enumerator struct {
	Constant string
	Want     string
}

// view is the Go source of one generated type.
type view struct {
	Source string
}

type generator struct {
	data *dwarf.Data
	// definitions holds every complete definition of a named structure
	// or union, by tag name.
	definitions map[string][]dwarf.Offset
	// names maps a DWARF type to the Go type generated for it.
	names map[dwarf.Type]string
	// views holds the generated types by Go name.
	views map[string]*view
	// constants holds the enumerators, by Go name.
	constants map[string]string
	// typedConstants holds the enumerators of the enumerations named as
	// constants, in the order they were named.
	typedConstants []typedConstant
	// enums holds both definitions and forward declarations by tag name.
	enums map[string][]*dwarf.EnumType
	// signedEnums holds known signedness, including information from
	// compatible declarations in other units.
	signedEnums map[*dwarf.EnumType]bool
	// atomics maps each _Atomic type to the type it qualifies, which
	// debug/dwarf does not resolve.
	atomics map[dwarf.Type]dwarf.Type
	queue   []pending
	checks  []check
	// methods holds the accessors of flexible array members.
	methods []string
	// pins holds the declarations that pin the Go type of each field of
	// the external views.
	pins []string
	// enumerators holds the enumerators of the external views'
	// enumerations.
	enumerators []enumerator
	// namedTypes holds the first DWARF type queued under each Go name.
	namedTypes map[string]dwarf.Type
	// conflicts collects Go names whose C types disagree.
	conflicts []string
	// locals holds the struct.field pointers that hold a process-local
	// address.
	locals map[string]bool
	// relatives holds the struct.field pointers to pointers C stores
	// relative while their elements stay absolute.
	relatives map[string]bool
	// matched holds the local and relative struct.field keys a view
	// field took.
	matched map[string]bool
	// externs maps each structure another package has a view of to that
	// package's import path.
	externs map[string]string
	// packages names the packages of external views by import path.
	packages map[string]string
	// self is the name the generated test gives the package of the views
	// generated.
	self string
	// owner is the import path of the other package whose views an
	// external generator generates, empty for the generated package.
	owner string
	// reached holds the external structures a view field took.
	reached map[string]bool
}

// pending is a type waiting to be generated.
type pending struct {
	Name string
	Type dwarf.Type
}

func newGenerator(data *dwarf.Data, order binary.ByteOrder, locals, relatives map[string]bool) (*generator, error) {
	m := &generator{
		data:        data,
		locals:      locals,
		relatives:   relatives,
		matched:     map[string]bool{},
		reached:     map[string]bool{},
		definitions: map[string][]dwarf.Offset{},
		names:       map[dwarf.Type]string{},
		views:       map[string]*view{},
		constants:   map[string]string{},
		atomics:     map[dwarf.Type]dwarf.Type{},
		namedTypes:  map[string]dwarf.Type{},

		enums:       map[string][]*dwarf.EnumType{},
		signedEnums: map[*dwarf.EnumType]bool{},
	}
	// debug/dwarf drops whether a zero bit offset was present. Match the
	// original member entry to its field while that distinction is known.
	type parent struct {
		Offset  dwarf.Offset
		Members int
	}
	var parents []parent
	reader := data.Reader()
	for {
		entry, err := reader.Next()
		if err != nil {
			return nil, err
		}
		if entry == nil {
			break
		}
		if entry.Tag == 0 {
			if len(parents) == 0 {
				return nil, fmt.Errorf("unexpected end of DWARF children at %#x", entry.Offset)
			}
			parents = parents[:len(parents)-1]
			continue
		}
		if entry.Tag == dwarf.TagMember && len(parents) != 0 {
			owner := &parents[len(parents)-1]
			if offset, ok := entry.Val(dwarf.AttrBitOffset).(int64); ok {
				if err := m.normalizeBitOffset(owner.Offset, owner.Members, offset, order); err != nil {
					return nil, err
				}
			}
			owner.Members++
		}
		if entry.Children {
			parents = append(parents, parent{Offset: entry.Offset})
		}
		if entry.Tag == dwarf.TagAtomicType {
			if err := m.addAtomic(entry); err != nil {
				return nil, err
			}
			continue
		}
		if entry.Tag == dwarf.TagEnumerationType {
			if err := m.addEnum(entry); err != nil {
				return nil, err
			}
			continue
		}
		if entry.Tag != dwarf.TagStructType && entry.Tag != dwarf.TagUnionType {
			continue
		}
		name, _ := entry.Val(dwarf.AttrName).(string)
		declaration, _ := entry.Val(dwarf.AttrDeclaration).(bool)
		if name == "" || declaration {
			continue
		}
		m.definitions[name] = append(m.definitions[name], entry.Offset)
	}
	return m, nil
}

// normalizeBitOffset converts the legacy offset from the high end of a
// storage unit to the bit position from the start of the structure.
func (m *generator) normalizeBitOffset(owner dwarf.Offset, member int, offset int64, order binary.ByteOrder) error {
	typ, err := m.data.Type(owner)
	if err != nil {
		return err
	}
	structure, ok := typ.(*dwarf.StructType)
	if !ok || member >= len(structure.Field) {
		return fmt.Errorf("invalid bit-field member %d at %#x", member, owner)
	}
	field := structure.Field[member]
	if order == binary.LittleEndian {
		size := field.ByteSize
		if size == 0 {
			size = field.Type.Size()
		}
		offset = size*8 - offset - field.BitSize
	}
	field.DataBitOffset = field.ByteOffset*8 + offset
	field.ByteOffset, field.BitOffset = 0, 0
	return nil
}

// addAtomic records the type an _Atomic qualifier applies to.
//
// debug/dwarf caches types by offset, so a field typed by this qualifier
// refers to the same value as the key.
func (m *generator) addAtomic(entry *dwarf.Entry) error {
	underlying, ok := entry.Val(dwarf.AttrType).(dwarf.Offset)
	if !ok {
		return nil
	}
	atomicType, err := m.data.Type(entry.Offset)
	if err != nil {
		return err
	}
	typ, err := m.data.Type(underlying)
	if err != nil {
		return err
	}
	m.atomics[atomicType] = typ
	return nil
}

// addEnum indexes a named enumeration and records whether its underlying
// type is signed.
func (m *generator) addEnum(entry *dwarf.Entry) error {
	typ, err := m.data.Type(entry.Offset)
	if err != nil {
		return err
	}
	enumType, ok := typ.(*dwarf.EnumType)
	if !ok {
		return nil
	}
	// Some producers record an integer encoding on the enumeration itself.
	const (
		encodingSigned       = 0x05
		encodingSignedChar   = 0x06
		encodingUnsigned     = 0x07
		encodingUnsignedChar = 0x08
	)
	encoding, _ := entry.Val(dwarf.AttrEncoding).(int64)
	switch encoding {
	case encodingSigned, encodingSignedChar:
		m.signedEnums[enumType] = true
	case encodingUnsigned, encodingUnsignedChar:
		m.signedEnums[enumType] = false
	}
	if underlying, ok := entry.Val(dwarf.AttrType).(dwarf.Offset); ok {
		base, err := m.data.Type(underlying)
		if err != nil {
			return err
		}
		switch m.resolved(base).(type) {
		case *dwarf.IntType, *dwarf.CharType:
			m.signedEnums[enumType] = true
		case *dwarf.UintType, *dwarf.UcharType:
			m.signedEnums[enumType] = false
		}
	}
	if enumType.EnumName != "" {
		m.enums[enumType.EnumName] = append(m.enums[enumType.EnumName], enumType)
	}
	return nil
}

// addConstants generates an enumeration's enumerators as unsigned constants
// of its size.
//
// Every definition of the enumeration in the binary must agree. An
// enumerator's constant is named after it less the prefix it shares
// with its enumeration's name: in enum native_layout_u32, the enumerator
// native_layout_module_ABI_version becomes ModuleABIVersion.
func (m *generator) addConstants(name string) error {
	first, err := m.enumDefinition(name)
	if err != nil {
		return err
	}
	if first == nil || len(first.Val) == 0 {
		return fmt.Errorf("enum %s: no definition in the binary", name)
	}
	if m.enumSigned(first) {
		return fmt.Errorf("enum %s: signed, by its underlying type or a negative enumerator", name)
	}
	if !slices.Contains([]int64{1, 2, 4, 8}, first.ByteSize) {
		return fmt.Errorf("enum %s: %d bytes is no integer size", name, first.ByteSize)
	}
	goType := integer(first.ByteSize, false)
	for _, value := range first.Val {
		constant := camel(enumeratorStem(name, value.Name))
		if constant == "" {
			return fmt.Errorf("enum %s: enumerator %s names no constant", name, value.Name)
		}
		_, taken := m.constants[constant]
		_, isView := m.views[constant]
		if taken || isView || slices.ContainsFunc(m.typedConstants, func(other typedConstant) bool {
			return other.Name == constant
		}) {
			return fmt.Errorf("enum %s: enumerator %s: %s is taken", name, value.Name, constant)
		}
		unsigned, err := unsignedValue(value.Val, first.ByteSize)
		if err != nil {
			return fmt.Errorf("enum %s: enumerator %s: %w", name, value.Name, err)
		}
		m.typedConstants = append(m.typedConstants, typedConstant{Name: constant, Type: goType, Value: unsigned})
	}
	return nil
}

// enumDefinition reconciles the integer representation and enumerators
// recorded in different compilation units.
//
// A forward declaration can supply a width or signedness while omitting
// the enumerators. Only the properties present in both units must agree.
func (m *generator) enumDefinition(name string) (*dwarf.EnumType, error) {
	return m.reconcileEnums(name, m.enums[name])
}

func (m *generator) reconcileEnums(name string, entries []*dwarf.EnumType) (*dwarf.EnumType, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	label := "enum " + name
	if name == "" {
		label = "anonymous enum"
	}
	disagreement := func(first, other *dwarf.EnumType) error {
		return fmt.Errorf("%s: definitions disagree:\n%s\n%s", label, m.enumSignature(first), m.enumSignature(other))
	}
	var sized, signed, complete *dwarf.EnumType
	for _, entry := range entries {
		if entry.EnumName != entries[0].EnumName {
			return nil, disagreement(entries[0], entry)
		}
		if entry.ByteSize > 0 {
			if sized != nil && sized.ByteSize != entry.ByteSize {
				return nil, disagreement(sized, entry)
			}
			sized = entry
		}
		if sign, known := m.signedEnums[entry]; known {
			if signed != nil && m.signedEnums[signed] != sign {
				return nil, disagreement(signed, entry)
			}
			signed = entry
		}
		if len(entry.Val) != 0 {
			if complete != nil && complete.String() != entry.String() {
				return nil, disagreement(complete, entry)
			}
			complete = entry
		}
	}
	if sized == nil || (complete == nil && signed == nil) {
		return nil, fmt.Errorf("%s: incomplete integer representation in the binary", label)
	}
	if complete == nil {
		complete = sized
	}
	for _, entry := range entries {
		entry.ByteSize = sized.ByteSize
		if signed != nil {
			m.signedEnums[entry] = m.signedEnums[signed]
		}
	}
	return complete, nil
}

func (m *generator) enumSignature(typ *dwarf.EnumType) string {
	sign := "unknown signedness"
	if m.signedEnums[typ] {
		sign = "signed"
	} else if _, known := m.signedEnums[typ]; known {
		sign = "unsigned"
	}
	return fmt.Sprintf("size %d %s %s", typ.ByteSize, sign, typ)
}

// enumView selects the complete enumeration when another unit defines it.
func (m *generator) enumView(typ *dwarf.EnumType) *dwarf.EnumType {
	full, err := m.enumDefinition(typ.EnumName)
	if err != nil {
		m.conflicts = append(m.conflicts, err.Error())
	} else if full != nil {
		return full
	}
	return typ
}

// enumeratorStem returns an enumerator's name less the prefix, up to an
// underscore, it shares with its enumeration's name.
func enumeratorStem(enumName, enumerator string) string {
	prefix := enumName + "_"
	shared := 0
	for shared < len(prefix) && shared < len(enumerator) && prefix[shared] == enumerator[shared] {
		shared++
	}
	return enumerator[strings.LastIndexByte(enumerator[:shared], '_')+1:]
}

// unsignedValue returns an enumerator's value as an unsigned integer of
// size bytes.
//
// debug/dwarf reads every value as an int64: a 64-bit value with its top
// bit set comes back negative, and a narrower one may come back with its
// sign extended; both are the same bits.
func unsignedValue(value, size int64) (uint64, error) {
	bits := uint(size * 8)
	unsigned := uint64(value)
	if bits >= 64 {
		return unsigned, nil
	}
	if high := unsigned >> bits; high != 0 && high != 1<<(64-bits)-1 {
		return 0, fmt.Errorf("value %d does not fit %d bytes", value, size)
	}
	return unsigned & (1<<bits - 1), nil
}

// checkKeys fails on a local or relative struct.field key no view field took.
//
// A renamed field or structure would otherwise leave a pointer silently
// typed as a shared one.
func (m *generator) checkKeys() error {
	var unmatched []string
	for _, keys := range []struct {
		Flag string
		Keys map[string]bool
	}{{"-local", m.locals}, {"-relative", m.relatives}} {
		for _, key := range sortedKeys(keys.Keys) {
			if !m.matched[key] {
				unmatched = append(unmatched, keys.Flag+" "+key)
			}
		}
	}
	if len(unmatched) > 0 {
		return fmt.Errorf("keys match no field of the views:\n%s", strings.Join(unmatched, "\n"))
	}
	return nil
}

// addExterns pins the layout of each external view, and of each view of
// that package it holds, against the binary's one definition of its
// structure.
//
// The other package names its views and their fields as views here are
// named, so the test reaches every field by name and pins it as it pins
// the fields of its own views, its Go type but that of a pointer, and the
// value of each enumerator of an enumeration it holds. A structure of a
// third package such a view holds must be named as external too, and a
// flexible array of it the other package names local must be named local
// here.
func (m *generator) addExterns() error {
	for _, path := range slices.Sorted(maps.Keys(m.packages)) {
		if err := m.addExternalViews(path, m.externalGenerator(path)); err != nil {
			return err
		}
	}
	return nil
}

// addExternalViews pins the external views of the package of that import
// path with the checks of the generator of that package's views.
func (m *generator) addExternalViews(path string, other *generator) error {
	for _, name := range sortedKeys(m.externs) {
		if m.externs[name] != path {
			continue
		}
		typ, err := m.definition(name)
		if err != nil {
			return fmt.Errorf("external %w", err)
		}
		if typ == nil {
			return fmt.Errorf("%w: struct %s", errExternalUndefined, name)
		}
		view := m.external(name)
		m.checks = append(m.checks, check{
			Name: view + " align", Expression: "unsafe.Alignof(" + view + "{})", Want: m.goAlign(typ),
		})
		other.named(typ, camel(name))
	}
	if err := other.drain(); err != nil {
		return fmt.Errorf("external views of %s: %w", path, err)
	}
	m.checks = append(m.checks, other.checks...)
	m.pins = append(m.pins, other.pins...)
	m.enumerators = append(m.enumerators, other.enumerators...)
	return nil
}

// externalGenerator returns a generator of the views of the package of
// that import path, whose checks address them through that package.
//
// It shares what the binary and the flags hold, the local and relative
// keys it matches and the external structures it reaches included; the
// views and checks it generates are its own. It follows no pointer: the
// other package's own flags decide whether it holds a view of the target.
func (m *generator) externalGenerator(path string) *generator {
	return &generator{
		data:        m.data,
		definitions: m.definitions,
		names:       map[dwarf.Type]string{},
		views:       map[string]*view{},
		constants:   map[string]string{},
		enums:       m.enums,
		signedEnums: m.signedEnums,
		atomics:     m.atomics,
		namedTypes:  map[string]dwarf.Type{},
		locals:      m.locals,
		relatives:   m.relatives,
		matched:     m.matched,
		externs:     m.externs,
		packages:    m.packages,
		self:        m.packages[path],
		owner:       path,
		reached:     m.reached,
	}
}

// qualified returns the name of a view as the generated test reaches it:
// after the package that declares it when that is another one.
func (m *generator) qualified(name string) string {
	if m.owner == "" {
		return name
	}
	return m.self + "." + name
}

// external returns the qualified view of an external structure.
func (m *generator) external(name string) string {
	return m.packages[m.externs[name]] + "." + camel(name)
}

// checkExterns fails on an external structure no view field took, so a
// misspelt name does not pass unnoticed.
func (m *generator) checkExterns() error {
	var unreached []string
	for _, name := range sortedKeys(m.externs) {
		if !m.reached[name] {
			unreached = append(unreached, name)
		}
	}
	if len(unreached) > 0 {
		return fmt.Errorf("%w: %s", errExternalUnreached, strings.Join(unreached, ", "))
	}
	return nil
}

// addRoot queues the structure of that tag name, after checking that
// every definition of it in the binary has one layout.
func (m *generator) addRoot(name string) error {
	if _, ok := m.externs[name]; ok {
		return fmt.Errorf("%w: struct %s", errExternalRoot, name)
	}
	typ, err := m.definition(name)
	if err != nil {
		return err
	}
	if typ == nil {
		return fmt.Errorf("struct %s: no definition in the binary", name)
	}
	m.named(typ, camel(name))
	return nil
}

// definition returns the complete definition of a structure or union, or
// nil when the binary has none.
//
// A structure compiled into several units has one definition per unit;
// they must agree field by field, else two parts of the binary disagree
// about the bytes they share.
func (m *generator) definition(name string) (*dwarf.StructType, error) {
	offsets := m.definitions[name]
	if len(offsets) == 0 {
		return nil, nil
	}
	var first *dwarf.StructType
	for _, offset := range offsets {
		typ, err := m.data.Type(offset)
		if err != nil {
			return nil, err
		}
		structType, ok := typ.(*dwarf.StructType)
		if !ok {
			return nil, fmt.Errorf("%s at %#x is %T", name, offset, typ)
		}
		if first == nil {
			first = structType
		} else if err := m.compareStructs(name, first, structType); err != nil {
			return nil, err
		}
	}
	return first, nil
}

func (m *generator) compareStructs(name string, first, other *dwarf.StructType) error {
	var left, right []*dwarf.EnumType
	firstLayout := m.structSignature(first, &left)
	otherLayout := m.structSignature(other, &right)
	if firstLayout != otherLayout || len(left) != len(right) {
		return fmt.Errorf("struct %s: %w:\n%s\n%s", name, errDisagree, firstLayout, otherLayout)
	}
	for idx, enum := range left {
		if _, err := m.reconcileEnums(enum.EnumName, []*dwarf.EnumType{enum, right[idx]}); err != nil {
			return fmt.Errorf("struct %s: definitions disagree: %w", name, err)
		}
	}
	return nil
}

func (m *generator) structSignature(typ *dwarf.StructType, enums *[]*dwarf.EnumType) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "%s %s size %d:", typ.Kind, typ.StructName, typ.ByteSize)
	for _, field := range typ.Field {
		fmt.Fprintf(&builder, " %s@%d/%d+%d:%s",
			field.Name, field.ByteOffset, field.DataBitOffset, field.BitSize, m.fieldSignature(field.Type, enums),
		)
	}
	return builder.String()
}

// fieldSignature records enum leaves in field order so their DWARF
// properties can be reconciled after the enclosing shapes match.
func (m *generator) fieldSignature(typ dwarf.Type, enums *[]*dwarf.EnumType) string {
	var prefix strings.Builder
	sawTypedef := false
	for current := typ; current != nil; {
		if atomic, ok := m.atomics[current]; ok {
			prefix.WriteString("_Atomic ")
			current = atomic
			continue
		}
		switch field := current.(type) {
		case *dwarf.QualType:
			prefix.WriteString(field.Qual + " ")
			current = field.Type
		case *dwarf.TypedefType:
			if !sawTypedef {
				prefix.WriteString(field.Name + " ")
				sawTypedef = true
			}
			current = field.Type
		case *dwarf.PtrType:
			prefix.WriteByte('*')
			current = field.Type
		case *dwarf.ArrayType:
			fmt.Fprintf(&prefix, "[%d]", field.Count)
			current = field.Type
		case *dwarf.EnumType:
			if field.EnumName != "" {
				field = m.enumView(field)
			}
			*enums = append(*enums, field)
			return prefix.String() + "enum " + field.EnumName
		case *dwarf.StructType:
			if field.StructName == "" {
				return prefix.String() + m.structSignature(field, enums)
			}
			return typ.String()
		case *dwarf.CharType, *dwarf.UcharType:
			return fmt.Sprintf("%s%s %T", prefix.String(), field, field)
		default:
			return fmt.Sprintf("%s %s%T/%d", typ, prefix.String(), field, field.Size())
		}
	}
	return typ.String()
}

func (m *generator) drain() error {
	var enums []pending
	for len(m.queue) > 0 {
		next := m.queue[0]
		m.queue = m.queue[1:]
		var err error
		switch typ := next.Type.(type) {
		case *dwarf.StructType:
			err = m.emitStruct(next.Name, typ)
		case *dwarf.EnumType:
			enums = append(enums, next)
		}
		if err != nil {
			return err
		}
	}
	if len(m.conflicts) > 0 {
		slices.Sort(m.conflicts)
		return fmt.Errorf("types disagree between compilation units:\n%s", strings.Join(m.conflicts, "\n"))
	}
	for _, enum := range enums {
		if err := m.emitEnum(enum.Name, enum.Type.(*dwarf.EnumType)); err != nil {
			return err
		}
	}
	return nil
}

// goType returns the Go type a field of that C type is generated as.
//
// It queues the structures and enumerations the type names; context names
// an anonymous structure after the field that holds it.
func (m *generator) goType(typ dwarf.Type, context string) string {
	if atomic, ok := m.atomics[typ]; ok {
		return m.goType(atomic, context)
	}
	switch typ := typ.(type) {
	case *dwarf.QualType:
		return m.goType(typ.Type, context)
	case *dwarf.TypedefType:
		if structType, ok := m.underlying(typ.Type).(*dwarf.StructType); ok && structType.StructName == "" {
			return m.named(structType, camel(typ.Name))
		}
		if enumType, ok := m.underlying(typ.Type).(*dwarf.EnumType); ok && enumType.EnumName == "" {
			return m.named(enumType, camel(typ.Name))
		}
		return m.goType(typ.Type, context)
	case *dwarf.StructType:
		if typ.StructName == "" {
			return m.named(typ, context)
		}
		if path, ok := m.externs[typ.StructName]; ok {
			m.reached[typ.StructName] = true
			if path != m.owner {
				return m.external(typ.StructName)
			}
		}
		if existing, ok := m.names[typ]; ok {
			return m.qualified(existing)
		}
		full, err := m.definition(typ.StructName)
		if err != nil {
			m.conflicts = append(m.conflicts, err.Error())
			return "byte"
		}
		if full == nil {
			// An opaque structure: nothing reads it through a view.
			return "byte"
		}
		return m.named(full, camel(typ.StructName))
	case *dwarf.EnumType:
		if typ.EnumName == "" {
			return integer(typ.ByteSize, m.enumSigned(typ))
		}
		return m.named(m.enumView(typ), camel(typ.EnumName))
	case *dwarf.BoolType:
		return "bool"
	case *dwarf.CharType:
		// Plain char shares the signed encoding where it is signed and
		// stays a byte; only an explicitly signed one is an int8.
		if typ.Name == "signed char" {
			return "int8"
		}
		return "byte"
	case *dwarf.UcharType:
		return "byte"
	case *dwarf.IntType, *dwarf.UintType, *dwarf.FloatType:
		if rawScalar(typ) {
			return fmt.Sprintf("[%d]byte", typ.Size())
		}
		if _, ok := typ.(*dwarf.FloatType); ok {
			return fmt.Sprintf("float%d", typ.Size()*8)
		}
		_, signed := typ.(*dwarf.IntType)
		return integer(typ.Size(), signed)
	case *dwarf.PtrType:
		switch m.resolved(typ.Type).(type) {
		case *dwarf.FuncType:
			return "shm.Local"
		case *dwarf.VoidType, nil:
			return "shm.Ptr[byte]"
		default:
			if m.owner != "" {
				return "shm.Ptr[byte]"
			}
			return "shm.Ptr[" + m.goType(typ.Type, context+"Target") + "]"
		}
	case *dwarf.ArrayType:
		if typ.Count < 0 {
			return "[0]" + m.goType(typ.Type, context+"Element")
		}
		return fmt.Sprintf("[%d]%s", typ.Count, m.goType(typ.Type, context+"Element"))
	case *dwarf.VoidType:
		return "byte"
	default:
		return fmt.Sprintf("[%d]byte", m.size(typ))
	}
}

func (m *generator) named(typ dwarf.Type, name string) string {
	if existing, ok := m.names[typ]; ok {
		return m.qualified(existing)
	}
	m.names[typ] = name
	if previous, ok := m.namedTypes[name]; ok {
		if err := m.compareViews(name, previous, typ); err != nil {
			m.conflicts = append(m.conflicts, err.Error())
		}
		return m.qualified(name)
	}
	m.namedTypes[name] = typ
	m.queue = append(m.queue, pending{Name: name, Type: typ})
	return m.qualified(name)
}

func (m *generator) compareViews(name string, first, other dwarf.Type) error {
	switch first := first.(type) {
	case *dwarf.StructType:
		if current, ok := other.(*dwarf.StructType); ok {
			return m.compareStructs(name, first, current)
		}
	case *dwarf.EnumType:
		if current, ok := other.(*dwarf.EnumType); ok {
			_, err := m.reconcileEnums(name, []*dwarf.EnumType{first, current})
			return err
		}
	}
	return fmt.Errorf("%s names both a structure and an enumeration", name)
}

// fieldType returns the Go type of a structure field, applying what the C
// declarations do not say about pointers.
//
// A process-local pointer, an abs_ one or one named local, is an opaque
// word and must be an 8-byte pointer. A relative one, whatever its name,
// is a pointer to 8-byte pointers C stores relative while its elements
// stay absolute: a relative pointer to opaque words.
func (m *generator) fieldType(typ *dwarf.StructType, field *dwarf.StructField, context string, local, relative bool) (string, error) {
	if !local && !relative && !strings.HasPrefix(field.Name, "abs_") {
		return m.goType(field.Type, context), nil
	}
	pointer, ok := m.resolved(field.Type).(*dwarf.PtrType)
	if !ok || m.size(field.Type) != 8 {
		return "", fmt.Errorf(
			"struct %s: field %s is local or relative but no 8-byte pointer",
			typ.StructName, field.Name,
		)
	}
	if !relative {
		return "shm.Local", nil
	}
	if !m.isPointer(pointer.Type) {
		return "", fmt.Errorf(
			"struct %s: field %s is relative but no pointer to 8-byte pointers",
			typ.StructName, field.Name,
		)
	}
	return "shm.Ptr[shm.Local]", nil
}

// isPointer reports whether a C type is an 8-byte pointer.
func (m *generator) isPointer(typ dwarf.Type) bool {
	_, ok := m.resolved(typ).(*dwarf.PtrType)
	return ok && m.size(typ) == 8
}

// underlying strips qualifiers, _Atomic included: they change how C
// accesses a value, not its layout.
func (m *generator) underlying(typ dwarf.Type) dwarf.Type {
	for {
		if qualified, ok := typ.(*dwarf.QualType); ok {
			typ = qualified.Type
			continue
		}
		if atomic, ok := m.atomics[typ]; ok {
			typ = atomic
			continue
		}
		return typ
	}
}

// resolved strips qualifiers and typedefs.
func (m *generator) resolved(typ dwarf.Type) dwarf.Type {
	for {
		typ = m.underlying(typ)
		typedef, ok := typ.(*dwarf.TypedefType)
		if !ok {
			return typ
		}
		typ = typedef.Type
	}
}

// isAtomic reports whether C reads and writes the type atomically.
func (m *generator) isAtomic(typ dwarf.Type) bool {
	for {
		if _, ok := m.atomics[typ]; ok {
			return true
		}
		switch next := typ.(type) {
		case *dwarf.QualType:
			typ = next.Type
		case *dwarf.TypedefType:
			typ = next.Type
		default:
			return false
		}
	}
}

// size returns the size of a C type, which debug/dwarf leaves unknown
// for _Atomic types and the arrays and typedefs built on them.
func (m *generator) size(typ dwarf.Type) int64 {
	switch typ := m.resolved(typ).(type) {
	case *dwarf.EnumType:
		if typ.ByteSize <= 0 && typ.EnumName != "" {
			return m.enumView(typ).ByteSize
		}
		return typ.ByteSize
	case *dwarf.ArrayType:
		if typ.Count < 0 {
			return 0
		}
		return typ.Count * m.size(typ.Type)
	default:
		return typ.Size()
	}
}

// holdsPointer reports whether a C type is a pointer or an array of them.
func (m *generator) holdsPointer(typ dwarf.Type) bool {
	for {
		switch resolved := m.resolved(typ).(type) {
		case *dwarf.PtrType:
			return true
		case *dwarf.ArrayType:
			typ = resolved.Type
		default:
			return false
		}
	}
}

// flexibleArray returns the array for a member omitted from the Go view.
func (m *generator) flexibleArray(typ dwarf.Type) *dwarf.ArrayType {
	if array, ok := m.resolved(typ).(*dwarf.ArrayType); ok && m.size(array) == 0 {
		return array
	}
	return nil
}

func integer(size int64, signed bool) string {
	name := fmt.Sprintf("int%d", size*8)
	if !signed {
		name = "u" + name
	}
	return name
}

// goAlign returns the alignment Go gives the view generated for a C type.
//
// It is at most a word, one for a union kept as raw bytes, and one for a
// structure member that C packed off its natural alignment.
func (m *generator) goAlign(typ dwarf.Type) int64 {
	switch typ := m.resolved(typ).(type) {
	case *dwarf.StructType:
		if typ.Kind == "union" {
			return 1
		}
		align := int64(1)
		for _, field := range typ.Field {
			if field.BitSize != 0 || m.flexibleArray(field.Type) != nil {
				continue
			}
			fieldAlign := m.goAlign(field.Type)
			if field.ByteOffset%fieldAlign != 0 {
				fieldAlign = 1
			}
			align = max(align, fieldAlign)
		}
		return align
	case *dwarf.ArrayType:
		return m.goAlign(typ.Type)
	case *dwarf.PtrType:
		return 8
	case *dwarf.IntType, *dwarf.UintType, *dwarf.FloatType, *dwarf.EnumType:
		if size := m.size(typ); size > 0 && !rawScalar(typ) {
			return min(size, 8)
		}
	}
	return 1
}

// rawScalar reports whether a C scalar has no Go type of its size, as
// __int128, long double or _Float16, and is kept as raw bytes.
func rawScalar(typ dwarf.Type) bool {
	switch typ := typ.(type) {
	case *dwarf.IntType, *dwarf.UintType:
		return !slices.Contains([]int64{1, 2, 4, 8}, typ.Size())
	case *dwarf.FloatType:
		return typ.ByteSize != 4 && typ.ByteSize != 8
	default:
		return false
	}
}

// enumSigned uses the DWARF encoding or underlying integer type when
// known and otherwise infers signedness from a negative enumerator.
func (m *generator) enumSigned(typ *dwarf.EnumType) bool {
	if signed, known := m.signedEnums[typ]; known {
		return signed
	}
	return slices.ContainsFunc(typ.Val, func(value *dwarf.EnumValue) bool {
		return value.Val < 0
	})
}

func (m *generator) emitStruct(name string, typ *dwarf.StructType) error {
	var body strings.Builder
	if typ.Kind == "union" {
		fmt.Fprintf(&body, "// %s is the C union %s; read its members through unsafe.\n",
			name, cName(typ),
		)
		fmt.Fprintf(&body, "type %s struct {\n\traw [%d]byte\n}\n", name, typ.ByteSize)
		m.views[name] = &view{Source: body.String()}
		m.checks = append(m.checks, check{
			Name: m.qualified(name) + " size", Expression: fmt.Sprintf("unsafe.Sizeof(%s.%s{})", m.self, name), Want: typ.ByteSize,
		})
		return nil
	}

	fmt.Fprintf(&body, "// %s is the C struct %s, %d bytes.\n", name, cName(typ), typ.ByteSize)
	fmt.Fprintf(&body, "type %s struct {\n", name)
	cursor := int64(0)
	used := map[string]bool{}
	var accessors []string
	padding := 0
	pad := func(to int64) {
		if to > cursor {
			fmt.Fprintf(&body, "\t_ [%d]byte\n", to-cursor)
			padding++
			cursor = to
		}
	}

	fields := typ.Field
	for idx := 0; idx < len(fields); idx++ {
		field := fields[idx]
		if field.BitSize != 0 {
			// Bit-fields: keep the bytes they occupy as raw storage.
			first := field.DataBitOffset
			if first == 0 && field.ByteOffset != 0 {
				first = field.ByteOffset * 8
			}
			last := first + field.BitSize
			names := []string{field.Name}
			for idx+1 < len(fields) && fields[idx+1].BitSize != 0 {
				idx++
				next := fields[idx]
				end := next.DataBitOffset + next.BitSize
				if end > last {
					last = end
				}
				names = append(names, next.Name)
			}
			start := max(first/8, cursor)
			pad(start)
			size := (last+7)/8 - start
			fieldName := unique(used, fmt.Sprintf("Bits%d", start))
			fmt.Fprintf(&body, "\t%s [%d]byte // bit-fields %s\n", fieldName, size, strings.Join(names, ", "))
			cursor = start + size
			continue
		}

		key := typ.StructName + "." + field.Name
		local, relative := m.locals[key], m.relatives[key]
		if local && relative {
			return fmt.Errorf("struct %s: field %s is both local and relative", typ.StructName, field.Name)
		}
		if local || relative {
			m.matched[key] = true
		}

		offset := field.ByteOffset
		if array := m.flexibleArray(field.Type); array != nil {
			// A flexible array member: no bytes of its own, reached
			// through an accessor sized by the caller.
			//
			// One named local holds the absolute pointers only the
			// dataplane fills and follows, so it gets no accessor.
			if relative {
				return fmt.Errorf(
					"struct %s: field %s is a flexible array but -relative requires a pointer to 8-byte pointers",
					typ.StructName, field.Name,
				)
			}
			if local {
				if !m.isPointer(array.Type) {
					return fmt.Errorf(
						"struct %s: field %s is local but no flexible array of 8-byte pointers",
						typ.StructName, field.Name,
					)
				}
				fmt.Fprintf(&body, "\t// %s: dataplane-owned flexible array at offset %d.\n", field.Name, offset)
				continue
			}
			fmt.Fprintf(&body, "\t// %s: flexible array at offset %d.\n", field.Name, offset)
			element := m.goType(array.Type, name+camel(field.Name)+"Element")
			accessor := camel(field.Name)
			accessors = append(accessors, accessor)
			m.methods = append(m.methods, fmt.Sprintf(
				"// %[1]s returns the first count elements of the flexible array %[4]s.\n"+
					"func (m *%[2]s) %[1]s(count int) []%[3]s {\n"+
					"\treturn unsafe.Slice((*%[3]s)(unsafe.Add(unsafe.Pointer(m), %[5]d)), count)\n}\n",
				accessor, name, element, field.Name, offset,
			))
			// The accessor reads one element past the view.
			//
			// The buffer holds the view and that element, so the address
			// check stays inside one allocation.
			m.checks = append(m.checks, check{
				Name: m.qualified(name) + "." + accessor + " address",
				Expression: fmt.Sprintf("func() uintptr {\n"+
					"\tvar probe *%[3]s.%[1]s\n"+
					"\tbuffer := make([]uint64, (unsafe.Sizeof(%[3]s.%[1]s{})+unsafe.Sizeof(probe.%[2]s(0)[0]))/8+1)\n"+
					"\tview := (*%[3]s.%[1]s)(unsafe.Pointer(&buffer[0]))\n"+
					"\treturn uintptr(unsafe.Pointer(&view.%[2]s(1)[0])) - uintptr(unsafe.Pointer(view))\n"+
					"}()", name, accessor, m.self),
				Want: offset,
			})
			if m.owner != "" && !m.holdsPointer(array.Type) {
				m.pins = append(m.pins, fmt.Sprintf("_ func(*%[1]s, int) []%[2]s = (*%[1]s).%[3]s",
					m.qualified(name), element, accessor,
				))
			}
			continue
		}
		if offset < cursor {
			return fmt.Errorf("struct %s: field %s at %d overlaps the previous one ending at %d",
				name, field.Name, offset, cursor,
			)
		}
		fieldName := camel(field.Name)
		if fieldName == "" {
			fieldName = fmt.Sprintf("Anonymous%d", offset)
		}
		fieldName = unique(used, fieldName)
		goType, err := m.fieldType(typ, field, name+fieldName, local, relative)
		if err != nil {
			return err
		}
		pad(offset)
		comment := ""
		if m.isAtomic(field.Type) {
			comment = " // atomic"
		}
		size := m.size(field.Type)
		if size == 0 && offset > 0 && offset == typ.ByteSize {
			return fmt.Errorf("struct %s: trailing zero-sized field %s would add Go padding", cName(typ), fieldName)
		}
		viewType := goType
		if packed := offset%m.goAlign(field.Type) != 0; packed {
			viewType = fmt.Sprintf("[%d]byte", size)
			fmt.Fprintf(&body, "\t%s %s // packed %s %s\n", fieldName, viewType, field.Name, goType)
		} else {
			fmt.Fprintf(&body, "\t%s %s%s\n", fieldName, goType, comment)
		}
		// The type of a pointer is the other package's flags to choose.
		if m.owner != "" && (viewType != goType || !m.holdsPointer(field.Type)) {
			m.pins = append(m.pins, fmt.Sprintf("_ %s = %s{}.%s", viewType, m.qualified(name), fieldName))
		}
		m.checks = append(m.checks, check{
			Name:       m.qualified(name) + "." + fieldName + " offset",
			Expression: fmt.Sprintf("unsafe.Offsetof(%s.%s{}.%s)", m.self, name, fieldName),
			Want:       offset,
		})
		cursor = offset + size
	}
	if align := m.goAlign(typ); typ.ByteSize%align != 0 {
		return fmt.Errorf("struct %s: size %d is not a multiple of Go alignment %d", cName(typ), typ.ByteSize, align)
	}
	pad(typ.ByteSize)
	body.WriteString("}\n")
	for _, accessor := range accessors {
		if used[accessor] {
			return fmt.Errorf("struct %s: the accessor of a flexible array takes the field name %s", name, accessor)
		}
		used[accessor] = true
	}

	m.views[name] = &view{Source: body.String()}
	m.checks = append(m.checks, check{
		Name: m.qualified(name) + " size", Expression: fmt.Sprintf("unsafe.Sizeof(%s.%s{})", m.self, name), Want: typ.ByteSize,
	})
	return nil
}

func (m *generator) emitEnum(name string, typ *dwarf.EnumType) error {
	signed := m.enumSigned(typ)
	var body strings.Builder
	fmt.Fprintf(&body, "// %s is the C enum %s.\n", name, typ.EnumName)
	fmt.Fprintf(&body, "type %s %s\n", name, integer(typ.ByteSize, signed))
	m.views[name] = &view{Source: body.String()}
	// A pointer conversion builds only between one underlying type.
	if m.owner != "" {
		m.pins = append(m.pins, fmt.Sprintf("_ = (*%s)((*%s)(nil))", integer(typ.ByteSize, signed), m.qualified(name)))
	}
	for _, value := range typ.Val {
		constant := camel(strings.ToLower(value.Name))
		if _, taken := m.constants[constant]; taken {
			return fmt.Errorf("enum %s: enumerator %s: constant %s is taken", typ.EnumName, value.Name, constant)
		}
		literal := strconv.FormatInt(value.Val, 10)
		if !signed {
			unsigned, err := unsignedValue(value.Val, typ.ByteSize)
			if err != nil {
				return fmt.Errorf("enum %s: enumerator %s: %w", typ.EnumName, value.Name, err)
			}
			literal = strconv.FormatUint(unsigned, 10)
		}
		m.constants[constant] = fmt.Sprintf("%s %s = %s", constant, name, literal)
		if m.owner != "" {
			m.enumerators = append(m.enumerators, enumerator{
				Constant: m.qualified(constant),
				Want:     fmt.Sprintf("%s(%s)", m.qualified(name), literal),
			})
		}
	}
	return nil
}

func (m *generator) render(packageName, binary, constraint string) ([]byte, error) {
	var out bytes.Buffer
	fmt.Fprintf(&out, "// Code generated by shmgen from the DWARF of %s. DO NOT EDIT.\n\n", binary)
	fmt.Fprintf(&out, "%s\n\n", constraint)
	fmt.Fprintf(&out, "package %s\n\n", packageName)
	out.WriteString("import (\n\t\"unsafe\"\n\n\t\"github.com/yanet-platform/yanet2/controlplane/native/shm\"\n")
	out.WriteString(m.externalImports())
	out.WriteString(")\n\n")
	if len(m.constants) > 0 {
		names := sortedKeys(m.constants)
		out.WriteString("const (\n")
		for _, name := range names {
			fmt.Fprintf(&out, "\t%s\n", m.constants[name])
		}
		out.WriteString(")\n\n")
	}
	if len(m.typedConstants) > 0 {
		out.WriteString("// Values the headers define, from the same compilation as the views.\n")
		out.WriteString("const (\n")
		for _, constant := range m.typedConstants {
			fmt.Fprintf(&out, "\t%s %s = %#x // %d\n", constant.Name, constant.Type, constant.Value, constant.Value)
		}
		out.WriteString(")\n\n")
	}
	for _, name := range sortedKeys(m.views) {
		out.WriteString(m.views[name].Source)
		out.WriteString("\n")
	}
	slices.Sort(m.methods)
	for _, method := range m.methods {
		out.WriteString(method)
		out.WriteString("\n")
	}
	// Keep the imports used whatever the views hold: a packed field keeps
	// an external view as raw bytes.
	out.WriteString("var (\n\t_ shm.Local\n\t_ = unsafe.Pointer(nil)\n")
	for _, name := range sortedKeys(m.externs) {
		fmt.Fprintf(&out, "\t_ %s\n", m.external(name))
	}
	out.WriteString(")\n")
	return format.Source(out.Bytes())
}

func (m *generator) renderTest(packageName, importPath, binary, constraint string) ([]byte, error) {
	var out bytes.Buffer
	fmt.Fprintf(&out, "// Code generated by shmgen from the DWARF of %s. DO NOT EDIT.\n\n", binary)
	fmt.Fprintf(&out, "%s\n\n", constraint)
	fmt.Fprintf(&out, "package %s_test\n\n", packageName)
	if len(m.checks) == 0 && len(m.typedConstants) == 0 && len(m.enumerators) == 0 {
		return format.Source(out.Bytes())
	}
	unsafeImport := ""
	if len(m.checks) > 0 {
		unsafeImport = "\t\"unsafe\"\n"
	}
	layoutImport := strconv.Quote(importPath)
	if packageName != "layout" {
		layoutImport = m.self + " " + layoutImport
	}
	fmt.Fprintf(&out, "import (\n\t\"testing\"\n%s\n\t\"github.com/stretchr/testify/require\"\n\n\t%s\n%s)\n\n",
		unsafeImport, layoutImport, m.externalImports(),
	)
	if len(m.pins) > 0 {
		out.WriteString("// The fields and enumerations of the external views have the Go types\n")
		out.WriteString("// of the C types the compiler gave them.\n")
		out.WriteString("var (\n")
		for _, pin := range m.pins {
			fmt.Fprintf(&out, "\t%s\n", pin)
		}
		out.WriteString(")\n\n")
	}
	if len(m.checks) > 0 {
		out.WriteString("// Test_Layout_MatchesDWARF verifies that every view has the size and\n")
		out.WriteString("// field offsets the C compiler gave its structure.\n")
		out.WriteString("func Test_Layout_MatchesDWARF(t *testing.T) {\n")
		out.WriteString("\tcases := []struct {\n\t\tname string\n\t\tgot  uintptr\n\t\twant uintptr\n\t}{\n")
		for _, check := range m.checks {
			fmt.Fprintf(&out, "\t\t{%q, %s, %d},\n", check.Name, check.Expression, check.Want)
		}
		out.WriteString("\t}\n\tfor _, tc := range cases {\n")
		out.WriteString("\t\tt.Run(tc.name, func(t *testing.T) {\n\t\t\trequire.Equal(t, tc.want, tc.got)\n\t\t})\n\t}\n}\n")
	}
	if len(m.typedConstants) > 0 {
		out.WriteString("\n// Test_Layout_ConstantsMatchDWARF verifies that every constant has the\n")
		out.WriteString("// type and the value its enumerator has in the DWARF.\n")
		out.WriteString("func Test_Layout_ConstantsMatchDWARF(t *testing.T) {\n")
		out.WriteString("\tcases := []struct {\n\t\tname string\n\t\tgot  any\n\t\twant any\n\t}{\n")
		for _, constant := range m.typedConstants {
			fmt.Fprintf(&out, "\t\t{%q, %s.%s, %s(%#x)},\n", constant.Name, m.self, constant.Name, constant.Type, constant.Value)
		}
		out.WriteString("\t}\n\tfor _, tc := range cases {\n")
		out.WriteString("\t\tt.Run(tc.name, func(t *testing.T) {\n\t\t\trequire.Equal(t, tc.want, tc.got)\n\t\t})\n\t}\n}\n")
	}
	if len(m.enumerators) > 0 {
		out.WriteString("\n// Test_Layout_EnumeratorsMatchDWARF verifies that every enumerator of the\n")
		out.WriteString("// external views has the value the C compiler gave it.\n")
		out.WriteString("func Test_Layout_EnumeratorsMatchDWARF(t *testing.T) {\n")
		out.WriteString("\tcases := []struct {\n\t\tname string\n\t\tgot  any\n\t\twant any\n\t}{\n")
		for _, enumerator := range m.enumerators {
			fmt.Fprintf(&out, "\t\t{%q, %s, %s},\n", enumerator.Constant, enumerator.Constant, enumerator.Want)
		}
		out.WriteString("\t}\n\tfor _, tc := range cases {\n")
		out.WriteString("\t\tt.Run(tc.name, func(t *testing.T) {\n\t\t\trequire.Equal(t, tc.want, tc.got)\n\t\t})\n\t}\n}\n")
	}
	return format.Source(out.Bytes())
}

// externalImports returns the import lines of the packages of external
// views, each under its name.
func (m *generator) externalImports() string {
	var imports strings.Builder
	for _, path := range slices.Sorted(maps.Keys(m.packages)) {
		fmt.Fprintf(&imports, "\t%s %q\n", m.packages[path], path)
	}
	return imports.String()
}

func sortedKeys[V any](values map[string]V) []string {
	return slices.Sorted(maps.Keys(values))
}

func unique(used map[string]bool, name string) string {
	candidate := name
	for idx := 2; used[candidate]; idx++ {
		candidate = fmt.Sprintf("%s%d", name, idx)
	}
	used[candidate] = true
	return candidate
}

func cName(typ *dwarf.StructType) string {
	if typ.StructName == "" {
		return "(anonymous)"
	}
	return typ.StructName
}

// camel turns a C identifier into an exported Go one: cp_config becomes
// CpConfig.
func camel(name string) string {
	var builder strings.Builder
	for part := range strings.SplitSeq(name, "_") {
		if part == "" {
			continue
		}
		builder.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	result := builder.String()
	if result != "" && result[0] >= '0' && result[0] <= '9' {
		result = "X" + result
	}
	return result
}
