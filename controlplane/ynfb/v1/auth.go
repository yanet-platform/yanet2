package ynfb

import (
	"errors"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap/zapcore"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// NewIntrospectTokenRequest uses the caller's own credentials for an empty token.
func NewIntrospectTokenRequest(token string) *xgrpc.FlatBuffer[IntrospectTokenRequest] {
	builder := flatbuffers.NewBuilder(32 + len(token))
	request := IntrospectTokenRequestT{Token: token}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[IntrospectTokenRequest](builder)
}

func (m *IntrospectTokenRequest) Validate() error {
	if !utf8.Valid(m.Token()) {
		return errors.New("token must be valid UTF-8")
	}
	return nil
}

// MarshalLogObject keeps credentials out of access logs.
func (m *IntrospectTokenRequest) MarshalLogObject(encoder zapcore.ObjectEncoder) error {
	encoder.AddString("value", "<redacted>")
	return nil
}
