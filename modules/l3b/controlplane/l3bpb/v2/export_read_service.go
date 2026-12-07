package l3bpb

import (
	"bytes"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
)

// DecodeServiceExport reads one version 1 service body written by
// EncodeServiceExport.
//
// The body is read strictly and proved canonical by re-encoding: field 1 is the
// name. A body this package cannot reproduce byte for byte is refused, because
// an accepted service whose export is not the canonical encoding of its own
// contents cannot be proved, rewritten or published as if it were understood.
func DecodeServiceExport(body []byte) (string, error) {
	original := body
	var name string
	for len(body) > 0 {
		number, wire, length := protowire.ConsumeTag(body)
		if length < 0 {
			return "", errors.New(
				"the service export carries no readable field tag",
			)
		}
		body = body[length:]
		switch number {
		case 1:
			if wire != protowire.BytesType {
				return "", errors.New(
					"the service export name is not a byte field",
				)
			}
			raw, read := protowire.ConsumeBytes(body)
			if read < 0 {
				return "", errors.New("the service export name is truncated")
			}
			name = string(raw)
			body = body[read:]
		default:
			return "", fmt.Errorf(
				"the service export carries unknown field %d", number,
			)
		}
	}
	if name == "" {
		return "", errors.New("the service export carries no name")
	}
	canonical, err := EncodeServiceExport(name)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(canonical, original) {
		return "", errors.New(
			"the service export body is not the canonical encoding of its own contents",
		)
	}

	return name, nil
}
