package l3b

import (
	"bytes"
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// ServiceV2 serves L3B v2 RPCs on the module server.
//
// The service holds no state of its own: request validation runs in the
// server interceptor chain, page identities stay with the publisher, and
// every call is one hand-off to the typed backend.
type ServiceV2 struct {
	l3bpb.UnimplementedL3BServiceServer

	backend BackendV2
}

// NewServiceV2 connects the gRPC service to its backend.
func NewServiceV2(backend BackendV2) *ServiceV2 {
	return &ServiceV2{backend: backend}
}

// Name returns the gateway name of the service.
//
// It is the single approved module name, not a variant: the v2 service
// replaces v1 at the cutover, and registering both under different names would
// create a second module name for the same module.
func (m *ServiceV2) Name() string { return "l3b" }

// BeforeRequestValidation preserves recovery error precedence at the Gateway.
func (m *ServiceV2) BeforeRequestValidation() error {
	if publisher, ok := m.backend.(interface{ RecoveryError() error }); ok {
		return publisher.RecoveryError()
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

// PrepareCreate hands the permit request to the backend.
func (m *ServiceV2) PrepareCreate(
	ctx context.Context,
	request *l3bpb.PrepareCreateRequest,
) (*l3bpb.PrepareCreateResponse, error) {
	return m.backend.PrepareCreate(ctx, request)
}

// CreateVirtualService hands the create request to the backend.
func (m *ServiceV2) CreateVirtualService(
	ctx context.Context,
	request *l3bpb.CreateVirtualServiceRequest,
) (*l3bpb.CreateVirtualServiceResponse, error) {
	return m.backend.CreateVirtualService(ctx, request)
}

// UpdateVirtualService hands the replacement to the backend.
func (m *ServiceV2) UpdateVirtualService(
	ctx context.Context,
	request *l3bpb.UpdateVirtualServiceRequest,
) (*l3bpb.UpdateVirtualServiceResponse, error) {
	return m.backend.UpdateVirtualService(ctx, request)
}

// DeleteVirtualService hands the deletion to the backend.
func (m *ServiceV2) DeleteVirtualService(
	ctx context.Context,
	request *l3bpb.DeleteVirtualServiceRequest,
) (*l3bpb.DeleteVirtualServiceResponse, error) {
	return m.backend.DeleteVirtualService(ctx, request)
}

// ListVirtualServices hands the inventory query to the backend.
func (m *ServiceV2) ListVirtualServices(
	ctx context.Context,
	request *l3bpb.ListVirtualServicesRequest,
) (*l3bpb.ListVirtualServicesResponse, error) {
	response, err := m.backend.ListVirtualServices(ctx, request)
	if err != nil {
		return nil, err
	}
	scope := &l3bpb.ListScope{Module: request.GetModule(), Service: request.GetParent()}
	if err := response.GetPage().ValidatePage(l3bpb.Kind_KIND_VIRTUAL_SERVICE, scope, request.GetCursor(), request.GetLimit(), request.GetInclude()); err != nil {
		return nil, status.Errorf(codes.Unavailable, "invalid inventory page: %v", err)
	}
	return response, nil
}

// CreateModuleConfig hands the create request to the backend.
func (m *ServiceV2) CreateModuleConfig(
	ctx context.Context,
	request *l3bpb.CreateModuleConfigRequest,
) (*l3bpb.CreateModuleConfigResponse, error) {
	return m.backend.CreateModuleConfig(ctx, request)
}

// UpdateModuleConfig hands the replacement to the backend.
func (m *ServiceV2) UpdateModuleConfig(
	ctx context.Context,
	request *l3bpb.UpdateModuleConfigRequest,
) (*l3bpb.UpdateModuleConfigResponse, error) {
	return m.backend.UpdateModuleConfig(ctx, request)
}

// ListModuleConfigs hands the inventory query to the backend.
func (m *ServiceV2) ListModuleConfigs(
	ctx context.Context,
	request *l3bpb.ListModuleConfigsRequest,
) (*l3bpb.ListModuleConfigsResponse, error) {
	response, err := m.backend.ListModuleConfigs(ctx, request)
	if err != nil {
		return nil, err
	}
	scope := &l3bpb.ListScope{Module: request.GetModule()}
	if err := response.GetPage().ValidatePage(l3bpb.Kind_KIND_MODULE_CONFIG, scope, request.GetCursor(), request.GetLimit(), request.GetInclude()); err != nil {
		return nil, status.Errorf(codes.Unavailable, "invalid inventory page: %v", err)
	}
	return response, nil
}

// UpdateRealServerState hands the state change to the backend.
func (m *ServiceV2) UpdateRealServerState(
	ctx context.Context,
	request *l3bpb.UpdateRealServerStateRequest,
) (*l3bpb.UpdateRealServerStateResponse, error) {
	return m.backend.UpdateRealServerState(ctx, request)
}

// UpdateRealServerWeight hands the weight change to the backend.
func (m *ServiceV2) UpdateRealServerWeight(
	ctx context.Context,
	request *l3bpb.UpdateRealServerWeightRequest,
) (*l3bpb.UpdateRealServerWeightResponse, error) {
	return m.backend.UpdateRealServerWeight(ctx, request)
}

// GetVirtualService hands the export query to the backend.
func (m *ServiceV2) GetVirtualService(
	ctx context.Context,
	request *l3bpb.GetVirtualServiceRequest,
) (*l3bpb.GetVirtualServiceResponse, error) {
	return m.backend.GetVirtualService(ctx, request)
}

// ListSessions returns the backend's session traversal only as a usable page.
func (m *ServiceV2) ListSessions(
	ctx context.Context,
	request *l3bpb.ListSessionsRequest,
) (*l3bpb.ListSessionsResponse, error) {
	response, err := m.backend.ListSessions(ctx, request)
	if err != nil {
		return nil, err
	}
	page := response.GetPage()
	if err := page.Validate(); err != nil {
		return nil, status.Errorf(codes.Unavailable, "invalid session page: %v", err)
	}
	if len(page.Batches) != 1 || page.Batches[0].GetVs().GetName() != request.GetName() || !proto.Equal(page.GetScope(), &l3bpb.ListScope{Vs: page.Batches[0].GetVs()}) {
		return nil, status.Error(codes.Unavailable, "session page has the wrong VS")
	}
	if limit := request.GetLimit(); limit != 0 && uint32(len(page.Batches[0].GetRecords())) > limit {
		return nil, status.Error(codes.Unavailable, "session page exceeds requested limit")
	}
	if !page.End.GetComplete() && bytes.Equal(page.End.GetNextCursor(), request.GetCursor()) {
		return nil, status.Error(codes.Unavailable, "session page did not advance")
	}
	return response, nil
}

// GetModuleConfig hands the export query to the backend.
func (m *ServiceV2) GetModuleConfig(
	ctx context.Context,
	request *l3bpb.GetModuleConfigRequest,
) (*l3bpb.GetModuleConfigResponse, error) {
	return m.backend.GetModuleConfig(ctx, request)
}

// ResizeVirtualServiceSessions hands the capacity request to the backend.
func (m *ServiceV2) ResizeVirtualServiceSessions(
	ctx context.Context,
	request *l3bpb.ResizeVirtualServiceSessionsRequest,
) (*l3bpb.ResizeVirtualServiceSessionsResponse, error) {
	return m.backend.ResizeVirtualServiceSessions(ctx, request)
}

// DeleteModuleConfig hands the deletion to the backend.
func (m *ServiceV2) DeleteModuleConfig(
	ctx context.Context,
	request *l3bpb.DeleteModuleConfigRequest,
) (*l3bpb.DeleteModuleConfigResponse, error) {
	return m.backend.DeleteModuleConfig(ctx, request)
}

// GetVirtualServiceStatus hands the status query to the backend.
func (m *ServiceV2) GetVirtualServiceStatus(
	ctx context.Context,
	request *l3bpb.GetVirtualServiceStatusRequest,
) (*l3bpb.GetVirtualServiceStatusResponse, error) {
	return m.backend.GetVirtualServiceStatus(ctx, request)
}

// GetModuleConfigStatus hands the status query to the backend.
func (m *ServiceV2) GetModuleConfigStatus(
	ctx context.Context,
	request *l3bpb.GetModuleConfigStatusRequest,
) (*l3bpb.GetModuleConfigStatusResponse, error) {
	return m.backend.GetModuleConfigStatus(ctx, request)
}

// CreateService hands the create request to the backend.
func (m *ServiceV2) CreateService(
	ctx context.Context,
	request *l3bpb.CreateServiceRequest,
) (*l3bpb.CreateServiceResponse, error) {
	return m.backend.CreateService(ctx, request)
}

// DeleteService hands the deletion to the backend.
func (m *ServiceV2) DeleteService(
	ctx context.Context,
	request *l3bpb.DeleteServiceRequest,
) (*l3bpb.DeleteServiceResponse, error) {
	return m.backend.DeleteService(ctx, request)
}

// ListServices hands the inventory query to the backend.
func (m *ServiceV2) ListServices(
	ctx context.Context,
	request *l3bpb.ListServicesRequest,
) (*l3bpb.ListServicesResponse, error) {
	response, err := m.backend.ListServices(ctx, request)
	if err != nil {
		return nil, err
	}
	scope := &l3bpb.ListScope{Module: request.GetModule()}
	if err := response.GetPage().ValidatePage(l3bpb.Kind_KIND_SERVICE, scope, request.GetCursor(), request.GetLimit(), request.GetInclude()); err != nil {
		return nil, status.Errorf(codes.Unavailable, "invalid inventory page: %v", err)
	}
	return response, nil
}

// GetService hands the export query to the backend.
func (m *ServiceV2) GetService(
	ctx context.Context,
	request *l3bpb.GetServiceRequest,
) (*l3bpb.GetServiceResponse, error) {
	return m.backend.GetService(ctx, request)
}

// GetServiceStatus hands the status query to the backend.
func (m *ServiceV2) GetServiceStatus(
	ctx context.Context,
	request *l3bpb.GetServiceStatusRequest,
) (*l3bpb.GetServiceStatusResponse, error) {
	return m.backend.GetServiceStatus(ctx, request)
}

// OpenHealthStream hands the assignment activation to the backend.
func (m *ServiceV2) OpenHealthStream(
	ctx context.Context,
	request *l3bpb.OpenHealthStreamRequest,
) (*l3bpb.OpenHealthStreamResponse, error) {
	return m.backend.OpenHealthStream(ctx, request)
}

// SubmitHealthView hands the complete view to the backend.
func (m *ServiceV2) SubmitHealthView(
	ctx context.Context,
	request *l3bpb.SubmitHealthViewRequest,
) (*l3bpb.SubmitHealthViewResponse, error) {
	return m.backend.SubmitHealthView(ctx, request)
}

// SubmitHealthDelta hands the delta to the backend.
func (m *ServiceV2) SubmitHealthDelta(
	ctx context.Context,
	request *l3bpb.SubmitHealthDeltaRequest,
) (*l3bpb.SubmitHealthDeltaResponse, error) {
	return m.backend.SubmitHealthDelta(ctx, request)
}

// HeartbeatHealth hands the heartbeat to the backend.
func (m *ServiceV2) HeartbeatHealth(
	ctx context.Context,
	request *l3bpb.HeartbeatHealthRequest,
) (*l3bpb.HeartbeatHealthResponse, error) {
	return m.backend.HeartbeatHealth(ctx, request)
}

// GetHealthOutcome hands the outcome query to the backend.
func (m *ServiceV2) GetHealthOutcome(
	ctx context.Context,
	request *l3bpb.GetHealthOutcomeRequest,
) (*l3bpb.GetHealthOutcomeResponse, error) {
	return m.backend.GetHealthOutcome(ctx, request)
}

func (m *ServiceV2) StageReal(ctx context.Context, request *l3bpb.StageRealRequest) (*l3bpb.StageRealResponse, error) {
	return m.backend.StageReal(ctx, request)
}

func (m *ServiceV2) FlushReals(ctx context.Context, request *l3bpb.FlushRealsRequest) (*l3bpb.FlushRealsResponse, error) {
	return m.backend.FlushReals(ctx, request)
}

// ListReals rejects mismatched endpoint evidence before returning a page.
func (m *ServiceV2) ListReals(ctx context.Context, request *l3bpb.ListRealsRequest) (*l3bpb.ListRealsResponse, error) {
	response, err := m.backend.ListReals(ctx, request)
	if err != nil {
		return nil, err
	}
	if err := response.ValidatePage(request); err != nil {
		return nil, status.Errorf(codes.Unavailable, "invalid real page: %v", err)
	}
	return response, nil
}
