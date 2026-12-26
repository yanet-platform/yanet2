package l3bpb

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrPublicationChanged identifies a status page discarded during a concurrent publication.
var ErrPublicationChanged = status.Error(codes.Unavailable, "publication changed during observation")

// References returns the object identities in inventory order.
func (m *InventoryPage) References() []*ObjectRef {
	refs := make([]*ObjectRef, len(m.GetMembers()))
	for i, row := range m.GetMembers() {
		refs[i] = row.GetRef()
	}
	return refs
}
