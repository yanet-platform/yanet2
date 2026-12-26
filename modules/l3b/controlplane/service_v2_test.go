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

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// recordingBackend serves single overridden calls. An unexpected call reaches
// the nil embedded interface and fails the test by panicking.
type recordingBackend struct {
	l3b.Backend

	response  *pb.ListSessionsResponseT
	failWith  error
	callCount int
}

type permitRecorder struct {
	l3b.Backend
	Names chan string
}

func (m *permitRecorder) PrepareCreate(ctx context.Context, request *pb.PrepareCreateRequestT) (*pb.PrepareCreateResponseT, error) {
	select {
	case m.Names <- request.Name:
		return &pb.PrepareCreateResponseT{}, nil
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
	client := pb.NewL3bServiceClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	prefix := strings.Repeat("x", 78)
	for _, suffix := range []string{"A", "a", "/"} {
		_, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{
			Kind: new(pb.KindService),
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

// ListSessions counts calls and returns the configured result.
func (m *recordingBackend) ListSessions(
	_ context.Context,
	_ *pb.ListSessionsRequestT,
) (*pb.ListSessionsResponseT, error) {
	m.callCount++
	return m.response, m.failWith
}

// sessionPage returns a complete empty page with a valid readback context.
func sessionPage() *pb.SessionPageT {
	return &pb.SessionPageT{
		Vs:          &pb.ObjectRefT{Name: "vs-1", Incarnation: []byte{0, 0, 0, 0, 0, 0, 0, 1}},
		ChainId:     []byte("chain"),
		ClockDomain: []byte("clock"),
		Complete:    true,
	}
}

// sessionRecord returns a live portless TCP record pinned to the front layer.
func sessionRecord() *pb.SessionRecordT {
	return &pb.SessionRecordT{
		Key: &pb.SessionKeyT{
			Protocol: pb.TransportTcp,
			Client:   []byte{192, 0, 2, 1},
			Vip:      []byte{192, 0, 2, 2},
		},
		Real: &pb.RealRefT{
			Key:         &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 3}},
			Incarnation: []byte{0, 0, 0, 0, 0, 0, 0, 2},
		},
		ExpiresAtMs: 1,
		LayerId:     []byte("front"),
		LayerRole:   pb.LayerRoleFront,
	}
}

// Test_ServiceV2_ListSessions_RejectsUnusableResponse verifies that callers
// receive no rows or usable cursor when any evidence in the page is invalid.
func Test_ServiceV2_ListSessions_RejectsUnusableResponse(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*pb.ListSessionsResponseT)
	}{
		{"missing page", func(response *pb.ListSessionsResponseT) { response.Page = nil }},
		{"wrong VS", func(response *pb.ListSessionsResponseT) { response.Page.Vs.Name = "other" }},
		{"missing VS incarnation", func(response *pb.ListSessionsResponseT) {
			response.Page.Vs.Incarnation = nil
		}},
		{"missing chain", func(response *pb.ListSessionsResponseT) { response.Page.ChainId = nil }},
		{"missing clock domain", func(response *pb.ListSessionsResponseT) { response.Page.ClockDomain = nil }},
		{"missing continuation", func(response *pb.ListSessionsResponseT) { response.Page.Complete = false }},
		{"continuation after completion", func(response *pb.ListSessionsResponseT) {
			response.Page.NextCursor = []byte("next")
		}},
		{"nonadvancing continuation", func(response *pb.ListSessionsResponseT) {
			response.Page.Complete = false
			response.Page.NextCursor = []byte("start")
		}},
		{"invalid record", func(response *pb.ListSessionsResponseT) {
			response.Page.Records = []*pb.SessionRecordT{{}}
		}},
		{"missing layer", func(response *pb.ListSessionsResponseT) {
			response.Page.Records[0].LayerId = nil
		}},
		{"unknown layer role", func(response *pb.ListSessionsResponseT) {
			response.Page.Records[0].LayerRole = 99
		}},
		{"exact expiry", func(response *pb.ListSessionsResponseT) {
			response.Page.NowMs = response.Page.Records[0].ExpiresAtMs
		}},
		{"one role has two identities", func(response *pb.ListSessionsResponseT) {
			other := sessionRecord()
			other.LayerId = []byte("another-front")
			response.Page.Records = append(response.Page.Records, other)
		}},
		{"two roles share one identity", func(response *pb.ListSessionsResponseT) {
			other := sessionRecord()
			other.LayerRole = pb.LayerRoleBack
			response.Page.Records = append(response.Page.Records, other)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := &pb.ListSessionsResponseT{Page: sessionPage()}
			response.Page.Records = []*pb.SessionRecordT{sessionRecord()}
			tc.mutate(response)
			service := l3b.NewServiceV2(&recordingBackend{response: response})
			actual, err := service.ListSessions(t.Context(), &pb.ListSessionsRequestT{
				Name:   "vs-1",
				Cursor: []byte("start"),
			})
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Nil(t, actual)
		})
	}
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
		&pb.ListSessionsRequestT{Name: "vs-1"},
	)

	require.Equal(t, codes.Aborted, status.Code(err))
	require.Equal(t, 1, backend.callCount)
}

// Test_ServiceV2_RegisterService_ServesV2Name verifies that the registered
// descriptor is the v2 gRPC service, so a v1 client cannot be answered by it.
func Test_ServiceV2_RegisterService_ServesV2Name(t *testing.T) {
	service := l3b.NewServiceV2(&recordingBackend{})
	server := grpc.NewServer()
	service.RegisterService(server)

	serviceInfo := server.GetServiceInfo()
	info, ok := serviceInfo[pb.L3bService_ServiceDesc.ServiceName]
	require.True(t, ok)
	require.NotEmpty(t, info.Methods)
	require.Equal(t, "l3b", service.Name())
	require.Equal(t, []string{pb.L3bService_ServiceDesc.ServiceName},
		service.ServicesNames())
	require.Len(t, serviceInfo, 1)
}
