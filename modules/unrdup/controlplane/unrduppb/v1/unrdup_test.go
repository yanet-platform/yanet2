package unrduppb_test

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	unrduppb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
)

// Test_ShowConfigRequest_Validate verifies that every invalid config name is
// rejected while names within the C buffer's usable limit pass.
func Test_ShowConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *unrduppb.ShowConfigRequest
		message string
	}{
		{
			name:    "empty name",
			request: &unrduppb.ShowConfigRequest{},
			message: "name is required",
		},
		{
			name:    "embedded NUL",
			request: &unrduppb.ShowConfigRequest{Name: "unrdup\x000"},
			message: "name must not contain NUL",
		},
		{
			name: "name at usable limit",
			request: &unrduppb.ShowConfigRequest{
				Name: strings.Repeat("u", commonpb.MaxModuleNameLen-1),
			},
		},
		{
			name: "name exceeds usable limit",
			request: &unrduppb.ShowConfigRequest{
				Name: strings.Repeat("u", commonpb.MaxModuleNameLen),
			},
			message: "name must be shorter than 256 bytes",
		},
		{
			name:    "nil request",
			message: "name is required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// identity returns a 32-byte value distinguished by its last byte.
func identity(last byte) []byte {
	return []byte{31: last}
}

// projectedService serves both transports on one port with known empty lists.
func projectedService() *unrduppb.Service {
	return &unrduppb.Service{
		Vip: &commonpb.IPAddress{Addr: []byte{192, 0, 2, 20}},
		Endpoints: []*unrduppb.Endpoint{
			{Port: 443, Protocol: unrduppb.Protocol_PROTOCOL_TCP, VsIncarnation: identity(1)},
			{Port: 443, Protocol: unrduppb.Protocol_PROTOCOL_UDP, VsIncarnation: identity(2)},
		},
		Incarnation:       identity(3),
		ModuleIncarnation: identity(4),
		Ingress:           "port0",
		Peers:             &unrduppb.AddressList{},
		Locals:            &unrduppb.AddressList{},
		FanoutRate:        1,
		FanoutBurst:       1,
	}
}

// Test_UpdateConfigRequest_Validate verifies that names, the required config,
// and nested service rules are reported at their protobuf field paths.
func Test_UpdateConfigRequest_Validate(t *testing.T) {
	validService := projectedService()
	cases := []struct {
		name    string
		request *unrduppb.UpdateConfigRequest
		message string
	}{
		{
			name:    "empty name",
			request: &unrduppb.UpdateConfigRequest{},
			message: "name is required",
		},
		{
			name:    "embedded NUL",
			request: &unrduppb.UpdateConfigRequest{Name: "unrdup\x000"},
			message: "name must not contain NUL",
		},
		{
			name: "name exceeds usable limit",
			request: &unrduppb.UpdateConfigRequest{
				Name: strings.Repeat("u", commonpb.MaxModuleNameLen),
			},
			message: "name must be shorter than 256 bytes",
		},
		{
			name:    "missing config",
			request: &unrduppb.UpdateConfigRequest{Name: "unrdup0"},
			message: "config is required",
		},
		{
			name: "missing peers",
			request: &unrduppb.UpdateConfigRequest{
				Name: "unrdup0",
				Config: &unrduppb.Config{Services: []*unrduppb.Service{{
					Endpoints: validService.Endpoints,
				}}},
			},
			message: "config: services[0]: peers are required",
		},
		{
			name: "missing endpoints",
			request: &unrduppb.UpdateConfigRequest{
				Name: "unrdup0",
				Config: &unrduppb.Config{Services: []*unrduppb.Service{{
					Peers: validService.Peers,
				}}},
			},
			message: "config: services[0]: endpoints must contain at least one endpoint",
		},
		{
			name: "port below range",
			request: &unrduppb.UpdateConfigRequest{
				Name: "unrdup0",
				Config: &unrduppb.Config{Services: []*unrduppb.Service{{
					Peers: validService.Peers,
					Endpoints: []*unrduppb.Endpoint{{
						Protocol: unrduppb.Protocol_PROTOCOL_TCP,
					}},
				}}},
			},
			message: "config: services[0]: endpoints[0]: port 0 must be in range 1..65535",
		},
		{
			name: "protocol is unspecified",
			request: &unrduppb.UpdateConfigRequest{
				Name: "unrdup0",
				Config: &unrduppb.Config{Services: []*unrduppb.Service{{
					Peers:     validService.Peers,
					Endpoints: []*unrduppb.Endpoint{{Port: 443}},
				}}},
			},
			message: "config: services[0]: endpoints[0]: protocol unknown value 0",
		},
		{
			name: "endpoint listed twice in one service",
			request: &unrduppb.UpdateConfigRequest{
				Name: "unrdup0",
				Config: &unrduppb.Config{Services: []*unrduppb.Service{{
					Peers: validService.Peers,
					Endpoints: []*unrduppb.Endpoint{
						validService.Endpoints[0],
						{Port: 443, Protocol: unrduppb.Protocol_PROTOCOL_TCP, VsIncarnation: identity(9)},
					},
				}}},
			},
			message: "config: services[0]: endpoints[1]: endpoint 443 is listed twice",
		},
		{
			name:    "valid empty service list",
			request: &unrduppb.UpdateConfigRequest{Name: "unrdup0", Config: &unrduppb.Config{}},
		},
		{
			name: "valid service",
			request: &unrduppb.UpdateConfigRequest{
				Name:   "unrdup0",
				Config: &unrduppb.Config{Services: []*unrduppb.Service{validService}},
			},
		},
		{
			name:    "nil request",
			message: "name is required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_DeleteConfigRequest_Validate verifies that Show and Delete apply the
// same complete config-name rule as Update.
func Test_DeleteConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *unrduppb.DeleteConfigRequest
		message string
	}{
		{
			name:    "empty name",
			request: &unrduppb.DeleteConfigRequest{},
			message: "name is required",
		},
		{
			name:    "embedded NUL",
			request: &unrduppb.DeleteConfigRequest{Name: "unrdup\x000"},
			message: "name must not contain NUL",
		},
		{
			name: "name exceeds usable limit",
			request: &unrduppb.DeleteConfigRequest{
				Name: strings.Repeat("u", commonpb.MaxModuleNameLen),
			},
			message: "name must be shorter than 256 bytes",
		},
		{
			name:    "valid name",
			request: &unrduppb.DeleteConfigRequest{Name: "unrdup0", ExpectedRevision: identity(5)},
		},
		{
			name:    "nil request",
			message: "name is required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_ConfigMutation_ValidateRevision verifies that only creation without
// retirements can omit the revision and each retirement names a distinct service.
func Test_ConfigMutation_ValidateRevision(t *testing.T) {
	const invalidRevision = "expected_revision must be a nonzero 32-byte value"
	const invalidRetirement = "invalid or duplicate retirement"
	revision := identity(5)
	first, second := identity(6), identity(7)
	short := bytes.Repeat([]byte{1}, 31)
	long := bytes.Repeat([]byte{1}, 33)
	for _, tc := range []struct {
		name     string
		revision []byte
		retire   [][]byte
		update   string
		delete   string
	}{
		{"no revision", nil, nil, "", invalidRevision},
		{"empty revision and list", []byte{}, [][]byte{}, "", invalidRevision},
		{"retirement without revision", nil, [][]byte{first}, invalidRevision, invalidRevision},
		{"bad revision before bad retirement", short, [][]byte{nil}, invalidRevision, invalidRevision},
		{"short revision", short, nil, invalidRevision, invalidRevision},
		{"long revision", long, nil, invalidRevision, invalidRevision},
		{"zero revision", identity(0), nil, invalidRevision, invalidRevision},
		{"revision alone", revision, nil, "", ""},
		{"one retirement", revision, [][]byte{first}, "", ""},
		{"distinct final bytes", revision, [][]byte{first, second}, "", ""},
		{"nil retirement", revision, [][]byte{nil}, invalidRetirement, invalidRetirement},
		{"empty retirement", revision, [][]byte{{}}, invalidRetirement, invalidRetirement},
		{"short retirement", revision, [][]byte{short}, invalidRetirement, invalidRetirement},
		{"long retirement", revision, [][]byte{long}, invalidRetirement, invalidRetirement},
		{"zero after valid retirement", revision, [][]byte{first, identity(0)}, invalidRetirement, invalidRetirement},
		{"nonadjacent duplicate", revision, [][]byte{first, second, bytes.Clone(first)}, invalidRetirement, invalidRetirement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			update := &unrduppb.UpdateConfigRequest{
				Name:             "unrdup0",
				Config:           &unrduppb.Config{},
				ExpectedRevision: tc.revision,
				Retire:           tc.retire,
			}
			remove := &unrduppb.DeleteConfigRequest{
				Name:             "unrdup0",
				ExpectedRevision: tc.revision,
				Retire:           tc.retire,
			}
			if tc.update == "" {
				require.NoError(t, update.Validate())
			} else {
				require.EqualError(t, update.Validate(), tc.update)
			}
			if tc.delete == "" {
				require.NoError(t, remove.Validate())
			} else {
				require.EqualError(t, remove.Validate(), tc.delete)
			}
		})
	}
}

// Test_Config_Validate verifies that nested service errors retain their
// repeated field index while an empty service list passes.
func Test_Config_Validate(t *testing.T) {
	cases := []struct {
		name    string
		config  *unrduppb.Config
		message string
	}{
		{
			name:   "empty service list",
			config: &unrduppb.Config{},
		},
		{
			name: "invalid service at repeated index",
			config: &unrduppb.Config{
				Services: []*unrduppb.Service{projectedService(), {}},
			},
			message: "services[1]: peers are required",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.config.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_Service_Validate verifies that explicit empty memberships survive the
// wire and missing fields still fail at the first invalid endpoint or service.
func Test_Service_Validate(t *testing.T) {
	const required = "locals, ingress and positive rate and burst are required"
	cases := []struct {
		name    string
		change  func(*unrduppb.Service)
		message string
	}{
		{name: "empty memberships and both transports on one port"},
		{"missing peers", func(service *unrduppb.Service) { service.Peers = nil }, "peers are required"},
		{"missing locals", func(service *unrduppb.Service) { service.Locals = nil }, required},
		{"missing ingress", func(service *unrduppb.Service) { service.Ingress = "" }, required},
		{"zero rate", func(service *unrduppb.Service) { service.FanoutRate = 0 }, required},
		{"zero burst", func(service *unrduppb.Service) { service.FanoutBurst = 0 }, required},
		{
			name: "maximum rate and burst",
			change: func(service *unrduppb.Service) {
				service.FanoutRate, service.FanoutBurst = math.MaxUint32, math.MaxUint32
			},
		},
		{
			name: "one peer and no local addresses",
			change: func(service *unrduppb.Service) {
				service.Peers.Members = []*commonpb.IPAddress{{Addr: []byte{203, 0, 113, 1}}}
			},
		},
		{
			name: "one local address and no peers",
			change: func(service *unrduppb.Service) {
				service.Locals.Members = []*commonpb.IPAddress{{Addr: []byte{203, 0, 113, 2}}}
			},
		},
		{
			name:    "missing endpoints",
			change:  func(service *unrduppb.Service) { service.Endpoints = nil },
			message: "endpoints must contain at least one endpoint",
		},
		{
			name:    "invalid endpoint at repeated index",
			change:  func(service *unrduppb.Service) { service.Endpoints[1].Protocol = 0 },
			message: "endpoints[1]: protocol unknown value 0",
		},
	}

	require.EqualError(t, (*unrduppb.Service)(nil).Validate(), "peers are required")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := projectedService()
			if tc.change != nil {
				tc.change(service)
			}
			encoded, err := proto.Marshal(service)
			require.NoError(t, err)
			var decoded unrduppb.Service
			require.NoError(t, proto.Unmarshal(encoded, &decoded))
			require.True(t, proto.Equal(service, &decoded))
			err = decoded.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_UpdateConfigRequest_ValidateIncarnations verifies that each identity
// must be nonzero and exactly 32 bytes, even on a later endpoint.
func Test_UpdateConfigRequest_ValidateIncarnations(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value []byte
	}{
		{"absent", nil},
		{"empty", []byte{}},
		{"short", bytes.Repeat([]byte{1}, 31)},
		{"zero", identity(0)},
		{"long", bytes.Repeat([]byte{1}, 33)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := projectedService()
			request := &unrduppb.UpdateConfigRequest{
				Name:   "unrdup0",
				Config: &unrduppb.Config{Services: []*unrduppb.Service{service}},
			}
			const invalid = "config: services[0]: invalid service or module incarnation"
			service.Incarnation = tc.value
			require.EqualError(t, request.Validate(), invalid)
			service.Incarnation = identity(3)
			service.ModuleIncarnation = tc.value
			require.EqualError(t, request.Validate(), invalid)
			service.ModuleIncarnation = identity(4)
			service.Endpoints[1].VsIncarnation = tc.value
			require.EqualError(t, request.Validate(), "config: services[0]: endpoints[1]: invalid VS incarnation")
		})
	}
}

// Test_Endpoint_Validate verifies that only nonzero 16-bit ports and served
// protocol enum values are accepted.
func Test_Endpoint_Validate(t *testing.T) {
	cases := []struct {
		name     string
		endpoint *unrduppb.Endpoint
		message  string
	}{
		{
			name:     "port zero",
			endpoint: &unrduppb.Endpoint{Protocol: unrduppb.Protocol_PROTOCOL_TCP},
			message:  "port 0 must be in range 1..65535",
		},
		{
			name:     "port at minimum",
			endpoint: &unrduppb.Endpoint{Port: 1, Protocol: unrduppb.Protocol_PROTOCOL_UDP, VsIncarnation: identity(1)},
		},
		{
			name:     "port at maximum",
			endpoint: &unrduppb.Endpoint{Port: 65535, Protocol: unrduppb.Protocol_PROTOCOL_TCP, VsIncarnation: identity(1)},
		},
		{
			name:     "port above maximum",
			endpoint: &unrduppb.Endpoint{Port: 65536, Protocol: unrduppb.Protocol_PROTOCOL_TCP},
			message:  "port 65536 must be in range 1..65535",
		},
		{
			name:     "unspecified protocol",
			endpoint: &unrduppb.Endpoint{Port: 443},
			message:  "protocol unknown value 0",
		},
		{
			name:     "unknown protocol value",
			endpoint: &unrduppb.Endpoint{Port: 443, Protocol: 3},
			message:  "protocol unknown value 3",
		},
		{
			name:     "TCP without a VS incarnation",
			endpoint: &unrduppb.Endpoint{Port: 443, Protocol: unrduppb.Protocol_PROTOCOL_TCP},
			message:  "invalid VS incarnation",
		},
		{
			name:     "TCP protocol",
			endpoint: &unrduppb.Endpoint{Port: 443, Protocol: unrduppb.Protocol_PROTOCOL_TCP, VsIncarnation: identity(1)},
		},
		{
			name:     "UDP protocol",
			endpoint: &unrduppb.Endpoint{Port: 443, Protocol: unrduppb.Protocol_PROTOCOL_UDP, VsIncarnation: identity(2)},
		},
		{
			name:    "nil endpoint",
			message: "port 0 must be in range 1..65535",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.endpoint.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
