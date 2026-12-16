package main

import (
	"cmp"
	"debug/dwarf"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
)

// cFrontend lowers the C structures and enumerations a binary's DWARF
// describes to the storage graph, applying what the C declarations do not
// say about pointers.
type cFrontend struct {
	data                       *dwarf.Data
	order                      binary.ByteOrder
	normalized                 map[dwarf.Offset]bool
	definitions                map[string][]dwarf.Offset
	enums                      map[string][]*dwarf.EnumType
	signedEnums                map[*dwarf.EnumType]bool
	atomics                    map[dwarf.Type]dwarf.Type
	conflicts                  []string
	locals, relatives, matched map[string]bool
	externs                    map[string]externView
	reached                    map[string]bool
	lowered                    map[dwarf.Type]storageType
	declarations               map[string]dwarf.Type
}

// newCFrontend indexes the definitions of the binary's structures and
// enumerations and its _Atomic types.
func newCFrontend(data *dwarf.Data, order binary.ByteOrder, options options) (*cFrontend, error) {
	m := &cFrontend{
		data:         data,
		order:        order,
		normalized:   map[dwarf.Offset]bool{},
		externs:      options.Externs,
		lowered:      map[dwarf.Type]storageType{},
		declarations: map[string]dwarf.Type{},
		locals:       options.Locals,
		relatives:    options.Relatives,
		matched:      map[string]bool{},
		reached:      map[string]bool{},
		definitions:  map[string][]dwarf.Offset{},
		atomics:      map[dwarf.Type]dwarf.Type{},

		enums:       map[string][]*dwarf.EnumType{},
		signedEnums: map[*dwarf.EnumType]bool{},
	}
	reader := data.Reader()
	depth := 0
	for {
		entry, err := reader.Next()
		if err != nil {
			return nil, err
		}
		if entry == nil {
			break
		}
		if entry.Tag == 0 {
			if depth == 0 {
				return nil, fmt.Errorf("unexpected end of DWARF children at %#x", entry.Offset)
			}
			depth--
			continue
		}
		if entry.Children {
			depth++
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

// readType normalizes bit-fields only in records reachable from a requested
// definition. Unrelated records can contain types Go cannot decode.
func (m *cFrontend) readType(offset dwarf.Offset) (dwarf.Type, error) {
	typ, err := m.data.Type(offset)
	if err != nil || m.normalized[offset] {
		return typ, err
	}
	// Mark the type before following pointers back to the same record.
	m.normalized[offset] = true
	reader := m.data.Reader()
	reader.Seek(offset)
	entry, err := reader.Next()
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, fmt.Errorf("missing DWARF type at %#x", offset)
	}
	if record, ok := typ.(*dwarf.StructType); ok && entry.Children {
		err = m.normalizeMembers(record, reader)
	} else if target, ok := entry.Val(dwarf.AttrType).(dwarf.Offset); ok {
		_, err = m.readType(target)
	}
	return typ, err
}

// normalizeMembers matches direct member entries to their cached fields.
func (m *cFrontend) normalizeMembers(record *dwarf.StructType, reader *dwarf.Reader) error {
	var previous *dwarf.ArrayType
	for idx := 0; idx < len(record.Field); {
		entry, err := reader.Next()
		if err != nil {
			return err
		}
		if entry == nil || entry.Tag == 0 {
			return fmt.Errorf("missing DWARF member %d of %s", idx, record)
		}
		if entry.Children || entry.Tag != dwarf.TagMember {
			reader.SkipChildren()
			continue
		}
		field := record.Field[idx]
		if offset, ok := entry.Val(dwarf.AttrBitOffset).(int64); ok {
			m.normalizeBitOffset(field, offset)
		}
		if field.BitSize > 0 && previous != nil {
			m.restoreArray(record.Field[idx-1], previous, field.DataBitOffset)
		}
		previous = nil
		if reference, ok := entry.Val(dwarf.AttrType).(dwarf.Offset); ok {
			declared, err := m.readType(reference)
			if err != nil {
				return err
			}
			previous, _ = declared.(*dwarf.ArrayType)
		}
		idx++
	}
	return nil
}

// restoreArray recovers the declared bound unless the array would overlap
// the bit-field, as a zero-length marker encoded with one element would.
//
// When the bit-field's byte offset is absent or points to the same storage
// unit, Go's DWARF reader can zero the count on a copy of the array type.
func (m *cFrontend) restoreArray(field *dwarf.StructField, declared *dwarf.ArrayType, bitOffset int64) {
	if declared.Count > 0 && m.size(declared) <= bitOffset/8-field.ByteOffset {
		field.Type = declared
	}
}

// normalizeBitOffset converts the legacy offset from the high end of a
// storage unit to the bit position from the start of the structure.
//
// Only the raw entry distinguishes a zero offset from an absent one.
func (m *cFrontend) normalizeBitOffset(field *dwarf.StructField, offset int64) {
	if m.order == binary.LittleEndian {
		size := field.ByteSize
		if size == 0 {
			size = field.Type.Size()
		}
		offset = size*8 - offset - field.BitSize
	}
	field.DataBitOffset = field.ByteOffset*8 + offset
	field.ByteOffset, field.BitOffset = 0, 0
}

// addAtomic records the type an _Atomic qualifier applies to.
//
// debug/dwarf caches types by offset, so a field typed by this qualifier
// refers to the same value as the key.
func (m *cFrontend) addAtomic(entry *dwarf.Entry) error {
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
func (m *cFrontend) addEnum(entry *dwarf.Entry) error {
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

// enumDefinition returns the enumeration of that name, reconciled across
// the compilation units that declare it, or nil when the binary has none.
func (m *cFrontend) enumDefinition(name string) (*dwarf.EnumType, error) {
	return m.reconcileEnums(name, m.enums[name])
}

// reconcileEnums reconciles the integer representation and enumerators
// recorded in different compilation units.
//
// A forward declaration can supply a width or signedness while omitting
// the enumerators. Only the properties present in both units must agree.
func (m *cFrontend) reconcileEnums(name string, entries []*dwarf.EnumType) (*dwarf.EnumType, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	label := "enum " + name
	if name == "" {
		label = "anonymous enum"
	}
	disagreement := func(first, other *dwarf.EnumType) error {
		return fmt.Errorf("%s: %w:\n%s\n%s", label, errDefinitionsDisagree, m.enumSignature(first), m.enumSignature(other))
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

// enumSignature describes an enumeration's size, signedness and
// enumerators, for a report of a disagreement.
func (m *cFrontend) enumSignature(typ *dwarf.EnumType) string {
	sign := "unknown signedness"
	if m.signedEnums[typ] {
		sign = "signed"
	} else if _, known := m.signedEnums[typ]; known {
		sign = "unsigned"
	}
	return fmt.Sprintf("size %d %s %s", typ.ByteSize, sign, typ)
}

// enumView selects the complete enumeration when another unit defines it.
func (m *cFrontend) enumView(typ *dwarf.EnumType) *dwarf.EnumType {
	full, err := m.enumDefinition(typ.EnumName)
	if err != nil {
		m.conflicts = append(m.conflicts, err.Error())
	} else if full != nil {
		return full
	}
	return typ
}

// definition returns the complete definition of a structure or union, or
// nil when the binary has none.
//
// A structure compiled into several units has one definition per unit;
// they must agree field by field, else two parts of the binary disagree
// about the bytes they share.
func (m *cFrontend) definition(name string) (*dwarf.StructType, error) {
	offsets := m.definitions[name]
	if len(offsets) == 0 {
		return nil, nil
	}
	var first *dwarf.StructType
	for _, offset := range offsets {
		typ, err := m.readType(offset)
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

// compareStructs fails when two definitions of a structure differ, their
// enumerations included.
func (m *cFrontend) compareStructs(name string, first, other *dwarf.StructType) error {
	var left, right []*dwarf.EnumType
	firstLayout := m.structSignature(first, &left)
	otherLayout := m.structSignature(other, &right)
	if firstLayout != otherLayout || len(left) != len(right) {
		return fmt.Errorf("struct %s: %w:\n%s\n%s", name, errDefinitionsDisagree, firstLayout, otherLayout)
	}
	for idx, enum := range left {
		if _, err := m.reconcileEnums(enum.EnumName, []*dwarf.EnumType{enum, right[idx]}); err != nil {
			return fmt.Errorf("struct %s: definitions disagree: %w", name, err)
		}
	}
	return nil
}

// structSignature describes a structure's size and fields as one string
// two definitions are compared by.
func (m *cFrontend) structSignature(typ *dwarf.StructType, enums *[]*dwarf.EnumType) string {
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
func (m *cFrontend) fieldSignature(typ dwarf.Type, enums *[]*dwarf.EnumType) string {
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

// underlying strips qualifiers, _Atomic included: they change how C
// accesses a value, not its layout.
func (m *cFrontend) underlying(typ dwarf.Type) dwarf.Type {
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
func (m *cFrontend) resolved(typ dwarf.Type) dwarf.Type {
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
func (m *cFrontend) isAtomic(typ dwarf.Type) bool {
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
func (m *cFrontend) size(typ dwarf.Type) int64 {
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

// goAlign returns the alignment Go gives the view generated for a C type.
//
// It is at most a word, one for a union kept as raw bytes, and one for a
// structure member that C packed off its natural alignment.
func (m *cFrontend) goAlign(typ dwarf.Type) int64 {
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

// isPointer reports whether a C type is an 8-byte pointer.
func (m *cFrontend) isPointer(typ dwarf.Type) bool {
	_, ok := m.resolved(typ).(*dwarf.PtrType)
	return ok && m.size(typ) == 8
}

// flexibleArray returns the array type of a flexible array member, or nil
// for any other member.
func (m *cFrontend) flexibleArray(typ dwarf.Type) *dwarf.ArrayType {
	if array, ok := m.resolved(typ).(*dwarf.ArrayType); ok && m.size(array) == 0 {
		return array
	}
	return nil
}

// enumSigned uses the DWARF encoding or underlying integer type when
// known and otherwise infers signedness from a negative enumerator.
func (m *cFrontend) enumSigned(typ *dwarf.EnumType) bool {
	if signed, known := m.signedEnums[typ]; known {
		return signed
	}
	return slices.ContainsFunc(typ.Val, func(value *dwarf.EnumValue) bool {
		return value.Val < 0
	})
}

// checkKeys fails on a local or relative struct.field key no view field took.
//
// A renamed field or structure would otherwise leave a pointer silently
// typed as a shared one.
func (m *cFrontend) checkKeys() error {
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

// checkExterns fails on an external structure no view field took, so a
// misspelt name does not pass unnoticed.
func (m *cFrontend) checkExterns() error {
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

// Load lowers the roots, after checking that every definition of each in
// the binary has one layout, and the enumerators of the enumerations named
// as constants to unsigned constants of their size.
//
// Every definition of such an enumeration must agree. An enumerator's
// constant is named after it less the prefix it shares with its
// enumeration's name: in enum native_layout_u32, the enumerator
// native_layout_module_ABI_version becomes ModuleABIVersion.
func (m *cFrontend) Load(roots, constants []string) (*typeGraph, error) {
	graph := &typeGraph{}
	for _, name := range roots {
		if _, ok := m.externs[name]; ok {
			return nil, fmt.Errorf("%w: struct %s", errExternalRoot, name)
		}
		typ, err := m.definition(name)
		if err != nil {
			return nil, err
		}
		if typ == nil {
			return nil, fmt.Errorf("struct %s: no definition in the binary", name)
		}
		lowered, err := m.lower(typ, camel(name))
		if err != nil {
			return nil, err
		}
		graph.Roots = append(graph.Roots, lowered)
	}
	for _, name := range constants {
		typ, err := m.enumDefinition(name)
		if err != nil {
			return nil, err
		}
		if typ == nil || len(typ.Val) == 0 {
			return nil, fmt.Errorf("enum %s: no definition in the binary", name)
		}
		if m.enumSigned(typ) {
			return nil, fmt.Errorf("enum %s: signed, by its underlying type or a negative enumerator", name)
		}
		if !slices.Contains([]int64{1, 2, 4, 8}, typ.ByteSize) {
			return nil, fmt.Errorf("enum %s: %d bytes is no integer size", name, typ.ByteSize)
		}
		for _, value := range typ.Val {
			key := camel(enumeratorStem(name, value.Name))
			if key == "" {
				return nil, fmt.Errorf("enum %s: enumerator %s names no constant", name, value.Name)
			}
			unsigned, err := unsignedValue(value.Val, typ.ByteSize)
			if err != nil {
				return nil, err
			}
			graph.Constants = append(graph.Constants, constant{Name: key, Type: &integerType{Size: typ.ByteSize}, Value: unsigned})
		}
	}
	if len(m.conflicts) > 0 {
		slices.Sort(m.conflicts)
		return nil, fmt.Errorf("types disagree between compilation units:\n%s", strings.Join(m.conflicts, "\n"))
	}
	if err := m.checkKeys(); err != nil {
		return nil, err
	}
	if err := m.checkExterns(); err != nil {
		return nil, err
	}
	return graph, nil
}

// declare reconciles source declarations before lowering erases qualifiers.
func (m *cFrontend) declare(name string, typ dwarf.Type) error {
	previous, ok := m.declarations[name]
	if !ok {
		m.declarations[name] = typ
		return nil
	}
	switch previous := previous.(type) {
	case *dwarf.StructType:
		if current, ok := typ.(*dwarf.StructType); ok {
			return m.compareStructs(name, previous, current)
		}
	case *dwarf.EnumType:
		if current, ok := typ.(*dwarf.EnumType); ok {
			_, err := m.reconcileEnums(name, []*dwarf.EnumType{previous, current})
			return err
		}
	}
	return fmt.Errorf("%s names both a structure and an enumeration", name)
}

// lower returns the storage of a C type; context names the view of an
// anonymous structure after the field that holds it.
func (m *cFrontend) lower(original dwarf.Type, context string) (storageType, error) {
	original = m.underlying(original)
	if alias, ok := original.(*dwarf.TypedefType); ok {
		switch typ := m.underlying(alias.Type).(type) {
		case *dwarf.StructType:
			if typ.StructName != "" {
				return m.lower(alias.Type, context)
			}
		case *dwarf.EnumType:
			if typ.EnumName != "" {
				return m.lower(alias.Type, context)
			}
		default:
			return m.lower(alias.Type, context)
		}
		context = camel(alias.Name)
	}
	typ := m.resolved(original)
	if enumeration, ok := typ.(*dwarf.EnumType); ok && enumeration.EnumName == "" {
		if _, named := original.(*dwarf.TypedefType); !named {
			return &integerType{Size: typ.Size(), Signed: m.enumSigned(enumeration)}, nil
		}
	}
	if cached, ok := m.lowered[typ]; ok {
		return cached, nil
	}
	layout := memoryLayout{Size: m.size(typ)}
	switch typ := typ.(type) {
	case *dwarf.StructType:
		if view, ok := m.externs[typ.StructName]; ok {
			m.reached[typ.StructName] = true
			return &externalType{Size: typ.ByteSize, Alignment: m.goAlign(typ), Identity: typ.StructName, Name: cmp.Or(view.Name, camel(typ.StructName)), Package: view.Package}, nil
		}
		if typ.StructName != "" {
			full, err := m.definition(typ.StructName)
			if err != nil {
				return nil, err
			}
			if full == nil {
				return &characterType{memoryLayout{Size: 1}}, nil
			}
			if full != typ {
				value, err := m.lower(full, camel(typ.StructName))
				m.lowered[original] = value
				return value, err
			}
			context = camel(typ.StructName)
		}
		if err := m.declare(context, typ); err != nil {
			return nil, err
		}
		source := typ.StructName
		if source == "" {
			source = "<anonymous>"
		}
		identity := typeSymbol{Identity: typ.StructName, Name: context, Description: "C " + typ.Kind + " " + source}
		if typ.Kind == "union" {
			value := &opaqueType{memoryLayout: layout, typeSymbol: identity}
			m.lowered[typ] = value
			return value, nil
		}
		value := &recordType{memoryLayout: layout, typeSymbol: identity}
		m.lowered[original] = value
		m.lowered[typ] = value
		fields, err := m.fields(typ, context)
		if err != nil {
			return nil, err
		}
		value.Fields = fields
		return value, nil
	case *dwarf.EnumType:
		if typ.EnumName != "" {
			full := m.enumView(typ)
			if full != typ {
				return m.lower(full, context)
			}
			context = camel(typ.EnumName)
		}
		if err := m.declare(context, typ); err != nil {
			return nil, err
		}
		value := &enumType{memoryLayout: layout, Identity: typ.EnumName, Name: context, Description: "C enum " + typ.EnumName, Signed: m.enumSigned(typ)}
		for _, entry := range typ.Val {
			value.Values = append(value.Values, enumValue{SourceName: entry.Name, Name: camel(strings.ToLower(entry.Name)), Value: entry.Val})
		}
		m.lowered[typ] = value
		return value, nil
	case *dwarf.PtrType:
		switch m.resolved(typ.Type).(type) {
		case *dwarf.FuncType:
			return &localPointer{memoryLayout{Size: 8}}, nil
		case *dwarf.VoidType, nil:
			return &relativePointer{memoryLayout: layout, Target: &characterType{memoryLayout{Size: 1}}}, nil
		}
		value := &relativePointer{memoryLayout: layout}
		m.lowered[typ] = value
		target, err := m.lower(typ.Type, context+"Target")
		if err != nil {
			return nil, err
		}
		value.Target = target
		return value, nil
	case *dwarf.ArrayType:
		element, err := m.lower(typ.Type, context+"Element")
		if err != nil {
			return nil, err
		}
		return &arrayType{memoryLayout: layout, Element: element, Count: typ.Count}, nil
	default:
		return scalarStorage(typ), nil
	}
}

// aliased returns the unnamed structure a union holds, beside arrays of its
// bytes or alone, or nil for any other type.
//
// Such a union is the structure: the arrays are the same fields as raw
// words, which code writes at once. A union with a scalar or with a named
// structure has members to choose from, and stays opaque.
func (m *cFrontend) aliased(typ dwarf.Type) *dwarf.StructType {
	union, ok := m.resolved(typ).(*dwarf.StructType)
	if !ok || union.Kind != "union" {
		return nil
	}
	var record *dwarf.StructType
	for _, field := range union.Field {
		member := m.resolved(field.Type)
		switch member := member.(type) {
		case *dwarf.ArrayType:
		case *dwarf.StructType:
			if member.Kind != "struct" || member.StructName != "" || record != nil {
				return nil
			}
			record = member
		default:
			return nil
		}
	}
	return record
}

// fields lowers the members of a structure whose view is named context.
//
// The view of an unnamed type a member holds is named after the member's
// field in the structure's view, so the names the emitter gives the fields
// are replayed in their order: bit-field runs, pointers and members alike,
// flexible arrays aside, as the emitter names those apart. The fields of a
// union aliased by its arrays are the structure's own: they take the
// member's offset and the holding structure's name in the pointer keys,
// and what follows the union starts after its whole size.
func (m *cFrontend) fields(typ *dwarf.StructType, context string) ([]storageField, error) {
	var result []storageField
	cursor := int64(0)
	used := map[string]bool{}
	// The members of one structure at its base offset, the named structure
	// holding it owning the pointer keys.
	var visit func(owner string, base int64, typ *dwarf.StructType) error
	visit = func(owner string, base int64, typ *dwarf.StructType) error {
		for idx := 0; idx < len(typ.Field); idx++ {
			field := typ.Field[idx]
			if field.BitSize != 0 {
				// A bit-field's position counts from the structure declaring
				// it, which a union may hold away from the start of the named
				// one.
				first := base*8 + field.DataBitOffset
				if first == base*8 && field.ByteOffset != 0 {
					first = (base + field.ByteOffset) * 8
				}
				last := first + field.BitSize
				names := []string{field.Name}
				for idx+1 < len(typ.Field) && typ.Field[idx+1].BitSize != 0 {
					idx++
					next := typ.Field[idx]
					last = max(last, base*8+next.DataBitOffset+next.BitSize)
					names = append(names, next.Name)
				}
				start := max(first/8, cursor)
				size := (last+7)/8 - start
				name := fmt.Sprintf("Bits%d", start)
				unique(used, viewFieldName(name, start))
				result = append(result, storageField{
					Name:    name,
					Offset:  start,
					Type:    &bytesType{memoryLayout{Size: size}},
					Comment: "bit-fields " + strings.Join(names, ", "),
				})
				cursor = start + size
				continue
			}
			if record := m.aliased(field.Type); record != nil {
				if err := visit(owner, base+field.ByteOffset, record); err != nil {
					return err
				}
				cursor = base + field.ByteOffset + m.size(field.Type)
				continue
			}
			key := owner + "." + field.Name
			local, relative := m.locals[key], m.relatives[key]
			if local && relative {
				return fmt.Errorf("struct %s: field %s is both local and relative", owner, field.Name)
			}
			if local || relative {
				m.matched[key] = true
			}
			value := storageField{Name: field.Name, Offset: base + field.ByteOffset}
			if array := m.flexibleArray(field.Type); array != nil {
				if relative {
					return fmt.Errorf("struct %s: field %s is a flexible array but -relative requires a pointer to 8-byte pointers", owner, field.Name)
				}
				value.Flexible = true
				// One named local holds the absolute pointers only the dataplane
				// fills and follows: it gets no accessor, so its element type is
				// not lowered, and types only the dataplane uses get no view.
				if local {
					if !m.isPointer(array.Type) {
						return fmt.Errorf("struct %s: field %s is local but no flexible array of 8-byte pointers", owner, field.Name)
					}
					value.Hidden = true
					result = append(result, value)
					continue
				}
				element, err := m.lower(array.Type, context+camel(field.Name)+"Element")
				if err != nil {
					return err
				}
				value.Type = element
			} else if local || relative || strings.HasPrefix(field.Name, "abs_") {
				unique(used, viewFieldName(field.Name, base+field.ByteOffset))
				pointer, ok := m.resolved(field.Type).(*dwarf.PtrType)
				if !ok || m.size(field.Type) != 8 {
					return fmt.Errorf("struct %s: field %s is local or relative but no 8-byte pointer", owner, field.Name)
				}
				value.Type = &localPointer{memoryLayout{Size: 8}}
				if relative {
					if !m.isPointer(pointer.Type) {
						return fmt.Errorf("struct %s: field %s is relative but no pointer to 8-byte pointers", owner, field.Name)
					}
					value.Type = &relativePointer{Size: 8, Target: value.Type}
				}
			} else {
				fieldName := unique(used, viewFieldName(field.Name, base+field.ByteOffset))
				lowered, err := m.lower(field.Type, context+fieldName)
				if err != nil {
					return err
				}
				value.Type = lowered
				if m.isAtomic(field.Type) {
					value.Comment = "atomic"
				}
			}
			result = append(result, value)
			if !value.Flexible {
				cursor = value.Offset + value.Type.Layout().Size
			}
		}
		return nil
	}
	if err := visit(typ.StructName, 0, typ); err != nil {
		return nil, err
	}
	return result, nil
}
