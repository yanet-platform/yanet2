package unrdup

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

type projectionStore interface {
	List(ctx context.Context) ([]string, error)
	Show(ctx context.Context, name string, configOnly bool) (*unrdupfb.ShowConfigResponseT, error)
	Apply(ctx context.Context, name string, config *unrdupconfig.Config, expected []byte) ([]byte, error)
}

type UnrdupService struct {
	unrdupfb.UnimplementedUnrdupServiceServer

	store projectionStore
}

func NewUnrdupService(store projectionStore) *UnrdupService {
	return &UnrdupService{store: store}
}

// ValidatesUnaryRequests tells the interceptor that handlers validate their own inputs.
func (*UnrdupService) ValidatesUnaryRequests() bool { return true }

func (m *UnrdupService) ListConfigs(
	ctx context.Context,
	request *unrdupfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[unrdupfb.ListConfigsResponse], error) {
	names, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	return pack[unrdupfb.ListConfigsResponse](&unrdupfb.ListConfigsResponseT{Configs: names}), nil
}

func (m *UnrdupService) ShowConfig(
	ctx context.Context,
	request *unrdupfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[unrdupfb.ShowConfigResponse], error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	response, err := m.store.Show(ctx, string(request.Name()), request.ConfigOnly())
	if err != nil {
		return nil, err
	}
	return pack[unrdupfb.ShowConfigResponse](response), nil
}

func (m *UnrdupService) UpdateConfig(
	ctx context.Context,
	request *unrdupfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[unrdupfb.UpdateConfigResponse], error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	updated, err := unrdupfb.ReadConfig(request.Config(nil))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if err := unrdupshm.ValidateProjection(updated.Services); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	revision, err := m.store.Apply(ctx, string(request.Name()), updated, request.ExpectedRevisionBytes())
	if err != nil {
		return nil, err
	}
	return pack[unrdupfb.UpdateConfigResponse](&unrdupfb.UpdateConfigResponseT{Revision: revision}), nil
}

// DeleteConfig removes the named config if it is not referenced by any
// pipeline.
func (m *UnrdupService) DeleteConfig(
	ctx context.Context,
	request *unrdupfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[unrdupfb.DeleteConfigResponse], error) {
	if err := request.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if _, err := m.store.Apply(ctx, string(request.Name()), nil, request.ExpectedRevisionBytes()); err != nil {
		return nil, err
	}

	return pack[unrdupfb.DeleteConfigResponse](&unrdupfb.DeleteConfigResponseT{}), nil
}

func pack[T any](message interface {
	Pack(*flatbuffers.Builder) flatbuffers.UOffsetT
}) *xgrpc.FlatBuffer[T] {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish(message.Pack(builder))
	return xgrpc.TakeFlatBuffer[T](builder)
}
