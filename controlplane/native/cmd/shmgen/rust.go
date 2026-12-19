package main

import (
	"cmp"
	"debug/dwarf"
	"debug/elf"
	"errors"
	"fmt"
	"go/token"
	"reflect"
	"slices"
	"strings"
)

// rustType records information that debug/dwarf's type abstraction omits.
type rustType struct {
	Name          string
	Align         int64
	Arguments     []dwarf.Offset
	Variant       bool
	VariantOffset dwarf.Offset
	Signed        bool
	SignedKnown   bool
}

// rustTypes indexes the Rust types of a binary's DWARF by their qualified
// names, with what debug/dwarf's types omit: alignment, template arguments
// and variant parts. It indexes the statics by their qualified names too.
type rustTypes struct {
	Data        *dwarf.Data
	entries     map[dwarf.Offset]*rustType
	Definitions map[string][]dwarf.Offset
	Metadata    map[dwarf.Type]*rustType
	// Statics holds the entries of the statics that have an address.
	Statics map[string][]dwarf.Offset
}

// newRustTypes walks the DWARF once, tracking the namespaces and the type
// each entry is nested in.
func newRustTypes(data *dwarf.Data) (*rustTypes, error) {
	m := &rustTypes{
		Data: data, entries: map[dwarf.Offset]*rustType{},
		Definitions: map[string][]dwarf.Offset{}, Metadata: map[dwarf.Type]*rustType{}, Statics: map[string][]dwarf.Offset{},
	}
	type scope struct {
		Namespace string
		Owner     dwarf.Offset
		// Function is set inside a function, whose variables are locals.
		Function bool
	}
	stack := []scope{{}}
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
			if len(stack) <= 1 {
				return nil, fmt.Errorf("%w: unbalanced Rust DWARF", errMalformedDWARF)
			}
			stack = stack[:len(stack)-1]
			continue
		}
		parent := stack[len(stack)-1]
		next := parent
		// Method template parameters belong to the method, not its type.
		next.Owner = 0
		name, _ := entry.Val(dwarf.AttrName).(string)
		switch entry.Tag {
		case dwarf.TagNamespace:
			if name != "" {
				if next.Namespace != "" {
					next.Namespace += "::"
				}
				next.Namespace += name
			}
		case dwarf.TagStructType, dwarf.TagUnionType, dwarf.TagEnumerationType:
			full := name
			if parent.Namespace != "" {
				full = parent.Namespace + "::" + name
			}
			alignment, _ := entry.Val(dwarf.AttrAlignment).(int64)
			info := &rustType{Name: full, Align: alignment}
			if entry.Tag == dwarf.TagEnumerationType {
				info.Signed, info.SignedKnown = enumEncoding(data, entry)
			}
			m.entries[entry.Offset] = info
			declaration, _ := entry.Val(dwarf.AttrDeclaration).(bool)
			if name != "" && !declaration {
				m.Definitions[full] = append(m.Definitions[full], entry.Offset)
			}
			next.Owner = entry.Offset
			next.Namespace = full
		case dwarf.TagSubprogram, dwarf.TagInlinedSubroutine, dwarf.TagLexDwarfBlock:
			next.Function = true
		case dwarf.TagVariable:
			if _, located := entry.Val(dwarf.AttrLocation).([]byte); located && name != "" && !parent.Function {
				full := name
				if parent.Namespace != "" {
					full = parent.Namespace + "::" + name
				}
				m.Statics[full] = append(m.Statics[full], entry.Offset)
			}
		case dwarf.TagTemplateTypeParameter:
			if info := m.entries[parent.Owner]; info != nil {
				if target, ok := entry.Val(dwarf.AttrType).(dwarf.Offset); ok {
					info.Arguments = append(info.Arguments, target)
				}
			}
		case dwarf.TagVariantPart:
			if info := m.entries[parent.Owner]; info != nil {
				info.Variant = true
				info.VariantOffset = entry.Offset
			}
		}
		if entry.Children {
			stack = append(stack, next)
		}
	}
	return m, nil
}

// Read associates a decoded type with its full Rust identity.
func (m *rustTypes) Read(offset dwarf.Offset) (dwarf.Type, error) {
	typ, err := m.Data.Type(offset)
	if err != nil {
		return nil, err
	}
	if info := m.entries[offset]; info != nil {
		m.Metadata[typ] = info
	}
	return typ, nil
}

// Prepare registers identities before following recursive pointer graphs.
func (m *rustTypes) Prepare() {
	for offset, info := range m.entries {
		typ, err := m.Read(offset)
		if err != nil {
			continue
		} // Unreachable compiler-internal types need no view.
		m.Metadata[typ] = info
	}
}

// atomicStorage returns the integer an atomic holds, through the
// single-field wrappers the standard library nests it in.
func atomicStorage(typ dwarf.Type) (dwarf.Type, error) {
	for range 8 {
		switch value := typ.(type) {
		case *dwarf.IntType, *dwarf.UintType:
			return typ, nil
		case *dwarf.StructType:
			if len(value.Field) != 1 || value.Field[0].ByteOffset != 0 || value.Field[0].Type.Size() != value.ByteSize {
				return nil, fmt.Errorf("%w: unexpected atomic storage", errUnsupportedStorage)
			}
			typ = value.Field[0].Type
		default:
			return nil, fmt.Errorf("%w: atomic storage %T", errUnsupportedStorage, typ)
		}
	}
	return nil, fmt.Errorf("%w: atomic storage nesting exceeds limit", errUnsupportedStorage)
}

// The refusals of the Rust frontend.
var (
	// errNoDefinition marks a root the binary has no definition of.
	errNoDefinition = errors.New("no definition in the binary")
	// errUnsupportedStorage marks a Rust type no Go view can hold as it is.
	errUnsupportedStorage = errors.New("unsupported storage")
	// errInvalidRootName marks a Go name a root cannot take.
	errInvalidRootName = errors.New("invalid Go root name")
	// errMalformedDWARF marks debug information the frontend cannot read.
	errMalformedDWARF = errors.New("malformed DWARF")
)

// rustFrontend lowers the Rust types a binary's DWARF describes to the
// storage graph.
type rustFrontend struct {
	types *rustTypes
	file  *elf.File
	// image reads the statics whose fields are constants, made when the
	// first is named.
	image    *elfImage
	externs  map[string]externView
	bindings map[string]bindingRequest
	lowered  map[dwarf.Type]storageType
	reached  map[string]storageType
	// symbols holds every named declaration of each Rust type, one per
	// definition lowered, so that all of them take one Go name.
	symbols map[string][]*typeSymbol
	// payloads holds the payload types of tagged enums, which the emitter
	// names after their enum.
	payloads map[string]bool
	// externals holds the -extern keys a lowered type matched.
	externals map[string]bool
}

// newRustFrontend indexes the binary's Rust types. Rust takes no -local or
// -relative: its types say what a pointer is, and an external view needs
// a Go name, as a Rust path makes none.
func newRustFrontend(file *elf.File, data *dwarf.Data, options options) (*rustFrontend, error) {
	if len(options.Locals)+len(options.Relatives) != 0 {
		return nil, fmt.Errorf("Rust storage semantics come from types; -local and -relative are C frontend options")
	}
	for _, name := range sortedKeys(options.Externs) {
		if options.Externs[name].Name == "" {
			return nil, fmt.Errorf("%w: Rust type %s needs a Go name, as TYPE=NAME", errExternalPackage, name)
		}
	}
	types, err := newRustTypes(data)
	if err != nil {
		return nil, err
	}
	types.Prepare()
	return &rustFrontend{
		types: types, file: file, externs: options.Externs, bindings: options.Bindings,
		lowered: map[dwarf.Type]storageType{}, reached: map[string]storageType{},
		symbols: map[string][]*typeSymbol{}, payloads: map[string]bool{}, externals: map[string]bool{},
	}, nil
}

// Load lowers the roots, checks that every definition of each type they
// reach agrees across compilation units, and names the views.
//
// A name of -constants is either a fieldless enum, lowered as a root
// whose values become typed constants, or a static, whose fields become
// constants of their own names.
func (m *rustFrontend) Load(roots, constants []string) (*typeGraph, error) {
	graph := &typeGraph{}
	aliases := map[string]string{}
	bindings := map[string]bool{}
	registered := map[[2]string]bool{}
	objects := map[string]string{}
	var enums []string
	for _, name := range constants {
		path, _, renamed := strings.Cut(name, "=")
		offsets, ok := m.types.Statics[path]
		if !ok {
			enums = append(enums, name)
			continue
		}
		if renamed {
			return nil, fmt.Errorf("%w: the constants of static %s take the names of its fields", errInvalidRootName, path)
		}
		if m.image == nil {
			image, err := newElfImage(m.file)
			if err != nil {
				return nil, err
			}
			m.image = image
		}
		values, err := m.staticConstants(path, offsets[0])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		for _, offset := range offsets[1:] {
			other, err := m.staticConstants(path, offset)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if !reflect.DeepEqual(values, other) {
				return nil, fmt.Errorf("%w: static %s", errDefinitionsDisagree, path)
			}
		}
		for _, value := range values {
			graph.Constants = append(graph.Constants, value.Constant)
			if value.Root == nil {
				continue
			}
			request := m.bindings[value.Field]
			key := [2]string{request.Kind, value.Constant.Text}
			identity := request.Kind + "<" + value.Identity + ">"
			if bindings[value.Field] || registered[key] || aliases[identity] != "" {
				return nil, fmt.Errorf("%w: duplicate %s binding %s.%s (%q)", errDefinitionsDisagree, request.Kind, path, value.Field, value.Constant.Text)
			}
			bindings[value.Field] = true
			registered[key] = true
			if request.Kind == "Object" {
				objects[value.Identity] = value.Constant.Name
			}
			// Two registrations can share storage, never the declaration.
			root := *value.Root
			root.Identity = identity
			root.Registration = &registration{
				Kind: request.Kind, Type: value.Constant.Name, Handle: request.Handle,
				Suffix: request.Suffix, SuffixMode: request.SuffixMode,
				Release: request.Release, Links: value.Links,
			}
			aliases[root.Identity] = request.Root
			m.track(root.Symbol())
			graph.Roots = append(graph.Roots, &root)
		}
	}
	for _, field := range sortedKeys(m.bindings) {
		if !bindings[field] {
			return nil, fmt.Errorf("%w: expected a %s binding for %s", errNoDefinition, m.bindings[field].Kind, field)
		}
	}
	// A target can be declared after the module, even in another static.
	for _, root := range graph.Roots {
		reg := root.(*recordType).Registration
		for idx, link := range reg.Links {
			name, ok := objects[link.Target]
			if !ok {
				return nil, fmt.Errorf("%w: %s.%s requires an object binding for %s", errNoDefinition, reg.Type, link.Field, link.Target)
			}
			reg.Links[idx].Target = name
		}
	}
	for _, root := range append(slices.Clone(roots), enums...) {
		name, alias, renamed := strings.Cut(root, "=")
		if renamed && (!token.IsIdentifier(alias) || !token.IsExported(alias)) {
			return nil, fmt.Errorf("%w: %q", errInvalidRootName, alias)
		}
		if previous, ok := aliases[name]; ok && previous != alias {
			return nil, fmt.Errorf("%w: Rust root %s already has Go name %s", errInvalidRootName, name, previous)
		}
		if renamed {
			aliases[name] = alias
		}
		offsets := m.types.Definitions[name]
		if len(offsets) == 0 {
			return nil, fmt.Errorf("%w: Rust type %s; retain it in the layout target", errNoDefinition, name)
		}
		original, err := m.types.Read(offsets[0])
		if err != nil {
			return nil, err
		}
		typ, err := m.lower(original)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if _, ok := typ.(*externalType); ok {
			return nil, fmt.Errorf("%w: %s", errExternalRoot, name)
		}
		if symbol(typ) == nil {
			return nil, fmt.Errorf("%w: Rust root %s is not a structure or enum", errUnsupportedStorage, name)
		}
		graph.Roots = append(graph.Roots, typ)
	}
	checked := map[string]bool{}
	for len(checked) < len(m.reached) {
		for _, name := range sortedKeys(m.reached) {
			if checked[name] {
				continue
			}
			checked[name] = true
			first := m.reached[name]
			for _, offset := range m.types.Definitions[name] {
				original, err := m.types.Read(offset)
				if err != nil {
					return nil, err
				}
				other, err := m.lower(original)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
				if first.Layout().Alignment != other.Layout().Alignment {
					return nil, fmt.Errorf("%w: %s, on alignment", errDefinitionsDisagree, name)
				}
				if !sameStorage(first, other, map[storagePair]bool{}) {
					return nil, fmt.Errorf("%w: %s", errDefinitionsDisagree, name)
				}
			}
		}
	}
	var unreached []string
	for _, key := range sortedKeys(m.externs) {
		if !m.externals[key] {
			unreached = append(unreached, key)
		}
	}
	if len(unreached) > 0 {
		return nil, fmt.Errorf("%w: %s", errExternalUnreached, strings.Join(unreached, ", "))
	}
	if err := m.nameTypes(aliases); err != nil {
		return nil, err
	}
	return graph, nil
}

// external finds the view another package declares of a Rust type: the
// one named by its full name, else the one named by its path without
// generic arguments, which then stands for every instance.
func (m *rustFrontend) external(name, base string) (externView, string, bool) {
	if view, ok := m.externs[name]; ok {
		return view, name, true
	}
	view, ok := m.externs[base]
	return view, base, ok
}

// track records a named declaration of a Rust type for nameTypes.
func (m *rustFrontend) track(label *typeSymbol) {
	m.symbols[label.Identity] = append(m.symbols[label.Identity], label)
}

// remember caches a lowered type and records the first lowering of each
// Rust type, which Load compares the other definitions with.
func (m *rustFrontend) remember(original dwarf.Type, typ storageType) {
	m.lowered[original] = typ
	if info := m.types.Metadata[original]; info != nil {
		if _, ok := m.reached[info.Name]; !ok {
			m.reached[info.Name] = typ
		}
	}
}

// lower returns the storage of a Rust type: external views, atomics,
// UnsafeCell, the SDK's containers and its relative pointer by their
// paths, the rest by their DWARF.
func (m *rustFrontend) lower(original dwarf.Type) (storageType, error) {
	if cached, ok := m.lowered[original]; ok {
		return cached, nil
	}
	layout := memoryLayout{Size: original.Size()}
	switch typ := original.(type) {
	case *dwarf.TypedefType:
		return m.lower(typ.Type)
	case *dwarf.QualType:
		return m.lower(typ.Type)
	case *dwarf.PtrType:
		if typ.Size() != 8 {
			return nil, fmt.Errorf("%w: pointer of %d bytes", errUnsupportedStorage, typ.Size())
		}
		return &localPointer{layout}, nil
	case *dwarf.ArrayType:
		if typ.Count < 0 {
			return nil, fmt.Errorf("%w: unsized Rust array", errUnsupportedStorage)
		}
		element, err := m.lower(typ.Type)
		if err != nil {
			return nil, err
		}
		return &arrayType{memoryLayout: layout, Count: typ.Count, Element: element}, nil
	case *dwarf.StructType:
		info := m.types.Metadata[typ]
		if info == nil {
			return nil, fmt.Errorf("%w: no identity for %s", errMalformedDWARF, typ.StructName)
		}
		if typ.Incomplete {
			return nil, fmt.Errorf("%w: incomplete type %s", errMalformedDWARF, info.Name)
		}
		if info.Align <= 0 || info.Align&(info.Align-1) != 0 {
			return nil, fmt.Errorf("%w: missing or invalid alignment for %s", errMalformedDWARF, info.Name)
		}
		layout.Alignment = info.Align
		base, _, _ := strings.Cut(info.Name, "<")
		// An external view cannot make an obsolete SDK layout current.
		if base == oldSlicePath || base == oldBoxPath || base == oldChunksPath || base == oldRecordSlicePath {
			return nil, fmt.Errorf("%w: obsolete %s; rebuild the SDK layout target", errUnsupportedStorage, info.Name)
		}
		var external *externalType
		if view, key, ok := m.external(info.Name, base); ok {
			m.externals[key] = true
			external = &externalType{memoryLayout: layout, Identity: info.Name, Name: view.Name, Package: view.Package, Pinned: true}
			// A type of no generic arguments has one instance, which its
			// path names as its full name does. Its view is still generic
			// over descriptors among its own members, whose elements the
			// consumer's views spell.
			if key == base && (info.Name != base || m.types.OwnsDescriptor(typ)) {
				external.Base = base
			}
		}
		switch base {
		case boxPath:
			return m.shapedField(typ, info, ownedPath, external)
		case workerPath + "PerWorker":
			return m.shapedField(typ, info, workerPath, external)
		case "yanet_sys::dp::fields::PerWorker", "yanet_sys::dp::fields::PerWorkerSlice", "yanet_sys::dp::chunks::PerWorkerChunks", chunkTablePath:
			// A stale layout binary must not turn a worker field into an ordinary record.
			return nil, fmt.Errorf("%w: obsolete %s; rebuild the SDK layout target", errUnsupportedStorage, info.Name)
		}
		if external != nil {
			m.lowered[typ] = external
			if external.Base != "" && typ.Kind == "struct" && !info.Variant {
				if err := m.instance(external, typ); err != nil {
					return nil, err
				}
			}
			return external, nil
		}
		label := typeSymbol{Identity: info.Name, Description: "Rust " + typ.Kind + " " + info.Name}
		if info.Variant {
			value := &taggedType{memoryLayout: layout, typeSymbol: label}
			m.track(value.Symbol())
			m.remember(typ, value)
			if err := m.variants(value, info); err != nil {
				return nil, err
			}
			return value, nil
		}
		if typ.Kind == "union" {
			value := &opaqueType{memoryLayout: layout, typeSymbol: label}
			m.track(value.Symbol())
			m.remember(typ, value)
			return value, nil
		}
		if strings.HasPrefix(info.Name, "core::cell::UnsafeCell<") {
			if len(typ.Field) != 1 || typ.Field[0].ByteOffset != 0 || typ.Field[0].Type.Size() != typ.ByteSize {
				return nil, fmt.Errorf("%w: unexpected UnsafeCell representation", errUnsupportedStorage)
			}
			value, err := m.lower(typ.Field[0].Type)
			if err != nil {
				return nil, err
			}
			m.remember(typ, value)
			return value, nil
		}
		// The toolchains the SDK builds with name every atomic Atomic<T>; a
		// type of another form, as an AtomicBool of an older one, would be
		// read as plain storage, so it is refused.
		if strings.HasPrefix(info.Name, "core::sync::atomic::") {
			if !strings.HasPrefix(info.Name, "core::sync::atomic::Atomic<") {
				return nil, fmt.Errorf("%w: %s", errUnsupportedStorage, info.Name)
			}
			value, err := atomicStorage(typ)
			if err != nil {
				return nil, err
			}
			width := value.Size()
			if width != 4 && width != 8 {
				return nil, fmt.Errorf("%w: atomic of %d bytes has no Go atomic view", errUnsupportedStorage, width)
			}
			if typ.ByteSize != width || info.Align < width {
				return nil, fmt.Errorf("%w: unexpected atomic size or alignment", errUnsupportedStorage)
			}
			_, signed := value.(*dwarf.IntType)
			atomic := &atomicType{Integer: &integerType{memoryLayout: layout, Signed: signed}}
			m.remember(typ, atomic)
			return atomic, nil
		}
		if sdk, ok := sdkContainers[base]; ok {
			return m.container(typ, info, layout, sdk)
		}
		if strings.HasPrefix(info.Name, "yanet_shm::rel::RelPtr<") {
			if err := checkRelativePointer(typ, info); err != nil {
				return nil, err
			}
			value := &relativePointer{memoryLayout: layout}
			m.remember(typ, value)
			target, err := m.types.Read(info.Arguments[0])
			if err != nil {
				return nil, err
			}
			value.Target, err = m.lower(target)
			if err != nil {
				return nil, err
			}
			return value, nil
		}
		value := &recordType{memoryLayout: layout, typeSymbol: label}
		m.track(value.Symbol())
		m.remember(typ, value)
		for _, field := range typ.Field {
			if field.Type.Size() == 0 {
				continue
			}
			child, err := m.lower(field.Type)
			if err != nil {
				return nil, fmt.Errorf("field %s: %w", field.Name, err)
			}
			value.Fields = append(value.Fields, storageField{Name: field.Name, Offset: field.ByteOffset, Type: child})
		}
		slices.SortStableFunc(value.Fields, func(left, right storageField) int {
			if left.Offset < right.Offset {
				return -1
			}
			if left.Offset > right.Offset {
				return 1
			}
			return 0
		})
		return value, nil
	case *dwarf.EnumType:
		info := m.types.Metadata[typ]
		if info == nil {
			return nil, fmt.Errorf("%w: no identity for enum %s", errMalformedDWARF, typ.EnumName)
		}
		// A Go integer holds at most 8 bytes, and DWARF gives the values of
		// a wider enum as blocks the reader decodes as zero.
		if !slices.Contains([]int64{1, 2, 4, 8}, typ.ByteSize) {
			return nil, fmt.Errorf("%w: Rust enum %s of %d bytes", errUnsupportedStorage, info.Name, typ.ByteSize)
		}
		signed := info.Signed
		if !info.SignedKnown {
			signed = slices.ContainsFunc(typ.Val, func(value *dwarf.EnumValue) bool { return value.Val < 0 })
		}
		value := &enumType{memoryLayout: layout, Identity: info.Name, Description: "Rust enum " + info.Name, Signed: signed, Scoped: true}
		for _, entry := range typ.Val {
			value.Values = append(value.Values, enumValue{Name: camel(entry.Name), Value: entry.Val})
		}
		m.track(value.Symbol())
		m.remember(typ, value)
		return value, nil
	case *dwarf.IntType, *dwarf.UintType, *dwarf.CharType, *dwarf.UcharType, *dwarf.BoolType, *dwarf.FloatType, *dwarf.VoidType:
		return scalarStorage(typ), nil
	default:
		return nil, fmt.Errorf("%w: Rust DWARF type %T (%s)", errUnsupportedStorage, typ, typ)
	}
}

// instance makes the view of a generic record named by its path generic
// when the record's direct members include slice descriptors. Their
// elements, lowered as ordinary types, become the view's type arguments in
// member order, and the members the layout the generated views check each
// instance against. A descriptor below a direct member has no type argument
// to take, so it fails generation.
func (m *rustFrontend) instance(view *externalType, typ *dwarf.StructType) error {
	fields := slices.Clone(typ.Field)
	slices.SortStableFunc(fields, func(left, right *dwarf.StructField) int {
		return cmp.Compare(left.ByteOffset, right.ByteOffset)
	})
	var members []externalMember
	for _, field := range fields {
		if field.Type.Size() == 0 {
			continue
		}
		member := externalMember{Name: field.Name, Offset: field.ByteOffset, Size: field.Type.Size()}
		if m.types.Descriptor(field.Type) {
			lowered, err := m.lower(field.Type)
			if err != nil {
				return fmt.Errorf("field %s: %w", field.Name, err)
			}
			container, ok := lowered.(*containerType)
			if !ok || container.Name != "VSlice" && container.Name != "Slice" {
				return fmt.Errorf("%w: %s.%s is no slice descriptor", errUnsupportedStorage, view.Identity, field.Name)
			}
			member.Container, member.Argument = container.Name, len(view.Arguments)
			view.Arguments = append(view.Arguments, container.Element)
		} else {
			held, err := m.types.HoldsDescriptor(field.Type, map[dwarf.Type]bool{})
			if err != nil {
				return err
			}
			if held {
				return fmt.Errorf("%w: external view %s holds a slice descriptor inside its member %s, "+
					"where no type argument of its view reaches", errUnsupportedStorage, view.Identity, field.Name)
			}
		}
		members = append(members, member)
	}
	if len(view.Arguments) != 0 {
		view.Members = members
	}
	return nil
}

// OwnsDescriptor reports whether a direct member of a record is a slice
// descriptor.
func (m *rustTypes) OwnsDescriptor(typ *dwarf.StructType) bool {
	return slices.ContainsFunc(typ.Field, func(field *dwarf.StructField) bool {
		return m.Descriptor(field.Type)
	})
}

// Descriptor reports whether a type is a slice descriptor, a record's run of
// values or the box of an owned slice.
func (m *rustTypes) Descriptor(typ dwarf.Type) bool {
	structure, ok := bare(typ).(*dwarf.StructType)
	if !ok || m.Metadata[structure] == nil {
		return false
	}
	base, _, _ := strings.Cut(m.Metadata[structure].Name, "<")
	if descriptorPaths[base] {
		return true
	}
	return base == boxPath && len(structure.Field) == 1 && m.Descriptor(structure.Field[0].Type)
}

// HoldsDescriptor reports whether a type holds a slice descriptor: in its
// fields, its elements, its variants or the targets of its relative
// pointers.
func (m *rustTypes) HoldsDescriptor(typ dwarf.Type, visited map[dwarf.Type]bool) (bool, error) {
	typ = bare(typ)
	if visited[typ] {
		return false, nil
	}
	visited[typ] = true
	var parts []dwarf.Type
	switch value := typ.(type) {
	case *dwarf.ArrayType:
		parts = append(parts, value.Type)
	case *dwarf.StructType:
		if m.Descriptor(value) {
			return true, nil
		}
		for _, field := range value.Field {
			parts = append(parts, field.Type)
		}
		info := m.Metadata[value]
		if info == nil {
			break
		}
		if strings.HasPrefix(info.Name, "yanet_shm::rel::RelPtr<") && len(info.Arguments) == 1 {
			target, err := m.Read(info.Arguments[0])
			if err != nil {
				return false, err
			}
			parts = append(parts, target)
		}
		if info.Variant {
			payloads, err := m.variantMembers(info)
			if err != nil {
				return false, err
			}
			parts = append(parts, payloads...)
		}
	}
	for _, part := range parts {
		if held, err := m.HoldsDescriptor(part, visited); held || err != nil {
			return held, err
		}
	}
	return false, nil
}

// variantMembers returns the types of the members of a tagged enum's
// variants, without reading its tag.
func (m *rustTypes) variantMembers(info *rustType) ([]dwarf.Type, error) {
	reader := m.Data.Reader()
	reader.Seek(info.VariantOffset)
	part, err := reader.Next()
	if err != nil || part == nil || !part.Children {
		return nil, err
	}
	var members []dwarf.Type
	for depth := 1; depth > 0; {
		entry, err := reader.Next()
		if err != nil {
			return nil, err
		}
		if entry == nil {
			return nil, fmt.Errorf("%w: truncated Rust variant part", errMalformedDWARF)
		}
		if entry.Tag == 0 {
			depth--
			continue
		}
		if offset, ok := entry.Val(dwarf.AttrType).(dwarf.Offset); ok && entry.Tag == dwarf.TagMember && depth == 2 {
			member, err := m.Read(offset)
			if err != nil {
				return nil, err
			}
			members = append(members, member)
		}
		if entry.Children {
			depth++
		}
	}
	return members, nil
}

// bare strips the typedefs and qualifiers of a type.
func bare(typ dwarf.Type) dwarf.Type {
	for {
		switch value := typ.(type) {
		case *dwarf.TypedefType:
			typ = value.Type
		case *dwarf.QualType:
			typ = value.Type
		default:
			return typ
		}
	}
}

// variants reads the variant part of a tagged enum: its tag, and one
// payload per explicit tag value.
func (m *rustFrontend) variants(typ *taggedType, info *rustType) error {
	reader := m.types.Data.Reader()
	reader.Seek(info.VariantOffset)
	part, err := reader.Next()
	if err != nil {
		return err
	}
	if part == nil {
		return fmt.Errorf("%w: missing Rust variant part", errMalformedDWARF)
	}
	discriminator, ok := part.Val(dwarf.AttrDiscr).(dwarf.Offset)
	if !ok {
		return fmt.Errorf("%w: Rust enum %s has no explicit tag; an enum of constants needs #[repr(uN)]", errUnsupportedStorage, info.Name)
	}
	tagReader := m.types.Data.Reader()
	tagReader.Seek(discriminator)
	tagEntry, err := tagReader.Next()
	if err != nil {
		return err
	}
	if tagEntry == nil {
		return fmt.Errorf("%w: missing Rust enum tag", errMalformedDWARF)
	}
	location, located := tagEntry.Val(dwarf.AttrDataMemberLoc).(int64)
	offset, typed := tagEntry.Val(dwarf.AttrType).(dwarf.Offset)
	if !located || location != 0 || !typed {
		return fmt.Errorf("%w: Rust enum %s keeps its tag past offset 0", errUnsupportedStorage, info.Name)
	}
	original, err := m.types.Read(offset)
	if err != nil {
		return err
	}
	lowered, err := m.lower(original)
	if err != nil {
		return err
	}
	integer, ok := lowered.(*integerType)
	if !ok || integer.Size <= 0 || integer.Size > 8 || integer.Size > typ.Size {
		return fmt.Errorf("%w: Rust enum %s has no integer tag of at most 8 bytes", errUnsupportedStorage, info.Name)
	}
	typ.Tag = integer
	depth := 1
	var tag int64
	for depth > 0 {
		entry, err := reader.Next()
		if err != nil {
			return err
		}
		if entry == nil {
			return fmt.Errorf("%w: truncated Rust variant part", errMalformedDWARF)
		}
		if entry.Tag == 0 {
			depth--
			continue
		}
		if entry.Tag == dwarf.TagVariant && depth == 1 {
			var exists bool
			tag, exists = entry.Val(dwarf.AttrDiscrValue).(int64)
			if !exists {
				return fmt.Errorf("%w: Rust enum %s has a niche or default variant", errUnsupportedStorage, info.Name)
			}
		}
		if entry.Tag == dwarf.TagMember && depth == 2 {
			name, _ := entry.Val(dwarf.AttrName).(string)
			offset, ok := entry.Val(dwarf.AttrType).(dwarf.Offset)
			if !ok || name == "" {
				return fmt.Errorf("%w: invalid Rust variant member", errMalformedDWARF)
			}
			original, err := m.types.Read(offset)
			if err != nil {
				return err
			}
			lowered, err := m.lower(original)
			if err != nil {
				return err
			}
			body, ok := lowered.(*recordType)
			if !ok || body.Size != typ.Size {
				return fmt.Errorf("%w: a variant of Rust enum %s does not span the enum", errUnsupportedStorage, info.Name)
			}
			for _, field := range body.Fields {
				if field.Offset < integer.Size {
					return fmt.Errorf("%w: a payload of Rust enum %s overlaps its tag", errUnsupportedStorage, info.Name)
				}
			}
			m.payloads[body.Identity] = true
			typ.Variants = append(typ.Variants, variant{Name: camel(name), Tag: tag, Body: body})
		}
		if entry.Children {
			depth++
		}
	}
	if len(typ.Variants) == 0 {
		return fmt.Errorf("%w: Rust enum %s has no variants", errUnsupportedStorage, info.Name)
	}
	return nil
}
