package l3b

import (
	"bytes"
	"context"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

type inventoryRequest interface {
	GetInclude() []pb.Include
	GetCursor() []byte
	GetLimit() uint32
}

type inventoryRead struct {
	Scope               *pb.ListScope
	Include             []pb.Include
	Publication, Cohort []byte
	Adoption            pb.Adoption
	Now, Observed       uint64
	Remaining           int
	Selector            *adaptiveState
	Selected            *virtualView
}

func (m inventoryRead) Has(group pb.Include) bool { return slices.Contains(m.Include, group) }

func (m inventoryRead) Runtime() bool {
	return m.Has(pb.Include_INCLUDE_READINESS) || m.Has(pb.Include_INCLUDE_RUNTIME)
}

// ListReals uses the enclosing VS and a canonical real offset as its position.
func (m *ModulePublisher) ListReals(ctx context.Context, request *pb.ListRealsRequest) (*pb.ListRealsResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	scope := request.GetScope()
	if scope == nil {
		scope = &pb.ListScope{}
	}
	_, response, err := m.listAccepted(ctx, pb.Kind_KIND_UNSPECIFIED, scope, request)
	return response, err
}

func (m *moduleLinks) Contains(target *pb.ObjectRef) bool {
	idx, found := slices.BinarySearchFunc(m.Virtual, target, compareMembers)
	return found && proto.Equal(m.Virtual[idx], target)
}

func (m *ModulePublisher) inventoryMembers(generation *zone.Generation, kind pb.Kind, query inventoryRead) ([]*pb.ObjectRef, []byte, error) {
	scope := query.Scope
	var links *moduleLinks
	if module := scope.Module; module != nil {
		record, err := moduleRecord(generation, module.Name)
		if err != nil {
			return nil, nil, err
		}
		links = m.links[module.Name]
		if links == nil || !proto.Equal(links.Module, module) || !bytes.Equal(record.Incarnation[:], module.Incarnation) {
			return nil, nil, status.Error(codes.Aborted, "module changed")
		}
		if kind == pb.Kind_KIND_MODULE_CONFIG {
			var token, versions []byte
			if len(query.Include) != 0 {
				token = record.MutationToken[:]
			}
			if query.Runtime() || query.Has(pb.Include_INCLUDE_ANNOUNCEMENT) {
				versions = links.Versions
			}
			return []*pb.ObjectRef{module}, inventoryRevision(scope, query.Include, links.Revision, token, versions), nil
		}
	}
	parent := scope.Service
	key := string(parent.GetIncarnation())
	if parent != nil {
		page, err := m.acceptedPage(generation, pb.Kind_KIND_SERVICE, parent.Name)
		if err != nil {
			return nil, nil, err
		}
		if !bytes.Equal(page.Accepted.Incarnation, parent.Incarnation) {
			return nil, nil, status.Error(codes.Aborted, "stale service filter")
		}
		if links != nil && links.ByService[key] == nil {
			return nil, nil, status.Error(codes.InvalidArgument, "service outside module")
		}
	}
	if target := scope.Vs; target != nil {
		view, record, err := m.virtualView(generation, target.Name)
		if err != nil {
			return nil, nil, err
		}
		if !bytes.Equal(record.Incarnation[:], target.Incarnation) {
			return nil, nil, status.Error(codes.Aborted, "VS changed")
		}
		if parent != nil && !proto.Equal(parent, view.parent) || links != nil && !links.Contains(target) {
			return nil, nil, status.Error(codes.InvalidArgument, "VS outside scope")
		}
		owner := m.inventoryOwner(query, view.parent, target, nil, "")
		return []*pb.ObjectRef{target}, inventoryRevision(scope, query.Include, record.MutationToken[:], owner.GetIncarnation()), nil
	}
	reals := kind == pb.Kind_KIND_UNSPECIFIED
	if reals {
		kind = pb.Kind_KIND_VIRTUAL_SERVICE
	}
	var members []*pb.ObjectRef
	var membership, versions []byte
	if links != nil {
		membership, versions = links.Revision, links.Versions
		if kind == pb.Kind_KIND_SERVICE {
			members = links.Services
		} else {
			members = links.Virtual
			if parent != nil {
				group := links.ByService[key]
				members, membership, versions = group.Members, group.Revision, group.Versions
			}
		}
	} else if index := m.inventories[inventoryScope{kind: kind, parent: key}]; index != nil {
		members, membership, versions = index.Members, index.Revision, index.Versions
	}
	if !reals && (len(query.Include) == 0 || kind == pb.Kind_KIND_SERVICE && !query.Runtime() && !query.Has(pb.Include_INCLUDE_ANNOUNCEMENT)) {
		versions = nil
	}
	return members, inventoryRevision(scope, query.Include, membership, versions), nil
}

func (m *ModulePublisher) listAccepted(ctx context.Context, kind pb.Kind, scope *pb.ListScope, request inventoryRequest) (*pb.InventoryPage, *pb.ListRealsResponse, error) {
	limit, err := m.policy.Records(request.GetLimit())
	if err != nil {
		return nil, nil, err
	}
	cursor, err := m.openCursor(inventoryCursor, kind, request.GetCursor(), positionSize)
	if err != nil {
		return nil, nil, err
	}
	if err = m.acquire(ctx); err != nil {
		return nil, nil, err
	}
	defer m.mu.Release(1)
	query := inventoryRead{Scope: scope, Include: request.GetInclude(), Remaining: m.policy.ScanSteps}
	generation, err := m.pinPublished(false)
	if err != nil {
		return nil, nil, err
	}
	defer generation.Release()
	if generation.Gen == nil || generation.Gen.Gen == 0 && generation.Gen.CounterEpochsExhausted == 0 {
		return nil, nil, status.Error(codes.Unavailable, "no published generation")
	}
	members, revision, err := m.inventoryMembers(generation, kind, query)
	if err != nil {
		if len(cursor) > 0 && (status.Code(err) == codes.NotFound || status.Code(err) == codes.InvalidArgument) {
			err = status.Error(codes.Aborted, "inventory scope changed")
		}
		return nil, nil, err
	}
	reals := kind == pb.Kind_KIND_UNSPECIFIED
	size := len(members)
	if reals {
		size <<= 32
	}
	start, err := cursorPosition(cursor, revision, size)
	if err != nil {
		return nil, nil, err
	}
	idx, offset := start, 0
	if reals {
		idx, offset = start>>32, int(uint32(start))
	}
	query.Publication = publicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen)
	if query.Runtime() {
		if m.owner.Instance.Dp.WorkerCount > uint64(m.policy.CounterCells) {
			return nil, nil, status.Error(codes.ResourceExhausted, "worker cohort exceeds observation budget")
		}
		query.Adoption, query.Cohort = observeWorkers(m.owner.Instance.Dp, generation.Gen, nil)
		query.Now, err = objectshm.MonotonicMillis()
		if err != nil {
			return nil, nil, publicationError(err)
		}
	}
	query.Observed = uint64(time.Now().UnixMilli())
	end := &pb.PageEnd{}
	page := &pb.InventoryPage{Scope: proto.CloneOf(scope), End: end}
	response := &pb.ListRealsResponse{Scope: page.Scope, End: end}
	remaining := m.policy.ResponseBytes - proto.Size(page) - cursorOverhead - positionSize - 16
	for idx < len(members) && len(page.Members)+len(response.Rows) < limit && query.Remaining > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, status.FromContextError(err).Err()
		}
		member := members[idx]
		query.Remaining--
		var row *pb.InventoryRow
		var real *pb.RealRow
		var encoded int
		last := true
		if reals {
			real, last, err = m.realRow(generation, &query, member, offset)
			encoded = proto.Size(real)
		} else {
			row, err = m.inventoryRow(ctx, generation, &query, kind, member, remaining)
			encoded = proto.Size(row)
		}
		if err != nil && (status.Code(err) != codes.ResourceExhausted || len(page.Members)+len(response.Rows) == 0) {
			return nil, nil, err
		}
		if err != nil || statusField(encoded) > remaining {
			break
		}
		if scope.Module != nil && kind != pb.Kind_KIND_MODULE_CONFIG && len(query.Include) == 0 &&
			(row != nil && row.Module == nil || real != nil && real.Hierarchy.Module == nil) {
			return nil, nil, status.Error(codes.Unavailable, "module ownership unavailable")
		}
		if row != nil {
			page.Members = append(page.Members, row)
		}
		if real != nil {
			response.Rows = append(response.Rows, real)
		}
		if row != nil || real != nil {
			remaining -= statusField(encoded)
		}
		if last {
			idx++
			offset = 0
		} else {
			offset++
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, status.FromContextError(err).Err()
	}
	if m.owner.Instance.Cp.CpConfigGen.Load() != generation.Gen {
		return nil, nil, pb.ErrPublicationChanged
	}
	end.Complete = idx == len(members)
	if !end.Complete {
		position := idx
		if reals {
			position = idx<<32 | offset
		}
		if position == start {
			return nil, nil, status.Error(codes.ResourceExhausted, "inventory row exceeds page budget")
		}
		end.NextCursor = m.positionCursor(inventoryCursor, kind, revision, position)
	}
	return page, response, nil
}

func gap(observations *pb.Observations, projection pb.Include, field, reason string) {
	observations.Unavailable = append(observations.Unavailable, &pb.ObservationGap{Projection: projection, Field: field, Reason: reason})
}

func (m inventoryRead) Observations() *pb.Observations {
	if len(m.Include) == 0 {
		return nil
	}
	result := &pb.Observations{Generation: m.Publication, ObservedAtMs: &m.Observed}
	if m.Runtime() {
		result.Adoption = m.Adoption
		if m.Adoption == pb.Adoption_ADOPTION_UNAVAILABLE {
			gap(result, m.Evidence(), "adoption", "worker observations unavailable")
		}
	}
	if m.Has(pb.Include_INCLUDE_READINESS) {
		result.Policy = pb.PolicyState_POLICY_STATE_UNKNOWN
		gap(result, pb.Include_INCLUDE_READINESS, "policy", "ACL policy not reported")
	}
	if m.Has(pb.Include_INCLUDE_ANNOUNCEMENT) {
		gap(result, pb.Include_INCLUDE_ANNOUNCEMENT, "", "operator handoff not reported")
	}
	if m.Has(pb.Include_INCLUDE_TRAFFIC) {
		gap(result, pb.Include_INCLUDE_TRAFFIC, "", "traffic counters unavailable")
	}
	if m.Has(pb.Include_INCLUDE_SESSIONS) {
		gap(result, pb.Include_INCLUDE_SESSIONS, "", "session aggregates unavailable")
	}
	return result
}

func (m inventoryRead) Evidence() pb.Include {
	if m.Has(pb.Include_INCLUDE_RUNTIME) {
		return pb.Include_INCLUDE_RUNTIME
	}
	return pb.Include_INCLUDE_READINESS
}

func (m *ModulePublisher) inventoryOwner(query inventoryRead, service, vs *pb.ObjectRef, observations *pb.Observations, field string) *pb.ObjectRef {
	owners := m.owners[string(service.Incarnation)]
	reason := "service is unowned"
	if len(owners) > 1 {
		reason = "ambiguous service ownership"
	} else {
		for name, owner := range owners {
			if vs == nil || m.links[name].Contains(vs) {
				return proto.CloneOf(owner)
			}
			reason = "virtual service is not bound"
		}
	}
	if observations == nil {
		return proto.CloneOf(query.Scope.GetModule())
	}
	gap(observations, slices.Min(query.Include), field, reason)
	return nil
}

func (m *inventoryRead) Charge(steps int) error {
	if steps > m.Remaining {
		return status.Error(codes.ResourceExhausted, "inventory row exceeds scan budget")
	}
	m.Remaining -= steps
	return nil
}

func (m *ModulePublisher) inventoryRow(ctx context.Context, generation *zone.Generation, query *inventoryRead, kind pb.Kind, member *pb.ObjectRef, remaining int) (*pb.InventoryRow, error) {
	row := &pb.InventoryRow{Name: member.Name, Incarnation: bytes.Clone(member.Incarnation), Observations: query.Observations()}
	configuration := query.Has(pb.Include_INCLUDE_CONFIGURATION)
	var children []*pb.ObjectRef
	switch kind {
	case pb.Kind_KIND_MODULE_CONFIG:
		record, err := moduleRecord(generation, member.Name)
		if err != nil {
			return nil, err
		}
		links := m.links[member.Name]
		if links == nil || !proto.Equal(links.Module, member) || !bytes.Equal(record.Incarnation[:], member.Incarnation) {
			return nil, status.Error(codes.Aborted, "module changed")
		}
		row.AcceptedToken = m.version(record.Incarnation[:], record.MutationToken[:]).Token
		if configuration {
			if err := query.Charge(len(links.Services)); err != nil {
				return nil, err
			}
			descriptor := &pb.ModuleDescriptor{Metadata: new(links.Metadata)}
			for _, service := range links.Services {
				if err := ctx.Err(); err != nil {
					return nil, status.FromContextError(err).Err()
				}
				descriptor.Services = append(descriptor.Services, proto.CloneOf(service))
			}
			row.Configuration = &pb.ObjectDescriptor{Value: &pb.ObjectDescriptor_Module{Module: descriptor}}
		}
		if query.Runtime() {
			row.Observations.Services = new(uint32(len(links.Services)))
		}
		children = links.Virtual
	case pb.Kind_KIND_SERVICE:
		page, err := m.acceptedPage(generation, kind, member.Name)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(page.Accepted.Incarnation, member.Incarnation) {
			return nil, status.Error(codes.Aborted, "service changed")
		}
		row.AcceptedToken = page.Accepted.Token
		row.Module = m.inventoryOwner(*query, member, nil, row.Observations, "module")
		if configuration {
			row.Configuration = &pb.ObjectDescriptor{Value: &pb.ObjectDescriptor_Service{Service: &pb.ServiceDescriptor{}}}
		}
		key := string(member.Incarnation)
		if query.Scope.Module != nil {
			children = m.links[query.Scope.Module.Name].ByService[key].Members
		} else if index := m.inventories[inventoryScope{kind: pb.Kind_KIND_VIRTUAL_SERVICE, parent: key}]; index != nil {
			children = index.Members
		}
	case pb.Kind_KIND_VIRTUAL_SERVICE:
		view, record, err := m.inventoryView(generation, *query, member)
		if err != nil {
			return nil, err
		}
		row.AcceptedToken = m.version(record.Incarnation[:], record.MutationToken[:]).Token
		row.Service = proto.CloneOf(view.parent)
		row.Module = m.inventoryOwner(*query, row.Service, member, row.Observations, "module")
		if configuration {
			if statusField(proto.Size(row)+statusField(statusField(view.descriptorSize))) > remaining {
				return nil, status.Error(codes.ResourceExhausted, "VS configuration exceeds page budget")
			}
			if err := query.Charge(len(view.states)); err != nil {
				return nil, err
			}
			descriptor := &pb.VirtualServiceDescriptor{Config: proto.CloneOf(view.config), InitialSessionSlots: new(view.slots)}
			for _, state := range view.states {
				if err := ctx.Err(); err != nil {
					return nil, status.FromContextError(err).Err()
				}
				if state.AdminEnabled == nil {
					return nil, status.Error(codes.Unavailable, "missing administrative state")
				}
				descriptor.PermanentWeights = append(descriptor.PermanentWeights, &pb.SetWeight{Real: proto.CloneOf(state.Real), Weight: new(permanentWeight(state))})
				descriptor.AdministrativeStates = append(descriptor.AdministrativeStates, &pb.SetState{Real: proto.CloneOf(state.Real), Enabled: new(*state.AdminEnabled)})
			}
			row.Configuration = &pb.ObjectDescriptor{Value: &pb.ObjectDescriptor_Vs{Vs: descriptor}}
		}
		children = []*pb.ObjectRef{member}
	}
	if query.Runtime() || query.Has(pb.Include_INCLUDE_ANNOUNCEMENT) {
		if err := m.summarize(ctx, generation, query, kind, member, children, row.Observations); err != nil {
			return nil, err
		}
	}
	return row, nil
}

func permanentWeight(state pb.AcceptedRealState) uint32 {
	if state.NativeWeight != nil {
		return *state.NativeWeight
	}
	return state.ConfiguredWeight
}

func (m *ModulePublisher) inventoryView(generation *zone.Generation, query inventoryRead, member *pb.ObjectRef) (*virtualView, *layout.L3bVirtualServiceObject, error) {
	view, record, err := m.virtualView(generation, member.Name)
	if err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(record.Incarnation[:], member.Incarnation) || query.Scope.Service != nil && !proto.Equal(query.Scope.Service, view.parent) {
		return nil, nil, status.Error(codes.Aborted, "virtual service hierarchy changed")
	}
	return view, record, nil
}

func (m *ModulePublisher) inventorySelector(generation *zone.Generation, query *inventoryRead, view *virtualView) (*adaptiveState, error) {
	if view.scheduler != pb.Scheduler_SCHEDULER_WLC {
		return nil, nil
	}
	if query.Selected != view {
		if m.adaptive[view.config.Name] != nil {
			cost := generation.Gen.ObjectRegistry.EntityRegistry.Registry.Capacity + generation.Gen.ConfigGenEctxCount
			if err := query.Charge(int(cost)); err != nil {
				return nil, err
			}
		}
		query.Selected = view
		_, query.Selector = m.selectorEvidence(generation, view, query.Now, query.Adoption, query.Cohort)
	}
	return query.Selector, nil
}

func (m *ModulePublisher) healthKnown(view *virtualView, idx int, now uint64) bool {
	stream := m.health[view.config.Name]
	return stream != nil && !stream.Gap && view.deadlines[idx] > now
}

func (m *ModulePublisher) realRow(generation *zone.Generation, query *inventoryRead, member *pb.ObjectRef, offset int) (*pb.RealRow, bool, error) {
	view, record, err := m.inventoryView(generation, *query, member)
	if err != nil {
		return nil, false, err
	}
	if len(view.states) == 0 {
		return nil, true, nil
	}
	if offset >= len(view.states) {
		return nil, false, status.Error(codes.Aborted, "real position changed")
	}
	state := view.states[offset]
	observations := query.Observations()
	row := &pb.RealRow{
		Hierarchy:  &pb.ListScope{Module: m.inventoryOwner(*query, view.parent, member, observations, "hierarchy.module"), Service: proto.CloneOf(view.parent), Vs: proto.CloneOf(member)},
		AcceptedVs: m.version(record.Incarnation[:], record.MutationToken[:]), VsKey: proto.CloneOf(view.config.Key), Real: proto.CloneOf(state.Real), Observations: observations,
	}
	if query.Has(pb.Include_INCLUDE_CONFIGURATION) {
		row.Configuration = proto.CloneOf(view.members[offset])
	}
	if query.Runtime() {
		selector, err := m.inventorySelector(generation, query, view)
		if err != nil {
			return nil, false, err
		}
		if state.AdminEnabled == nil {
			return nil, false, status.Error(codes.Unavailable, "missing administrative state")
		}
		runtime := view.RealStatus(offset, query.Now, query.Publication, selector, m.health[member.Name])
		runtime.PermanentWeight = new(permanentWeight(state))
		if state.NativeWeight != nil {
			runtime.TemporaryWeight = new(state.ConfiguredWeight)
		}
		selectorReason := "WLC selector unavailable"
		if !m.healthKnown(view, offset, query.Now) {
			runtime.Health = pb.Availability_AVAILABILITY_UNAVAILABLE
			runtime.HealthEligible = nil
			runtime.DeadlineMs = nil
			if runtime.GetAdminEnabled() {
				runtime.EffectiveEnabled = nil
				gap(observations, query.Evidence(), "runtime.effective_enabled", "health unavailable")
				if runtime.GetConfiguredWeight() != 0 {
					runtime.SelectorWeight = nil
					selectorReason = "health unavailable"
				}
			}
			gap(observations, query.Evidence(), "runtime.health_eligible", "no current checker evidence")
		}
		if runtime.SelectorWeight != nil {
			runtime.SchedulerEligible = new(*runtime.SelectorWeight > 0)
		} else {
			gap(observations, query.Evidence(), "runtime.selector_weight", selectorReason)
			if !runtime.GetAdminEnabled() || runtime.GetConfiguredWeight() == 0 || runtime.EffectiveEnabled != nil && !runtime.GetEffectiveEnabled() {
				runtime.SchedulerEligible = new(false)
			} else {
				gap(observations, query.Evidence(), "runtime.scheduler_eligible", selectorReason)
			}
		}
		row.Runtime = runtime
	}
	return row, offset+1 == len(view.states), nil
}

func (m *ModulePublisher) summarize(ctx context.Context, generation *zone.Generation, query *inventoryRead, kind pb.Kind, member *pb.ObjectRef, children []*pb.ObjectRef, observations *pb.Observations) error {
	if kind != pb.Kind_KIND_VIRTUAL_SERVICE {
		if err := query.Charge(len(children)); err != nil {
			return err
		}
	}
	var reals, enabled, healthy, active uint32
	knownHealth := true
	var missingHealth, missingWLC bool
	vips := map[string]*pb.VipObservation{}
	for _, child := range children {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		view, record, err := m.inventoryView(generation, *query, child)
		if err != nil {
			return err
		}
		if kind == pb.Kind_KIND_SERVICE && !proto.Equal(view.parent, member) {
			return status.Error(codes.Aborted, "inventory parent changed")
		}
		address := view.config.Key.Vip
		vip := vips[string(address)]
		if vip == nil {
			vip = &pb.VipObservation{Vip: bytes.Clone(address)}
			vips[string(address)] = vip
			if query.Has(pb.Include_INCLUDE_ANNOUNCEMENT) {
				vip.AnnouncementUnavailableReason = "operator handoff not reported"
			}
			if query.Has(pb.Include_INCLUDE_READINESS) {
				vip.Ready = new(true)
			}
			if query.Has(pb.Include_INCLUDE_ANNOUNCEMENT) || query.Has(pb.Include_INCLUDE_READINESS) {
				observations.VipStatus = append(observations.VipStatus, vip)
			}
		}
		if !query.Runtime() {
			continue
		}
		if err := query.Charge(len(view.states)); err != nil {
			return err
		}
		selector, err := m.inventorySelector(generation, query, view)
		if err != nil {
			return err
		}
		runtime := view.StatusPage(child.Name, m.version(record.Incarnation[:], record.MutationToken[:]), query.Publication).VsState
		table := record.VirtualService.SessionTable.Get()
		front := table.Table.Head.Load()
		valid := validSessionLayers(table, front, m.owner.Instance.Dp.WorkerCount, view.slots)
		missingSelector := view.scheduler == pb.Scheduler_SCHEDULER_WLC && selector == nil
		selected, unknown := false, false
		for idx, state := range view.states {
			if err := ctx.Err(); err != nil {
				return status.FromContextError(err).Err()
			}
			if state.AdminEnabled == nil {
				return status.Error(codes.Unavailable, "missing administrative state")
			}
			reals++
			if *state.AdminEnabled {
				enabled++
			}
			known := m.healthKnown(view, idx, query.Now)
			if !known {
				knownHealth = false
			} else {
				healthy++
			}
			if !*state.AdminEnabled || state.ConfiguredWeight == 0 {
				continue
			}
			if !known || missingSelector {
				missingHealth = missingHealth || !known
				missingWLC = missingWLC || missingSelector
				unknown = true
				continue
			}
			if selector == nil || selector.SelectorWeight(state.Real, state.ConfiguredWeight) > 0 {
				active++
				selected = true
			}
		}
		selector.SetReadiness(runtime, selected, query.Adoption)
		refineReadiness(runtime, !selected && unknown, !valid, missingSelector)
		if kind == pb.Kind_KIND_VIRTUAL_SERVICE {
			if front != nil && front.Next.Load() != nil {
				if err := query.Charge(int(m.owner.Instance.Dp.WorkerCount)); err != nil {
					return err
				}
			}
			m.sessionRuntime(runtime, table, front, query.Adoption, query.Now)
			if !query.Has(pb.Include_INCLUDE_READINESS) {
				runtime.Readiness = nil
			}
			observations.Runtime = runtime
		}
		if query.Has(pb.Include_INCLUDE_READINESS) {
			mergeReadiness(vip, child.Name, runtime)
		}
	}
	if query.Runtime() {
		if kind != pb.Kind_KIND_VIRTUAL_SERVICE {
			observations.VirtualServices = new(uint32(len(children)))
		}
		observations.Reals = &reals
		observations.EnabledReals = &enabled
		if knownHealth {
			observations.HealthyReals = &healthy
		} else {
			gap(observations, query.Evidence(), "healthy_reals", "incomplete health evidence")
		}
		switch {
		case missingHealth && missingWLC:
			gap(observations, query.Evidence(), "active_reals", "health and WLC selector unavailable")
		case missingHealth:
			gap(observations, query.Evidence(), "active_reals", "health unavailable")
		case missingWLC:
			gap(observations, query.Evidence(), "active_reals", "WLC selector unavailable")
		default:
			observations.ActiveReals = &active
		}
		observations.Vips = new(uint32(len(vips)))
	}
	if query.Has(pb.Include_INCLUDE_READINESS) {
		var ready uint32
		for _, vip := range observations.VipStatus {
			if vip.Ready == nil {
				gap(observations, pb.Include_INCLUDE_READINESS, "ready_vips", "incomplete readiness evidence")
				return nil
			}
			if *vip.Ready {
				ready++
			}
		}
		observations.ReadyVips = &ready
	}
	return nil
}

// A known blocker decides serving even when another prerequisite is unknown.
func refineReadiness(runtime *pb.VsRuntime, selection, session, wlc bool) {
	unavailable := func(group *pb.ReadinessGroup) {
		group.Availability = pb.Availability_AVAILABILITY_UNAVAILABLE
		group.Ready, group.Provenance = nil, nil
	}
	var serving *pb.ReadinessGroup
	blocked, unknown := false, false
	for _, group := range runtime.Readiness {
		switch group.Scope {
		case pb.ReadinessScope_READINESS_SCOPE_SERVING:
			serving = group
			continue
		case pb.ReadinessScope_READINESS_SCOPE_SELECTION:
			if selection {
				unavailable(group)
			}
		case pb.ReadinessScope_READINESS_SCOPE_SESSION:
			if session {
				unavailable(group)
			}
		case pb.ReadinessScope_READINESS_SCOPE_WLC:
			if wlc {
				unavailable(group)
			}
		}
		if group.Ready == nil {
			unknown = true
		} else if !*group.Ready {
			blocked = true
		}
	}
	if unknown && !blocked {
		unavailable(serving)
	}
}

func mergeReadiness(vip *pb.VipObservation, name string, runtime *pb.VsRuntime) {
	for _, group := range runtime.Readiness {
		if group.GetReady() {
			continue
		}
		if group.Scope == pb.ReadinessScope_READINESS_SCOPE_SERVING {
			if group.Ready == nil {
				if vip.GetReady() {
					vip.Ready = nil
				}
			} else {
				vip.Ready = new(false)
			}
			continue
		}
		reason := map[pb.ReadinessScope]string{
			pb.ReadinessScope_READINESS_SCOPE_SELECTION:   "no active reals",
			pb.ReadinessScope_READINESS_SCOPE_PUBLICATION: "workers have not adopted publication",
			pb.ReadinessScope_READINESS_SCOPE_SESSION:     "session capacity unavailable",
			pb.ReadinessScope_READINESS_SCOPE_WLC:         "WLC not ready",
		}[group.Scope]
		if group.Ready == nil && group.Scope != pb.ReadinessScope_READINESS_SCOPE_SESSION {
			reason += " (evidence unavailable)"
		}
		vip.ReadinessReasons = append(vip.ReadinessReasons, name+": "+reason)
	}
}
