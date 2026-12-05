package l3b

import (
	"context"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// ResolvedIdentity is the caller identity the gateway resolved from verified
// transport credentials.
//
// It is not a claim from the request: the username comes from the identity
// provider that interpreted the verified credential, and the raw credential
// context key never leaves the gateway. Health calls carry it because the
// assignment and stream authority bind to that username.
//
// The resolver has to be built only from the enforcing authentication path,
// where an identity provider resolved the account: an audit-mode principal is
// produced without that lookup and carries the certificate identifier, so the
// service cannot tell the two apart by method or anonymity. Submitting an
// audit, disabled-provider or lookup-failure principal as a resolved username
// would bind health authority to an account nobody verified.
type ResolvedIdentity struct {
	Username   string
	AuthMethod string
	Anonymous  bool
}

// BackendV2 is the typed seam between the v2 gRPC surface and the publisher.
//
// The gateway validates a request before the service hands it over
// unchanged: the wire messages are the data-transfer objects of this
// generation, so no parallel type system repeats their fields. Everything the
// backend needs that is not in the request — incarnations, tokens, membership
// revisions, page identities — belongs to the publisher and stays out of this
// interface.
//
// Proposal state: the shape below is the gateway side of the contract with the
// publisher owner. It is not implemented by any backend yet, and no method may
// acquire a second implementation while the publisher is the only writer.
type BackendV2 interface {
	PrepareCreate(ctx context.Context, request *l3bpb.PrepareCreateRequest) (*l3bpb.PrepareCreateResponse, error)

	CreateVirtualService(ctx context.Context, request *l3bpb.CreateVirtualServiceRequest) (*l3bpb.CreateVirtualServiceResponse, error)
	UpdateVirtualService(ctx context.Context, request *l3bpb.UpdateVirtualServiceRequest) (*l3bpb.UpdateVirtualServiceResponse, error)
	DeleteVirtualService(ctx context.Context, request *l3bpb.DeleteVirtualServiceRequest) (*l3bpb.DeleteVirtualServiceResponse, error)
	ListVirtualServices(ctx context.Context, request *l3bpb.ListVirtualServicesRequest) (*l3bpb.ListVirtualServicesResponse, error)

	CreateModuleConfig(ctx context.Context, request *l3bpb.CreateModuleConfigRequest) (*l3bpb.CreateModuleConfigResponse, error)
	UpdateModuleConfig(ctx context.Context, request *l3bpb.UpdateModuleConfigRequest) (*l3bpb.UpdateModuleConfigResponse, error)
	ListModuleConfigs(ctx context.Context, request *l3bpb.ListModuleConfigsRequest) (*l3bpb.ListModuleConfigsResponse, error)
	GetModuleConfig(ctx context.Context, request *l3bpb.GetModuleConfigRequest) (*l3bpb.GetModuleConfigResponse, error)
	GetModuleConfigStatus(ctx context.Context, request *l3bpb.GetModuleConfigStatusRequest) (*l3bpb.GetModuleConfigStatusResponse, error)
	DeleteModuleConfig(ctx context.Context, request *l3bpb.DeleteModuleConfigRequest) (*l3bpb.DeleteModuleConfigResponse, error)

	UpdateRealServerState(ctx context.Context, request *l3bpb.UpdateRealServerStateRequest) (*l3bpb.UpdateRealServerStateResponse, error)
	UpdateRealServerWeight(ctx context.Context, request *l3bpb.UpdateRealServerWeightRequest) (*l3bpb.UpdateRealServerWeightResponse, error)
	ResizeVirtualServiceSessions(ctx context.Context, request *l3bpb.ResizeVirtualServiceSessionsRequest) (*l3bpb.ResizeVirtualServiceSessionsResponse, error)

	GetVirtualService(ctx context.Context, request *l3bpb.GetVirtualServiceRequest) (*l3bpb.GetVirtualServiceResponse, error)
	GetVirtualServiceStatus(ctx context.Context, request *l3bpb.GetVirtualServiceStatusRequest) (*l3bpb.GetVirtualServiceStatusResponse, error)
	ListSessions(ctx context.Context, request *l3bpb.ListSessionsRequest) (*l3bpb.ListSessionsResponse, error)

	CreateService(ctx context.Context, request *l3bpb.CreateServiceRequest) (*l3bpb.CreateServiceResponse, error)
	UpdateService(ctx context.Context, request *l3bpb.UpdateServiceRequest) (*l3bpb.UpdateServiceResponse, error)
	DeleteService(ctx context.Context, request *l3bpb.DeleteServiceRequest) (*l3bpb.DeleteServiceResponse, error)
	ListServices(ctx context.Context, request *l3bpb.ListServicesRequest) (*l3bpb.ListServicesResponse, error)
	GetService(ctx context.Context, request *l3bpb.GetServiceRequest) (*l3bpb.GetServiceResponse, error)
	GetServiceStatus(ctx context.Context, request *l3bpb.GetServiceStatusRequest) (*l3bpb.GetServiceStatusResponse, error)

	OpenHealthStream(ctx context.Context, identity ResolvedIdentity, request *l3bpb.OpenHealthStreamRequest) (*l3bpb.OpenHealthStreamResponse, error)
	SubmitHealthView(ctx context.Context, identity ResolvedIdentity, request *l3bpb.SubmitHealthViewRequest) (*l3bpb.SubmitHealthViewResponse, error)
	SubmitHealthDelta(ctx context.Context, identity ResolvedIdentity, request *l3bpb.SubmitHealthDeltaRequest) (*l3bpb.SubmitHealthDeltaResponse, error)
	HeartbeatHealth(ctx context.Context, identity ResolvedIdentity, request *l3bpb.HeartbeatHealthRequest) (*l3bpb.HeartbeatHealthResponse, error)
	GetHealthOutcome(ctx context.Context, identity ResolvedIdentity, request *l3bpb.GetHealthOutcomeRequest) (*l3bpb.GetHealthOutcomeResponse, error)
}
