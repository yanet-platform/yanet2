package l3b

import (
	"bytes"
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// ServiceV2 checks session pages before returning them through gRPC.
type ServiceV2 struct {
	Backend
}

// NewServiceV2 wraps the generated RPC surface with response validation.
func NewServiceV2(server Backend) *ServiceV2 {
	return &ServiceV2{Backend: server}
}

// Name returns the gateway name of the service.
//
// It is the single approved module name, not a variant: the v2 service
// replaces v1 at the cutover, and registering both under different names would
// create a second module name for the same module.
func (m *ServiceV2) Name() string { return "l3b" }

// ValidatesUnaryRequests reports whether every handler checks its own input.
func (m *ServiceV2) ValidatesUnaryRequests() bool {
	_, ok := m.Backend.(*ModulePublisher)
	return ok
}

// ServicesNames returns the gRPC service names served by this adapter.
func (m *ServiceV2) ServicesNames() []string {
	return []string{pb.L3bService_ServiceDesc.ServiceName}
}

// RegisterService registers the v2 RPCs on a server with request validation.
func (m *ServiceV2) RegisterService(server *grpc.Server) {
	pb.RegisterL3bServiceServer(server, &wireService{m})
}

// ListSessions returns the backend's session traversal only as a usable page.
func (m *ServiceV2) ListSessions(
	ctx context.Context,
	request *pb.ListSessionsRequestT,
) (*pb.ListSessionsResponseT, error) {
	response, err := m.Backend.ListSessions(ctx, request)
	if err != nil {
		return nil, err
	}
	page := response.Page
	if err := page.Validate(); err != nil {
		return nil, status.Errorf(codes.Unavailable, "invalid session page: %v", err)
	}
	if page.Vs.Name != request.Name {
		return nil, status.Error(codes.Unavailable, "session page has the wrong VS")
	}
	if limit := request.Limit; limit != 0 && uint32(len(page.Records)) > limit {
		return nil, status.Error(codes.Unavailable, "session page exceeds requested limit")
	}
	if !page.Complete && bytes.Equal(page.NextCursor, request.Cursor) {
		return nil, status.Error(codes.Unavailable, "session page did not advance")
	}
	return response, nil
}
