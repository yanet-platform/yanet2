package l3bpb

import (
	"bytes"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// DecodeServiceExport reads one version 1 service body written by
// EncodeServiceExport.
//
// The body is read strictly and proved canonical by re-encoding: field 1 is the
// name, field 2 is the policy binding. A body this package cannot reproduce byte
// for byte is refused, because an accepted service whose export is not the
// canonical encoding of its own contents cannot be proved, rewritten or published
// as if it were understood. The decoded binding is what the caller compares its
// policy frame with, so the frame is never taken from the request alone.
func DecodeServiceExport(body []byte) (string, *PolicyBinding, error) {
	original := body
	var (
		name   string
		policy *PolicyBinding
	)
	for len(body) > 0 {
		number, wire, length := protowire.ConsumeTag(body)
		if length < 0 {
			return "", nil, errors.New(
				"the service export carries no readable field tag",
			)
		}
		body = body[length:]
		switch number {
		case 1:
			if wire != protowire.BytesType {
				return "", nil, errors.New(
					"the service export name is not a byte field",
				)
			}
			raw, read := protowire.ConsumeBytes(body)
			if read < 0 {
				return "", nil, errors.New("the service export name is truncated")
			}
			name = string(raw)
			body = body[read:]
		case 2:
			if wire != protowire.BytesType {
				return "", nil, errors.New(
					"the service export policy is not a byte field",
				)
			}
			raw, read := protowire.ConsumeBytes(body)
			if read < 0 {
				return "", nil, errors.New("the service export policy is truncated")
			}
			policy = &PolicyBinding{}
			if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, policy); err != nil {
				return "", nil, fmt.Errorf(
					"the service export policy does not decode: %w", err,
				)
			}
			body = body[read:]
		default:
			return "", nil, fmt.Errorf(
				"the service export carries unknown field %d", number,
			)
		}
	}
	if name == "" {
		return "", nil, errors.New("the service export carries no name")
	}
	if policy == nil {
		return "", nil, errors.New("the service export carries no policy")
	}
	canonical, err := EncodeServiceExport(name, policy)
	if err != nil {
		return "", nil, err
	}
	if !bytes.Equal(canonical, original) {
		return "", nil, errors.New(
			"the service export body is not the canonical encoding of its own contents",
		)
	}

	return name, policy, nil
}
