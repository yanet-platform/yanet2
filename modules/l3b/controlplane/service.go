package l3b

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v1"
)

// backendError preserves a gRPC status returned by the backend and wraps any
// other error as Internal.
func backendError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Internal, err.Error())
}

// L3BService implements the L3BService gRPC server.
type L3BService struct {
	l3bfb.UnimplementedL3bServiceServer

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
	req *l3bfb.CreateServiceRequest,
) (*xgrpc.FlatBuffer[l3bfb.CreateServiceResponse], error) {
	service := req.Service(nil)
	if err := m.backend.CreateService(service); err != nil {
		return nil, backendError(err)
	}

	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&l3bfb.CreateServiceResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.CreateServiceResponse](builder), nil
}

// UpdateService replaces an existing named virtual service.
func (m *L3BService) UpdateService(
	ctx context.Context,
	req *l3bfb.UpdateServiceRequest,
) (*xgrpc.FlatBuffer[l3bfb.UpdateServiceResponse], error) {
	service := req.Service(nil)
	if err := m.backend.UpdateService(service); err != nil {
		return nil, backendError(err)
	}

	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&l3bfb.UpdateServiceResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.UpdateServiceResponse](builder), nil
}

// DeleteService removes a named virtual service.
func (m *L3BService) DeleteService(
	ctx context.Context,
	req *l3bfb.DeleteServiceRequest,
) (*xgrpc.FlatBuffer[l3bfb.DeleteServiceResponse], error) {
	name := string(req.Name())
	if err := m.backend.DeleteService(name); err != nil {
		return nil, backendError(err)
	}

	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&l3bfb.DeleteServiceResponseT{Deleted: true}).Pack(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.DeleteServiceResponse](builder), nil
}

// ListServices returns the names of all virtual services.
func (m *L3BService) ListServices(
	ctx context.Context,
	req *l3bfb.ListServicesRequest,
) (*xgrpc.FlatBuffer[l3bfb.ListServicesResponse], error) {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&l3bfb.ListServicesResponseT{Services: m.backend.ListServices()}).Pack(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.ListServicesResponse](builder), nil
}

// UpdateModuleConfig installs destination filters and services into a named
// module configuration.
func (m *L3BService) UpdateModuleConfig(
	ctx context.Context,
	req *l3bfb.UpdateModuleConfigRequest,
) (*xgrpc.FlatBuffer[l3bfb.UpdateModuleConfigResponse], error) {
	config := req.Config(nil)
	if err := m.backend.UpdateModuleConfig(config); err != nil {
		return nil, backendError(err)
	}

	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&l3bfb.UpdateModuleConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.UpdateModuleConfigResponse](builder), nil
}

// ListModuleConfigs returns the names of all module configurations.
func (m *L3BService) ListModuleConfigs(
	ctx context.Context,
	req *l3bfb.ListModuleConfigsRequest,
) (*xgrpc.FlatBuffer[l3bfb.ListModuleConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&l3bfb.ListModuleConfigsResponseT{Configs: m.backend.ListModuleConfigs()}).Pack(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.ListModuleConfigsResponse](builder), nil
}

// UpdateRealServerState enables or disables a real server within a named
// virtual service.
func (m *L3BService) UpdateRealServerState(
	ctx context.Context,
	req *l3bfb.UpdateRealServerStateRequest,
) (*xgrpc.FlatBuffer[l3bfb.UpdateRealServerStateResponse], error) {
	if err := m.backend.UpdateRealServerState(string(req.Service()), req.RealServerIndex(), req.Enabled()); err != nil {
		return nil, backendError(err)
	}

	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&l3bfb.UpdateRealServerStateResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.UpdateRealServerStateResponse](builder), nil
}

// UpdateRealServerWeight sets the weight of a real server within a named
// virtual service.
func (m *L3BService) UpdateRealServerWeight(
	ctx context.Context,
	req *l3bfb.UpdateRealServerWeightRequest,
) (*xgrpc.FlatBuffer[l3bfb.UpdateRealServerWeightResponse], error) {
	if err := m.backend.UpdateRealServerWeight(string(req.Service()), req.RealServerIndex(), req.Weight()); err != nil {
		return nil, backendError(err)
	}

	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&l3bfb.UpdateRealServerWeightResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.UpdateRealServerWeightResponse](builder), nil
}

// ListSessions pages through the session records of a named virtual service.
func (m *L3BService) ListSessions(
	ctx context.Context,
	req *l3bfb.ListSessionsRequest,
) (*xgrpc.FlatBuffer[l3bfb.ListSessionsResponse], error) {
	service := string(req.Service())
	sessions, nextCursor, nowNs, err := m.backend.ListSessions(
		service,
		req.Cursor(),
		req.Limit(),
	)
	if err != nil {
		return nil, backendError(err)
	}

	builder := flatbuffers.NewBuilder(0)
	records := make([]flatbuffers.UOffsetT, len(sessions))
	for idx, session := range sessions {
		source := builder.CreateByteVector(session.SourceAddress.AsSlice())
		real := builder.CreateByteVector(session.RealAddress.AsSlice())
		l3bfb.SessionRecordStart(builder)
		l3bfb.SessionRecordAddSourceAddress(builder, source)
		l3bfb.SessionRecordAddSourcePort(builder, uint32(session.SourcePort))
		l3bfb.SessionRecordAddRealAddress(builder, real)
		l3bfb.SessionRecordAddExpiresAt(builder, session.ExpiresAt)
		records[idx] = l3bfb.SessionRecordEnd(builder)
	}
	page := builder.CreateVectorOfTables(records)
	l3bfb.ListSessionsResponseStart(builder)
	l3bfb.ListSessionsResponseAddSessions(builder, page)
	l3bfb.ListSessionsResponseAddNextCursor(builder, nextCursor)
	l3bfb.ListSessionsResponseAddNowNs(builder, nowNs)
	builder.Finish(l3bfb.ListSessionsResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.ListSessionsResponse](builder), nil
}

// GetService inspects a named virtual service: its scheduler masks and the
// live real servers with addresses, weights and states.
func (m *L3BService) GetService(
	ctx context.Context,
	req *l3bfb.GetServiceRequest,
) (*xgrpc.FlatBuffer[l3bfb.GetServiceResponse], error) {
	name := string(req.Name())
	response, err := m.backend.GetService(name)
	if err != nil {
		return nil, backendError(err)
	}
	return response, nil
}
