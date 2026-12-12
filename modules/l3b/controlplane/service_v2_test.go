package l3b_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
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

type permitRecorder struct {
	l3b.BackendV2
	Names chan string
}

func (m *permitRecorder) PrepareCreate(ctx context.Context, request *l3bpb.PrepareCreateRequest) (*l3bpb.PrepareCreateResponse, error) {
	select {
	case m.Names <- request.GetName():
		return &l3bpb.PrepareCreateResponse{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func Test_ServiceV2_PrepareCreatePreservesFullNames(t *testing.T) {
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.UnaryInterceptor(xgrpc.ValidateUnaryInterceptor()))
	backend := &permitRecorder{Names: make(chan string, 3)}
	l3b.NewServiceV2(backend, nil).RegisterService(server)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	connection, err := grpc.NewClient("passthrough:///l3b",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := l3bpb.NewL3BServiceClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	prefix := strings.Repeat("x", 254)
	for _, suffix := range []string{"A", "a", "aa"} {
		_, err := client.PrepareCreate(ctx, &l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_SERVICE.Enum(), Name: prefix + suffix,
		})
		if suffix == "aa" {
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.Empty(t, backend.Names)
			continue
		}
		require.NoError(t, err)
		require.Len(t, backend.Names, 1)
		require.Equal(t, prefix+suffix, <-backend.Names)
	}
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
// service hands the decoded request to the backend and returns a sparse page
// with its continuation intact.
func Test_ServiceV2_ListSessions_DelegatesRequestUnchanged(t *testing.T) {
	page := sessionPage()
	page.Complete = false
	page.NextCursor = []byte("next")
	response := &l3bpb.ListSessionsResponse{Page: page}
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

// sessionPage returns a complete empty page with a valid readback context.
func sessionPage() *l3bpb.SessionPage {
	return &l3bpb.SessionPage{
		Vs:          &l3bpb.ObjectRef{Name: "vs-1", Incarnation: []byte{0, 0, 0, 0, 0, 0, 0, 1}},
		ChainId:     []byte("chain"),
		ClockDomain: []byte("clock"),
		Complete:    true,
	}
}

// sessionRecord returns a live portless TCP record pinned to the front layer.
func sessionRecord() *l3bpb.SessionRecord {
	return &l3bpb.SessionRecord{
		Key: &l3bpb.SessionKey{
			Protocol: l3bpb.Transport_TRANSPORT_TCP,
			Client:   []byte{192, 0, 2, 1},
			Vip:      []byte{192, 0, 2, 2},
		},
		Real: &l3bpb.RealRef{
			Key:         &l3bpb.RealKey{DestinationAddress: []byte{192, 0, 2, 3}},
			Incarnation: []byte{0, 0, 0, 0, 0, 0, 0, 2},
		},
		ExpiresAtMs: 1,
		LayerId:     []byte("front"),
		LayerRole:   l3bpb.LayerRole_LAYER_ROLE_FRONT,
	}
}

// Test_ServiceV2_ListSessions_RejectsUnusableResponse verifies that callers
// receive no rows or usable cursor when any evidence in the page is invalid.
func Test_ServiceV2_ListSessions_RejectsUnusableResponse(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*l3bpb.ListSessionsResponse)
	}{
		{"missing page", func(response *l3bpb.ListSessionsResponse) { response.Page = nil }},
		{"wrong VS", func(response *l3bpb.ListSessionsResponse) { response.Page.Vs.Name = "other" }},
		{"missing VS incarnation", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Vs.Incarnation = nil
		}},
		{"missing chain", func(response *l3bpb.ListSessionsResponse) { response.Page.ChainId = nil }},
		{"missing clock domain", func(response *l3bpb.ListSessionsResponse) { response.Page.ClockDomain = nil }},
		{"missing continuation", func(response *l3bpb.ListSessionsResponse) { response.Page.Complete = false }},
		{"continuation after completion", func(response *l3bpb.ListSessionsResponse) {
			response.Page.NextCursor = []byte("next")
		}},
		{"nonadvancing continuation", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Complete = false
			response.Page.NextCursor = []byte("start")
		}},
		{"invalid record", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Records = []*l3bpb.SessionRecord{{}}
		}},
		{"missing layer", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Records[0].LayerId = nil
		}},
		{"unknown layer role", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Records[0].LayerRole = 99
		}},
		{"exact expiry", func(response *l3bpb.ListSessionsResponse) {
			response.Page.NowMs = response.Page.Records[0].GetExpiresAtMs()
		}},
		{"one role has two identities", func(response *l3bpb.ListSessionsResponse) {
			other := sessionRecord()
			other.LayerId = []byte("another-front")
			response.Page.Records = append(response.Page.Records, other)
		}},
		{"two roles share one identity", func(response *l3bpb.ListSessionsResponse) {
			other := sessionRecord()
			other.LayerRole = l3bpb.LayerRole_LAYER_ROLE_BACK
			response.Page.Records = append(response.Page.Records, other)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := &l3bpb.ListSessionsResponse{Page: sessionPage()}
			response.Page.Records = []*l3bpb.SessionRecord{sessionRecord()}
			tc.mutate(response)
			service := l3b.NewServiceV2(&recordingBackend{response: response}, staticIdentity())
			actual, err := service.ListSessions(t.Context(), &l3bpb.ListSessionsRequest{
				Name:   "vs-1",
				Cursor: []byte("start"),
			})
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Nil(t, actual)
		})
	}
}

// Test_ServiceV2_ListSessions_PreservesLayerCopies verifies that physical
// copies of one flow are not deduplicated or given a fabricated port.
func Test_ServiceV2_ListSessions_PreservesLayerCopies(t *testing.T) {
	front := sessionRecord()
	back := proto.CloneOf(front)
	back.LayerId = []byte("back")
	back.LayerRole = l3bpb.LayerRole_LAYER_ROLE_BACK
	page := sessionPage()
	page.Records = []*l3bpb.SessionRecord{front, back}
	response := &l3bpb.ListSessionsResponse{Page: page}
	service := l3b.NewServiceV2(&recordingBackend{response: response}, staticIdentity())
	actual, err := service.ListSessions(t.Context(), &l3bpb.ListSessionsRequest{Name: "vs-1"})
	require.NoError(t, err)
	require.Same(t, response, actual)
	require.Nil(t, actual.GetPage().GetRecords()[0].GetKey().ClientPort)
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
