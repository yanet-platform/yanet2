// Package readinessfb encodes the readiness contract shared by all services.
package readinessfb

import (
	"fmt"
	"time"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// NewRequest selects every scope when no names are given.
func NewRequest(names ...string) *xgrpc.FlatBuffer[ReadyRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := ReadyRequestT{Scopes: names}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ReadyRequest](builder)
}

func (m *ReadyRequest) Validate() error {
	for idx := range m.ScopesLength() {
		if !utf8.Valid(m.Scopes(idx)) {
			return fmt.Errorf("scope %d must be valid UTF-8", idx)
		}
	}
	return nil
}

// Encode transfers one snapshot or delta to the transport.
func (m *ReadyResponseT) Encode() (*xgrpc.FlatBuffer[ReadyResponse], error) {
	for idx, scope := range m.Scopes {
		if !utf8.ValidString(scope.Name) {
			return nil, fmt.Errorf("scope %d must be valid UTF-8", idx)
		}
		for reasonIndex, reason := range scope.Reasons {
			if !utf8.ValidString(reason.Code) || !utf8.ValidString(reason.Message) {
				return nil, fmt.Errorf("scope %q reason %d must be valid UTF-8", scope.Name, reasonIndex)
			}
		}
	}
	builder := flatbuffers.NewBuilder(256)
	builder.Finish(m.Pack(builder))
	return xgrpc.TakeFlatBuffer[ReadyResponse](builder), nil
}

func NewTimestamp(instant time.Time) *TimestampT {
	return &TimestampT{Seconds: instant.Unix(), Nanos: int32(instant.Nanosecond())}
}

func (m *TimestampT) AsTime() time.Time {
	return time.Unix(m.Seconds, int64(m.Nanos)).UTC()
}

func NewDuration(interval time.Duration) *DurationT {
	return &DurationT{Seconds: int64(interval / time.Second), Nanos: int32(interval % time.Second)}
}

func (m *DurationT) AsDuration() time.Duration {
	return time.Duration(m.Seconds)*time.Second + time.Duration(m.Nanos)
}
