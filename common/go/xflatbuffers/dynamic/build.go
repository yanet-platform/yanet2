package dynamic

import (
	"fmt"
	"net/netip"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/reflection"
)

// Build writes one request from a decoded YAML mapping. Fields are visited
// in schema order so equivalent mappings produce identical messages.
func (m *Method) Build(values map[string]any) (*flatbuffers.Builder, error) {
	builder := flatbuffers.NewBuilder(1024)
	writer := encoder{Builder: builder, schema: m.schema}
	root, err := writer.Table(&m.request, values)
	if err != nil {
		return nil, err
	}
	builder.Finish(root)
	return builder, nil
}

type encoder struct {
	*flatbuffers.Builder
	schema *reflection.Schema
	depth  int
}

// A vector and a single value share the same element representation.
// Size is zero for values written through a relative offset.
type element struct {
	Kind          reflection.BaseType
	Object        *reflection.Object
	Enum          *reflection.Enum
	Size, Align   int
	PutPrefix     func(*flatbuffers.Builder, netip.Prefix) error
	PutNetwork    func(*flatbuffers.Builder, string) error
	AddressString bool
	PrefixString  bool
	MACString     bool
}

func (m *encoder) element(field *reflection.Field) (element, error) {
	dataType := field.Type(&reflection.Type{})
	kind := dataType.BaseType()
	if kind == reflection.BaseTypeVector {
		kind = dataType.Element()
	}
	width := int(reflection.ScalarSize(kind))
	result := element{Kind: kind, Size: width, Align: width}
	index := int(dataType.Index())
	if kind == reflection.BaseTypeObj {
		var object reflection.Object
		if index < 0 || index >= m.schema.ObjectsLength() {
			return element{}, fmt.Errorf("invalid object index %d", index)
		}
		m.schema.Objects(&object, index)
		result.Object = &object
		var attribute reflection.KeyValue
		if string(object.Name()) == "common.commonfb.v1.IPAddress" && field.AttributesByKey(&attribute, "yaml_address_string") {
			if !hasAddressLayout(&object) {
				return element{}, fmt.Errorf("incompatible IP address layout")
			}
			result.AddressString = true
		} else if string(object.Name()) == "common.commonfb.v1.IPPrefix" && field.AttributesByKey(&attribute, "yaml_network_string") {
			if object.IsStruct() || object.FieldsLength() != 2 {
				return element{}, fmt.Errorf("incompatible IP prefix layout")
			}
			result.PrefixString = true
		} else if object.IsStruct() {
			result.Size, result.Align = int(object.Bytesize()), int(object.Minalign())
			switch string(object.Name()) {
			case "common.commonfb.v1.MACAddress":
				result.MACString = field.AttributesByKey(&attribute, "yaml_mac_string")
				if result.MACString && (result.Size != flatbuffers.SizeUint64 || result.Align != flatbuffers.SizeUint64) {
					return element{}, fmt.Errorf("incompatible MAC address layout")
				}
			case "common.commonfb.v1.IPv4Address":
				result.AddressString = field.AttributesByKey(&attribute, "yaml_address_string")
				if result.AddressString && (result.Size != 4 || result.Align != 4) {
					return element{}, fmt.Errorf("incompatible IPv4 address layout")
				}
			case "common.commonfb.v1.IPv6Address":
				result.AddressString = field.AttributesByKey(&attribute, "yaml_address_string")
				if result.AddressString && (result.Size != 16 || result.Align != 8) {
					return element{}, fmt.Errorf("incompatible IPv6 address layout")
				}
			case "common.commonfb.v1.IPv4Prefix":
				if result.Size != commonfb.IPv4PrefixSize || result.Align != 4 {
					return element{}, fmt.Errorf("incompatible IPv4 prefix layout")
				}
				result.PutPrefix = commonfb.PutIPv4Prefix
			case "common.commonfb.v1.IPv6Prefix":
				if result.Size != commonfb.IPv6PrefixSize || result.Align != 8 {
					return element{}, fmt.Errorf("incompatible IPv6 prefix layout")
				}
				result.PutPrefix = commonfb.PutIPv6Prefix
			case "common.commonfb.v1.IPv4Network":
				if !field.AttributesByKey(&attribute, "yaml_network_string") {
					break
				}
				if result.Size != 8 || result.Align != 4 {
					return element{}, fmt.Errorf("incompatible IPv4 network layout")
				}
				result.PutNetwork = putNetwork4
			case "common.commonfb.v1.IPv6Network":
				if !field.AttributesByKey(&attribute, "yaml_network_string") {
					break
				}
				if result.Size != 32 || result.Align != 8 {
					return element{}, fmt.Errorf("incompatible IPv6 network layout")
				}
				result.PutNetwork = putNetwork6
			}
		}
	} else if index >= 0 {
		var enumeration reflection.Enum
		if index >= m.schema.EnumsLength() {
			return element{}, fmt.Errorf("invalid enum index %d", index)
		}
		m.schema.Enums(&enumeration, index)
		result.Enum = &enumeration
	}
	return result, nil
}

// An external schema may reuse the name with a different wire layout.
func hasAddressLayout(object *reflection.Object) bool {
	var field reflection.Field
	if object.IsStruct() || object.FieldsLength() != 1 || !object.FieldsByKey(&field, "addr") || field.Deprecated() {
		return false
	}
	octets := field.Type(&reflection.Type{})
	return octets.BaseType() == reflection.BaseTypeVector &&
		octets.Element() == reflection.BaseTypeUByte && octets.Index() < 0
}

// Table builds every referenced value before opening the table. Inline
// values are written only after the table starts.
func (m encoder) Table(object *reflection.Object, input any) (flatbuffers.UOffsetT, error) {
	if m.depth >= xflatbuffers.MaxTableDepth {
		return 0, fmt.Errorf("table nesting exceeds %d", xflatbuffers.MaxTableDepth)
	}
	m.depth++
	values, ok := input.(map[string]any)
	if !ok {
		return 0, fmt.Errorf("expected a mapping for %s", object.Name())
	}
	type reference struct {
		Offset flatbuffers.UOffsetT
		Tag    byte
	}
	offsets := make([]reference, object.FieldsLength())
	for idx := range object.FieldsLength() {
		var field reflection.Field
		object.Fields(&field, idx)
		if field.Deprecated() {
			continue
		}
		name := field.Name()
		value, present := values[string(name)]
		dataType := field.Type(&reflection.Type{})
		kind := dataType.BaseType()
		// Only vectors accept YAML aliases. Both spellings together are
		// ambiguous even when one is null or empty.
		var alias reflection.KeyValue
		if kind == reflection.BaseTypeVector && field.AttributesByKey(&alias, "yaml_vector_alias") {
			if legacy, ok := values[string(alias.Value())]; ok {
				if present {
					return 0, fmt.Errorf("both %q and %q are specified", alias.Value(), name)
				}
				value = legacy
			}
		}
		if value == nil && field.Required() {
			return 0, fmt.Errorf("%s is required", name)
		}
		if kind == reflection.BaseTypeUType || (value == nil && kind != reflection.BaseTypeUnion) {
			continue
		}
		item, err := m.element(&field)
		if err != nil {
			return 0, err
		}
		switch {
		case kind == reflection.BaseTypeVector:
			offsets[idx].Offset, err = m.vector(item, value)
		case item.Kind == reflection.BaseTypeUnion:
			offsets[idx].Offset, offsets[idx].Tag, err = m.union(item.Enum, values[string(name)+"_type"], value)
		case item.Size == 0:
			offsets[idx].Offset, err = m.reference(item, value)
		}
		if err != nil {
			return 0, fmt.Errorf("%s: %w", name, err)
		}
	}

	m.StartObject(object.FieldsLength())
	for idx, entry := range offsets {
		var field reflection.Field
		object.Fields(&field, idx)
		if field.Deprecated() {
			continue
		}
		if entry.Offset != 0 {
			m.PrependUOffsetTSlot(int(field.Id()), entry.Offset, 0)
			if entry.Tag != 0 {
				m.PrependByteSlot(int(field.Id())-1, entry.Tag, 0)
			}
			continue
		}
		value := values[string(field.Name())]
		if value == nil {
			continue
		}
		dataType := field.Type(&reflection.Type{})
		if dataType.BaseType() == reflection.BaseTypeUType {
			continue
		}
		item, err := m.element(&field)
		if err != nil {
			return 0, err
		}
		if err := m.inline(item, value); err != nil {
			return 0, fmt.Errorf("%s: %w", field.Name(), err)
		}
		m.Slot(int(field.Id()))
	}
	return m.EndObject(), nil
}

func (m *encoder) reference(item element, value any) (flatbuffers.UOffsetT, error) {
	if item.AddressString {
		address, err := parseAddress(value)
		if err != nil {
			return 0, err
		}
		return commonfb.PutIPAddress(m.Builder, address), nil
	}
	if item.PrefixString {
		prefix, err := parsePrefix(value)
		if err != nil {
			return 0, err
		}
		family := "v6"
		if prefix.Addr().Is4() {
			family = "v4"
		}
		var field reflection.Field
		if !item.Object.FieldsByKey(&field, family) || field.Deprecated() || field.Type(nil).BaseType() != reflection.BaseTypeObj {
			return 0, fmt.Errorf("incompatible IP prefix layout")
		}
		child, err := m.element(&field)
		if err != nil {
			return 0, err
		}
		if child.PutPrefix == nil {
			return 0, fmt.Errorf("incompatible IP prefix family %s", family)
		}
		return m.Table(item.Object, map[string]any{family: value})
	}
	if item.Object != nil {
		return m.Table(item.Object, value)
	}
	text, ok := value.(string)
	if !ok || item.Kind != reflection.BaseTypeString {
		return 0, fmt.Errorf("expected a string")
	}
	return m.CreateString(text), nil
}

func (m *encoder) union(union *reflection.Enum, tag, value any) (flatbuffers.UOffsetT, byte, error) {
	if tag == nil && value == nil {
		return 0, 0, nil
	}
	variant, err := enumValue(union, tag)
	if err != nil {
		return 0, 0, err
	}
	if variant.Value() == 0 {
		if value != nil {
			return 0, 0, fmt.Errorf("unexpected payload for %s", variant.Name())
		}
		return 0, 0, nil
	}
	var object reflection.Object
	m.schema.Objects(&object, int(variant.UnionType(&reflection.Type{}).Index()))
	offset, err := m.Table(&object, value)
	return offset, byte(variant.Value()), err
}

func (m *encoder) vector(item element, value any) (flatbuffers.UOffsetT, error) {
	list, ok := value.([]any)
	if !ok {
		return 0, fmt.Errorf("expected a sequence")
	}
	if item.Size == 0 {
		offsets := make([]flatbuffers.UOffsetT, len(list))
		for idx, entry := range list {
			offset, err := m.reference(item, entry)
			if err != nil {
				return 0, fmt.Errorf("[%d]: %w", idx, err)
			}
			offsets[idx] = offset
		}
		return m.CreateVectorOfTables(offsets), nil
	}
	m.StartVector(item.Size, len(list), item.Align)
	for idx, entry := range slices.Backward(list) {
		if err := m.inline(item, entry); err != nil {
			return 0, fmt.Errorf("[%d]: %w", idx, err)
		}
	}
	return m.EndVector(len(list)), nil
}

func putNetwork4(builder *flatbuffers.Builder, text string) error {
	network, err := xnetip.ParseNetwork4(text)
	if err != nil {
		return err
	}
	commonfb.PutIPv4Network(builder, network)
	return nil
}

func putNetwork6(builder *flatbuffers.Builder, text string) error {
	network, err := xnetip.ParseNetwork6(text)
	if err != nil {
		return err
	}
	commonfb.PutIPv6Network(builder, network)
	return nil
}

// Reserve one aligned region so field offsets include the compiler's
// padding, even for nested structs in a vector.
func (m *encoder) inline(item element, value any) error {
	if item.PutNetwork != nil {
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("expected a network string")
		}
		return item.PutNetwork(m.Builder, text)
	}
	if item.PutPrefix != nil {
		prefix, err := parsePrefix(value)
		if err != nil {
			return err
		}
		return item.PutPrefix(m.Builder, prefix)
	}
	m.Prep(item.Align, item.Size)
	m.Pad(item.Size)
	return m.write(m.Bytes[m.Head():][:item.Size], item, value)
}

func (m *encoder) write(data []byte, item element, value any) error {
	if item.Object == nil {
		return writeScalar(data, item, value)
	}
	if item.MACString {
		text, ok := value.(string)
		if !ok || len(text) != len("00:00:00:00:00:00") {
			return fmt.Errorf("expected an EUI-48 address string")
		}
		address, err := xnetip.ParseMacAddr(text)
		if err != nil {
			return err
		}
		flatbuffers.WriteUint64(data, address.Uint64())
		return nil
	}
	if item.AddressString {
		return writeAddress(data, value)
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("expected a mapping for %s", item.Object.Name())
	}
	for idx := range item.Object.FieldsLength() {
		var field reflection.Field
		item.Object.Fields(&field, idx)
		dataType := field.Type(&reflection.Type{})
		child, err := m.element(&field)
		if err != nil {
			return err
		}
		start := int(field.Offset())
		if child.Size == 0 || start+child.Size > len(data) || dataType.BaseType() == reflection.BaseTypeVector {
			return fmt.Errorf("%s: invalid inline type", field.Name())
		}
		value := fields[string(field.Name())]
		if value == nil {
			// A missing inline address cannot be represented separately from
			// the valid all-zero address once written.
			if child.AddressString || child.MACString {
				return fmt.Errorf("%s is required", field.Name())
			}
			continue
		}
		if err := m.write(data[start:start+child.Size], child, value); err != nil {
			return fmt.Errorf("%s: %w", field.Name(), err)
		}
	}
	return nil
}

func parsePrefix(value any) (netip.Prefix, error) {
	text, ok := value.(string)
	if !ok {
		return netip.Prefix{}, fmt.Errorf("expected a CIDR string")
	}
	return netip.ParsePrefix(text)
}

func parseAddress(value any) (netip.Addr, error) {
	text, ok := value.(string)
	if !ok {
		return netip.Addr{}, fmt.Errorf("expected an IP address string")
	}
	address, err := netip.ParseAddr(text)
	if err != nil {
		return netip.Addr{}, err
	}
	if address.Zone() != "" {
		return netip.Addr{}, fmt.Errorf("expected an unzoned IPv6 address")
	}
	return address, nil
}

func writeAddress(data []byte, value any) error {
	address, err := parseAddress(value)
	if err != nil {
		return err
	}
	if len(data) == 4 {
		if !address.Is4() {
			return fmt.Errorf("expected an IPv4 address")
		}
		flatbuffers.WriteUint32(data, commonfb.NewIPv4Address(address.As4()).Addr)
		return nil
	}
	if !address.Is6() {
		return fmt.Errorf("expected an unzoned IPv6 address")
	}
	ipv6 := commonfb.NewIPv6Address(address.As16())
	flatbuffers.WriteUint64(data, ipv6.Hi)
	flatbuffers.WriteUint64(data[8:], ipv6.Lo)
	return nil
}
