package ynfb_test

import (
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Test_RegisterRequest_Validate verifies that registration reports a missing
// backend or field with the nested field path, including for nil messages.
func Test_RegisterRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *ynfb.RegisterRequestT
		message string
	}{
		{
			name:    "missing backend",
			request: &ynfb.RegisterRequestT{},
			message: "backend is required",
		},
		{
			name:    "nil request",
			request: nil,
			message: "backend is required",
		},
		{
			name: "empty backend name",
			request: &ynfb.RegisterRequestT{Backend: &ynfb.BackendDescT{
				Endpoint: "passthrough:test-endpoint",
			}},
			message: "backend: name is required",
		},
		{
			name: "empty backend endpoint",
			request: &ynfb.RegisterRequestT{Backend: &ynfb.BackendDescT{
				Name: "svc.Test",
			}},
			message: "backend: endpoint is required",
		},
		{
			name: "valid backend",
			request: &ynfb.RegisterRequestT{Backend: &ynfb.BackendDescT{
				Name: "svc.Test", Endpoint: "passthrough:test-endpoint",
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var request *ynfb.RegisterRequest
			if tc.request != nil {
				builder := flatbuffers.NewBuilder(128)
				builder.Finish(tc.request.Pack(builder))
				request = ynfb.GetRootAsRegisterRequest(builder.FinishedBytes(), 0)
			}
			err := request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_BackendDesc_Validate verifies that a backend descriptor requires
// both the service name and the endpoint, and that the endpoint is an
// absolute path or a host:port pair, including for a nil descriptor.
func Test_BackendDesc_Validate(t *testing.T) {
	cases := []struct {
		name    string
		backend *ynfb.BackendDescT
		message string
	}{
		{
			name:    "empty name",
			backend: &ynfb.BackendDescT{Endpoint: "passthrough:test-endpoint"},
			message: "name is required",
		},
		{
			name:    "nil backend",
			backend: nil,
			message: "name is required",
		},
		{
			name:    "empty endpoint",
			backend: &ynfb.BackendDescT{Name: "svc.Test"},
			message: "endpoint is required",
		},
		{
			name:    "invalid UTF-8 in the service name",
			backend: &ynfb.BackendDescT{Name: "\xff", Endpoint: ":9000"},
			message: "name must be valid UTF-8",
		},
		{
			name:    "invalid UTF-8 in the endpoint",
			backend: &ynfb.BackendDescT{Name: "svc.Test", Endpoint: "/\xff"},
			message: "endpoint must be valid UTF-8",
		},
		{
			name:    "endpoint without port",
			backend: &ynfb.BackendDescT{Name: "svc.Test", Endpoint: "127.0.0.1"},
			message: "endpoint: address 127.0.0.1: missing port in address",
		},
		{
			name:    "endpoint as bare word",
			backend: &ynfb.BackendDescT{Name: "svc.Test", Endpoint: "passthrough"},
			message: "endpoint: address passthrough: missing port in address",
		},
		{
			name:    "valid backend",
			backend: &ynfb.BackendDescT{Name: "svc.Test", Endpoint: "passthrough:test-endpoint"},
		},
		{
			name:    "valid backend with empty host",
			backend: &ynfb.BackendDescT{Name: "svc.Test", Endpoint: ":9000"},
		},
		{
			name:    "valid backend with absolute path endpoint",
			backend: &ynfb.BackendDescT{Name: "svc.Test", Endpoint: "/run/module.sock"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var backend *ynfb.BackendDesc
			if tc.backend != nil {
				builder := flatbuffers.NewBuilder(128)
				builder.Finish(tc.backend.Pack(builder))
				backend = ynfb.GetRootAsBackendDesc(builder.FinishedBytes(), 0)
			}
			err := backend.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
