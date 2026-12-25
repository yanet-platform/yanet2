// Package reflection reads the FlatBuffers compiler's binary schemas.
package reflection

import "fmt"

// Layout resolves the wire types and table names used by both generated
// bindings and dynamic clients. Indices follow the schema's object vector.
func (m *Schema) Layout() ([][]FieldDescriptor, map[string]int, error) {
	tables := make([][]FieldDescriptor, m.ObjectsLength())
	indices := map[string]int{}
	for idx := range m.ObjectsLength() {
		var object Object
		m.Objects(&object, idx)
		tables[idx] = []FieldDescriptor{}
		if object.IsStruct() {
			size, align := object.Bytesize(), object.Minalign()
			if size <= 0 || size > 65535 || align <= 0 || align&(align-1) != 0 || size%align != 0 {
				return nil, nil, fmt.Errorf("%s: invalid struct layout", object.Name())
			}
			continue
		}
		indices[string(object.Name())] = idx
		for fieldIndex := range object.FieldsLength() {
			var field Field
			object.Fields(&field, fieldIndex)
			if int(field.Id()) >= object.FieldsLength() || int(field.Offset()) != 4+2*int(field.Id()) {
				return nil, nil, fmt.Errorf("%s.%s: invalid table slot", object.Name(), field.Name())
			}
			if field.Deprecated() {
				continue
			}
			descriptor, err := m.readField(&field)
			if err != nil {
				return nil, nil, fmt.Errorf("%s.%s: %w", object.Name(), field.Name(), err)
			}
			tables[idx] = append(tables[idx], descriptor)
		}
	}
	return tables, indices, nil
}

// FieldDescriptor records indices into the schema's object list. This keeps
// cycles intact in both output languages.
type FieldDescriptor struct {
	Slot     uint16          `json:"slot"`
	Required bool            `json:"required,omitempty"`
	Vector   bool            `json:"vector,omitempty"`
	Size     uint32          `json:"size,omitempty"`
	Align    uint32          `json:"align,omitempty"`
	String   bool            `json:"string,omitempty"`
	Table    *int32          `json:"table,omitempty"`
	Union    map[int64]int32 `json:"union,omitempty"`
}

func (m *Schema) readField(field *Field) (FieldDescriptor, error) {
	var attribute KeyValue
	if field.Offset64() || field.AttributesByKey(&attribute, "nested_flatbuffer") ||
		field.AttributesByKey(&attribute, "flexbuffer") {
		return FieldDescriptor{}, fmt.Errorf("unsupported offset or nested buffer")
	}
	result := FieldDescriptor{Slot: field.Offset(), Required: field.Required()}
	dataType := field.Type(nil)
	kind, width := dataType.BaseType(), dataType.BaseSize()
	if kind == BaseTypeVector {
		result.Vector = true
		kind, width = dataType.Element(), dataType.ElementSize()
	}
	switch {
	case kind >= BaseTypeUType && kind <= BaseTypeDouble:
		if width != ScalarSize(kind) || int(dataType.Index()) >= m.EnumsLength() {
			return FieldDescriptor{}, fmt.Errorf("invalid scalar type")
		}
		result.Size, result.Align = width, width
	case kind == BaseTypeString:
		result.String = true
	case kind == BaseTypeObj:
		var object Object
		if dataType.Index() < 0 || int(dataType.Index()) >= m.ObjectsLength() {
			return FieldDescriptor{}, fmt.Errorf("invalid object index %d", dataType.Index())
		}
		m.Objects(&object, int(dataType.Index()))
		if object.IsStruct() {
			result.Size, result.Align = uint32(object.Bytesize()), uint32(object.Minalign())
		} else {
			result.Table = new(dataType.Index())
		}
	case kind == BaseTypeUnion && !result.Vector:
		var union Enum
		if dataType.Index() < 0 || int(dataType.Index()) >= m.EnumsLength() || field.Id() == 0 {
			return FieldDescriptor{}, fmt.Errorf("invalid union type")
		}
		m.Enums(&union, int(dataType.Index()))
		result.Union = map[int64]int32{}
		for idx := range union.ValuesLength() {
			var variant EnumVal
			union.Values(&variant, idx)
			if variant.Value() == 0 {
				continue
			}
			target := variant.UnionType(nil)
			var object Object
			if variant.Value() < 0 || variant.Value() > 255 || target == nil || target.BaseType() != BaseTypeObj ||
				target.Index() < 0 || int(target.Index()) >= m.ObjectsLength() ||
				!m.Objects(&object, int(target.Index())) || object.IsStruct() {
				return FieldDescriptor{}, fmt.Errorf("unsupported union member %s", variant.Name())
			}
			result.Union[variant.Value()] = target.Index()
		}
	default:
		return FieldDescriptor{}, fmt.Errorf("unsupported field type %s", kind)
	}
	return result, nil
}

// ScalarSize returns the inline width of a scalar, or zero for other types.
func ScalarSize(kind BaseType) uint32 {
	switch kind {
	case BaseTypeUType, BaseTypeBool, BaseTypeByte, BaseTypeUByte:
		return 1
	case BaseTypeShort, BaseTypeUShort:
		return 2
	case BaseTypeInt, BaseTypeUInt, BaseTypeFloat:
		return 4
	case BaseTypeLong, BaseTypeULong, BaseTypeDouble:
		return 8
	default:
		return 0
	}
}
