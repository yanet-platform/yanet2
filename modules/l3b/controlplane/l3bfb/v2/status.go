package l3bfb

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrPublicationChanged identifies a status page discarded during a concurrent publication.
var ErrPublicationChanged = status.Error(codes.Unavailable, "publication changed during observation")

// References returns the object identities in inventory order.
func (m *InventoryPageT) References() []*ObjectRefT {
	refs := make([]*ObjectRefT, len(m.Members))
	for idx, row := range m.Members {
		refs[idx] = row.Ref
	}
	return refs
}
