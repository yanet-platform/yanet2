package dscp

import (
	"cmp"
	"context"
	"net/netip"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	dscpfb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpfb/v1"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpshm"
)

// Backend abstracts shared memory operations.
type Backend interface {
	// Update builds a module config from the prefix sets and the marking
	// and publishes it to the dataplane.
	Update(name string, payload *dscpfb.Settings) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
}

type DscpService struct {
	dscpfb.UnimplementedDscpServiceServer

	core *crud.Core[*dscpfb.Settings]
}

func NewDscpService(backend Backend) *DscpService {
	return &DscpService{
		core: crud.NewCore(backend),
	}
}

func (m *DscpService) ListConfigs(
	ctx context.Context,
	request *dscpfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[dscpfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	response := dscpfb.ListConfigsResponseT{Configs: m.core.List()}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[dscpfb.ListConfigsResponse](builder), nil
}

func (m *DscpService) ShowConfig(
	ctx context.Context,
	request *dscpfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[dscpfb.ShowConfigResponse], error) {
	name := string(request.Name())
	published, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}
	response, err := dscpfb.NewShowConfigResponse(*published)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to convert prefixes: %v", err)
	}
	return response, nil
}

// UpdateConfig replaces both prefix sets and the marking atomically.
func (m *DscpService) UpdateConfig(
	ctx context.Context,
	request *dscpfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[dscpfb.UpdateConfigResponse], error) {
	name := string(request.Name())
	settings, err := dscpfb.ReadConfig(request.Config(nil))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to convert prefixes: %v", err)
	}
	settings.SourcePrefixes4 = normalizePrefixes(settings.SourcePrefixes4)
	settings.SourcePrefixes6 = normalizePrefixes(settings.SourcePrefixes6)
	settings.DestinationPrefixes4 = normalizePrefixes(settings.DestinationPrefixes4)
	settings.DestinationPrefixes6 = normalizePrefixes(settings.DestinationPrefixes6)
	if err := m.core.Replace(name, &settings); err != nil {
		return nil, crud.PublishError(name, err, dscpshm.ErrInvalidConfig)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&dscpfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[dscpfb.UpdateConfigResponse](builder), nil
}

func normalizePrefixes(prefixes []netip.Prefix) []netip.Prefix {
	slices.SortFunc(prefixes, comparePrefixes)
	return slices.Compact(prefixes)
}

func comparePrefixes(first, second netip.Prefix) int {
	return cmp.Or(
		first.Addr().Compare(second.Addr()),
		cmp.Compare(first.Bits(), second.Bits()),
	)
}

// DeleteConfig removes the named config if it is not referenced by any
// pipeline.
func (m *DscpService) DeleteConfig(
	ctx context.Context,
	request *dscpfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[dscpfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&dscpfb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[dscpfb.DeleteConfigResponse](builder), nil
}
