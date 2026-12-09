package l3b

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// AcceptedService is control-plane evidence, not dataplane publication status.
type AcceptedService = authority.AcceptedService

// ReadAcceptedService reads the exact Service the accepted snapshot names.
//
// Only absence in a proved snapshot is NotFound. An unproved snapshot or record
// is Unavailable; success does not imply worker acknowledgement.
func (m *PublisherV2Authority) ReadAcceptedService(ctx context.Context, name string) (AcceptedService, error) {
	if err := ctx.Err(); err != nil {
		return AcceptedService{}, status.FromContextError(err).Err()
	}
	if err := (&l3bpb.GetServiceStatusRequest{Name: name}).Validate(); err != nil {
		return AcceptedService{}, status.Error(codes.InvalidArgument, err.Error())
	}
	if m == nil {
		return AcceptedService{}, errPublisherV2Detached
	}
	m.mutation.Lock()
	defer m.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return AcceptedService{}, status.FromContextError(err).Err()
	}
	if m.backend == nil || m.participant == nil {
		return AcceptedService{}, errPublisherV2Detached
	}
	result, found, err := m.participant.ReadAcceptedService(m.backend.Epoch(), name)
	if err != nil {
		return AcceptedService{}, status.Error(codes.Unavailable, "the accepted Service is unproved")
	}
	if !found {
		return AcceptedService{}, status.Error(codes.NotFound, "Service is absent from the accepted snapshot")
	}
	return result, nil
}
