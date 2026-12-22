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
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// recordingBackend serves single overridden calls. An unexpected call reaches
// the nil embedded interface and fails the test by panicking.
type recordingBackend struct {
	l3b.BackendV2

	sessions  *l3bpb.ListSessionsRequest
	response  *l3bpb.ListSessionsResponse
	failWith  error
	callCount int

	healthCalled bool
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
	l3b.NewServiceV2(backend).RegisterService(server)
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
	prefix := strings.Repeat("x", 78)
	for _, suffix := range []string{"A", "a", "/"} {
		_, err := client.PrepareCreate(ctx, &l3bpb.PrepareCreateRequest{
			Kind: l3bpb.Kind_KIND_SERVICE.Enum(),
			Name: prefix + suffix,
		})
		if suffix == "/" {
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

// OpenHealthStream records whether the request reached the backend.
func (m *recordingBackend) OpenHealthStream(
	_ context.Context,
	_ *l3bpb.OpenHealthStreamRequest,
) (*l3bpb.OpenHealthStreamResponse, error) {
	m.healthCalled = true
	return &l3bpb.OpenHealthStreamResponse{}, nil
}

// Test_ServiceV2_ListSessions_DelegatesRequestUnchanged verifies that the
// service hands the decoded request to the backend and returns a sparse page
// with its continuation intact.
func Test_ServiceV2_ListSessions_DelegatesRequestUnchanged(t *testing.T) {
	page := sessionPage()
	page.End.Complete = false
	page.End.NextCursor = []byte("next")
	page.Batches[0].Observations.Unavailable = []*l3bpb.ObservationGap{
		{Projection: l3bpb.Include_INCLUDE_TRAFFIC, Reason: "counters unavailable"},
		{Projection: l3bpb.Include_INCLUDE_TRAFFIC, Field: "packets", Reason: "counter reset"},
		{Projection: l3bpb.Include_INCLUDE_TRAFFIC, Field: "bytes", Reason: "counter not supported"},
	}
	response := &l3bpb.ListSessionsResponse{Page: page}
	backend := &recordingBackend{response: response}
	service := l3b.NewServiceV2(backend)

	request := &l3bpb.ListSessionsRequest{Name: "vs-1", Limit: 10}
	actual, err := service.ListSessions(
		t.Context(),
		request,
	)

	require.NoError(t, err)
	require.Same(t, response, actual)
	require.Same(t, request, backend.sessions)
	wire, err := proto.Marshal(actual)
	require.NoError(t, err)
	var decoded l3bpb.ListSessionsResponse
	require.NoError(t, proto.Unmarshal(wire, &decoded))
	require.True(t, proto.Equal(page, decoded.Page))
}

// sessionPage returns a complete empty page with a valid readback context.
func sessionPage() *l3bpb.SessionPage {
	ref := &l3bpb.ObjectRef{Name: "vs-1", Incarnation: []byte{0, 0, 0, 0, 0, 0, 0, 1}}
	return &l3bpb.SessionPage{
		Scope: &l3bpb.ListScope{Vs: ref}, End: &l3bpb.PageEnd{Complete: true}, ScanBudget: 2,
		Batches: []*l3bpb.SessionBatch{{
			Vs: proto.CloneOf(ref), Service: &l3bpb.ObjectRef{Name: "parent", Incarnation: []byte{1}},
			Accepted:     &l3bpb.AcceptedVersion{Incarnation: ref.Incarnation, Token: []byte{1}},
			Observations: &l3bpb.Observations{Generation: []byte("gen"), ObservedAtMs: proto.Uint64(0)},
			NowMs:        proto.Uint64(0), ChainId: []byte("chain"), ClockDomain: []byte("clock"), FrontLayerId: []byte("front"), BackLayerId: []byte("back"), ExaminedSlots: 2,
		}},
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
	page := sessionPage()
	gap := &l3bpb.ObservationGap{Projection: l3bpb.Include_INCLUDE_TRAFFIC, Reason: "offline"}
	page.Batches[0].Observations.Unavailable = []*l3bpb.ObservationGap{gap}
	require.NoError(t, page.Validate())
	gap.ProtoReflect().SetUnknown([]byte{0x78, 1})
	for _, invalid := range []*l3bpb.ObservationGap{
		nil, gap, {Reason: "offline"}, {Projection: 99, Reason: "offline"}, {Projection: l3bpb.Include_INCLUDE_TRAFFIC},
	} {
		page.Batches[0].Observations.Unavailable[0] = invalid
		require.Error(t, page.Validate())
	}

	cases := []struct {
		name   string
		mutate func(*l3bpb.ListSessionsResponse)
	}{
		{"missing page", func(response *l3bpb.ListSessionsResponse) { response.Page = nil }},
		{"wrong VS", func(response *l3bpb.ListSessionsResponse) { response.Page.Batches[0].Vs.Name = "other" }},
		{"wrong scoped VS", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Scope.Vs.Name = "other"
			response.Page.Batches[0].Vs.Name = "other"
		}},
		{"scan budget exceeded", func(response *l3bpb.ListSessionsResponse) { response.Page.ScanBudget = 1 }},
		{"future creation", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Batches[0].Records[0].CreatedAtMs = proto.Uint64(1)
		}},
		{"unknown TCP class", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Batches[0].Records[0].TcpClass = l3bpb.TcpClass(99).Enum()
		}},
		{"unspecified TCP class", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Batches[0].Records[0].TcpClass = l3bpb.TcpClass(0).Enum()
		}},
		{"UDP with TCP class", func(response *l3bpb.ListSessionsResponse) {
			row := response.Page.Batches[0].Records[0]
			row.Key.Protocol = l3bpb.Transport_TRANSPORT_UDP
			row.TcpClass = l3bpb.TcpClass_TCP_CLASS_SYN.Enum()
		}},
		{"missing VS incarnation", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Batches[0].Vs.Incarnation = nil
		}},
		{"missing chain", func(response *l3bpb.ListSessionsResponse) { response.Page.Batches[0].ChainId = nil }},
		{"missing generation", func(response *l3bpb.ListSessionsResponse) { response.Page.Batches[0].Observations.Generation = nil }},
		{"missing Unix time", func(response *l3bpb.ListSessionsResponse) { response.Page.Batches[0].Observations.ObservedAtMs = nil }},
		{"missing observation time", func(response *l3bpb.ListSessionsResponse) { response.Page.Batches[0].NowMs = nil }},
		{"unknown page end field", func(response *l3bpb.ListSessionsResponse) {
			response.Page.End.ProtoReflect().SetUnknown([]byte{0x78, 1})
		}},
		{"unknown accepted field", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Batches[0].Accepted.ProtoReflect().SetUnknown([]byte{0x78, 1})
		}},
		{"missing clock domain", func(response *l3bpb.ListSessionsResponse) { response.Page.Batches[0].ClockDomain = nil }},
		{"missing continuation", func(response *l3bpb.ListSessionsResponse) { response.Page.End.Complete = false }},
		{"continuation after completion", func(response *l3bpb.ListSessionsResponse) {
			response.Page.End.NextCursor = []byte("next")
		}},
		{"nonadvancing continuation", func(response *l3bpb.ListSessionsResponse) {
			response.Page.End.Complete = false
			response.Page.End.NextCursor = []byte("start")
		}},
		{"invalid record", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Batches[0].Records = []*l3bpb.SessionRecord{{}}
		}},
		{"missing layer", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Batches[0].Records[0].LayerId = nil
		}},
		{"unknown layer role", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Batches[0].Records[0].LayerRole = 99
		}},
		{"exact expiry", func(response *l3bpb.ListSessionsResponse) {
			response.Page.Batches[0].NowMs = proto.Uint64(response.Page.Batches[0].Records[0].GetExpiresAtMs())
		}},
		{"one role has two identities", func(response *l3bpb.ListSessionsResponse) {
			other := sessionRecord()
			other.LayerId = []byte("another-front")
			response.Page.Batches[0].Records = append(response.Page.Batches[0].Records, other)
		}},
		{"empty batch with identical layers", func(response *l3bpb.ListSessionsResponse) {
			batch := response.Page.Batches[0]
			batch.Records = nil
			batch.BackLayerId = batch.FrontLayerId
		}},
		{"two roles share one identity", func(response *l3bpb.ListSessionsResponse) {
			other := sessionRecord()
			other.LayerRole = l3bpb.LayerRole_LAYER_ROLE_BACK
			response.Page.Batches[0].Records = append(response.Page.Batches[0].Records, other)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := &l3bpb.ListSessionsResponse{Page: sessionPage()}
			response.Page.Batches[0].Records = []*l3bpb.SessionRecord{sessionRecord()}
			tc.mutate(response)
			service := l3b.NewServiceV2(&recordingBackend{response: response})
			actual, err := service.ListSessions(t.Context(), &l3bpb.ListSessionsRequest{
				Name:   "vs-1",
				Cursor: []byte("start"),
			})
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Nil(t, actual)
		})
	}
}

func Test_ServiceV2_ListSessions_NamedPageBounds(t *testing.T) {
	empty := sessionPage()
	empty.Batches = nil
	two := sessionPage()
	two.Batches[0].ExaminedSlots = 1
	two.Batches = append(two.Batches, proto.CloneOf(two.Batches[0]))
	overLimit := sessionPage()
	other := sessionRecord()
	other.Key.Client = []byte{192, 0, 2, 3}
	overLimit.Batches[0].Records = []*l3bpb.SessionRecord{sessionRecord(), other}
	unscoped := sessionPage()
	unscoped.Scope = &l3bpb.ListScope{}
	for name, page := range map[string]*l3bpb.SessionPage{
		"no batches": empty, "two batches": two, "over record limit": overLimit,
		"unscoped": unscoped,
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, page.Validate())
			backend := &recordingBackend{response: &l3bpb.ListSessionsResponse{Page: page}}
			service := l3b.NewServiceV2(backend)
			actual, err := service.ListSessions(t.Context(), &l3bpb.ListSessionsRequest{Name: "vs-1", Limit: 1})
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
	page.Batches[0].Records = []*l3bpb.SessionRecord{front, back}
	response := &l3bpb.ListSessionsResponse{Page: page}
	service := l3b.NewServiceV2(&recordingBackend{response: response})
	actual, err := service.ListSessions(t.Context(), &l3bpb.ListSessionsRequest{Name: "vs-1"})
	require.NoError(t, err)
	require.Same(t, response, actual)
	require.Nil(t, actual.GetPage().Batches[0].GetRecords()[0].GetKey().ClientPort)
}

// Test_ServiceV2_ListSessions_PreservesBackendStatus verifies that a backend
// error reaches the caller unchanged, so the publisher keeps control of the
// status it returns.
func Test_ServiceV2_ListSessions_PreservesBackendStatus(t *testing.T) {
	backend := &recordingBackend{
		failWith: status.Error(codes.Aborted, "stale cursor"),
	}
	service := l3b.NewServiceV2(backend)

	_, err := service.ListSessions(
		t.Context(),
		&l3bpb.ListSessionsRequest{Name: "vs-1"},
	)

	require.Equal(t, codes.Aborted, status.Code(err))
	require.Equal(t, 1, backend.callCount)
}

// Test_ServiceV2_OpenHealthStream_Delegates verifies that health uses the same dispatch as other RPCs.
func Test_ServiceV2_OpenHealthStream_Delegates(t *testing.T) {
	backend := &recordingBackend{}
	service := l3b.NewServiceV2(backend)

	_, err := service.OpenHealthStream(
		t.Context(),
		&l3bpb.OpenHealthStreamRequest{
			AssignmentId: []byte("assignment"),
			ActivationId: []byte("activation"),
		},
	)

	require.NoError(t, err)
	require.True(t, backend.healthCalled)
}

// Test_ServiceV2_RegisterService_ServesV2Name verifies that the registered
// descriptor is the v2 gRPC service, so a v1 client cannot be answered by it.
func Test_ServiceV2_RegisterService_ServesV2Name(t *testing.T) {
	service := l3b.NewServiceV2(&recordingBackend{})
	server := grpc.NewServer()
	service.RegisterService(server)

	serviceInfo := server.GetServiceInfo()
	info, ok := serviceInfo[l3bpb.L3BService_ServiceDesc.ServiceName]
	require.True(t, ok)
	require.NotEmpty(t, info.Methods)
	require.Equal(t, "l3b", service.Name())
	require.Equal(t, []string{l3bpb.L3BService_ServiceDesc.ServiceName},
		service.ServicesNames())
	require.Len(t, serviceInfo, 1)
}

func Test_SessionPage_EmptyScanScope(t *testing.T) {
	page := &l3bpb.SessionPage{End: &l3bpb.PageEnd{Complete: true}, ScanBudget: 1}
	require.ErrorContains(t, page.Validate(), "scope")
	page.Scope = &l3bpb.ListScope{}
	require.NoError(t, page.Validate())
}
