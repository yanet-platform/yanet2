package l3boperator_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/operators/l3b"
)

type growthServer struct {
	pb.UnimplementedL3BServiceServer
	runtime         *pb.VsRuntime
	ceiling         uint32
	changed         bool
	oversizedCursor bool
	repeatedCursor  bool
	failure         codes.Code
	readback        func(*pb.VirtualService, *pb.AcceptedVersion) uint32
	reads           atomic.Int32
	exports         atomic.Int32
	writes          atomic.Int32
}

func (m *growthServer) client(t *testing.T) pb.L3BServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pb.RegisterL3BServiceServer(server, m)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///growth",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewL3BServiceClient(conn)
}

func (m *growthServer) GetVirtualServiceStatus(_ context.Context, req *pb.GetVirtualServiceStatusRequest) (*pb.GetVirtualServiceStatusResponse, error) {
	if req.Name != "vs" || string(req.Incarnation) != "inc" {
		return nil, status.Error(codes.Internal, "incorrect status identity")
	}
	token := []byte{byte(m.reads.Add(1))}
	if m.runtime.FrontSlots == 0 {
		token = nil
	}
	return &pb.GetVirtualServiceStatusResponse{Page: &pb.VsStatusPage{
		Vs:            &pb.ObjectRef{Name: "vs", Incarnation: []byte("inc")},
		AcceptedToken: token,
		VsState:       m.runtime,
	}}, nil
}

func (m *growthServer) GetVirtualService(_ context.Context, req *pb.GetVirtualServiceRequest) (*pb.GetVirtualServiceResponse, error) {
	m.exports.Add(1)
	if req.Name != "vs" {
		return nil, status.Error(codes.Internal, "incorrect export name")
	}
	vs := &pb.VirtualService{
		Name:            "vs",
		Key:             &pb.VsKey{Vip: []byte{192, 0, 2, 1}, Protocol: pb.Transport_TRANSPORT_TCP.Enum()},
		Parent:          &pb.ObjectRef{Name: "parent", Incarnation: []byte("parent-inc")},
		Reals:           &pb.RealList{},
		SessionTimeouts: &pb.SessionTimeouts{},
		Scheduler:       pb.Scheduler_SCHEDULER_WRR.Enum(),
		MaxSessionSlots: &m.ceiling,
	}
	version := &pb.AcceptedVersion{Incarnation: []byte("inc"), Token: []byte{byte(m.reads.Load())}}
	slots := m.runtime.FrontSlots
	if m.readback != nil && m.writes.Load() != 0 {
		slots = m.readback(vs, version)
	}
	body, err := pb.EncodeVirtualServiceExport(vs, slots, nil)
	if err != nil {
		return nil, err
	}
	p := &pb.SnapshotPage{
		Accepted:        version,
		EncodingVersion: 1,
		TotalBytes:      uint64(len(body)),
	}
	switch string(req.Cursor) {
	case "":
		p.Chunk = body[:1]
		p.NextCursor = []byte("next")
		if m.oversizedCursor {
			p.NextCursor = make([]byte, 1025)
		}
	case "next":
		p.Offset = 1
		p.Chunk = body[1:]
		p.Complete = true
		if m.repeatedCursor {
			p.Chunk = body[1:2]
			p.Complete = false
			p.NextCursor = req.Cursor
		}
		if m.changed {
			p.Accepted.Token = []byte("changed")
		}
	default:
		return nil, status.Error(codes.Internal, "incorrect cursor")
	}
	return &pb.GetVirtualServiceResponse{Page: p}, nil
}

func (m *growthServer) ResizeVirtualServiceSessions(_ context.Context, req *pb.ResizeVirtualServiceSessionsRequest) (*pb.ResizeVirtualServiceSessionsResponse, error) {
	n := m.writes.Add(1)
	if req.Name != "vs" || string(req.ExpectedToken) != string([]byte{byte(m.reads.Load())}) || req.GetNewSlots() != 2*m.runtime.FrontSlots {
		return nil, status.Error(codes.Internal, "incorrect O14 request")
	}
	if n == 1 && m.failure != codes.OK {
		return nil, status.Error(m.failure, "first growth declined")
	}
	return &pb.ResizeVirtualServiceSessionsResponse{
		Accepted: &pb.AcceptedVersion{Incarnation: []byte("inc"), Token: []byte("grown")},
	}, nil
}

// Test_AutoGrowOnce_Admission verifies that only consistent, eligible snapshots trigger growth.
func Test_AutoGrowOnce_Admission(t *testing.T) {
	for _, tc := range []struct {
		name     string
		occupied *uint32
		back     *uint32
		ceiling  uint32
		changed  bool
		code     codes.Code
		grow     bool
	}{
		{"absent", nil, nil, 256, false, codes.Unavailable, false},
		{"above capacity", new(uint32(65)), nil, 256, false, codes.DataLoss, false},
		{"empty", new(uint32(0)), nil, 256, false, codes.OK, false},
		{"below", new(uint32(47)), nil, 256, false, codes.OK, false},
		{"exact threshold", new(uint32(48)), nil, 256, false, codes.OK, true},
		{"exact ceiling", new(uint32(63)), nil, 128, false, codes.OK, true},
		{"at ceiling", new(uint32(64)), nil, 64, false, codes.OK, false},
		{"back exists", new(uint32(64)), new(uint32(32)), 256, false, codes.OK, false},
		{"detached layer", new(uint32(64)), nil, 256, false, codes.OK, false},
		{"deleted incarnation", nil, nil, 256, false, codes.OK, false},
		{"missing cleanup", new(uint32(64)), nil, 256, false, codes.OK, false},
		{"mixed versions", new(uint32(64)), nil, 256, true, codes.Aborted, false},
		{"export over budget", new(uint32(64)), nil, 256, false, codes.ResourceExhausted, false},
		{"repeated cursor", new(uint32(64)), nil, 256, false, codes.DataLoss, false},
		{"oversized cursor", new(uint32(64)), nil, 256, false, codes.DataLoss, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &growthServer{
				runtime:         &pb.VsRuntime{FrontSlots: 64, FrontOccupiedSlots: tc.occupied, BackSlots: tc.back},
				ceiling:         tc.ceiling,
				changed:         tc.changed,
				repeatedCursor:  tc.name == "repeated cursor",
				oversizedCursor: tc.name == "oversized cursor",
			}
			if tc.name != "missing cleanup" {
				s.runtime.Cleanup = &pb.CleanupStatus{Availability: pb.Availability_AVAILABILITY_NOT_APPLICABLE}
			}
			if tc.name == "deleted incarnation" {
				s.runtime.FrontSlots = 0
			}
			if tc.name == "detached layer" || tc.name == "deleted incarnation" {
				s.runtime.Cleanup = &pb.CleanupStatus{
					Availability: pb.Availability_AVAILABILITY_AVAILABLE,
					Phase:        pb.CleanupPhase_CLEANUP_PHASE_READER_SAFETY,
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if tc.name == "export over budget" {
				ctx = l3boperator.WithExportBudget(ctx, 1)
			}
			v, err := l3boperator.AutoGrowOnce(ctx, s.client(t), "vs", []byte("inc"), 75)
			require.Equal(t, tc.code, status.Code(err), "%v", err)
			require.Equal(t, tc.grow, v != nil)
			if s.repeatedCursor {
				require.EqualValues(t, 2, s.exports.Load())
			}
			if s.oversizedCursor || tc.name == "export over budget" {
				require.EqualValues(t, 1, s.exports.Load())
			}
			if s.runtime.GetCleanup().GetAvailability() != pb.Availability_AVAILABILITY_NOT_APPLICABLE {
				require.Zero(t, s.exports.Load())
			}
			if tc.grow {
				require.EqualValues(t, 1, s.writes.Load())
			} else {
				require.Zero(t, s.writes.Load())
			}
		})
	}
}

// Test_AutoGrowOnce_LostReply verifies that only the exact growth of the
// same service confirms an uncertain write without another resize.
func Test_AutoGrowOnce_LostReply(t *testing.T) {
	for _, tc := range []struct {
		name      string
		slots     uint32
		confirmed bool
	}{
		{"exact growth", 128, true},
		{"no growth", 64, false},
		{"larger growth", 256, false},
		{"recreated service", 128, false},
		{"same token", 128, false},
		{"changed descriptor", 128, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &growthServer{
				runtime: &pb.VsRuntime{FrontSlots: 64, FrontOccupiedSlots: new(uint32(64)),
					Cleanup: &pb.CleanupStatus{Availability: pb.Availability_AVAILABILITY_NOT_APPLICABLE}},
				ceiling: 256, failure: codes.Unavailable,
				readback: func(service *pb.VirtualService, version *pb.AcceptedVersion) uint32 {
					if tc.name != "same token" {
						version.Token = []byte("grown")
					}
					switch tc.name {
					case "recreated service":
						version.Incarnation = []byte("other")
					case "changed descriptor":
						service.Metadata = new("changed")
					}
					return tc.slots
				},
			}
			version, err := l3boperator.AutoGrowOnce(t.Context(), server.client(t), "vs", []byte("inc"), 100)
			if tc.confirmed {
				require.NoError(t, err)
				require.Equal(t, []byte("grown"), version.GetToken())
			} else {
				require.Equal(t, codes.Unavailable, status.Code(err))
				require.Nil(t, version)
			}
			require.EqualValues(t, 1, server.writes.Load())
		})
	}
}

// Test_AutoGrowOnce_NextCycle verifies that a refusal requires a fresh snapshot.
func Test_AutoGrowOnce_NextCycle(t *testing.T) {
	for _, code := range []codes.Code{codes.Aborted, codes.FailedPrecondition, codes.ResourceExhausted} {
		t.Run(code.String(), func(t *testing.T) {
			s := &growthServer{
				runtime: &pb.VsRuntime{FrontSlots: 1 << 29, FrontOccupiedSlots: new(uint32(1 << 29)),
					Cleanup: &pb.CleanupStatus{Availability: pb.Availability_AVAILABILITY_NOT_APPLICABLE}},
				ceiling: 1 << 30,
				failure: code,
			}
			client := s.client(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := l3boperator.AutoGrowOnce(ctx, client, "vs", []byte("inc"), 100)
			require.Equal(t, code, status.Code(err))
			require.EqualValues(t, 1, s.writes.Load())
			require.EqualValues(t, 1, s.reads.Load())
			v, err := l3boperator.AutoGrowOnce(ctx, client, "vs", []byte("inc"), 100)
			require.NoError(t, err)
			require.Equal(t, "grown", string(v.GetToken()))
			require.EqualValues(t, 2, s.reads.Load())
			require.EqualValues(t, 2, s.writes.Load())
		})
	}
}
