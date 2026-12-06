package l3b

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// AcceptedVirtualService contains the accepted identities of a VS and its parent.
type AcceptedVirtualService struct {
	Incarnation       uint64
	Token             authority.MutationToken
	ParentName        string
	ParentIncarnation uint64
	ParentToken       authority.MutationToken
}

// ReadAcceptedVirtualService proves the accepted VS and its current parent.
//
// It returns copied control-plane values, not health, session or worker status.
func (m *PublisherV2Authority) ReadAcceptedVirtualService(ctx context.Context, name string) (AcceptedVirtualService, error) {
	if err := ctx.Err(); err != nil {
		return AcceptedVirtualService{}, status.FromContextError(err).Err()
	}
	if err := l3bpb.ValidateObjectName(name); err != nil {
		return AcceptedVirtualService{}, status.Error(codes.InvalidArgument, err.Error())
	}
	if m == nil {
		return AcceptedVirtualService{}, errPublisherV2Detached
	}
	m.mutation.Lock()
	defer m.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return AcceptedVirtualService{}, status.FromContextError(err).Err()
	}
	if m.backend == nil || m.participant == nil {
		return AcceptedVirtualService{}, errPublisherV2Detached
	}
	const unproved = "accepted virtual service or parent is unproved"
	epoch := m.backend.Epoch()
	// The owner lock excludes both CP mutations and Stop; open-epoch
	// retention keeps exact immutable records live after the root copy.
	root, err := m.participant.ResolveAcceptedSnapshotRoot(epoch)
	if err != nil {
		return AcceptedVirtualService{}, status.Error(codes.Unavailable, unproved)
	}
	row, found := findSnapshotRow(root.VirtualServices, name)
	if !found {
		return AcceptedVirtualService{}, status.Error(codes.NotFound, "virtual service is absent from the accepted snapshot")
	}
	version, err := m.participant.ResolveVirtualServiceRecord(row.Record)
	if err != nil || version.Name != row.Name {
		return AcceptedVirtualService{}, status.Error(codes.Unavailable, unproved)
	}
	parent, err := m.participant.ResolveServiceRecord(version.Service)
	if err != nil || parent.Incarnation != version.ServiceIncarnation {
		return AcceptedVirtualService{}, status.Error(codes.Unavailable, unproved)
	}
	parentRow, found := findSnapshotRow(root.Services, parent.Name)
	if !found {
		return AcceptedVirtualService{}, status.Error(codes.Unavailable, unproved)
	}
	// A policy replacement preserves the VS token and its retained parent
	// reference. The current parent must still be the same incarnation.
	if parentRow.Record != version.Service {
		current, err := m.participant.ResolveServiceRecord(parentRow.Record)
		if err != nil || current.Name != parentRow.Name || current.Incarnation != parent.Incarnation {
			return AcceptedVirtualService{}, status.Error(codes.Unavailable, unproved)
		}
	}
	return AcceptedVirtualService{
		Incarnation:       version.Incarnation,
		Token:             authority.MutationToken{Epoch: epoch, Identity: row.Record.Identity},
		ParentName:        parentRow.Name,
		ParentIncarnation: parent.Incarnation,
		ParentToken:       authority.MutationToken{Epoch: epoch, Identity: parentRow.Record.Identity},
	}, nil
}
