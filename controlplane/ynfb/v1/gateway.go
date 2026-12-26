package ynfb

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewListServicesRequest() *xgrpc.FlatBuffer[ListServicesRequest] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ListServicesRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListServicesRequest](builder)
}

func NewRegisterRequest(name, endpoint string) *xgrpc.FlatBuffer[RegisterRequest] {
	builder := flatbuffers.NewBuilder(64 + len(name) + len(endpoint))
	request := RegisterRequestT{Backend: &BackendDescT{Name: name, Endpoint: endpoint}}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[RegisterRequest](builder)
}

func NewRegisterResponse(status RegistrationStatus) *xgrpc.FlatBuffer[RegisterResponse] {
	builder := flatbuffers.NewBuilder(32)
	response := RegisterResponseT{Status: status}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[RegisterResponse](builder)
}

// Validate checks that a registration includes a valid backend descriptor.
func (m *RegisterRequest) Validate() error {
	var backend BackendDesc
	if m == nil || m.Backend(&backend) == nil {
		return errors.New("backend is required")
	}
	if err := backend.Validate(); err != nil {
		return fmt.Errorf("backend: %w", err)
	}

	return nil
}

// Validate checks that a backend descriptor has a name and a dialable
// endpoint.
//
// The endpoint is either an absolute path (a unix socket the callee may
// gate separately) or a host:port pair the dialer accepts.
func (m *BackendDesc) Validate() error {
	if m == nil || len(m.Name()) == 0 {
		return errors.New("name is required")
	}
	if !utf8.Valid(m.Name()) {
		return errors.New("name must be valid UTF-8")
	}
	endpoint := string(m.Endpoint())
	if endpoint == "" {
		return errors.New("endpoint is required")
	}
	if !utf8.ValidString(endpoint) {
		return errors.New("endpoint must be valid UTF-8")
	}
	if strings.HasPrefix(endpoint, "/") {
		return nil
	}
	if _, _, err := net.SplitHostPort(endpoint); err != nil {
		return fmt.Errorf("endpoint: %w", err)
	}

	return nil
}
