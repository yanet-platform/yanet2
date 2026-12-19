package main

import "slices"

// storageType describes bytes and references, independently of DWARF and Go.
type storageType interface {
	Layout() memoryLayout
}

// memoryLayout is the size of a storage type and the alignment an
// allocation of it needs.
//
// The Rust frontend gives every named type the alignment its DWARF
// records, which may exceed what a Go view can have, and the emitter
// generates an Align constant of it. The C frontend gives none (zero),
// and its views take Go's natural alignment, but for an external view,
// whose alignment is the one Go gives that view.
type memoryLayout struct {
	Size      int64
	Alignment int64
}

// Layout returns the layout, so that every storage type embedding it is
// one.
func (m memoryLayout) Layout() memoryLayout { return m }

// integerType is a two's-complement integer of 1, 2, 4 or 8 bytes.
type integerType struct {
	memoryLayout
	Signed bool
}

// floatType, booleanType and characterType are the scalars they name;
// bytesType is storage kept as raw bytes, as a scalar with no Go type of
// its size.
type floatType struct{ memoryLayout }
type booleanType struct{ memoryLayout }
type characterType struct{ memoryLayout }
type bytesType struct{ memoryLayout }

// atomicType is an integer read and written atomically, a sync/atomic
// value in Go.
type atomicType struct{ Integer *integerType }

func (m *atomicType) Layout() memoryLayout { return m.Integer.Layout() }

// localPointer is an address only the writing process can follow, an
// opaque word in Go.
type localPointer struct{ memoryLayout }

// relativePointer is an offset from its own slot to Target, a shm.Ptr in
// Go.
type relativePointer struct {
	memoryLayout
	Target storageType
}

// containerType is a generic container of the shared-memory package over
// Element, shm.Name in Go: storage a source library and the package lay
// out alike.
type containerType struct {
	memoryLayout
	Name    string
	Element storageType
}

// arrayType is Count elements of Element.
type arrayType struct {
	memoryLayout
	Element storageType
	Count   int64
}

// typeSymbol keeps source identity separate from the requested output name.
type typeSymbol struct {
	Identity    string
	Name        string
	Description string
}

// recordType is a structure: its fields at their offsets.
type recordType struct {
	memoryLayout
	typeSymbol
	Fields []storageField
	// Registration is set only on nominal SDK roots, not their storage.
	Registration *registration
}

type registration struct {
	Kind, Type, Handle, Suffix string
	Release                    bool
	SuffixMode                 string
	Links                      []objectLink
}

type objectLink struct {
	Field, Target string
}

// opaqueType is storage of a known size whose members the views do not
// interpret, as a union.
type opaqueType struct {
	memoryLayout
	typeSymbol
}

// externalType is a type another package declares the view of.
//
// A view of a record whose direct members include chunk or slice
// descriptors is generic: the elements of the descriptors are its type
// arguments, and its members are what the generated views check each
// instance against.
type externalType struct {
	memoryLayout
	typeSymbol
	Package string
	// Pinned asks for a compile-time check that the view has the size of
	// the type it stands for, which comes from another source than the
	// view.
	Pinned bool
	// Base is the path without generic arguments of a generic type named
	// by it, whose binder then covers every instance of a generic view.
	Base string
	// Arguments are a generic view's type arguments, in member order.
	Arguments []storageType
	// Members are a generic view's members by offset, zero-sized ones left
	// out.
	Members []externalMember
}

// externalMember is a member of the record a generic view stands for.
type externalMember struct {
	Name         string
	Offset, Size int64
	// Container is the shm container of a descriptor, VSlice or Slice,
	// whose element is the view's type argument of index Argument. It is
	// empty for another member.
	Container string
	Argument  int
}

// storageField is a member of a record. A flexible member has no bytes of
// its own and is reached through an accessor; a hidden one, which only
// the dataplane follows, gets none.
type storageField struct {
	Name     string
	Offset   int64
	Type     storageType
	Comment  string
	Flexible bool
	Hidden   bool
}

// enumValue is one enumerator: its source name, its Go name and its value.
type enumValue struct {
	SourceName string
	Name       string
	Value      int64
}

// enumType is an integer of named values; a scoped one prefixes its values'
// Go names with its own.
type enumType struct {
	memoryLayout
	typeSymbol
	Signed bool
	Scoped bool
	Values []enumValue
}

// variant is one alternative of a tagged type: its tag and its payload,
// laid out over the whole type.
type variant struct {
	Name string
	Tag  int64
	Body *recordType
}

// taggedType is an enum with payloads: an integer tag at offset 0 and one
// variant per tag.
type taggedType struct {
	memoryLayout
	typeSymbol
	Tag      *integerType
	Variants []variant
}

// constant is a value the source defines, generated as a typed constant:
// an integer of its integer type, or a string.
type constant struct {
	Name string
	// Type is the integer type of Value; nil for a string, whose value is
	// Text.
	Type  *integerType
	Value uint64
	Text  string
}

// typeGraph is what a frontend gives the emitter: the roots and the
// constants.
type typeGraph struct {
	Roots     []storageType
	Constants []constant
	Binders   map[string]externView
}

// namedType is a storage type declared under a name.
type namedType interface {
	storageType
	Symbol() *typeSymbol
}

// Symbol returns the identity and the name of the type.
func (m *typeSymbol) Symbol() *typeSymbol { return m }

// symbol returns the identity and the name of a named storage type, or nil
// for an unnamed one.
func symbol(typ storageType) *typeSymbol {
	if named, ok := typ.(namedType); ok {
		return named.Symbol()
	}
	return nil
}

// storagePair is two types sameStorage compares, recorded to stop at
// cycles.
type storagePair struct{ Left, Right storageType }

// sameStorage compares recursive layouts without requiring identical nodes.
func sameStorage(left, right storageType, visited map[storagePair]bool) bool {
	if left == right {
		return true
	}
	if left == nil || right == nil || left.Layout() != right.Layout() {
		return false
	}
	pair := storagePair{left, right}
	if visited[pair] {
		return true
	}
	visited[pair] = true
	if label := symbol(left); label != nil {
		other := symbol(right)
		if other == nil || label.Identity != other.Identity {
			return false
		}
	}
	switch left := left.(type) {
	case *integerType:
		other, ok := right.(*integerType)
		return ok && left.Signed == other.Signed
	case *floatType:
		_, ok := right.(*floatType)
		return ok
	case *booleanType:
		_, ok := right.(*booleanType)
		return ok
	case *characterType:
		_, ok := right.(*characterType)
		return ok
	case *bytesType:
		_, ok := right.(*bytesType)
		return ok
	case *localPointer:
		_, ok := right.(*localPointer)
		return ok
	case *opaqueType:
		_, ok := right.(*opaqueType)
		return ok
	case *atomicType:
		other, ok := right.(*atomicType)
		return ok && sameStorage(left.Integer, other.Integer, visited)
	case *relativePointer:
		other, ok := right.(*relativePointer)
		return ok && sameStorage(left.Target, other.Target, visited)
	case *containerType:
		other, ok := right.(*containerType)
		return ok && left.Name == other.Name && sameStorage(left.Element, other.Element, visited)
	case *arrayType:
		other, ok := right.(*arrayType)
		return ok && left.Count == other.Count && sameStorage(left.Element, other.Element, visited)
	case *externalType:
		other, ok := right.(*externalType)
		if !ok || left.Package != other.Package || left.Name != other.Name ||
			len(left.Arguments) != len(other.Arguments) || !slices.Equal(left.Members, other.Members) {
			return false
		}
		for idx, argument := range left.Arguments {
			if !sameStorage(argument, other.Arguments[idx], visited) {
				return false
			}
		}
		return true
	case *enumType:
		other, ok := right.(*enumType)
		if !ok || left.Signed != other.Signed || left.Scoped != other.Scoped || len(left.Values) != len(other.Values) {
			return false
		}
		for idx, value := range left.Values {
			if value != other.Values[idx] {
				return false
			}
		}
		return true
	case *recordType:
		other, ok := right.(*recordType)
		if !ok || len(left.Fields) != len(other.Fields) {
			return false
		}
		for idx, field := range left.Fields {
			next := other.Fields[idx]
			if field.Name != next.Name || field.Offset != next.Offset || field.Flexible != next.Flexible || field.Hidden != next.Hidden || !sameStorage(field.Type, next.Type, visited) {
				return false
			}
		}
		return true
	case *taggedType:
		other, ok := right.(*taggedType)
		if !ok || len(left.Variants) != len(other.Variants) || !sameStorage(left.Tag, other.Tag, visited) {
			return false
		}
		for idx, value := range left.Variants {
			next := other.Variants[idx]
			if value.Name != next.Name || value.Tag != next.Tag || !sameStorage(value.Body, next.Body, visited) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
