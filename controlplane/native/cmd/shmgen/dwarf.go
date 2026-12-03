package main

import (
	"debug/dwarf"
	"slices"
)

// unalias follows DWARF typedefs to their underlying type.
func unalias(typ dwarf.Type) dwarf.Type {
	for {
		alias, ok := typ.(*dwarf.TypedefType)
		if !ok {
			return typ
		}
		typ = alias.Type
	}
}

// scalarStorage keeps unsupported arithmetic representations opaque.
func scalarStorage(typ dwarf.Type) storageType {
	layout := memoryLayout{Size: typ.Size()}
	switch typ := typ.(type) {
	case *dwarf.BoolType:
		return &booleanType{layout}
	case *dwarf.CharType:
		if typ.Name == "signed char" {
			return &integerType{memoryLayout: layout, Signed: true}
		}
		return &characterType{layout}
	case *dwarf.UcharType:
		return &characterType{layout}
	case *dwarf.IntType:
		if !rawScalar(typ) {
			return &integerType{memoryLayout: layout, Signed: true}
		}
	case *dwarf.UintType:
		if !rawScalar(typ) {
			return &integerType{memoryLayout: layout}
		}
	case *dwarf.FloatType:
		if !rawScalar(typ) {
			return &floatType{layout}
		}
	case *dwarf.VoidType:
		return &characterType{memoryLayout{Size: 1}}
	}
	return &bytesType{layout}
}

// enumEncoding reports an enumeration's signedness from its underlying type
// or its DWARF encoding, and whether either gives it.
func enumEncoding(data *dwarf.Data, entry *dwarf.Entry) (signed, known bool) {
	if offset, ok := entry.Val(dwarf.AttrType).(dwarf.Offset); ok {
		typ, err := data.Type(offset)
		if err == nil {
			switch typ.(type) {
			case *dwarf.IntType, *dwarf.CharType:
				return true, true
			case *dwarf.UintType, *dwarf.UcharType:
				return false, true
			}
		}
	}
	switch entry.Val(dwarf.AttrEncoding) {
	case int64(5), int64(6):
		return true, true
	case int64(7), int64(8):
		return false, true
	}
	return false, false
}

// rawScalar reports whether a scalar has no Go type of its size, as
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
