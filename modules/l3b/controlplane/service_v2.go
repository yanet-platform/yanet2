package l3b

import (
	"bytes"
	"context"
	"io"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// ServiceV2 exposes the l3b v2 RPCs as a gateway service.
//
// The service holds no state of its own: request validation runs in the
// gateway interceptor chain, page identities stay with the publisher, and
// every call is one hand-off to the typed backend.
type ServiceV2 struct {
	l3bpb.UnimplementedL3BServiceServer

	backend  BackendV2
	identity IdentityResolver
}

// AuthMethodX509 is the authentication method of a verified client
// certificate, mirroring the value the gateway authenticator reports.
const AuthMethodX509 = "x509"

// IdentityResolver resolves the verified caller identity of one call.
//
// The gateway supplies it, because only the gateway may read the credential
// context; a health request never carries its own identity. With no resolver
// installed the health calls are refused instead of trusting the request.
type IdentityResolver func(ctx context.Context) ResolvedIdentity

// NewServiceV2 returns the v2 service over the typed backend.
func NewServiceV2(backend BackendV2, identity IdentityResolver) *ServiceV2 {
	return &ServiceV2{backend: backend, identity: identity}
}

// Close closes the backend if it implements io.Closer.
func (m *ServiceV2) Close() error {
	if closer, ok := m.backend.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// Name returns the gateway name of the service.
//
// It is the single approved module name, not a variant: the v2 service
// replaces v1 at the cutover, and registering both under different names would
// create a second module name for the same module.
func (m *ServiceV2) Name() string { return "l3b" }

// Endpoint returns the empty endpoint of an in-process builtin.
func (m *ServiceV2) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names this builtin serves.
func (m *ServiceV2) ServicesNames() []string {
	return []string{l3bpb.L3BService_ServiceDesc.ServiceName}
}

// healthIdentity resolves the caller of a health call.
//
// The assignment and stream authority binds to a verified certificate
// principal, so an anonymous or non-x509 caller is refused here rather than
// inside the backend.
func (m *ServiceV2) healthIdentity(ctx context.Context) (ResolvedIdentity, error) {
	if m.identity == nil {
		return ResolvedIdentity{}, status.Error(
			codes.Unavailable,
			"caller identity is not resolvable",
		)
	}
	identity := m.identity(ctx)
	if identity.Anonymous || identity.AuthMethod != AuthMethodX509 {
		return ResolvedIdentity{}, status.Error(
			codes.Unauthenticated,
			"health requires a verified x509 principal",
		)
	}
	if identity.Username == "" {
		return ResolvedIdentity{}, status.Error(
			codes.Unauthenticated,
			"health requires a resolved account name",
		)
	}
	return identity, nil
}

// RegisterService registers the v2 RPCs on the gateway server.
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
	return m.backend.ListVirtualServices(ctx, request)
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
	return m.backend.ListModuleConfigs(ctx, request)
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

// UpdateService hands the replacement to the backend.
func (m *ServiceV2) UpdateService(
	ctx context.Context,
	request *l3bpb.UpdateServiceRequest,
) (*l3bpb.UpdateServiceResponse, error) {
	return m.backend.UpdateService(ctx, request)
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
	return m.backend.ListServices(ctx, request)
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
	identity, err := m.healthIdentity(ctx)
	if err != nil {
		return nil, err
	}
	return m.backend.OpenHealthStream(ctx, identity, request)
}

// SubmitHealthView hands the complete view to the backend.
func (m *ServiceV2) SubmitHealthView(
	ctx context.Context,
	request *l3bpb.SubmitHealthViewRequest,
) (*l3bpb.SubmitHealthViewResponse, error) {
	identity, err := m.healthIdentity(ctx)
	if err != nil {
		return nil, err
	}
	return m.backend.SubmitHealthView(ctx, identity, request)
}

// SubmitHealthDelta hands the delta to the backend.
func (m *ServiceV2) SubmitHealthDelta(
	ctx context.Context,
	request *l3bpb.SubmitHealthDeltaRequest,
) (*l3bpb.SubmitHealthDeltaResponse, error) {
	identity, err := m.healthIdentity(ctx)
	if err != nil {
		return nil, err
	}
	return m.backend.SubmitHealthDelta(ctx, identity, request)
}

// HeartbeatHealth hands the heartbeat to the backend.
func (m *ServiceV2) HeartbeatHealth(
	ctx context.Context,
	request *l3bpb.HeartbeatHealthRequest,
) (*l3bpb.HeartbeatHealthResponse, error) {
	identity, err := m.healthIdentity(ctx)
	if err != nil {
		return nil, err
	}
	return m.backend.HeartbeatHealth(ctx, identity, request)
}

// GetHealthOutcome hands the outcome query to the backend.
func (m *ServiceV2) GetHealthOutcome(
	ctx context.Context,
	request *l3bpb.GetHealthOutcomeRequest,
) (*l3bpb.GetHealthOutcomeResponse, error) {
	identity, err := m.healthIdentity(ctx)
	if err != nil {
		return nil, err
	}
	return m.backend.GetHealthOutcome(ctx, identity, request)
}
