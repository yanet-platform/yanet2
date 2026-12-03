package main

// storageType describes bytes and references, independently of DWARF and Go.
type storageType interface {
	Layout() memoryLayout
}

type memoryLayout struct {
	Size      int64
	Alignment int64
}

func (m memoryLayout) Layout() memoryLayout { return m }

type integerType struct {
	memoryLayout
	Signed bool
}

type floatType struct{ memoryLayout }
type booleanType struct{ memoryLayout }
type characterType struct{ memoryLayout }
type bytesType struct{ memoryLayout }

type atomicType struct{ Integer *integerType }

func (m *atomicType) Layout() memoryLayout { return m.Integer.Layout() }

type localPointer struct{ memoryLayout }
type relativePointer struct {
	memoryLayout
	Target storageType
}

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

type recordType struct {
	memoryLayout
	typeSymbol
	Fields []storageField
}

type opaqueType struct {
	memoryLayout
	typeSymbol
}

type externalType struct {
	memoryLayout
	typeSymbol
	Package string
	// Pinned asks for a compile-time check that the view has the size of
	// the type it stands for, which comes from another source than the
	// view.
	Pinned bool
}

type storageField struct {
	Name     string
	Offset   int64
	Type     storageType
	Comment  string
	Flexible bool
	Hidden   bool
}

type enumValue struct {
	SourceName string
	Name       string
	Value      int64
}

type enumType struct {
	memoryLayout
	typeSymbol
	Signed bool
	Scoped bool
	Values []enumValue
}

type variant struct {
	Name string
	Tag  int64
	Body *recordType
}

type taggedType struct {
	memoryLayout
	typeSymbol
	Tag      *integerType
	Variants []variant
}

type constant struct {
	Name  string
	Type  *integerType
	Value uint64
}

type typeGraph struct {
	Roots     []storageType
	Constants []constant
}

type namedType interface {
	storageType
	Symbol() *typeSymbol
}

func (m *typeSymbol) Symbol() *typeSymbol { return m }

func symbol(typ storageType) *typeSymbol {
	if named, ok := typ.(namedType); ok {
		return named.Symbol()
	}
	return nil
}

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
	case *arrayType:
		other, ok := right.(*arrayType)
		return ok && left.Count == other.Count && sameStorage(left.Element, other.Element, visited)
	case *externalType:
		other, ok := right.(*externalType)
		return ok && left.Package == other.Package && left.Name == other.Name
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
