package yanetsnap

import (
	"bytes"
	"encoding/base64"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strconv"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// A snapshot stores a message as the JSON form of its Go type: the field
// names as the proto declares them, an address or a network as its text,
// defaults omitted and an optional field present only when it is set.
//
// A message is written member by member off what it holds, so a message
// that is set and empty, such as an unbound device, is an empty object and
// reads back as set. An enum is written as its declared name and read by
// the name or by the number.

var documentMarshalers = json.WithMarshalers(json.JoinMarshalers(
	json.MarshalToFunc(marshalMessage),
	json.MarshalToFunc(marshalEnum),
))

var documentUnmarshalers = json.WithUnmarshalers(json.JoinUnmarshalers(
	json.UnmarshalFromFunc(unmarshalFieldless),
	json.UnmarshalFromFunc(unmarshalEnum),
))

// Encode renders a message as a document of one object member per line.
func Encode(message proto.Message) ([]byte, error) {
	return json.Marshal(message, json.Deterministic(true), documentMarshalers, jsontext.WithIndent("  "))
}

// EncodeCompact renders a message as a document of one line.
func EncodeCompact(message proto.Message) ([]byte, error) {
	return json.Marshal(message, json.Deterministic(true), documentMarshalers)
}

// Decode reads the document form of a message into target.
//
// A member that the type of target does not declare fails the read: the
// document came from a newer gateway, and reading it without that member
// would produce something else than what was written.
func Decode(document []byte, target proto.Message) error {
	return json.Unmarshal(document, target, json.RejectUnknownMembers(true), documentUnmarshalers)
}

// marshalMessage writes a message as an object of the members it holds,
// in the order the proto declares them; a message without fields is an
// empty object.
//
// A message with a JSON form of its own is left to that form, as an
// address or a network is its text only through it.
func marshalMessage(encoder *jsontext.Encoder, message proto.Message) error {
	if hasOwnForm(message.ProtoReflect()) {
		return errors.ErrUnsupported
	}
	return marshalMembers(encoder, message.ProtoReflect())
}

func marshalMembers(encoder *jsontext.Encoder, source protoreflect.Message) error {
	if err := encoder.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	fields := source.Descriptor().Fields()
	for idx := 0; idx < fields.Len(); idx++ {
		field := fields.Get(idx)
		if !source.Has(field) {
			continue
		}
		if err := encoder.WriteToken(jsontext.String(string(field.Name()))); err != nil {
			return err
		}
		if err := writeMember(encoder, field, source.Get(field)); err != nil {
			return err
		}
	}
	return encoder.WriteToken(jsontext.EndObject)
}

// writeMember writes the value of a field the message holds: a list as an
// array, a map as an object under its keys as text, a message through its
// own writer and the rest as one token.
func writeMember(encoder *jsontext.Encoder, field protoreflect.FieldDescriptor, value protoreflect.Value) error {
	switch {
	case field.IsList():
		if err := encoder.WriteToken(jsontext.BeginArray); err != nil {
			return err
		}
		list := value.List()
		for idx := 0; idx < list.Len(); idx++ {
			if err := writeSingle(encoder, field, list.Get(idx)); err != nil {
				return err
			}
		}
		return encoder.WriteToken(jsontext.EndArray)
	case field.IsMap():
		return writeMap(encoder, field, value.Map())
	}
	return writeSingle(encoder, field, value)
}

// writeSingle writes one value of a field that is neither a list nor a
// map: a message through its own writer, an enum by its name, and the rest
// as one token.
func writeSingle(encoder *jsontext.Encoder, field protoreflect.FieldDescriptor, value protoreflect.Value) error {
	switch {
	case field.Message() != nil:
		return writeMessage(encoder, value.Message())
	case field.Kind() == protoreflect.EnumKind:
		return writeEnum(encoder, field.Enum(), value.Enum())
	}
	return encoder.WriteToken(scalar(field.Kind(), value))
}

func writeMap(encoder *jsontext.Encoder, field protoreflect.FieldDescriptor, values protoreflect.Map) error {
	if err := encoder.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	failed := error(nil)
	values.Range(func(key protoreflect.MapKey, item protoreflect.Value) bool {
		if failed = encoder.WriteToken(jsontext.String(fmt.Sprint(key.Interface()))); failed != nil {
			return false
		}
		failed = writeMember(encoder, field.MapValue(), item)
		return failed == nil
	})
	if failed != nil {
		return failed
	}
	return encoder.WriteToken(jsontext.EndObject)
}

// writeMessage writes a nested message: through the form of its type when
// it has one, and member by member otherwise. The encoder goes on applying
// the marshalers, so a message inside a form of a type's own is written
// the same way.
func writeMessage(encoder *jsontext.Encoder, message protoreflect.Message) error {
	if hasOwnForm(message) {
		return json.MarshalEncode(encoder, message.Interface())
	}
	return marshalMembers(encoder, message)
}

// scalar is the token of a scalar that is neither an enum nor a message;
// bytes are their base64 text, as the decoder reads them.
func scalar(kind protoreflect.Kind, value protoreflect.Value) jsontext.Token {
	switch kind {
	case protoreflect.BoolKind:
		return jsontext.Bool(value.Bool())
	case protoreflect.Int32Kind, protoreflect.Int64Kind,
		protoreflect.Sint32Kind, protoreflect.Sint64Kind,
		protoreflect.Sfixed32Kind, protoreflect.Sfixed64Kind:
		return jsontext.Int(value.Int())
	case protoreflect.Uint32Kind, protoreflect.Uint64Kind,
		protoreflect.Fixed32Kind, protoreflect.Fixed64Kind:
		return jsontext.Uint(value.Uint())
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return jsontext.Float(value.Float())
	case protoreflect.StringKind:
		return jsontext.String(value.String())
	case protoreflect.BytesKind:
		return jsontext.String(base64.StdEncoding.EncodeToString(value.Bytes()))
	}
	return jsontext.Null
}

// unmarshalFieldless reads a message without fields, which takes an empty
// object.
//
// A member inside the object is refused rather than skipped: the type
// gained a field after the binary was built, and leaving it out would
// publish another configuration than the one written.
func unmarshalFieldless(decoder *jsontext.Decoder, message proto.Message) error {
	if message.ProtoReflect().Descriptor().Fields().Len() != 0 {
		return errors.ErrUnsupported
	}
	document, err := decoder.ReadValue()
	if err != nil {
		return err
	}
	if !bytes.Equal(bytes.TrimSpace(document), []byte("{}")) {
		return errors.New("a message without fields takes an empty object")
	}
	return nil
}

// marshalEnum writes an enum as its declared name, or as its number when
// none is declared for it, so a value of a newer gateway survives.
func marshalEnum(encoder *jsontext.Encoder, value protoreflect.Enum) error {
	return writeEnum(encoder, value.Descriptor(), value.Number())
}

func writeEnum(encoder *jsontext.Encoder, descriptor protoreflect.EnumDescriptor, number protoreflect.EnumNumber) error {
	if declared := descriptor.Values().ByNumber(number); declared != nil {
		return encoder.WriteToken(jsontext.String(string(declared.Name())))
	}
	return encoder.WriteToken(jsontext.Int(int64(number)))
}

// unmarshalEnum reads an enum written as its declared name or as a number.
//
// The decoder hands the enum as a pointer to the field it is stored in, so
// the value is set through the pointer.
func unmarshalEnum(decoder *jsontext.Decoder, value protoreflect.Enum) error {
	target := reflect.ValueOf(value)
	if target.Kind() != reflect.Pointer || target.IsNil() || !target.Elem().CanSet() {
		return errors.ErrUnsupported
	}
	descriptor := value.Descriptor()
	token, err := decoder.ReadToken()
	if err != nil {
		return err
	}
	var number protoreflect.EnumNumber
	switch token.Kind() {
	case jsontext.KindString:
		declared := descriptor.Values().ByName(protoreflect.Name(token.String()))
		if declared == nil {
			return fmt.Errorf("%q is not a value of %s", token.String(), descriptor.FullName())
		}
		number = declared.Number()
	case jsontext.KindNumber:
		parsed, err := strconv.ParseInt(token.String(), 10, 32)
		if err != nil {
			return fmt.Errorf("%s is not a number of %s", token.String(), descriptor.FullName())
		}
		number = protoreflect.EnumNumber(parsed)
	default:
		return fmt.Errorf("a value of %s is a name or a number, not %s", descriptor.FullName(), token.Kind())
	}
	target.Elem().SetInt(int64(number))
	return nil
}

// checkEncoded reads a document back into a fresh message of the type it
// was written from and fails when that message does not hold what the
// original holds.
//
// A document that does not read back is not stored: a snapshot holds
// what the gateway holds, or it reports the object as missed.
func checkEncoded(document []byte, message proto.Message) error {
	if message == nil || !message.ProtoReflect().IsValid() {
		return errors.New("the message is nil")
	}
	fresh := reflect.New(reflect.TypeOf(message).Elem()).Interface().(proto.Message)
	if err := Decode(document, fresh); err != nil {
		return fmt.Errorf("the document does not read back: %w", err)
	}
	if !holds(message.ProtoReflect(), fresh.ProtoReflect()) {
		return errors.New("the document does not read back as the same message")
	}
	return nil
}

var (
	formV1 = reflect.TypeFor[stdjson.Marshaler]()
	formV2 = reflect.TypeFor[json.MarshalerTo]()
)

// hasOwnForm reports whether the Go type of a message renders itself as
// JSON, so that its form decides what its text holds.
func hasOwnForm(message protoreflect.Message) bool {
	goType := reflect.TypeOf(message.Interface())
	return goType.Implements(formV1) || goType.Implements(formV2)
}

// holds reports whether the message a document read back into holds what
// the message it was written from holds.
//
// The two are compared field by field. They may differ only inside a
// message that has a JSON form of its own, where the form is what
// normalized the value: a network written with host bits reads back
// masked, as its text spells it, and the dataplane masks it the same way.
// A field that is missing, a shorter list or another scalar is a loss, and
// so is a field this build does not know, whatever message holds it: its
// form of its own spells its text and nothing else.
func holds(message, read protoreflect.Message) bool {
	if len(message.GetUnknown()) > 0 {
		return false
	}
	if proto.Equal(message.Interface(), read.Interface()) {
		return true
	}
	if hasOwnForm(message) {
		return true
	}
	same := true
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if !read.Has(field) {
			same = false
			return false
		}
		other := read.Get(field)
		switch {
		case field.IsMap():
			same = value.Map().Len() == other.Map().Len() &&
				holdsMap(field, value.Map(), other.Map())
		case field.IsList():
			same = value.List().Len() == other.List().Len() &&
				holdsList(field, value.List(), other.List())
		case field.Message() != nil:
			same = holds(value.Message(), other.Message())
		default:
			same = sameValue(field.Kind(), value, other)
		}
		return same
	})
	return same
}

// holdsList reports whether every element of a list read back holds what
// the element of the original holds, at the same index.
func holdsList(field protoreflect.FieldDescriptor, expected, read protoreflect.List) bool {
	for idx := 0; idx < expected.Len(); idx++ {
		if field.Message() == nil {
			if !sameValue(field.Kind(), expected.Get(idx), read.Get(idx)) {
				return false
			}
			continue
		}
		if !holds(expected.Get(idx).Message(), read.Get(idx).Message()) {
			return false
		}
	}
	return true
}

// holdsMap reports whether every value of a map read back holds what the
// value of the original holds, under the same key.
func holdsMap(field protoreflect.FieldDescriptor, expected, read protoreflect.Map) bool {
	same := true
	expected.Range(func(key protoreflect.MapKey, value protoreflect.Value) bool {
		if !read.Has(key) {
			same = false
			return false
		}
		other := read.Get(key)
		if field.MapValue().Message() == nil {
			same = sameValue(field.MapValue().Kind(), value, other)
		} else {
			same = holds(value.Message(), other.Message())
		}
		return same
	})
	return same
}

// sameValue reports whether two scalars are equal; bytes are the only
// scalar a document cannot compare by itself.
func sameValue(kind protoreflect.Kind, expected, read protoreflect.Value) bool {
	if kind == protoreflect.BytesKind {
		return bytes.Equal(expected.Bytes(), read.Bytes())
	}
	return expected.Interface() == read.Interface()
}
