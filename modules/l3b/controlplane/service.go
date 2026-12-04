package l3b

import (
	"context"
	"errors"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// backendError preserves a gRPC status returned by the backend and wraps any
// native refusals as their public error kinds.
func backendError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	err = crud.NativeError(
		err, classify.ErrInvalidRule, l3bshm.ErrInvalidConfig,
		l3bobjectshm.ErrInvalidTable, l3bobjectshm.ErrInvalidService,
	)
	code := codes.Internal
	switch {
	case errors.Is(err, cerrors.FailedPrecondition):
		code = codes.FailedPrecondition
	case errors.Is(err, cerrors.ResourceExhausted):
		code = codes.ResourceExhausted
	case errors.Is(err, cerrors.InvalidArgument):
		code = codes.InvalidArgument
	}
	return status.Error(code, err.Error())
}

// L3BService implements the L3BService gRPC server.
type L3BService struct {
	l3bpb.UnimplementedL3BServiceServer

	backend Backend
}

// NewL3BService constructs an L3BService backed by the given Backend.
func NewL3BService(backend Backend) *L3BService {
	return &L3BService{
		backend: backend,
	}
}

// CreateService creates a named virtual service.
func (m *L3BService) CreateService(
	ctx context.Context,
	req *l3bpb.CreateServiceRequest,
) (*l3bpb.CreateServiceResponse, error) {
	service := req.GetService()
	if err := m.backend.CreateService(service); err != nil {
		return nil, backendError(err)
	}

	return &l3bpb.CreateServiceResponse{}, nil
}

// UpdateService replaces an existing named virtual service.
func (m *L3BService) UpdateService(
	ctx context.Context,
	req *l3bpb.UpdateServiceRequest,
) (*l3bpb.UpdateServiceResponse, error) {
	service := req.GetService()
	if err := m.backend.UpdateService(service); err != nil {
		return nil, backendError(err)
	}

	return &l3bpb.UpdateServiceResponse{}, nil
}

// DeleteService removes a named virtual service.
func (m *L3BService) DeleteService(
	ctx context.Context,
	req *l3bpb.DeleteServiceRequest,
) (*l3bpb.DeleteServiceResponse, error) {
	name := req.GetName()
	if err := m.backend.DeleteService(name); err != nil {
		return nil, backendError(err)
	}

	return &l3bpb.DeleteServiceResponse{Deleted: true}, nil
}

// ListServices returns the names of all virtual services.
func (m *L3BService) ListServices(
	ctx context.Context,
	req *l3bpb.ListServicesRequest,
) (*l3bpb.ListServicesResponse, error) {
	return &l3bpb.ListServicesResponse{Services: m.backend.ListServices()}, nil
}

// UpdateModuleConfig installs destination filters and services into a named
// module configuration.
func (m *L3BService) UpdateModuleConfig(
	ctx context.Context,
	req *l3bpb.UpdateModuleConfigRequest,
) (*l3bpb.UpdateModuleConfigResponse, error) {
	config := req.GetConfig()
	if err := m.backend.UpdateModuleConfig(config); err != nil {
		return nil, backendError(err)
	}

	return &l3bpb.UpdateModuleConfigResponse{}, nil
}

// ListModuleConfigs returns the names of all module configurations.
func (m *L3BService) ListModuleConfigs(
	ctx context.Context,
	req *l3bpb.ListModuleConfigsRequest,
) (*l3bpb.ListModuleConfigsResponse, error) {
	return &l3bpb.ListModuleConfigsResponse{Configs: m.backend.ListModuleConfigs()}, nil
}

// UpdateRealServerState enables or disables a real server within a named
// virtual service.
func (m *L3BService) UpdateRealServerState(
	ctx context.Context,
	req *l3bpb.UpdateRealServerStateRequest,
) (*l3bpb.UpdateRealServerStateResponse, error) {
	if err := m.backend.UpdateRealServerState(req.GetService(), req.GetRealServerIndex(), req.GetEnabled()); err != nil {
		return nil, backendError(err)
	}

	return &l3bpb.UpdateRealServerStateResponse{}, nil
}

// UpdateRealServerWeight sets the weight of a real server within a named
// virtual service.
func (m *L3BService) UpdateRealServerWeight(
	ctx context.Context,
	req *l3bpb.UpdateRealServerWeightRequest,
) (*l3bpb.UpdateRealServerWeightResponse, error) {
	if err := m.backend.UpdateRealServerWeight(req.GetService(), req.GetRealServerIndex(), req.GetWeight()); err != nil {
		return nil, backendError(err)
	}

	return &l3bpb.UpdateRealServerWeightResponse{}, nil
}

// ListSessions pages through the session records of a named virtual service.
func (m *L3BService) ListSessions(
	ctx context.Context,
	req *l3bpb.ListSessionsRequest,
) (*l3bpb.ListSessionsResponse, error) {
	service := req.GetService()
	sessions, nextCursor, nowNs, err := m.backend.ListSessions(
		service,
		req.GetCursor(),
		req.GetLimit(),
	)
	if err != nil {
		return nil, backendError(err)
	}

	records := make([]*l3bpb.SessionRecord, 0, len(sessions))
	for _, session := range sessions {
		var sourceBytes []byte
		var realBytes []byte
		if session.SourceAddress.Is4() {
			octets := session.SourceAddress.As4()
			sourceBytes = octets[:]
		} else {
			octets := session.SourceAddress.As16()
			sourceBytes = octets[:]
		}
		if session.RealAddress.Is4() {
			octets := session.RealAddress.As4()
			realBytes = octets[:]
		} else {
			octets := session.RealAddress.As16()
			realBytes = octets[:]
		}

		records = append(records, &l3bpb.SessionRecord{
			SourceAddress: sourceBytes,
			SourcePort:    uint32(session.SourcePort),
			RealAddress:   realBytes,
			ExpiresAt:     session.ExpiresAt,
		})
	}

	return &l3bpb.ListSessionsResponse{
		Sessions:   records,
		NextCursor: nextCursor,
		NowNs:      nowNs,
	}, nil
}

// GetService inspects a named virtual service: its scheduler masks and the
// live real servers with addresses, weights and states.
func (m *L3BService) GetService(
	ctx context.Context,
	req *l3bpb.GetServiceRequest,
) (*l3bpb.GetServiceResponse, error) {
	name := req.GetName()
	response, err := m.backend.GetService(name)
	if err != nil {
		return nil, backendError(err)
	}
	return response, nil
}
