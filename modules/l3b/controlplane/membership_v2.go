package l3b

import (
	"bytes"
	"context"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
)

func (m *ModulePublisher) inventoryIndex(kind pb.Kind, parent *pb.ObjectRef) *nameInventory {
	scope := inventoryScope{kind: kind, parent: string(parent.GetIncarnation())}
	if m.inventories[scope] == nil {
		m.inventories[scope] = &nameInventory{Revision: identity.NewToken()}
	}
	return m.inventories[scope]
}

func (m *ModulePublisher) confirmMembership(ctx context.Context, g *zone.Generation, intent *pb.ModuleConfig, prior *pb.BindingList) (*pb.ModuleConfig, error) {
	config := proto.CloneOf(intent)
	if config.GetMetadata() == "" {
		config.Metadata = nil
	}
	config.Confirmed = &pb.BindingList{}
	excluded := make(map[string]bool, len(config.ExcludedVips))
	for _, vip := range config.ExcludedVips {
		excluded[string(vip)] = true
	}
	// A pending port can share an active VIP. Only a fresh admission may add it.
	var retained map[string]*pb.ObjectRef
	if prior != nil {
		retained = make(map[string]*pb.ObjectRef, len(prior.Members))
		for _, ref := range prior.Members {
			retained[ref.Name] = ref
		}
	}
	for _, binding := range config.Services.GetMembers() {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		parent := binding.Service
		page, err := m.acceptedPage(g, pb.Kind_KIND_SERVICE, parent.Name)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(page.Accepted.Incarnation, parent.Incarnation) {
			return nil, status.Error(codes.Aborted, "stale Service incarnation")
		}
		inventory := m.inventoryIndex(pb.Kind_KIND_VIRTUAL_SERVICE, parent)
		if !bytes.Equal(inventory.Revision, binding.MembershipRevision) {
			return nil, status.Error(codes.Aborted, "stale membership revision")
		}
		for _, row := range inventory.Members {
			child := row.Ref
			if err := ctx.Err(); err != nil {
				return nil, status.FromContextError(err).Err()
			}
			if row.Retiring {
				continue
			}
			page, err := m.pinnedExport(g, pb.Kind_KIND_VIRTUAL_SERVICE, child.Name)
			if err != nil {
				return nil, err
			}
			vs, _, _, err := decodeVirtual(child.Name, page.Chunk)
			if err != nil || vs.Retiring || !proto.Equal(vs.Parent, parent) || !bytes.Equal(page.Accepted.Incarnation, child.Incarnation) {
				return nil, status.Error(codes.Unavailable, "inconsistent membership")
			}
			if excluded[string(vs.Key.Vip)] || prior != nil && !proto.Equal(retained[child.Name], child) {
				continue
			}
			config.Confirmed.Members = append(config.Confirmed.Members, proto.CloneOf(child))
			if len(config.Confirmed.Members) > m.policy.MaxBindings {
				return nil, status.Error(codes.ResourceExhausted, "too many confirmed members")
			}
		}
	}
	return config, m.checkModuleSize(config)
}

// Compaction preserves the adopted links verbatim. Even an unlinked or
// retiring VS keeps its VIP blocked until deletion passes unbound.
func (m *ModulePublisher) compactExclusions(ctx context.Context, g *zone.Generation, current *pb.ModuleConfig, request *pb.UpdateModuleConfigRequest) (*pb.ModuleConfig, error) {
	next := proto.CloneOf(request.Config)
	if next.GetMetadata() == "" {
		next.Metadata = nil
	}
	next.Confirmed = current.Confirmed
	if !proto.Equal(next, current) {
		return nil, status.Error(codes.InvalidArgument, "compaction requires the unchanged module")
	}
	candidates := make(map[string]bool, len(request.CompactExcludedVips))
	for _, vip := range request.CompactExcludedVips {
		candidates[string(vip)] = true
	}
	selectors, err := m.virtualSelectors(ctx, g)
	if err != nil {
		return nil, err
	}
	for _, key := range selectors {
		delete(candidates, string(key.Vip))
	}
	next.ExcludedVips = slices.DeleteFunc(next.ExcludedVips, func(vip []byte) bool {
		return candidates[string(vip)]
	})
	return next, nil
}

func (m *ModulePublisher) markRetiring(parent *pb.ObjectRef, name string) {
	for _, scope := range membershipScopes(pb.Kind_KIND_VIRTUAL_SERVICE, parent) {
		index := m.inventories[scope]
		pos, found := slices.BinarySearchFunc(index.Members, name, func(row *pb.ObjectSummary, name string) int { return strings.Compare(row.Ref.Name, name) })
		if !found {
			m.unavailable.Store(true)
			return
		}
		// List readers keep immutable rows after releasing the writer lock.
		row := proto.CloneOf(index.Members[pos])
		row.Retiring = true
		index.Members[pos] = row
		index.Revision = identity.NewToken()
	}
}

func (m *ModulePublisher) RetireVirtualService(ctx context.Context, r *pb.RetireVirtualServiceRequest) (*pb.RetireVirtualServiceResponse, error) {
	if err := m.validateRequest(r); err != nil {
		return nil, err
	}
	g, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, g)
	page, err := m.pinnedExport(g, pb.Kind_KIND_VIRTUAL_SERVICE, r.Name)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(page.Accepted.Token, r.ExpectedToken) {
		return nil, status.Error(codes.Aborted, "stale retirement token")
	}
	vs, slots, states, err := decodeVirtual(r.Name, page.Chunk)
	if err != nil {
		return nil, err
	}
	if vs.Retiring {
		return &pb.RetireVirtualServiceResponse{Accepted: page.Accepted}, nil
	}
	vs.Retiring = true
	body, err := pb.EncodeVirtualServiceExport(vs, slots, states)
	if err != nil {
		return nil, publicationError(err)
	}
	accepted, err := m.publishVirtual(ctx, g, r.Name, page.Accepted.Incarnation, body, virtualUpdate{})
	if err != nil {
		return nil, err
	}
	m.markRetiring(vs.Parent, r.Name)
	return &pb.RetireVirtualServiceResponse{Accepted: accepted}, nil
}

func (m *ModulePublisher) unbound(ctx context.Context, g *zone.Generation, kind pb.Kind, name string) error {
	for _, entry := range g.Modules() {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		if entry.Type != "l3b" {
			continue
		}
		config, _, err := m.retainedModule(ctx, g, entry.Name)
		if err != nil {
			return err
		}
		if kind == pb.Kind_KIND_SERVICE {
			for _, binding := range config.Services.GetMembers() {
				if err := ctx.Err(); err != nil {
					return status.FromContextError(err).Err()
				}
				if binding.Service.Name == name {
					return status.Error(codes.FailedPrecondition, "Service still bound")
				}
			}
		} else {
			for _, ref := range config.Confirmed.Members {
				if err := ctx.Err(); err != nil {
					return status.FromContextError(err).Err()
				}
				if ref.Name == name {
					return status.Error(codes.FailedPrecondition, "virtual service still bound")
				}
			}
		}
	}
	if state, _ := observeWorkers(m.owner.Instance.Dp, g.Gen, nil); state != pb.Adoption_ADOPTION_ADOPTED {
		return status.Error(codes.FailedPrecondition, "workers have not acknowledged removal")
	}
	return nil
}

func checkConfirmed(refs *pb.BindingList, incarnations map[string][]byte) error {
	for _, ref := range refs.Members {
		if !bytes.Equal(incarnations[ref.Name], ref.Incarnation) {
			return status.Error(codes.Aborted, "confirmed child changed")
		}
	}
	return nil
}
