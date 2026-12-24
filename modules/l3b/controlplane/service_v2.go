package l3b

import (
	"bytes"
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// ServiceV2 checks session pages before returning them through gRPC.
type ServiceV2 struct {
	l3bpb.L3BServiceServer
}

// NewServiceV2 wraps the generated RPC surface with response validation.
func NewServiceV2(server l3bpb.L3BServiceServer) *ServiceV2 {
	return &ServiceV2{L3BServiceServer: server}
}

// Name returns the gateway name of the service.
//
// It is the single approved module name, not a variant: the v2 service
// replaces v1 at the cutover, and registering both under different names would
// create a second module name for the same module.
func (m *ServiceV2) Name() string { return "l3b" }

// ValidatesUnaryRequests reports whether every handler checks its own input.
func (m *ServiceV2) ValidatesUnaryRequests() bool {
	_, ok := m.L3BServiceServer.(*ModulePublisher)
	return ok
}

// BeforeRequestValidation preserves availability error precedence at the Gateway.
func (m *ServiceV2) BeforeRequestValidation() error {
	if publisher, ok := m.L3BServiceServer.(interface{ AvailabilityError() error }); ok && !m.ValidatesUnaryRequests() {
		return publisher.AvailabilityError()
	}
	return nil
}

// ServicesNames returns the gRPC service names served by this adapter.
func (m *ServiceV2) ServicesNames() []string {
	return []string{l3bpb.L3BService_ServiceDesc.ServiceName}
}

// RegisterService registers the v2 RPCs on a server with request validation.
func (m *ServiceV2) RegisterService(server *grpc.Server) {
	l3bpb.RegisterL3BServiceServer(server, m)
}

// ListSessions returns the backend's session traversal only as a usable page.
func (m *ServiceV2) ListSessions(
	ctx context.Context,
	request *l3bpb.ListSessionsRequest,
) (*l3bpb.ListSessionsResponse, error) {
	response, err := m.L3BServiceServer.ListSessions(ctx, request)
	if err != nil {
		return nil, err
	}
	page := response.GetPage()
	if err := page.Validate(); err != nil {
		return nil, status.Errorf(codes.Unavailable, "invalid session page: %v", err)
	}
	if page.GetVs().GetName() != request.GetName() {
		return nil, status.Error(codes.Unavailable, "session page has the wrong VS")
	}
	if limit := request.GetLimit(); limit != 0 && uint32(len(page.GetRecords())) > limit {
		return nil, status.Error(codes.Unavailable, "session page exceeds requested limit")
	}
	if !page.GetComplete() && bytes.Equal(page.GetNextCursor(), request.GetCursor()) {
		return nil, status.Error(codes.Unavailable, "session page did not advance")
	}
	return response, nil
}
