package l3b

import (
	"bytes"
	"context"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
)

func (m *ModulePublisher) inventoryIndex(kind pb.Kind, parent *pb.ObjectRefT) *nameInventory {
	var incarnation string
	if parent != nil {
		incarnation = string(parent.Incarnation)
	}
	scope := inventoryScope{kind: kind, parent: incarnation}
	if m.inventories[scope] == nil {
		m.inventories[scope] = &nameInventory{Revision: identity.NewToken()}
	}
	return m.inventories[scope]
}

func (m *ModulePublisher) confirmMembership(ctx context.Context, g *zone.Generation, intent *pb.ModuleConfigT, prior *pb.BindingListT) (*pb.ModuleConfigT, error) {
	config := pb.Clone(intent, pb.GetRootAsModuleConfig)

	config.Confirmed = &pb.BindingListT{Members: []*pb.ObjectRefT{}}
	excluded := make(map[string]bool, len(config.ExcludedVips))
	for _, vip := range config.ExcludedVips {
		excluded[string(vip.Address)] = true
	}
	// A pending port can share an active VIP. Only a fresh admission may add it.
	var retained map[string]*pb.ObjectRefT
	if prior != nil {
		retained = make(map[string]*pb.ObjectRefT, len(prior.Members))
		for _, ref := range prior.Members {
			retained[ref.Name] = ref
		}
	}
	for _, binding := range config.Services.Members {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		parent := binding.Service
		page, err := m.acceptedPage(g, pb.KindService, parent.Name)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(page.Accepted.Incarnation, parent.Incarnation) {
			return nil, status.Error(codes.Aborted, "stale Service incarnation")
		}
		inventory := m.inventoryIndex(pb.KindVirtualService, parent)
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
			page, err := m.pinnedExport(g, pb.KindVirtualService, child.Name)
			if err != nil {
				return nil, err
			}
			vs, _, _, err := decodeVirtual(child.Name, page.Chunk)
			if err != nil || vs.Retiring || !pb.Equal(vs.Parent, parent) || !bytes.Equal(page.Accepted.Incarnation, child.Incarnation) {
				return nil, status.Error(codes.Unavailable, "inconsistent membership")
			}
			if excluded[string(vs.Key.Vip)] || prior != nil && !pb.Equal(retained[child.Name], child) {
				continue
			}
			config.Confirmed.Members = append(config.Confirmed.Members, pb.Clone(child, pb.GetRootAsObjectRef))
			if len(config.Confirmed.Members) > m.policy.MaxBindings {
				return nil, status.Error(codes.ResourceExhausted, "too many confirmed members")
			}
		}
	}
	return config, m.checkModuleSize(config)
}

// Compaction preserves the adopted links verbatim. Even an unlinked or
// retiring VS keeps its VIP blocked until deletion passes unbound.
func (m *ModulePublisher) compactExclusions(ctx context.Context, g *zone.Generation, current *pb.ModuleConfigT, request *pb.UpdateModuleConfigRequestT) (*pb.ModuleConfigT, error) {
	next := pb.Clone(request.Config, pb.GetRootAsModuleConfig)

	next.Confirmed = current.Confirmed
	if !pb.Equal(next, current) {
		return nil, status.Error(codes.InvalidArgument, "compaction requires the unchanged module")
	}
	candidates := make(map[string]bool, len(request.CompactExcludedVips))
	for _, vip := range request.CompactExcludedVips {
		candidates[string(vip.Address)] = true
	}
	selectors, err := m.virtualSelectors(ctx, g)
	if err != nil {
		return nil, err
	}
	for _, key := range selectors {
		delete(candidates, string(key.Vip))
	}
	next.ExcludedVips = slices.DeleteFunc(next.ExcludedVips, func(vip *pb.VipT) bool {
		return candidates[string(vip.Address)]
	})
	return next, nil
}

func (m *ModulePublisher) markRetiring(parent *pb.ObjectRefT, name string) {
	for _, scope := range membershipScopes(pb.KindVirtualService, parent) {
		index := m.inventories[scope]
		pos, found := slices.BinarySearchFunc(index.Members, name, func(row *pb.ObjectSummaryT, name string) int { return strings.Compare(row.Ref.Name, name) })
		if !found {
			m.unavailable.Store(true)
			return
		}
		// List readers keep immutable rows after releasing the writer lock.
		row := pb.Clone(index.Members[pos], pb.GetRootAsObjectSummary)
		row.Retiring = true
		index.Members[pos] = row
		index.Revision = identity.NewToken()
	}
}

func (m *ModulePublisher) RetireVirtualService(ctx context.Context, r *pb.RetireVirtualServiceRequestT) (*pb.RetireVirtualServiceResponseT, error) {
	if err := m.validateRequest(r); err != nil {
		return nil, err
	}
	g, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, g)
	page, err := m.pinnedExport(g, pb.KindVirtualService, r.Name)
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
		return &pb.RetireVirtualServiceResponseT{Accepted: page.Accepted}, nil
	}
	vs.Retiring = true
	body, err := pb.EncodeVirtualState(vs, slots, states)
	if err != nil {
		return nil, publicationError(err)
	}
	accepted, err := m.publishVirtual(ctx, g, r.Name, page.Accepted.Incarnation, body, virtualUpdate{})
	if err != nil {
		return nil, err
	}
	m.markRetiring(vs.Parent, r.Name)
	return &pb.RetireVirtualServiceResponseT{Accepted: accepted}, nil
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
		if kind == pb.KindService {
			for _, binding := range config.Services.Members {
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
	if state, _ := observeWorkers(m.owner.Instance.Dp, g.Gen, nil); state != pb.AdoptionAdopted {
		return status.Error(codes.FailedPrecondition, "workers have not acknowledged removal")
	}
	return nil
}

func checkConfirmed(refs *pb.BindingListT, incarnations map[string][]byte) error {
	for _, ref := range refs.Members {
		if !bytes.Equal(incarnations[ref.Name], ref.Incarnation) {
			return status.Error(codes.Aborted, "confirmed child changed")
		}
	}
	return nil
}
