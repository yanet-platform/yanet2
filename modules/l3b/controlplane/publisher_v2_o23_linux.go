package l3b

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// AcceptedServicePolicy is control-plane evidence, not dataplane publication status.
type AcceptedServicePolicy = authority.AcceptedServicePolicy

// ReadAcceptedServicePolicy reads the exact Service and its native policy pair.
//
// Only absence in a proved snapshot is NotFound. An unproved snapshot or pair
// is Unavailable; success does not imply worker acknowledgement.
func (m *PublisherV2Authority) ReadAcceptedServicePolicy(ctx context.Context, name string) (AcceptedServicePolicy, error) {
	if err := ctx.Err(); err != nil {
		return AcceptedServicePolicy{}, status.FromContextError(err).Err()
	}
	if err := (&l3bpb.GetServiceStatusRequest{Name: name}).Validate(); err != nil {
		return AcceptedServicePolicy{}, status.Error(codes.InvalidArgument, err.Error())
	}
	if m == nil {
		return AcceptedServicePolicy{}, errPublisherV2Detached
	}
	m.mutation.Lock()
	defer m.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return AcceptedServicePolicy{}, status.FromContextError(err).Err()
	}
	if m.backend == nil || m.participant == nil {
		return AcceptedServicePolicy{}, errPublisherV2Detached
	}
	result, found, err := m.participant.ReadAcceptedServicePolicy(m.backend.Epoch(), name)
	if err != nil {
		return AcceptedServicePolicy{}, status.Error(codes.Unavailable, "accepted Service policy is unproved")
	}
	if !found {
		return AcceptedServicePolicy{}, status.Error(codes.NotFound, "Service is absent from the accepted snapshot")
	}
	return result, nil
}
