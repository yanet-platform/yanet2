package l3b

import (
	"context"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

type Backend interface {
	ListRealServerStates(context.Context, *pb.ListRealServerStatesRequestT) (*pb.ListRealServerStatesResponseT, error)
	BatchUpdateRealServerState(context.Context, *pb.BatchUpdateRealServerStateRequestT) (*pb.BatchUpdateRealServerStateResponseT, error)
	PrepareCreate(context.Context, *pb.PrepareCreateRequestT) (*pb.PrepareCreateResponseT, error)
	CreateVirtualService(context.Context, *pb.CreateVirtualServiceRequestT) (*pb.CreateVirtualServiceResponseT, error)
	UpdateVirtualService(context.Context, *pb.UpdateVirtualServiceRequestT) (*pb.UpdateVirtualServiceResponseT, error)
	RetireVirtualService(context.Context, *pb.RetireVirtualServiceRequestT) (*pb.RetireVirtualServiceResponseT, error)
	DeleteVirtualService(context.Context, *pb.DeleteVirtualServiceRequestT) (*pb.DeleteVirtualServiceResponseT, error)
	ListVirtualServices(context.Context, *pb.ListVirtualServicesRequestT) (*pb.ListVirtualServicesResponseT, error)
	CreateModuleConfig(context.Context, *pb.CreateModuleConfigRequestT) (*pb.CreateModuleConfigResponseT, error)
	UpdateModuleConfig(context.Context, *pb.UpdateModuleConfigRequestT) (*pb.UpdateModuleConfigResponseT, error)
	ListModuleConfigs(context.Context, *pb.ListModuleConfigsRequestT) (*pb.ListModuleConfigsResponseT, error)
	UpdateRealServerState(context.Context, *pb.UpdateRealServerStateRequestT) (*pb.UpdateRealServerStateResponseT, error)
	GetVirtualService(context.Context, *pb.GetVirtualServiceRequestT) (*pb.GetVirtualServiceResponseT, error)
	ListSessions(context.Context, *pb.ListSessionsRequestT) (*pb.ListSessionsResponseT, error)
	GetModuleConfig(context.Context, *pb.GetModuleConfigRequestT) (*pb.GetModuleConfigResponseT, error)
	ResizeVirtualServiceSessions(context.Context, *pb.ResizeVirtualServiceSessionsRequestT) (*pb.ResizeVirtualServiceSessionsResponseT, error)
	DeleteModuleConfig(context.Context, *pb.DeleteModuleConfigRequestT) (*pb.DeleteModuleConfigResponseT, error)
	GetVirtualServiceStatus(context.Context, *pb.GetVirtualServiceStatusRequestT) (*pb.GetVirtualServiceStatusResponseT, error)
	GetModuleConfigStatus(context.Context, *pb.GetModuleConfigStatusRequestT) (*pb.GetModuleConfigStatusResponseT, error)
	CreateService(context.Context, *pb.CreateServiceRequestT) (*pb.CreateServiceResponseT, error)
	UpdateService(context.Context, *pb.UpdateServiceRequestT) (*pb.UpdateServiceResponseT, error)
	ApplyServicePolicy(context.Context, *pb.ApplyServicePolicyRequestT) (*pb.ApplyServicePolicyResponseT, error)
	DeleteService(context.Context, *pb.DeleteServiceRequestT) (*pb.DeleteServiceResponseT, error)
	ListServices(context.Context, *pb.ListServicesRequestT) (*pb.ListServicesResponseT, error)
	GetService(context.Context, *pb.GetServiceRequestT) (*pb.GetServiceResponseT, error)
	BatchGetServicePolicies(context.Context, *pb.BatchGetServicePoliciesRequestT) (*pb.BatchGetServicePoliciesResponseT, error)
	GetServiceStatus(context.Context, *pb.GetServiceStatusRequestT) (*pb.GetServiceStatusResponseT, error)
}

type wireService struct{ service *ServiceV2 }

func (m *wireService) ValidatesUnaryRequests() bool { return m.service.ValidatesUnaryRequests() }

func (m *wireService) ListRealServerStates(ctx context.Context, req *pb.ListRealServerStatesRequest) (*xgrpc.FlatBuffer[pb.ListRealServerStatesResponse], error) {
	return respond[pb.ListRealServerStatesResponse](m.service.ListRealServerStates(ctx, req.UnPack()))
}

func (m *wireService) BatchUpdateRealServerState(ctx context.Context, req *pb.BatchUpdateRealServerStateRequest) (*xgrpc.FlatBuffer[pb.BatchUpdateRealServerStateResponse], error) {
	return respond[pb.BatchUpdateRealServerStateResponse](m.service.BatchUpdateRealServerState(ctx, req.UnPack()))
}

func (m *wireService) PrepareCreate(ctx context.Context, req *pb.PrepareCreateRequest) (*xgrpc.FlatBuffer[pb.PrepareCreateResponse], error) {
	return respond[pb.PrepareCreateResponse](m.service.PrepareCreate(ctx, req.UnPack()))
}

func (m *wireService) CreateVirtualService(ctx context.Context, req *pb.CreateVirtualServiceRequest) (*xgrpc.FlatBuffer[pb.CreateVirtualServiceResponse], error) {
	return respond[pb.CreateVirtualServiceResponse](m.service.CreateVirtualService(ctx, req.UnPack()))
}

func (m *wireService) UpdateVirtualService(ctx context.Context, req *pb.UpdateVirtualServiceRequest) (*xgrpc.FlatBuffer[pb.UpdateVirtualServiceResponse], error) {
	return respond[pb.UpdateVirtualServiceResponse](m.service.UpdateVirtualService(ctx, req.UnPack()))
}

func (m *wireService) RetireVirtualService(ctx context.Context, req *pb.RetireVirtualServiceRequest) (*xgrpc.FlatBuffer[pb.RetireVirtualServiceResponse], error) {
	return respond[pb.RetireVirtualServiceResponse](m.service.RetireVirtualService(ctx, req.UnPack()))
}

func (m *wireService) DeleteVirtualService(ctx context.Context, req *pb.DeleteVirtualServiceRequest) (*xgrpc.FlatBuffer[pb.DeleteVirtualServiceResponse], error) {
	return respond[pb.DeleteVirtualServiceResponse](m.service.DeleteVirtualService(ctx, req.UnPack()))
}

func (m *wireService) ListVirtualServices(ctx context.Context, req *pb.ListVirtualServicesRequest) (*xgrpc.FlatBuffer[pb.ListVirtualServicesResponse], error) {
	return respond[pb.ListVirtualServicesResponse](m.service.ListVirtualServices(ctx, req.UnPack()))
}

func (m *wireService) CreateModuleConfig(ctx context.Context, req *pb.CreateModuleConfigRequest) (*xgrpc.FlatBuffer[pb.CreateModuleConfigResponse], error) {
	return respond[pb.CreateModuleConfigResponse](m.service.CreateModuleConfig(ctx, req.UnPack()))
}

func (m *wireService) UpdateModuleConfig(ctx context.Context, req *pb.UpdateModuleConfigRequest) (*xgrpc.FlatBuffer[pb.UpdateModuleConfigResponse], error) {
	return respond[pb.UpdateModuleConfigResponse](m.service.UpdateModuleConfig(ctx, req.UnPack()))
}

func (m *wireService) ListModuleConfigs(ctx context.Context, req *pb.ListModuleConfigsRequest) (*xgrpc.FlatBuffer[pb.ListModuleConfigsResponse], error) {
	return respond[pb.ListModuleConfigsResponse](m.service.ListModuleConfigs(ctx, req.UnPack()))
}

func (m *wireService) UpdateRealServerState(ctx context.Context, req *pb.UpdateRealServerStateRequest) (*xgrpc.FlatBuffer[pb.UpdateRealServerStateResponse], error) {
	return respond[pb.UpdateRealServerStateResponse](m.service.UpdateRealServerState(ctx, req.UnPack()))
}

func (m *wireService) GetVirtualService(ctx context.Context, req *pb.GetVirtualServiceRequest) (*xgrpc.FlatBuffer[pb.GetVirtualServiceResponse], error) {
	return respond[pb.GetVirtualServiceResponse](m.service.GetVirtualService(ctx, req.UnPack()))
}

func (m *wireService) ListSessions(ctx context.Context, req *pb.ListSessionsRequest) (*xgrpc.FlatBuffer[pb.ListSessionsResponse], error) {
	return respond[pb.ListSessionsResponse](m.service.ListSessions(ctx, req.UnPack()))
}

func (m *wireService) GetModuleConfig(ctx context.Context, req *pb.GetModuleConfigRequest) (*xgrpc.FlatBuffer[pb.GetModuleConfigResponse], error) {
	return respond[pb.GetModuleConfigResponse](m.service.GetModuleConfig(ctx, req.UnPack()))
}

func (m *wireService) ResizeVirtualServiceSessions(ctx context.Context, req *pb.ResizeVirtualServiceSessionsRequest) (*xgrpc.FlatBuffer[pb.ResizeVirtualServiceSessionsResponse], error) {
	return respond[pb.ResizeVirtualServiceSessionsResponse](m.service.ResizeVirtualServiceSessions(ctx, req.UnPack()))
}

func (m *wireService) DeleteModuleConfig(ctx context.Context, req *pb.DeleteModuleConfigRequest) (*xgrpc.FlatBuffer[pb.DeleteModuleConfigResponse], error) {
	return respond[pb.DeleteModuleConfigResponse](m.service.DeleteModuleConfig(ctx, req.UnPack()))
}

func (m *wireService) GetVirtualServiceStatus(ctx context.Context, req *pb.GetVirtualServiceStatusRequest) (*xgrpc.FlatBuffer[pb.GetVirtualServiceStatusResponse], error) {
	return respond[pb.GetVirtualServiceStatusResponse](m.service.GetVirtualServiceStatus(ctx, req.UnPack()))
}

func (m *wireService) GetModuleConfigStatus(ctx context.Context, req *pb.GetModuleConfigStatusRequest) (*xgrpc.FlatBuffer[pb.GetModuleConfigStatusResponse], error) {
	return respond[pb.GetModuleConfigStatusResponse](m.service.GetModuleConfigStatus(ctx, req.UnPack()))
}

func (m *wireService) CreateService(ctx context.Context, req *pb.CreateServiceRequest) (*xgrpc.FlatBuffer[pb.CreateServiceResponse], error) {
	return respond[pb.CreateServiceResponse](m.service.CreateService(ctx, req.UnPack()))
}

func (m *wireService) UpdateService(ctx context.Context, req *pb.UpdateServiceRequest) (*xgrpc.FlatBuffer[pb.UpdateServiceResponse], error) {
	return respond[pb.UpdateServiceResponse](m.service.UpdateService(ctx, req.UnPack()))
}

func (m *wireService) ApplyServicePolicy(ctx context.Context, req *pb.ApplyServicePolicyRequest) (*xgrpc.FlatBuffer[pb.ApplyServicePolicyResponse], error) {
	return respond[pb.ApplyServicePolicyResponse](m.service.ApplyServicePolicy(ctx, req.UnPack()))
}

func (m *wireService) DeleteService(ctx context.Context, req *pb.DeleteServiceRequest) (*xgrpc.FlatBuffer[pb.DeleteServiceResponse], error) {
	return respond[pb.DeleteServiceResponse](m.service.DeleteService(ctx, req.UnPack()))
}

func (m *wireService) ListServices(ctx context.Context, req *pb.ListServicesRequest) (*xgrpc.FlatBuffer[pb.ListServicesResponse], error) {
	return respond[pb.ListServicesResponse](m.service.ListServices(ctx, req.UnPack()))
}

func (m *wireService) GetService(ctx context.Context, req *pb.GetServiceRequest) (*xgrpc.FlatBuffer[pb.GetServiceResponse], error) {
	return respond[pb.GetServiceResponse](m.service.GetService(ctx, req.UnPack()))
}

func (m *wireService) BatchGetServicePolicies(ctx context.Context, req *pb.BatchGetServicePoliciesRequest) (*xgrpc.FlatBuffer[pb.BatchGetServicePoliciesResponse], error) {
	return respond[pb.BatchGetServicePoliciesResponse](m.service.BatchGetServicePolicies(ctx, req.UnPack()))
}

func (m *wireService) GetServiceStatus(ctx context.Context, req *pb.GetServiceStatusRequest) (*xgrpc.FlatBuffer[pb.GetServiceStatusResponse], error) {
	return respond[pb.GetServiceStatusResponse](m.service.GetServiceStatus(ctx, req.UnPack()))
}

func respond[T any](response pb.Packable, err error) (*xgrpc.FlatBuffer[T], error) {
	if err != nil {
		return nil, err
	}
	return xgrpc.WrapFlatBuffer[T](pb.Pack(response)), nil
}
