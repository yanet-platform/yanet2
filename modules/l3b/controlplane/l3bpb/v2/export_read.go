package l3bpb

import (
	"bytes"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// DecodeVirtualServiceExport reads one version 1 body written by
// EncodeVirtualServiceExport.
//
// The body is read strictly, with one mechanism: unknown fields are dropped and the
// decoded contents are re-encoded with EncodeVirtualServiceExport, which has to
// reproduce the original bytes exactly. That single comparison refuses a field this
// build does not know (anywhere in the message tree, including the nested key,
// parent, timeouts and source template), a single-valued field written twice, a
// field out of order, an explicit default the format leaves absent and diagnostics
// out of their canonical order. A wire type the format does not use, a body that
// does not decode and a state without an identity are refused directly, because no
// comparison can be made. The descriptor keeps its authored member order; the
// diagnostics come back in the order the body carried them.
func DecodeVirtualServiceExport(
	body []byte,
) (*VirtualService, uint32, []AcceptedRealState, error) {
	original := body
	var (
		descriptor  *VirtualService
		actualSlots uint32
		reals       []AcceptedRealState
	)
	for len(body) > 0 {
		number, wire, length := protowire.ConsumeTag(body)
		if length < 0 {
			return nil, 0, nil, errors.New(
				"the virtual service export carries no readable field tag",
			)
		}
		body = body[length:]
		switch number {
		case 1:
			if wire != protowire.BytesType {
				return nil, 0, nil, errors.New(
					"the export descriptor is not a byte field",
				)
			}
			raw, read := protowire.ConsumeBytes(body)
			if read < 0 {
				return nil, 0, nil, errors.New(
					"the export descriptor is truncated",
				)
			}
			descriptor = &VirtualService{}
			if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, descriptor); err != nil {
				return nil, 0, nil, fmt.Errorf(
					"the export descriptor does not decode: %w", err,
				)
			}
			body = body[read:]
		case 2:
			if wire != protowire.VarintType {
				return nil, 0, nil, errors.New(
					"the export slot count is not a varint",
				)
			}
			value, read := protowire.ConsumeVarint(body)
			if read < 0 || value > 1<<32-1 {
				return nil, 0, nil, errors.New(
					"the export slot count is not a word",
				)
			}
			actualSlots = uint32(value)
			body = body[read:]
		case 3:
			if wire != protowire.BytesType {
				return nil, 0, nil, errors.New(
					"the export real state is not a byte field",
				)
			}
			raw, read := protowire.ConsumeBytes(body)
			if read < 0 {
				return nil, 0, nil, errors.New(
					"the export real state is truncated",
				)
			}
			real, err := decodeAcceptedReal(raw)
			if err != nil {
				return nil, 0, nil, fmt.Errorf("real_state[%d]: %w", len(reals), err)
			}
			reals = append(reals, real)
			body = body[read:]
		default:
			return nil, 0, nil, fmt.Errorf(
				"the export carries unknown field %d", number,
			)
		}
	}
	if descriptor == nil {
		return nil, 0, nil, errors.New("the export carries no descriptor")
	}
	// The body has to be exactly the canonical encoding of what it decodes to. This
	// is the one proof, and it covers the whole message tree: re-encoding omits a
	// field this build does not know at any depth (the descriptor's key, parent,
	// session timeouts and source template included), and it writes a single value
	// once, in ascending order, with defaults absent and diagnostics in their
	// canonical order. Any of those differences in the original bytes is refused.
	canonical, err := EncodeVirtualServiceExport(descriptor, actualSlots, reals)
	if err != nil {
		return nil, 0, nil, err
	}
	if !bytes.Equal(canonical, original) {
		return nil, 0, nil, errors.New(
			"the export body is not the canonical encoding of its own contents: " +
				"a field is repeated, out of order, an explicit default, unknown " +
				"to this build, or a diagnostic is out of its canonical order",
		)
	}

	return descriptor, actualSlots, reals, nil
}

// decodeAcceptedReal reads one AcceptedReal of the export body.
func decodeAcceptedReal(body []byte) (AcceptedRealState, error) {
	var real AcceptedRealState
	for len(body) > 0 {
		number, wire, length := protowire.ConsumeTag(body)
		if length < 0 {
			return real, errors.New("the real state carries no readable field tag")
		}
		body = body[length:]
		switch number {
		case 1:
			if wire != protowire.BytesType {
				return real, errors.New("the real identity is not a byte field")
			}
			raw, read := protowire.ConsumeBytes(body)
			if read < 0 {
				return real, errors.New("the real identity is truncated")
			}
			real.Real = &RealRef{}
			if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, real.Real); err != nil {
				return real, fmt.Errorf("the real identity does not decode: %w", err)
			}
			body = body[read:]
		case 2:
			if wire != protowire.VarintType {
				return real, errors.New("the real weight is not a varint")
			}
			value, read := protowire.ConsumeVarint(body)
			if read < 0 || value > 1<<32-1 {
				return real, errors.New("the real weight is not a word")
			}
			real.ConfiguredWeight = uint32(value)
			body = body[read:]
		case 3:
			if wire != protowire.VarintType {
				return real, errors.New("the real admin state is not a varint")
			}
			value, read := protowire.ConsumeVarint(body)
			if read < 0 || value > 1 {
				return real, errors.New("the real admin state is not a flag")
			}
			enabled := value == 1
			real.AdminEnabled = &enabled
			body = body[read:]
		default:
			return real, fmt.Errorf("the real state carries unknown field %d", number)
		}
	}
	if real.Real == nil {
		return real, errors.New("the real state carries no identity")
	}

	return real, nil
}
