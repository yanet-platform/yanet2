package decap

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
	decapfb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decapfb/v1"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
)

// PrefixSets is the published payload: the sorted, deduplicated
// prefix sets.
type PrefixSets struct {
	// Prefixes4 is the sorted IPv4 prefix set.
	Prefixes4 []netip.Prefix
	// Prefixes6 is the sorted IPv6 prefix set.
	Prefixes6 []netip.Prefix
}

// Backend abstracts shared memory operations.
type Backend interface {
	// Update builds a module config from the prefix sets and publishes
	// it to the dataplane.
	Update(name string, payload PrefixSets) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
}

// DecapService implements the DecapService gRPC server.
type DecapService struct {
	decapfb.UnimplementedDecapServiceServer

	core *crud.Core[PrefixSets]
}

// NewDecapService constructs a DecapService backed by the given Backend.
func NewDecapService(backend Backend) *DecapService {
	return &DecapService{
		core: crud.NewCore(backend),
	}
}

// ListConfigs returns all known config names across all dataplane instances.
func (m *DecapService) ListConfigs(
	ctx context.Context,
	request *decapfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[decapfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(256)
	response := decapfb.ListConfigsResponseT{Configs: m.core.List()}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[decapfb.ListConfigsResponse](builder), nil
}

// ShowConfig returns the current prefix set for the named config.
func (m *DecapService) ShowConfig(
	ctx context.Context,
	request *decapfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[decapfb.ShowConfigResponse], error) {
	name := string(request.Name())
	entry, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	response, err := decapfb.NewShowConfigResponse(entry.Prefixes4, entry.Prefixes6)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to convert prefixes: %v", err)
	}
	return response, nil
}

// UpdateConfig atomically replaces the whole prefix set of the named config.
func (m *DecapService) UpdateConfig(
	ctx context.Context,
	request *decapfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[decapfb.UpdateConfigResponse], error) {
	name := string(request.Name())
	prefixes4, prefixes6, err := decapfb.ReadPrefixes(request)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "failed to convert prefixes: %v", err)
	}

	payload := PrefixSets{
		Prefixes4: normalizePrefixes(prefixes4),
		Prefixes6: normalizePrefixes(prefixes6),
	}
	if err := m.core.Replace(name, payload); err != nil {
		return nil, crud.PublishError(name, err, decapshm.ErrInvalidPrefix)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&decapfb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[decapfb.UpdateConfigResponse](builder), nil
}

// DeleteConfig removes the named config if it is not referenced by any
// pipeline.
func (m *DecapService) DeleteConfig(
	ctx context.Context,
	request *decapfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[decapfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}

	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&decapfb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[decapfb.DeleteConfigResponse](builder), nil
}

func comparePrefixes(first, second netip.Prefix) int {
	return cmp.Or(
		first.Addr().Compare(second.Addr()),
		cmp.Compare(first.Bits(), second.Bits()),
	)
}

// normalizePrefixes sorts a prefix set and drops duplicates.
func normalizePrefixes(prefixes []netip.Prefix) []netip.Prefix {
	slices.SortFunc(prefixes, comparePrefixes)
	return slices.Compact(prefixes)
}
