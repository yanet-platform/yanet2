package trafgen

import (
	"bytes"
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
)

type Backend interface {
	Update(name string, payload trafgenfb.SettingsT) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
}

type TrafgenService struct {
	trafgenfb.UnimplementedTrafgenServiceServer

	core *crud.Core[trafgenfb.SettingsT]
}

func NewTrafgenService(backend Backend) *TrafgenService {
	return &TrafgenService{
		core: crud.NewCore[trafgenfb.SettingsT](backend),
	}
}

// ListConfigs returns the names published through this service.
func (m *TrafgenService) ListConfigs(
	ctx context.Context,
	request *trafgenfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[trafgenfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	response := trafgenfb.ListConfigsResponseT{Configs: m.core.List()}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.ListConfigsResponse](builder), nil
}

// ShowConfig returns the named config when it exists.
func (m *TrafgenService) ShowConfig(
	ctx context.Context,
	request *trafgenfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[trafgenfb.ShowConfigResponse], error) {
	name := string(request.Name())
	settings, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	builder := flatbuffers.NewBuilder(64)
	response := trafgenfb.ShowConfigResponseT{Name: name, Settings: &settings}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.ShowConfigResponse](builder), nil
}

// UpdateConfig creates or replaces the named config and publishes it to the
// dataplane.
func (m *TrafgenService) UpdateConfig(
	ctx context.Context,
	request *trafgenfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[trafgenfb.UpdateConfigResponse], error) {
	name := string(request.Name())
	settings := request.Settings(nil).UnPack()
	if settings == nil {
		return nil, status.Error(codes.InvalidArgument, "settings are required")
	}
	// The request buffer may be recycled after the call returns.
	settings.Data = bytes.Clone(settings.Data)
	if err := m.core.Replace(name, *settings); err != nil {
		return nil, crud.PublishError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&trafgenfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.UpdateConfigResponse](builder), nil
}

// DeleteConfig removes the named config if it is not referenced by any
// pipeline.
func (m *TrafgenService) DeleteConfig(
	ctx context.Context,
	request *trafgenfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[trafgenfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&trafgenfb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.DeleteConfigResponse](builder), nil
}
