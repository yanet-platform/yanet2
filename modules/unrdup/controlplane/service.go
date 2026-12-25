package unrdup

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

// ModuleConfig is the published payload: the source addresses the
// duplicated traffic is sent from and the services it is duplicated
// for.
type ModuleConfig struct {
	SourceV4 xnetip.Network
	SourceV6 xnetip.Network
	Services []unrdupshm.Service
}

func (m *ModuleConfig) Sources() []xnetip.Network {
	sources := make([]xnetip.Network, 0, 2)
	if sourceIsSet(m.SourceV4) {
		sources = append(sources, m.SourceV4)
	}
	if sourceIsSet(m.SourceV6) {
		sources = append(sources, m.SourceV6)
	}

	return sources
}

type projectionStore interface {
	List(ctx context.Context) ([]string, error)
	Show(ctx context.Context, name string) (*unrduppb.ShowConfigResponse, error)
	Apply(ctx context.Context, name string, config *ModuleConfig, expected []byte, retire [][]byte) ([]byte, error)
}

type UnrdupService struct {
	unrduppb.UnimplementedUnrdupServiceServer

	store projectionStore
}

func NewUnrdupService(store projectionStore) *UnrdupService {
	return &UnrdupService{store: store}
}

// ValidatesUnaryRequests tells the interceptor that handlers validate their own inputs.
func (*UnrdupService) ValidatesUnaryRequests() bool { return true }

func (m *UnrdupService) ListConfigs(
	ctx context.Context,
	request *unrduppb.ListConfigsRequest,
) (*unrduppb.ListConfigsResponse, error) {
	names, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	return &unrduppb.ListConfigsResponse{Configs: names}, nil
}

func (m *UnrdupService) ShowConfig(
	ctx context.Context,
	request *unrduppb.ShowConfigRequest,
) (*unrduppb.ShowConfigResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return m.store.Show(ctx, request.Name)
}

func (m *UnrdupService) UpdateConfig(
	ctx context.Context,
	request *unrduppb.UpdateConfigRequest,
) (*unrduppb.UpdateConfigResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	updated, err := configFromProto(request.GetConfig())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	revision, err := m.store.Apply(ctx, request.Name, updated, request.ExpectedRevision, request.Retire)
	if err != nil {
		return nil, err
	}
	return &unrduppb.UpdateConfigResponse{Revision: revision}, nil
}

// DeleteConfig removes the named config if it is not referenced by any
// pipeline.
func (m *UnrdupService) DeleteConfig(
	ctx context.Context,
	request *unrduppb.DeleteConfigRequest,
) (*unrduppb.DeleteConfigResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if _, err := m.store.Apply(ctx, request.Name, nil, request.ExpectedRevision, request.Retire); err != nil {
		return nil, err
	}

	return &unrduppb.DeleteConfigResponse{}, nil
}
