package l3bpb

import (
	"bytes"
	"errors"
	"google.golang.org/protobuf/proto"
)

// DecodeServiceState verifies the complete canonical v2 export before use.
func DecodeServiceState(body []byte) (*ServiceState, error) {
	s := new(ServiceState)
	if err := proto.Unmarshal(body, s); err != nil {
		return nil, err
	}
	encoded, err := EncodeServiceExport(s)
	if err != nil || !bytes.Equal(encoded, body) {
		return nil, errors.New("invalid canonical service export")
	}
	return s, nil
}

func DecodeServiceExport(body []byte) (string, error) {
	s, err := DecodeServiceState(body)
	return s.GetName(), err
}
