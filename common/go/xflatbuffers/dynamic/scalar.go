package dynamic

import (
	"fmt"
	"math"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/reflection"
)

func enumValue(enumeration *reflection.Enum, value any) (*reflection.EnumVal, error) {
	if enumeration == nil {
		return nil, fmt.Errorf("missing enum definition")
	}
	var variant reflection.EnumVal
	for idx := range enumeration.ValuesLength() {
		enumeration.Values(&variant, idx)
		if value == string(variant.Name()) || value == enumNumber(enumeration, variant.Value()) {
			return &variant, nil
		}
	}
	return nil, fmt.Errorf("unknown %s value %v", enumeration.Name(), value)
}

// Reflection stores all enum values as signed integers. YAML uses uint64
// for values above the largest native int.
func enumNumber(enumeration *reflection.Enum, value int64) any {
	if value < 0 && enumeration.UnderlyingType(&reflection.Type{}).BaseType() == reflection.BaseTypeULong {
		return uint64(value)
	}
	return int(value)
}

func writeScalar(data []byte, item element, value any) error {
	if item.Enum != nil {
		variant, err := enumValue(item.Enum, value)
		if err != nil {
			return err
		}
		value = enumNumber(item.Enum, variant.Value())
	}
	switch item.Kind {
	case reflection.BaseTypeBool:
		flag, ok := value.(bool)
		if !ok {
			return fmt.Errorf("expected a boolean")
		}
		flatbuffers.WriteBool(data, flag)
		return nil
	case reflection.BaseTypeFloat, reflection.BaseTypeDouble:
		return writeFloat(data, value)
	}

	// Never round a floating-point YAML value into an integer slot.
	width := len(data) * 8
	var bits uint64
	switch number := value.(type) {
	case int:
		bits = uint64(number)
	case uint64:
		bits = number
	default:
		return fmt.Errorf("expected an integer")
	}
	switch item.Kind {
	case reflection.BaseTypeByte, reflection.BaseTypeShort, reflection.BaseTypeInt, reflection.BaseTypeLong:
		number, ok := value.(int)
		maximum := math.MaxInt64 >> (64 - width)
		if !ok || number < -maximum-1 || number > maximum {
			return fmt.Errorf("invalid %s value %v", item.Kind, value)
		}
	default:
		if number, ok := value.(int); (ok && number < 0) || bits>>width != 0 {
			return fmt.Errorf("invalid %s value %v", item.Kind, value)
		}
	}
	switch len(data) {
	case 1:
		data[0] = byte(bits)
	case 2:
		flatbuffers.WriteUint16(data, uint16(bits))
	case 4:
		flatbuffers.WriteUint32(data, uint32(bits))
	case 8:
		flatbuffers.WriteUint64(data, bits)
	}
	return nil
}

func writeFloat(data []byte, value any) error {
	var number float64
	switch input := value.(type) {
	case float64:
		number = input
	case int:
		number = float64(input)
	case uint64:
		number = float64(input)
	default:
		return fmt.Errorf("expected a number")
	}
	if math.IsNaN(number) || math.IsInf(number, 0) || (len(data) == 4 && math.Abs(number) > math.MaxFloat32) {
		return fmt.Errorf("invalid floating-point value %v", value)
	}
	if len(data) == 4 {
		flatbuffers.WriteFloat32(data, float32(number))
	} else {
		flatbuffers.WriteFloat64(data, number)
	}
	return nil
}
