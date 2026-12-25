package xproto

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
)

// Unmarshal decodes a single YAML document, spelled as the message's JSON
// form, into the message.
//
// Known keys use the exact field name, including letter case. Unknown keys
// are ignored, and invalid known values report their JSON pointer.
//
// A dynamic message, such as one built from a module's descriptor set, is
// read by its descriptor with the same rules. A part of it whose linked Go
// type has a JSON form of its own, such as an IP address, is read by that
// form, and refused when the form would drop a field of the set's message.
// An enum is read by its declared name or a number, and a oneof member by
// its field name.
func Unmarshal(data []byte, msg proto.Message) error {
	if msg == nil || !msg.ProtoReflect().IsValid() {
		return errors.New("the target message is nil")
	}

	tree, err := xcfg.DecodeDocument(data)
	if err != nil {
		return err
	}
	if tree == nil {
		proto.Reset(msg)
		return nil
	}
	// Sorted keys make the reported error the same from run to run.
	encoded, err := json.Marshal(tree, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf(
			"the document holds what JSON cannot, such as a non-string mapping key or a NaN: %w", err,
		)
	}

	proto.Reset(msg)
	if dynamic, ok := msg.(*dynamicpb.Message); ok {
		return unmarshalDynamic(encoded, dynamic)
	}
	return json.Unmarshal(
		encoded, msg,
		json.WithUnmarshalers(json.UnmarshalFromFunc(unmarshalFieldless)),
	)
}

// unmarshalFieldless decodes a message without fields, whose Go struct
// encoding/json/v2 refuses for having no exported fields.
//
// Object members are ignored. Other messages and non-object values use the
// default decoding.
func unmarshalFieldless(decoder *jsontext.Decoder, message proto.Message) error {
	if message.ProtoReflect().Descriptor().Fields().Len() != 0 || decoder.PeekKind() != '{' {
		return errors.ErrUnsupported
	}
	_, err := decoder.ReadValue()
	return err
}
