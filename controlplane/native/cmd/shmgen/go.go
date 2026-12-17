package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/format"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// errNameTaken marks two declarations generated under one Go name, which
// would not compile, or one of which would be dropped.
var errNameTaken = errors.New("Go name taken")

// check is one size or offset the generated test pins.
type check struct {
	Name, Expression string
	Want             int64
}

// typedConstant is one value generated as a typed constant, its value as
// a Go literal with an optional trailing comment.
type typedConstant struct {
	Name, Type, Value, Comment string
}

// newTypedConstant renders a constant: an unsigned integer in hexadecimal
// with its decimal value beside, a signed one by its sign-extended value,
// a string quoted.
func newTypedConstant(value constant) typedConstant {
	if value.Type == nil {
		return typedConstant{Name: value.Name, Type: "string", Value: strconv.Quote(value.Text)}
	}
	typ := integer(value.Type.Size, value.Type.Signed)
	if !value.Type.Signed {
		return typedConstant{Name: value.Name, Type: typ, Value: fmt.Sprintf("%#x", value.Value), Comment: fmt.Sprintf(" // %d", value.Value)}
	}
	shift := 64 - 8*value.Type.Size
	return typedConstant{Name: value.Name, Type: typ, Value: strconv.FormatInt(int64(value.Value<<shift)>>shift, 10)}
}

// view is the Go source of one generated type.
type view struct{ Source string }

// goEmitter turns a storage graph into Go views and the test that pins
// them. It reads the graph alone: neither DWARF nor the source language.
type goEmitter struct {
	graph          *typeGraph
	names          map[storageType]string
	identities     map[string]string
	declarations   map[string]storageType
	queue          []storageType
	views          map[string]*view
	constants      map[string]string
	constantNames  map[string]bool
	typedConstants []typedConstant
	methods        []string
	checks         []check
	extendedRoots  []*recordType
	// externals holds the external views the views use, by package and
	// spelling.
	externals map[string]*externalUse
	// pins holds the external views whose sizes the views check, by
	// view and size.
	pins map[string]*externalType
	// instances holds the instances of generic external views, whose
	// layouts the views check, by package and spelling.
	instances  map[string]*externalUse
	packages   map[string]string
	usesAtomic bool
}

// externalUse is an external view as the views spell it: its name and, for
// a generic view, its type arguments.
type externalUse struct {
	Type      *externalType
	Selector  string
	Arguments []string
}

// newGoEmitter names and renders every declaration the roots reach, and
// checks that no generated constant takes the name of a view.
func newGoEmitter(graph *typeGraph, packageName, importPath string) (*goEmitter, error) {
	m := &goEmitter{
		graph: graph, names: map[storageType]string{}, identities: map[string]string{}, declarations: map[string]storageType{},
		views: map[string]*view{}, constants: map[string]string{}, constantNames: map[string]bool{}, externals: map[string]*externalUse{},
		pins: map[string]*externalType{}, instances: map[string]*externalUse{},
	}
	for _, root := range graph.Roots {
		if _, err := m.named(root, ""); err != nil {
			return nil, err
		}
	}
	for _, value := range graph.Constants {
		if m.constantNames[value.Name] {
			return nil, fmt.Errorf("%w: constant %s, which another generated constant takes", errNameTaken, value.Name)
		}
		m.constantNames[value.Name] = true
		m.typedConstants = append(m.typedConstants, newTypedConstant(value))
	}
	for len(m.queue) > 0 {
		typ := m.queue[0]
		m.queue = m.queue[1:]
		name := m.names[typ]
		if err := m.emit(name, typ); err != nil {
			return nil, err
		}
	}
	externs := map[string]string{}
	release := releaseEmitter{Binders: graph.Binders, Imports: externs, Used: map[string]bool{}, Spell: m.expression}
	for _, typ := range graph.Roots {
		if root, ok := typ.(*recordType); ok && root.Registration != nil {
			if err := m.emitRegistration(root, externs); err != nil {
				return nil, err
			}
			if root.Registration.Release {
				method, err := release.Method(m.names[root], root)
				if err != nil {
					return nil, err
				}
				m.methods = append(m.methods, method)
			}
		}
	}
	for _, identity := range sortedKeys(graph.Binders) {
		if !release.Used[identity] {
			return nil, fmt.Errorf("%w: unused -bind for %s", errExternalUnreached, identity)
		}
	}
	for key, external := range m.externals {
		externs[key] = external.Type.Package
	}
	packages, err := packageNames(packageName, importPath, externs)
	if err != nil {
		return nil, err
	}
	m.packages = packages
	for _, binder := range graph.Binders {
		name := packages[binder.Package]
		if m.views[name] != nil || m.constantNames[name] {
			return nil, fmt.Errorf("%w: binder package %s takes the generated name %s", errExternalPackage, binder.Package, name)
		}
	}
	if m.usesAtomic {
		for path, name := range packages {
			if name == "atomic" {
				return nil, fmt.Errorf("%w: %s takes the name atomic", errExternalPackage, path)
			}
		}
	}
	var collisions []string
	for _, name := range sortedKeys(m.constantNames) {
		if _, ok := m.views[name]; ok {
			collisions = append(collisions, name)
		}
	}
	if len(collisions) > 0 {
		return nil, fmt.Errorf("%w: %s, each both a view and a generated constant (a view's Size or Align, a tag or a value)", errNameTaken, strings.Join(collisions, ", "))
	}
	// An extension belongs to the consumer. Check its name only after
	// all roots, owner aliases, constants and imports are known.
	for _, root := range m.extendedRoots {
		suffix := root.Registration.Suffix
		if m.constantNames[suffix] || m.views[suffix] != nil {
			return nil, fmt.Errorf("%w: suffix of %s uses generated name %s", errNameTaken, m.names[root], suffix)
		}
		if suffix == "shm" || suffix == "unsafe" || m.usesAtomic && suffix == "atomic" {
			return nil, fmt.Errorf("%w: suffix of %s uses import name %s", errNameTaken, m.names[root], suffix)
		}
		for _, name := range packages {
			if suffix == name {
				return nil, fmt.Errorf("%w: suffix of %s uses import name %s", errNameTaken, m.names[root], suffix)
			}
		}
	}
	return m, nil
}

// named returns the Go name of a declaration, queueing the declaration on
// first sight; an explicit name overrides the one its symbol carries.
//
// One identity takes one name, and two declarations under one name must
// have one storage, else they would be two Go types of one name.
func (m *goEmitter) named(typ storageType, name string) (string, error) {
	if previous, ok := m.names[typ]; ok {
		return previous, nil
	}
	label := symbol(typ)
	if label == nil {
		return "", fmt.Errorf("unnamed declaration %T", typ)
	}
	if name == "" {
		name = label.Name
	}
	identity := ""
	if label.Identity != "" {
		identity = fmt.Sprintf("%T:%s", typ, label.Identity)
		if previous, ok := m.identities[identity]; ok {
			m.names[typ] = previous
			return previous, nil
		}
	}
	if previous, ok := m.declarations[name]; ok {
		if !sameStorage(previous, typ, map[storagePair]bool{}) {
			if _, ok := typ.(*enumType); ok {
				if _, ok := previous.(*enumType); ok {
					return "", fmt.Errorf("%w: enum %s, by enumerations of other values", errNameTaken, name)
				}
			}
			return "", fmt.Errorf("%w: %s, by types of other layouts", errNameTaken, name)
		}
		m.names[typ] = name
		return name, nil
	}
	m.names[typ] = name
	m.declarations[name] = typ
	if identity != "" {
		m.identities[identity] = name
	}
	m.queue = append(m.queue, typ)
	return name, nil
}

// expression returns the Go type expression of a storage type, naming the
// declarations it reaches.
func (m *goEmitter) expression(typ storageType) (string, error) {
	switch typ := typ.(type) {
	case *integerType:
		return integer(typ.Size, typ.Signed), nil
	case *floatType:
		return fmt.Sprintf("float%d", typ.Size*8), nil
	case *booleanType:
		return "bool", nil
	case *characterType:
		return "byte", nil
	case *bytesType:
		return fmt.Sprintf("[%d]byte", typ.Size), nil
	case *localPointer:
		return "shm.Local", nil
	case *atomicType:
		m.usesAtomic = true
		prefix := "Uint"
		if typ.Integer.Signed {
			prefix = "Int"
		}
		return fmt.Sprintf("atomic.%s%d", prefix, typ.Integer.Size*8), nil
	case *relativePointer:
		target, err := m.expression(typ.Target)
		return "shm.Ptr[" + target + "]", err
	case *containerType:
		element, err := m.expression(typ.Element)
		return "shm." + typ.Name + "[" + element + "]", err
	case *arrayType:
		element, err := m.expression(typ.Element)
		return fmt.Sprintf("[%d]%s", max(typ.Count, 0), element), err
	case *externalType:
		use := &externalUse{Type: typ, Selector: typ.Name}
		for _, argument := range typ.Arguments {
			spelled, err := m.expression(argument)
			if err != nil {
				return "", err
			}
			use.Arguments = append(use.Arguments, spelled)
		}
		if len(use.Arguments) != 0 {
			use.Selector += "[" + strings.Join(use.Arguments, ", ") + "]"
		}
		key := typ.Package + ":" + use.Selector
		if previous, ok := m.instances[key]; ok && (previous.Type.Size != typ.Size || !slices.Equal(previous.Type.Members, typ.Members)) {
			return "", fmt.Errorf("%w: %s and %s, both viewed as %s", errDefinitionsDisagree, previous.Type.Identity, typ.Identity, key)
		}
		m.externals[key] = use
		switch {
		case len(use.Arguments) != 0:
			m.instances[key] = use
		case typ.Pinned:
			m.pins[fmt.Sprintf("%s:%s:%d", typ.Package, typ.Name, typ.Size)] = typ
		}
		return typ.Package[strings.LastIndexByte(typ.Package, '/')+1:] + "." + use.Selector, nil
	case *recordType, *enumType, *opaqueType, *taggedType:
		return m.named(typ, "")
	default:
		return "", fmt.Errorf("unsupported storage type %T", typ)
	}
}

// goAlignment describes the emitted view, not its shared-memory allocation.
func goAlignment(typ storageType) int64 {
	if alignment := typ.Layout().Alignment; alignment > 0 {
		return min(alignment, 8)
	}
	switch typ := typ.(type) {
	case *recordType:
		alignment := int64(1)
		for _, field := range typ.Fields {
			if field.Flexible {
				continue
			}
			value := goAlignment(field.Type)
			if field.Offset%value != 0 {
				value = 1
			}
			alignment = max(alignment, value)
		}
		return alignment
	case *arrayType:
		return goAlignment(typ.Element)
	case *integerType, *floatType, *enumType, *atomicType, *localPointer, *relativePointer, *containerType:
		return max(1, min(typ.Layout().Size, 8))
	default:
		return 1
	}
}

// addConstant rejects names already used by another layout or source constant.
func (m *goEmitter) addConstant(name, value string) error {
	if m.constantNames[name] {
		return fmt.Errorf("%w: constant %s of a view (its Size or Align, a tag or a value), which a constant of the source or of another view takes", errNameTaken, name)
	}
	m.constantNames[name] = true
	m.constants[name] = value
	return nil
}

// emit renders a named declaration: its size and alignment constants,
// when the source gives an alignment, and its view.
func (m *goEmitter) emit(name string, typ storageType) error {
	if layout := typ.Layout(); layout.Alignment > 0 {
		size := fmt.Sprintf("%sSize = %d", name, layout.Size)
		if root, ok := typ.(*recordType); ok && root.Registration != nil && root.Registration.Suffix != "" {
			if err := m.addConstant(name+"PrefixSize", fmt.Sprintf("%sPrefixSize = %d", name, layout.Size)); err != nil {
				return err
			}
			size = fmt.Sprintf("%sSize = unsafe.Sizeof(%s{})", name, name)
		}
		if err := m.addConstant(name+"Size", size); err != nil {
			return err
		}
		if err := m.addConstant(name+"Align", fmt.Sprintf("%sAlign = %d", name, layout.Alignment)); err != nil {
			return err
		}
	}
	switch typ := typ.(type) {
	case *recordType:
		return m.emitRecord(name, typ)
	case *opaqueType:
		var body strings.Builder
		fmt.Fprintf(&body, "// %s is the %s; read its members through unsafe.\ntype %s struct {\n", name, typ.Description, name)
		if typ.Alignment > 0 && goAlignment(typ) > 1 {
			fmt.Fprintf(&body, "\t_ [0]uint%d\n", goAlignment(typ)*8)
		}
		fmt.Fprintf(&body, "\traw [%d]byte\n}\n", typ.Size)
		m.views[name] = &view{body.String()}
		m.checks = append(m.checks, check{Name: name + " size", Expression: fmt.Sprintf("unsafe.Sizeof(layout.%s{})", name), Want: typ.Size})
		return nil
	case *enumType:
		if !slices.Contains([]int64{1, 2, 4, 8}, typ.Size) {
			return fmt.Errorf("enum %s of %d bytes has no Go integer type", typ.Identity, typ.Size)
		}
		var body strings.Builder
		fmt.Fprintf(&body, "// %s is the %s.\ntype %s %s\n", name, typ.Description, name, integer(typ.Size, typ.Signed))
		m.views[name] = &view{body.String()}
		for _, value := range typ.Values {
			key := value.Name
			if typ.Scoped {
				key = name + key
			}
			literal, err := integerLiteral(value.Value, typ.Size, typ.Signed)
			if err != nil {
				return err
			}
			if err := m.addConstant(key, fmt.Sprintf("%s %s = %s", key, name, literal)); err != nil {
				return fmt.Errorf("enum %s: enumerator %s: %w", typ.Identity, value.SourceName, err)
			}
		}
		return nil
	case *taggedType:
		fields := []storageField{{Name: "tag", Type: typ.Tag}}
		if size := typ.Size - typ.Tag.Size; size > 0 {
			fields = append(fields, storageField{Name: "payload", Offset: typ.Tag.Size, Type: &arrayType{Size: size, Element: &integerType{Size: 1}, Count: size}})
		}
		if err := m.emitRecord(name, &recordType{memoryLayout: typ.Layout(), typeSymbol: *typ.Symbol(), Fields: fields}); err != nil {
			return err
		}
		for _, variant := range typ.Variants {
			variantName, err := m.named(variant.Body, name+variant.Name)
			if err != nil {
				return err
			}
			key := name + variant.Name + "Tag"
			literal, err := integerLiteral(variant.Tag, typ.Tag.Size, typ.Tag.Signed)
			if err != nil {
				return err
			}
			if err := m.addConstant(key, fmt.Sprintf("%s = %s", key, literal)); err != nil {
				return err
			}
			// The variant's view spans the whole enum, its tag included, so
			// an assignment of a whole variant value writes the tag's bytes
			// too: a writer sets the tag, then the variant's fields.
			m.methods = append(m.methods, fmt.Sprintf(
				"// As%[1]s returns the active variant, or nil for another tag.\n"+
					"func (m *%[2]s) As%[1]s() *%[3]s {\n"+
					"\tif m.Tag != %[4]s {\n\t\treturn nil\n\t}\n"+
					"\treturn (*%[3]s)(unsafe.Pointer(m))\n}\n",
				variant.Name, name, variantName, key,
			))
		}
		return nil
	default:
		return fmt.Errorf("unsupported declaration %T", typ)
	}
}

// integerLiteral writes a value of an integer of size bytes: sign-extended
// when signed, and as its unsigned bits otherwise.
func integerLiteral(value, size int64, signed bool) (string, error) {
	if signed {
		shift := uint(64 - size*8)
		return strconv.FormatInt(value<<shift>>shift, 10), nil
	}
	unsigned, err := unsignedValue(value, size)
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(unsigned, 10), nil
}

// emitRegistration runs after the layout declarations so an owner alias
// cannot silently replace a view, even one reached through another root.
func (m *goEmitter) emitRegistration(root *recordType, imports map[string]string) error {
	reg := root.Registration
	name := m.names[root]
	header, err := m.expression(root.Fields[0].Type)
	if err != nil {
		return err
	}
	body, err := m.expression(root.Fields[1].Type)
	if err != nil {
		return err
	}
	m.methods = append(m.methods, fmt.Sprintf(
		"// %[1]sKey identifies this registration even on a nil receiver.\n"+
			"func (*%[2]s) %[1]sKey() shm.Registration[%[2]s] { return shm.Registration[%[2]s](%[4]s) }\n"+
			"func (m *%[2]s) %[1]sHeader() *%[3]s { return &m.Header }\n"+
			"func (m *%[2]s) ConfigBody() *%[5]s { return &m.Body }\n",
		reg.Kind, name, header, reg.Type, body,
	))
	const native = "github.com/yanet-platform/yanet2/controlplane/native/"
	if reg.Handle != "" {
		if m.views[reg.Handle] != nil {
			return fmt.Errorf("%w: owner alias %s", errNameTaken, reg.Handle)
		}
		imports["sdk"] = native + "sdk"
		m.views[reg.Handle] = &view{fmt.Sprintf("type %s = sdk.%s[%s, %s, *%s]\n", reg.Handle, reg.Kind, name, body, name)}
	}
	for _, link := range reg.Links {
		imports["cpconfig"] = native + "cpconfig"
		selector := "m.Body"
		if link.Field != "" {
			selector += "." + link.Field
		}
		m.methods = append(m.methods, fmt.Sprintf(
			"// Link%[1]s records a named link during construction, without acquiring the object.\n"+
				"func (m *%[2]s) Link%[1]s(name string) error {\n"+
				"index, err := cpconfig.LinkObject(&m.Header, %[3]s, name)\n"+
				"if err != nil { return err }\n"+
				"%[4]s.Index = index\n"+
				"return nil\n}\n",
			link.Field, name, link.Target, selector,
		))
	}
	return nil
}

func packedField(record *recordType, field storageField) bool {
	return field.Offset%goAlignment(field.Type) != 0 || record.Alignment > 0 && goAlignment(field.Type) > goAlignment(record)
}

// emitRecord renders a structure's view and the checks of its size and
// offsets.
//
// Each field sits at its offset, gaps become explicit padding, a field Go
// would place elsewhere is kept as raw bytes, and a flexible array, which
// has no bytes of its own, gets an accessor sized by the caller.
func (m *goEmitter) emitRecord(name string, typ *recordType) error {
	var body strings.Builder
	var suffix string
	if typ.Registration != nil {
		suffix = typ.Registration.Suffix
	}
	if suffix == "" {
		fmt.Fprintf(&body, "// %s is the %s, %d bytes.\n", name, typ.Description, typ.Size)
	} else {
		fmt.Fprintf(&body, "// %s extends the %d-byte %s with control-plane data.\n", name, typ.Size, typ.Description)
	}
	fmt.Fprintf(&body, "type %s struct {\n", name)
	if typ.Alignment > 0 && goAlignment(typ) > 1 {
		fmt.Fprintf(&body, "\t_ [0]uint%d\n", goAlignment(typ)*8)
	}
	cursor := int64(0)
	used := map[string]bool{}
	var accessors []string
	pad := func(to int64) {
		if to > cursor {
			fmt.Fprintf(&body, "\t_ [%d]byte\n", to-cursor)
			cursor = to
		}
	}
	for _, field := range typ.Fields {
		if field.Flexible {
			if field.Hidden {
				fmt.Fprintf(&body, "\t// %s: dataplane-owned flexible array at offset %d.\n", field.Name, field.Offset)
				continue
			}
			fmt.Fprintf(&body, "\t// %s: flexible array at offset %d.\n", field.Name, field.Offset)
			element, err := m.expression(field.Type)
			if err != nil {
				return err
			}
			accessor := camel(field.Name)
			accessors = append(accessors, accessor)
			m.methods = append(m.methods, fmt.Sprintf(
				"// %[1]s returns the first count elements of the flexible array %[4]s.\n"+
					"func (m *%[2]s) %[1]s(count int) []%[3]s {\n"+
					"\treturn unsafe.Slice((*%[3]s)(unsafe.Add(unsafe.Pointer(m), %[5]d)), count)\n}\n",
				accessor, name, element, field.Name, field.Offset,
			))
			// The accessor reads one element past the view.
			//
			// The buffer holds the view and that element, so the address
			// check stays inside one allocation.
			m.checks = append(m.checks, check{
				Name: name + "." + accessor + " address",
				Expression: fmt.Sprintf("func() uintptr {\n"+
					"\tvar probe *layout.%[1]s\n"+
					"\tbuffer := make([]uint64, (unsafe.Sizeof(layout.%[1]s{})+unsafe.Sizeof(probe.%[2]s(0)[0]))/8+1)\n"+
					"\tview := (*layout.%[1]s)(unsafe.Pointer(&buffer[0]))\n"+
					"\treturn uintptr(unsafe.Pointer(&view.%[2]s(1)[0])) - uintptr(unsafe.Pointer(view))\n"+
					"}()", name, accessor),
				Want: field.Offset,
			})
			continue
		}
		if field.Offset < cursor {
			return fmt.Errorf("struct %s: field %s at %d overlaps the previous one ending at %d", name, field.Name, field.Offset, cursor)
		}
		fieldName := unique(used, viewFieldName(field.Name, field.Offset))
		expression, err := m.expression(field.Type)
		if err != nil {
			return err
		}
		pad(field.Offset)
		size := field.Type.Layout().Size
		if size == 0 && field.Offset > 0 && field.Offset == typ.Size {
			return fmt.Errorf("struct %s: trailing zero-sized field %s would add Go padding", typ.Identity, fieldName)
		}
		comment := ""
		if field.Comment != "" {
			comment = " // " + field.Comment
		}
		if packedField(typ, field) {
			fmt.Fprintf(&body, "\t%s [%d]byte // packed %s %s\n", fieldName, size, field.Name, expression)
		} else {
			fmt.Fprintf(&body, "\t%s %s%s\n", fieldName, expression, comment)
		}
		m.checks = append(m.checks, check{Name: name + "." + fieldName + " offset", Expression: fmt.Sprintf("unsafe.Offsetof(layout.%s{}.%s)", name, fieldName), Want: field.Offset})
		cursor = field.Offset + size
	}
	if alignment := goAlignment(typ); typ.Size%alignment != 0 {
		return fmt.Errorf("struct %s: size %d is not a multiple of Go alignment %d", typ.Identity, typ.Size, alignment)
	}
	if cursor > typ.Size {
		return fmt.Errorf("struct %s: fields exceed size %d", typ.Identity, typ.Size)
	}
	pad(typ.Size)
	if suffix != "" {
		fmt.Fprintf(&body, "\tSuffix %s\n", suffix)
		m.extendedRoots = append(m.extendedRoots, typ)
	}
	body.WriteString("}\n")
	for _, accessor := range accessors {
		if used[accessor] {
			return fmt.Errorf("%w: struct %s: the accessor of a flexible array takes the field name %s", errNameTaken, name, accessor)
		}
		used[accessor] = true
	}
	if suffix != "" {
		fmt.Fprintf(&body, "var _ [%[1]sPrefixSize]struct{} = [unsafe.Offsetof(%[1]s{}.Suffix)]struct{}{}\n", name)
	} else {
		m.checks = append(m.checks, check{Name: name + " size", Expression: fmt.Sprintf("unsafe.Sizeof(layout.%s{})", name), Want: typ.Size})
	}
	m.views[name] = &view{body.String()}
	return nil
}

// Generate returns the views and, when asked, their test.
func (m *goEmitter) Generate(packageName, importPath, binary, constraint string, withTest bool) ([]byte, []byte, error) {
	source, err := m.render(packageName, binary, constraint)
	if err != nil {
		return nil, nil, err
	}
	var test []byte
	if withTest {
		test, err = m.renderTest(packageName, importPath, binary, constraint)
	}
	return source, test, err
}

// externalImports returns the import lines of the packages of external
// views, each under its name.
func (m *goEmitter) externalImports() string {
	var imports strings.Builder
	for _, path := range slices.Sorted(maps.Keys(m.packages)) {
		fmt.Fprintf(&imports, "\t%s %q\n", m.packages[path], path)
	}
	return imports.String()
}

// render writes the views: the constants, the declarations, their methods
// and the imports they use.
func (m *goEmitter) render(packageName, binary, constraint string) ([]byte, error) {
	var out bytes.Buffer
	fmt.Fprintf(&out, "// Code generated by shmgen from the DWARF of %s. DO NOT EDIT.\n\n", binary)
	fmt.Fprintf(&out, "%s\n\n", constraint)
	fmt.Fprintf(&out, "package %s\n\n", packageName)
	out.WriteString("import (\n")
	if m.usesAtomic {
		out.WriteString("\t\"sync/atomic\"\n")
	}
	out.WriteString("\t\"unsafe\"\n\n\t\"github.com/yanet-platform/yanet2/controlplane/native/shm\"\n")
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
		out.WriteString("// Values the source defines, from the same compilation as the views.\n")
		out.WriteString("const (\n")
		for _, constant := range m.typedConstants {
			fmt.Fprintf(&out, "\t%s %s = %s%s\n", constant.Name, constant.Type, constant.Value, constant.Comment)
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
	for _, key := range sortedKeys(m.externals) {
		external := m.externals[key]
		fmt.Fprintf(&out, "\t_ %s.%s\n", m.packages[external.Type.Package], external.Selector)
	}
	out.WriteString(")\n")
	if len(m.pins) > 0 {
		// An array length out of range fails the build, so a view of
		// another size than the type it stands for never compiles.
		out.WriteString("\n// The views of other packages have the sizes of the types they stand for.\nvar (\n")
		for _, key := range sortedKeys(m.pins) {
			external := m.pins[key]
			view := fmt.Sprintf("unsafe.Sizeof(%s.%s{})", m.packages[external.Package], external.Name)
			fmt.Fprintf(&out, "\t_ [%s - %d]struct{}\n\t_ [%d - %s]struct{}\n", view, external.Size, external.Size, view)
		}
		out.WriteString(")\n")
	}
	if len(m.instances) > 0 {
		out.WriteString("\n// The instances of generic views of other packages have the layouts of\n" +
			"// the records they stand for, and their descriptors the elements those\n" +
			"// records name, or the views do not build.\n")
		for _, key := range sortedKeys(m.instances) {
			m.renderInstance(&out, m.instances[key])
		}
	}
	if m.usesAtomic {
		out.WriteString("\nvar _ atomic.Uint64\n")
	}
	return format.Source(out.Bytes())
}

// renderInstance checks an instance of a generic view at compile time: the
// size of the record, the offset and size of each member and the container
// and element of each descriptor. An array length out of range or a result
// of another type fails the build.
func (m *goEmitter) renderInstance(out *bytes.Buffer, use *externalUse) {
	typ := use.Type
	view := m.packages[typ.Package] + "." + use.Selector
	pin := func(expression string, want int64) {
		fmt.Fprintf(out, "\t_ [%s - %d]struct{}\n\t_ [%d - %s]struct{}\n", expression, want, want, expression)
	}
	fmt.Fprintf(out, "\n// %s stands for the Rust %s.\nvar (\n", view, typ.Identity)
	pin(fmt.Sprintf("unsafe.Sizeof(%s{})", view), typ.Size)
	used := map[string]bool{}
	var results, addresses []string
	for _, member := range typ.Members {
		field := unique(used, viewFieldName(member.Name, member.Offset))
		pin(fmt.Sprintf("unsafe.Offsetof(%s{}.%s)", view, field), member.Offset)
		pin(fmt.Sprintf("unsafe.Sizeof(%s{}.%s)", view, field), member.Size)
		if member.Container != "" {
			results = append(results, fmt.Sprintf("*shm.%s[%s]", member.Container, use.Arguments[member.Argument]))
			addresses = append(addresses, "&view."+field)
		}
	}
	out.WriteString(")\n")
	result := strings.Join(results, ", ")
	if len(results) > 1 {
		result = "(" + result + ")"
	}
	fmt.Fprintf(out, "var _ = func(view *%s) %s {\n\treturn %s\n}\n", view, result, strings.Join(addresses, ", "))
}

// Go alone knows the extension's fields. Walk their storage types in the
// consumer's test binary, including unexported fields and empty arrays.
func (m *goEmitter) renderSuffixTest(out *bytes.Buffer) {
	out.WriteString(`// Test_Layout_PortableSuffix verifies that control-plane extensions
// contain no fields of process-local types.
func Test_Layout_PortableSuffix(t *testing.T) {
	var check func(string, reflect.Type, string)
	check = func(path string, typ reflect.Type, plainPackage string) {
		if pkg := typ.PkgPath(); plainPackage != "" && pkg != "" && pkg != plainPackage {
			t.Errorf("%s: external type %s in plain suffix", path, typ)
			return
		}
		switch typ.Kind() {
		case reflect.Struct:
			for field := range typ.Fields() {
				check(path+"."+field.Name, field.Type, plainPackage)
			}
		case reflect.Array:
			check(path+"[]", typ.Elem(), plainPackage)
		case reflect.Pointer, reflect.UnsafePointer, reflect.Uintptr, reflect.String,
			reflect.Slice, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface:
			t.Errorf("%s: process-local type %s", path, typ)
		}
	}
	for _, extension := range []struct {
		root reflect.Type
		mode string
	}{
`)
	for _, root := range m.extendedRoots {
		fmt.Fprintf(out, "\t\t{reflect.TypeFor[layout.%s](), %q},\n", m.names[root], root.Registration.SuffixMode)
	}
	out.WriteString(`	} {
		field, _ := extension.root.FieldByName("Suffix")
		path := extension.root.Name()+".Suffix"
		var plainPackage string
		switch extension.mode {
		case "plain":
			plainPackage = extension.root.PkgPath()
		case "release":
			// A pointer's method set also includes methods that copy the value.
			if _, ok := field.Type.MethodByName("Release"); ok {
				t.Errorf("%s.Release must not copy its receiver", path)
			}
		}
		check(path, field.Type, plainPackage)
	}
}

`)
}

// renderTest checks source layouts and constants. Extended roots pin
// their prefix size at compile time, since only Go knows the full size.
func (m *goEmitter) renderTest(packageName, importPath, binary, constraint string) ([]byte, error) {
	var out bytes.Buffer
	fmt.Fprintf(&out, "// Code generated by shmgen from the DWARF of %s. DO NOT EDIT.\n\n", binary)
	fmt.Fprintf(&out, "%s\n\n", constraint)
	fmt.Fprintf(&out, "package %s_test\n\n", packageName)
	if len(m.checks) == 0 && len(m.typedConstants) == 0 {
		return format.Source(out.Bytes())
	}
	unsafeImport := ""
	if len(m.checks) > 0 {
		unsafeImport = "\t\"unsafe\"\n"
	}
	reflectImport := ""
	if len(m.extendedRoots) != 0 {
		reflectImport = "\t\"reflect\"\n"
	}
	layoutImport := strconv.Quote(importPath)
	if packageName != "layout" {
		layoutImport = "layout " + layoutImport
	}
	fmt.Fprintf(&out, "import (\n%s\t\"testing\"\n%s\n\t\"github.com/stretchr/testify/require\"\n\n\t%s\n)\n\n",
		reflectImport, unsafeImport, layoutImport,
	)
	if len(m.extendedRoots) != 0 {
		m.renderSuffixTest(&out)
	}
	if len(m.checks) > 0 {
		out.WriteString("// Test_Layout_MatchesDWARF verifies that sizes and offsets match\n")
		out.WriteString("// the source layout, excluding any Go-only extensions.\n")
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
		out.WriteString("// type and the value the DWARF gives it.\n")
		out.WriteString("func Test_Layout_ConstantsMatchDWARF(t *testing.T) {\n")
		out.WriteString("\tcases := []struct {\n\t\tname string\n\t\tgot  any\n\t\twant any\n\t}{\n")
		for _, constant := range m.typedConstants {
			fmt.Fprintf(&out, "\t\t{%q, layout.%s, %s(%s)},\n", constant.Name, constant.Name, constant.Type, constant.Value)
		}
		out.WriteString("\t}\n\tfor _, tc := range cases {\n")
		out.WriteString("\t\tt.Run(tc.name, func(t *testing.T) {\n\t\t\trequire.Equal(t, tc.want, tc.got)\n\t\t})\n\t}\n}\n")
	}
	return format.Source(out.Bytes())
}
