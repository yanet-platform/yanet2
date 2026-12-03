package l3b_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpbv1 "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// recordingBackend serves single overridden calls; an unexpected call reaches
// the nil embedded interface and fails the test by panicking.
type recordingBackend struct {
	l3b.BackendV2

	sessions  *l3bpb.ListSessionsRequest
	response  *l3bpb.ListSessionsResponse
	failWith  error
	callCount int

	healthIdentity l3b.ResolvedIdentity
	healthCalled   bool
}

// ListSessions records the request it receives.
func (m *recordingBackend) ListSessions(
	_ context.Context,
	request *l3bpb.ListSessionsRequest,
) (*l3bpb.ListSessionsResponse, error) {
	m.callCount++
	m.sessions = request
	return m.response, m.failWith
}

// OpenHealthStream records the resolved identity it receives.
func (m *recordingBackend) OpenHealthStream(
	_ context.Context,
	identity l3b.ResolvedIdentity,
	_ *l3bpb.OpenHealthStreamRequest,
) (*l3bpb.OpenHealthStreamResponse, error) {
	m.healthCalled = true
	m.healthIdentity = identity
	return &l3bpb.OpenHealthStreamResponse{}, nil
}

// staticIdentity returns the same resolved identity for every call.
func staticIdentity() l3b.IdentityResolver {
	return func(context.Context) l3b.ResolvedIdentity {
		return l3b.ResolvedIdentity{
			Username:   "l3b-operator",
			AuthMethod: "x509",
		}
	}
}

// Test_ServiceV2_ListSessions_DelegatesRequestUnchanged verifies that the
// service hands the decoded request to the backend and returns its reply.
func Test_ServiceV2_ListSessions_DelegatesRequestUnchanged(t *testing.T) {
	response := &l3bpb.ListSessionsResponse{
		Page: &l3bpb.SessionPage{Complete: true},
	}
	backend := &recordingBackend{response: response}
	service := l3b.NewServiceV2(backend, staticIdentity())

	request := &l3bpb.ListSessionsRequest{Name: "vs-1", Limit: 10}
	actual, err := service.ListSessions(
		t.Context(),
		request,
	)

	require.NoError(t, err)
	require.Same(t, response, actual)
	require.Same(t, request, backend.sessions)
}

// Test_ServiceV2_ListSessions_PreservesBackendStatus verifies that a backend
// error reaches the caller unchanged, so the publisher keeps control of the
// status it returns.
func Test_ServiceV2_ListSessions_PreservesBackendStatus(t *testing.T) {
	backend := &recordingBackend{
		failWith: status.Error(codes.Aborted, "stale cursor"),
	}
	service := l3b.NewServiceV2(backend, staticIdentity())

	_, err := service.ListSessions(
		t.Context(),
		&l3bpb.ListSessionsRequest{Name: "vs-1"},
	)

	require.Equal(t, codes.Aborted, status.Code(err))
	require.Equal(t, 1, backend.callCount)
}

// Test_ServiceV2_OpenHealthStream_PassesResolvedIdentity verifies that the
// health call carries the gateway-resolved username rather than anything the
// request could claim.
func Test_ServiceV2_OpenHealthStream_PassesResolvedIdentity(t *testing.T) {
	backend := &recordingBackend{}
	service := l3b.NewServiceV2(backend, staticIdentity())

	_, err := service.OpenHealthStream(
		t.Context(),
		&l3bpb.OpenHealthStreamRequest{
			AssignmentId: []byte("assignment"),
			ActivationId: []byte("activation"),
		},
	)

	require.NoError(t, err)
	require.True(t, backend.healthCalled)
	require.Equal(t, "l3b-operator", backend.healthIdentity.Username)
	require.Equal(t, "x509", backend.healthIdentity.AuthMethod)
}

// Test_ServiceV2_OpenHealthStream_NoResolverRefuses verifies that a health
// call without an installed resolver fails instead of trusting the request.
func Test_ServiceV2_OpenHealthStream_NoResolverRefuses(t *testing.T) {
	backend := &recordingBackend{}
	service := l3b.NewServiceV2(backend, nil)

	_, err := service.OpenHealthStream(
		t.Context(),
		&l3bpb.OpenHealthStreamRequest{
			AssignmentId: []byte("assignment"),
			ActivationId: []byte("activation"),
		},
	)

	require.Equal(t, codes.Unavailable, status.Code(err))
	require.False(t, backend.healthCalled)
}

// Test_ServiceV2_RegisterService_ServesV2Name verifies that the registered
// descriptor is the v2 gRPC service, so a v1 client cannot be answered by it.
func Test_ServiceV2_RegisterService_ServesV2Name(t *testing.T) {
	service := l3b.NewServiceV2(&recordingBackend{}, staticIdentity())
	server := grpc.NewServer()
	service.RegisterService(server)

	serviceInfo := server.GetServiceInfo()
	info, ok := serviceInfo[l3bpb.L3BService_ServiceDesc.ServiceName]
	require.True(t, ok)
	require.NotEmpty(t, info.Methods)
	require.Equal(t, "l3b", service.Name())
	require.Equal(t, []string{l3bpb.L3BService_ServiceDesc.ServiceName},
		service.ServicesNames())
	require.NotEqual(
		t,
		l3bpbv1.L3BService_ServiceDesc.ServiceName,
		l3bpb.L3BService_ServiceDesc.ServiceName,
	)
	_, v1Registered := serviceInfo[l3bpbv1.L3BService_ServiceDesc.ServiceName]
	require.False(t, v1Registered)
}

// Test_ServiceV2_OpenHealthStream_NonX509Refuses verifies that a resolved
// caller without a verified certificate principal is refused before the
// backend sees the call.
func Test_ServiceV2_OpenHealthStream_NonX509Refuses(t *testing.T) {
	cases := []struct {
		name     string
		identity l3b.ResolvedIdentity
	}{
		{
			name: "token principal",
			identity: l3b.ResolvedIdentity{
				Username:   "l3b-operator",
				AuthMethod: "token",
			},
		},
		{
			name: "anonymous caller",
			identity: l3b.ResolvedIdentity{
				AuthMethod: "x509",
				Anonymous:  true,
			},
		},
		{
			name: "x509 principal without a resolved account",
			identity: l3b.ResolvedIdentity{
				AuthMethod: "x509",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &recordingBackend{}
			service := l3b.NewServiceV2(
				backend,
				func(context.Context) l3b.ResolvedIdentity {
					return tc.identity
				},
			)

			_, err := service.OpenHealthStream(
				t.Context(),
				&l3bpb.OpenHealthStreamRequest{
					AssignmentId: []byte("assignment"),
					ActivationId: []byte("activation"),
				},
			)

			require.Equal(t, codes.Unauthenticated, status.Code(err))
			require.False(t, backend.healthCalled)
		})
	}
}
