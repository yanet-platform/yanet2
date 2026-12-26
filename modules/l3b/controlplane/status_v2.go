package l3b

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sync/atomic"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func publicationID(instance uint32, generation *layout.CpConfigGen) []byte {
	return publicationDigest(instance, generation.PublicationWraps, generation.Gen)
}

func nextPublicationID(instance uint32, generation *layout.CpConfigGen) []byte {
	wraps, number, ok := cpconfig.NextGenerationNumber(generation)
	if !ok {
		return nil
	}
	return publicationDigest(instance, wraps, number)
}

func publicationDigest(instance uint32, wraps, generation uint64) []byte {
	identity := binary.BigEndian.AppendUint32([]byte("l3b-publication:"), instance)
	identity = binary.BigEndian.AppendUint64(identity, wraps)
	digest := sha256.Sum256(binary.BigEndian.AppendUint64(identity, generation))
	return digest[:]
}

// Worker slots are fixed for the lifetime of the dataplane mapping. Use a
// relative offset so remapping the same instance preserves worker identities.
func workerIdentity(config *layout.DpConfig, idx int, worker *layout.DpWorker) [32]byte {
	var key [20]byte
	binary.BigEndian.PutUint32(key[:4], config.InstanceIdx)
	binary.BigEndian.PutUint64(key[4:12], uint64(idx))
	binary.BigEndian.PutUint64(key[12:], uint64(uintptr(unsafe.Pointer(worker))-uintptr(unsafe.Pointer(config))))
	return sha256.Sum256(key[:])
}

func adoptionState(state zone.Adoption) pb.Adoption {
	switch state {
	case zone.WorkersAdopted:
		return pb.Adoption_ADOPTION_ADOPTED
	case zone.WorkersPending:
		return pb.Adoption_ADOPTION_PENDING
	default:
		return pb.Adoption_ADOPTION_UNAVAILABLE
	}
}

// Only the worker scan needs a stable publication. The pin protects the
// selected configuration and counter storage while the page is assembled.
func observeWorkers(config *layout.DpConfig, generation *layout.CpConfigGen, observe func(int, []byte, pb.Adoption)) (pb.Adoption, []byte) {
	cohort := sha256.New()
	adoption := zone.WorkerAdoption(config, generation, func(idx int, worker *layout.DpWorker, state zone.Adoption) {
		identity := workerIdentity(config, idx, worker)
		cohort.Write(identity[:])
		if observe != nil {
			observe(idx, identity[:], adoptionState(state))
		}
	})
	if adoption == zone.WorkersUnavailable {
		return pb.Adoption_ADOPTION_UNAVAILABLE, nil
	}
	return adoptionState(adoption), cohort.Sum(nil)
}

// Both status responses use one-byte tags for the page and its nested messages.
func statusField(size int) int { return 1 + protowire.SizeBytes(size) }

// Reserve a whole group before sampling. A group that cannot fit even on
// an empty page is unavailable; a smaller one can wait for the next page.
func (m counterSource) Reserve(left *int, policy operationPolicy, width int) (counterSource, bool) {
	if len(m.storages) > policy.CounterCells/width {
		return counterSource{publication: m.publication}, true
	}
	cost := len(m.storages) * width
	if cost > *left {
		return counterSource{}, false
	}
	*left -= cost
	return m, true
}

func (m *ModulePublisher) statusFits(size, end, total int) bool {
	completion := proto.Size(&pb.PageEnd{Complete: true})
	if end != total {
		completion = statusField(cursorOverhead + positionSize)
	}
	return statusField(size+statusField(completion)) <= m.policy.ResponseBytes
}

func (m *ModulePublisher) policyPublication(name string, accepted *pb.AcceptedVersion, token []byte) []byte {
	sum := sha256.Sum256(append(m.objectRevision(name, accepted, 0), token...))
	return sum[:]
}

// BatchGetServicePolicies samples adoption once for all requested Services.
func (m *ModulePublisher) BatchGetServicePolicies(ctx context.Context, r *pb.BatchGetServicePoliciesRequest) (*pb.BatchGetServicePoliciesResponse, error) {
	if err := m.validateRequest(r); err != nil {
		return nil, err
	}
	if len(r.Names) > min(m.policy.MaxRecords, m.policy.ScanSteps) {
		return nil, status.Error(codes.ResourceExhausted, "too many Service names")
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.release()
	g, err := m.pinPublished(ctx, false)
	if err != nil {
		return nil, err
	}
	defer g.ReleaseContext(ctx)
	if g.Gen == nil {
		return nil, status.Error(codes.Unavailable, "no published generation")
	}
	config := m.owner.Instance.Dp
	reply := &pb.BatchGetServicePoliciesResponse{TargetPublication: publicationID(config.InstanceIdx, g.Gen)}
	reply.Adoption, reply.Cohort = observeWorkers(config, g.Gen, nil)
	size := proto.Size(reply)
	for _, name := range r.Names {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		row := &pb.ServicePolicyStatus{Name: name}
		object := g.LookupObject(acceptedType, acceptedKey(pb.Kind_KIND_SERVICE, name))
		if object != nil {
			meta, ok := m.policies[object]
			record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
			token := servicePolicyToken(record)
			if !ok || (len(token) == 0) != (meta.Kind == pb.PolicyKind_POLICY_KIND_UNBOUND) || (meta.Kind == pb.PolicyKind_POLICY_KIND_RULES) != (!record.PolicyConfig.IsNil()) {
				return nil, status.Error(codes.Unavailable, "inconsistent Service policy")
			}
			snapshot, err := m.pinnedExport(g, pb.Kind_KIND_SERVICE, name)
			if err != nil {
				return nil, err
			}
			row.Accepted = snapshot.Accepted
			row.PolicyRef = proto.CloneOf(meta.Ref)
			row.Kind = meta.Kind
			row.Revision = meta.Revision
			if len(token) != 0 {
				row.PolicyToken = token
				row.PolicyPublication = m.policyPublication(name, row.Accepted, token)
				row.PolicyDigest = meta.Digest[:]
			}
		}
		size += statusField(proto.Size(row))
		if size > m.policy.ResponseBytes {
			return nil, status.Error(codes.ResourceExhausted, "Service policy response too large")
		}
		reply.Services = append(reply.Services, row)
	}
	if m.owner.Instance.Cp.CpConfigGen.Load() != g.Gen {
		return nil, pb.ErrPublicationChanged
	}
	return reply, nil
}

// GetServiceStatus reports adoption of the generation holding the Service.
//
// Native publication builds an object context for every worker, including
// idle workers. The status read must also work before delivery completes.
func (m *ModulePublisher) GetServiceStatus(
	ctx context.Context, request *pb.GetServiceStatusRequest,
) (*pb.GetServiceStatusResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.publicationStatus(ctx, pb.Kind_KIND_SERVICE, request.GetName(), request.GetCursor(), request.GetLimit())
	if err != nil {
		return nil, err
	}
	return &pb.GetServiceStatusResponse{Page: page}, nil
}

// GetModuleConfigStatus includes idle workers in the adoption decision.
func (m *ModulePublisher) GetModuleConfigStatus(ctx context.Context, request *pb.GetModuleConfigStatusRequest) (*pb.GetModuleConfigStatusResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.publicationStatus(ctx, pb.Kind_KIND_MODULE_CONFIG, request.GetName(), request.GetCursor(), request.GetLimit())
	if err != nil {
		return nil, err
	}
	return &pb.GetModuleConfigStatusResponse{Page: page}, nil
}

func (m *ModulePublisher) publicationStatus(ctx context.Context, kind pb.Kind, name string, cursor []byte, requested uint32) (*pb.PublicationStatusPage, error) {
	limit, err := m.policy.Records(requested)
	if err != nil {
		return nil, err
	}
	cursor, err = m.openCursor(statusCursor, kind, cursor, positionSize)
	if err != nil {
		return nil, err
	}
	generation, err := m.pinPublished(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	if generation.Gen == nil {
		return nil, status.Error(codes.Unavailable, "no published generation")
	}
	var accepted *pb.AcceptedVersion
	var policyToken []byte
	var rules *layout.CounterRegistry
	var counts []uint64
	var module *layout.ModuleConfig
	if kind == pb.Kind_KIND_MODULE_CONFIG {
		module, err = moduleRecord(generation, name)
		if err == nil {
			accepted = m.version(module.Incarnation[:], module.MutationToken[:])
		}
	} else {
		var snapshot *pb.SnapshotPage
		snapshot, err = m.pinnedExport(generation, kind, name)
		accepted = snapshot.GetAccepted()
		if err == nil && kind == pb.Kind_KIND_SERVICE {
			record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(acceptedType, acceptedKey(kind, name))))
			policyToken = servicePolicyToken(record)
			classifier := record.PolicyConfig.Get()
			if len(cursor) == 0 {
				state, decodeErr := pb.DecodeServiceState(snapshot.Chunk)
				if decodeErr != nil || state.Name != name || !bytes.Equal(state.PolicyToken, policyToken) || (len(state.GetPolicy().GetRules()) != 0) != (classifier != nil) {
					return nil, status.Error(codes.Unavailable, "inconsistent Service policy")
				}
			}
			if classifier != nil {
				if classifier.RulesRegistryIdx >= classifier.CpModule.RuntimeCounterRegistryCount || classifier.CpModule.RuntimeCounterRegistries.IsNil() || record.PolicyCounts.IsNil() {
					return nil, status.Error(codes.Unavailable, "missing policy counters")
				}
				entry := unsafe.Slice(classifier.CpModule.RuntimeCounterRegistries.Get(), classifier.CpModule.RuntimeCounterRegistryCount)[classifier.RulesRegistryIdx].Get()
				if entry == nil || entry.Registry.Count > classifier.TargetCount {
					return nil, status.Error(codes.Unavailable, "invalid policy registry")
				}
				rules = &entry.Registry
				counts = unsafe.Slice(record.PolicyCounts.Get(), 2*rules.Count)
			}
		}
	}
	if err != nil {
		if len(cursor) != 0 && status.Code(err) == codes.NotFound {
			return nil, status.Error(codes.Aborted, "service no longer exists")
		}
		return nil, err
	}
	revision := m.objectRevision(name, accepted, 0)
	if kind == pb.Kind_KIND_SERVICE {
		revision = m.policyPublication(name, accepted, policyToken)
	}
	config := m.owner.Instance.Dp
	count := int(config.WorkerCount)
	header := 0
	var echoes []layout.L3bEchoGroup
	if module != nil {
		header = 2 // Totals and reasons can continue independently of worker rows.
		echoes = unsafe.Slice(module.EchoGroups.Get(), module.EchoGroupCount)
	}
	// Keep traversal positions independent of runtime adoption and reachability.
	size := max(count, len(echoes), len(counts)/2)
	position, err := cursorPosition(cursor, revision, header+size)
	if err != nil {
		return nil, err
	}
	start := max(0, position-header)
	var positions []zone.ModulePosition
	needCounters := position < header || start < len(echoes)
	if module != nil {
		// One extra path distinguishes an over-budget group from a complete one.
		paths := 1
		if needCounters && count > 0 {
			paths += m.policy.CounterCells / count
		}
		positions, err = generation.NamedModulePositionsContext(ctx, "l3b", name, paths)
		if err != nil {
			return nil, status.FromContextError(err).Err()
		}
	}
	// Each position includes at most one worker and one counter group.
	stop := min(start+min(limit, m.policy.ScanSteps), size)
	publication := publicationID(config.InstanceIdx, generation.Gen)
	page := &pb.PublicationStatusPage{PolicyToken: policyToken,
		Object:        &pb.ObjectRef{Name: name, Incarnation: accepted.GetIncarnation()},
		AcceptedToken: accepted.GetToken(), TargetPublication: publication[:],
	}
	if len(policyToken) != 0 {
		page.PolicyPublication = revision
	}
	page.Adoption, page.Cohort = observeWorkers(config, generation.Gen, func(idx int, identity []byte, state pb.Adoption) {
		if idx < start || idx >= stop {
			return
		}
		worker := &pb.WorkerStatus{WorkerId: identity, Adoption: state}
		if state == pb.Adoption_ADOPTION_ADOPTED {
			worker.Publication = page.TargetPublication
		}
		page.Workers = append(page.Workers, worker)
	})
	if m.owner.Instance.Cp.CpConfigGen.Load() != generation.Gen {
		return nil, pb.ErrPublicationChanged
	}
	if module != nil && len(positions) == 0 {
		if page.Adoption == pb.Adoption_ADOPTION_ADOPTED {
			page.Adoption = pb.Adoption_ADOPTION_NOT_APPLICABLE
		} else {
			page.Adoption = pb.Adoption_ADOPTION_UNAVAILABLE
		}
		page.Workers, page.Cohort = nil, nil
	} else if page.Adoption == pb.Adoption_ADOPTION_UNAVAILABLE {
		page.Workers = nil
	}
	var counters counterSource
	left := m.policy.CounterCells
	if needCounters {
		counters = counterSource{publication: publication}
		if count > 0 && len(positions) <= left/count {
			counters = nativeCounters(generation, &module.CpModule.CounterRegistry, accepted.Incarnation, publication, "", positions)
		}
		for position < header {
			semantic, metrics := "module", []string{"rx", "tx", "drop"}
			if position == 1 {
				semantic, metrics = "module:reasons", l3bshm.ReasonNames(module)
			}
			source, fits := counters.Reserve(&left, m.policy, len(metrics))
			if !fits {
				break
			}
			page.Groups = append(page.Groups, source.Group(semantic, metrics...))
			position++
		}
	}
	workers := page.Workers
	page.Workers = nil
	used, end := proto.Size(page), start
	for position >= header && end < stop {
		var group *pb.CounterGroup
		if end < len(echoes) {
			source, fits := counters.Reserve(&left, m.policy, 1)
			if !fits {
				break
			}
			group = source.Echo(&echoes[end])
		} else if end < len(counts)/2 {
			if left == 0 {
				break
			}
			left--
			metric := shm.String(rules.Counter(uint64(end)).Name[:])
			group = &pb.CounterGroup{
				SemanticId: []byte("acl:" + metric), AccumulationId: policyToken,
				Availability: pb.Availability_AVAILABILITY_AVAILABLE, Provenance: page.PolicyPublication,
				Values: []*pb.CounterValue{{
					Metric: metric, Packets: new(atomic.LoadUint64(&counts[2*end])), Bytes: new(atomic.LoadUint64(&counts[2*end+1])),
				}},
			}
		}
		if group != nil {
			used += statusField(proto.Size(group))
		}
		if end-start < len(workers) {
			used += statusField(proto.Size(workers[end-start]))
		}
		if !m.statusFits(used, end+1, size) {
			break
		}
		if group != nil {
			page.Groups = append(page.Groups, group)
		}
		end++
		position++
	}
	page.Workers = workers[:min(len(workers), end-start)]
	page.End = &pb.PageEnd{Complete: position == header+size}
	if !page.End.Complete {
		if end == start && len(page.Groups) == 0 {
			return nil, status.Error(codes.ResourceExhausted, "publication row exceeds page budget")
		}
		page.End.NextCursor = m.positionCursor(statusCursor, kind, revision, position)
	}
	if statusField(proto.Size(page)) > m.policy.ResponseBytes {
		return nil, status.Error(codes.ResourceExhausted, "publication status exceeds page budget")
	}
	return page, nil
}

// GetVirtualServiceStatus binds continuation to the accepted configuration.
func (m *ModulePublisher) GetVirtualServiceStatus(ctx context.Context, request *pb.GetVirtualServiceStatusRequest) (*pb.GetVirtualServiceStatusResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	limit, err := m.policy.Records(request.GetLimit())
	if err != nil {
		return nil, err
	}
	cursor, err := m.openCursor(statusCursor, pb.Kind_KIND_VIRTUAL_SERVICE, request.GetCursor(), positionSize)
	if err != nil {
		return nil, err
	}
	if err := m.admit(ctx, func(wait context.Context) error { return m.state.Acquire(wait, 1) }); err != nil {
		return nil, err
	}
	stateHeld := true
	defer func() {
		if stateHeld {
			m.state.Release(1)
		}
	}()
	// A current generation does not pin retired tables.
	retained := request.Incarnation != nil && len(request.Cursor) == 0 && len(m.cleanupPages) != 0
	generation, err := m.pinPublished(ctx, retained)
	if err != nil {
		return nil, err
	}
	if retained {
		defer cpconfig.DestroyReleasedContext(ctx, m.owner.Instance, m.owner.Agent)
	}
	defer generation.ReleaseContext(ctx)
	name := request.GetName()
	if retained {
		for table, saved := range m.cleanupPages {
			if saved.Vs.Name != name || !bytes.Equal(saved.Vs.Incarnation, request.Incarnation) {
				continue
			}
			page := proto.CloneOf(saved)
			page.VsState.Cleanup.Phase = pb.CleanupPhase_CLEANUP_PHASE_READER_SAFETY
			if atomic.LoadUint64(&table.Entity.ConfigItem.Refcnt) == 0 {
				page.VsState.Cleanup.Phase = pb.CleanupPhase_CLEANUP_PHASE_RECLAMATION
			}
			if statusField(proto.Size(page)) > m.policy.ResponseBytes {
				return nil, status.Error(codes.ResourceExhausted, "cleanup status exceeds page budget")
			}
			return &pb.GetVirtualServiceStatusResponse{Page: page}, nil
		}
	}
	view, object, err := m.virtualView(generation, name)
	if err != nil {
		if len(request.GetCursor()) > 0 && status.Code(err) == codes.NotFound {
			return nil, status.Error(codes.Aborted, "service no longer exists")
		}
		return nil, err
	}
	accepted := m.version(object.Incarnation[:], object.MutationToken[:])
	if request.Incarnation != nil && !bytes.Equal(accepted.GetIncarnation(), request.GetIncarnation()) {
		if len(request.Cursor) == 0 {
			return nil, status.Error(codes.NotFound, "virtual service incarnation not found")
		}
		return nil, status.Error(codes.Aborted, "virtual service replaced")
	}
	slots, total := view.Geometry()
	revision := m.objectRevision(name, accepted, 0)
	position, err := cursorPosition(cursor, revision, 1+total)
	start := max(0, position-1)
	if err != nil {
		return nil, err
	}
	key := acceptedKey(pb.Kind_KIND_VIRTUAL_SERVICE, name)
	table := object.VirtualService.SessionTable.Get()
	front := table.Table.Head.Load()
	if front == nil || front.IndexSize != slots {
		return nil, status.Error(codes.Unavailable, "unknown session capacity")
	}
	publication := publicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen)
	adoption, cohort := observeWorkers(m.owner.Instance.Dp, generation.Gen, nil)
	if m.owner.Instance.Cp.CpConfigGen.Load() != generation.Gen {
		return nil, pb.ErrPublicationChanged
	}
	page := view.StatusPage(name, accepted, publication)
	runtime := page.VsState
	// Physical allocations include expired slots awaiting reuse. A failed
	// concurrent allocation can temporarily overshoot the capacity.
	if occupied := atomic.LoadUint32(&front.KeyCursor); occupied <= slots {
		runtime.FrontOccupiedSlots = &occupied
	}
	var retireAfter uint64
	if back := front.Next.Load(); back != nil {
		runtime.BackSlots = new(back.IndexSize)
		runtime.Cleanup = &pb.CleanupStatus{Availability: pb.Availability_AVAILABILITY_UNAVAILABLE}
		dp := m.owner.Instance.Dp
		if adoption == pb.Adoption_ADOPTION_ADOPTED && validSessionLayers(table, front, dp.WorkerCount, slots) {
			retireAfter = statemap.MaxDeadline(back)
		}
	} else if table.Table.Stale.Load() != nil {
		phase := pb.CleanupPhase_CLEANUP_PHASE_READER_SAFETY
		if atomic.LoadUint64(&table.CpObject.Entity.ConfigItem.Refcnt) == 1 ||
			atomic.LoadUint32(&table.Retirement) == objectshm.LayerFreeing {
			phase = pb.CleanupPhase_CLEANUP_PHASE_RECLAMATION
		}
		runtime.Cleanup = &pb.CleanupStatus{
			Availability: pb.Availability_AVAILABILITY_AVAILABLE,
			Phase:        phase,
			Provenance:   publication,
		}
	}
	now, err := objectshm.MonotonicMillis()
	if err != nil {
		return nil, publicationError(err)
	}
	if retireAfter > now {
		runtime.Cleanup = &pb.CleanupStatus{
			Availability: pb.Availability_AVAILABILITY_AVAILABLE,
			Phase:        pb.CleanupPhase_CLEANUP_PHASE_EXPIRY,
			Provenance:   publication,
		}
	}
	// Input expiry invalidates readiness before the published ring changes.
	published := m.adaptive[name]
	if view == m.publishingView {
		published = m.publishingWLC
		if !published.MatchesRecord(object) {
			published = nil
		}
	} else if !published.Matches(object, m.selectors[name]) {
		published = nil
	}
	result := published
	if result != nil && (result.Pending != nil || !result.MatchesInput(view, now) ||
		adoption == pb.Adoption_ADOPTION_UNAVAILABLE || !validSessionLayers(table, front, m.owner.Instance.Dp.WorkerCount, slots) ||
		sampleIndex(generation.Gen, object, nil) == 0 || !result.MatchesCohort(cohort)) {
		result = nil
	}
	result.SetReadiness(runtime, view.SelectionActive(now), adoption)
	stateHeld = false
	m.state.Release(1)
	left := m.policy.CounterCells
	counters := counterSource{publication: publication}
	if generation.Gen.ConfigGenEctxCount <= uint64(left) {
		counters = nativeCounters(generation, &object.CpObject.CounterRegistry, accepted.Incarnation, publication, key, nil)
	}
	if position == 0 {
		metrics := objectshm.ServiceMetrics()
		source, _ := counters.Reserve(&left, m.policy, len(metrics))
		page.Groups = append(page.Groups, source.Group("vs", metrics...))
	}
	end, used := start, proto.Size(page)
	for end < total && end-start < min(limit, m.policy.ScanSteps) {
		source, fits := counters.Reserve(&left, m.policy, len(realMetrics))
		if !fits {
			break
		}
		row := view.RealStatus(end, now, publication, published)
		group := source.Real(row.Real)
		used += statusField(proto.Size(row)) + statusField(proto.Size(group))
		if !m.statusFits(used, end+1, total) {
			break
		}
		page.Reals = append(page.Reals, row)
		page.Groups = append(page.Groups, group)
		end++
	}
	page.End = &pb.PageEnd{Complete: end == total}
	if !page.End.Complete {
		if end == start && len(page.Groups) == 0 {
			return nil, status.Error(codes.ResourceExhausted, "real status exceeds page budget")
		}
		page.End.NextCursor = m.positionCursor(statusCursor, pb.Kind_KIND_VIRTUAL_SERVICE, revision, 1+end)
	}
	if statusField(proto.Size(page)) > m.policy.ResponseBytes {
		return nil, status.Error(codes.ResourceExhausted, "virtual service status exceeds page budget")
	}
	return &pb.GetVirtualServiceStatusResponse{Page: page}, nil
}

func (m *virtualView) Geometry() (uint32, int) { return m.slots, len(m.states) }

func (m *virtualView) AcceptsInput(input [32]byte, now uint64) bool {
	return m.input == input && (m.inputUntil == 0 || now < m.inputUntil)
}

func (m *virtualView) SelectionActive(now uint64) bool { return m.selectionUntil > now }

func (m *adaptiveState) MatchesCohort(cohort []byte) bool {
	return m.weights == nil || bytes.Equal(m.cohort, cohort)
}

func (m *adaptiveState) SelectorWeight(real *pb.RealRef, configured uint32) uint32 {
	if m != nil && m.weights != nil {
		return m.weights[selectorIdentity(real)]
	}
	return min(configured, 100)
}

func (m *virtualView) StatusPage(name string, accepted *pb.AcceptedVersion, publication []byte) *pb.VsStatusPage {
	runtime := &pb.VsRuntime{Publication: publication, FrontSlots: m.slots,
		Cleanup: &pb.CleanupStatus{Availability: pb.Availability_AVAILABILITY_NOT_APPLICABLE},
		Wlc:     &pb.WlcStatus{Mode: m.scheduler, Availability: pb.Availability_AVAILABILITY_NOT_APPLICABLE}}
	return &pb.VsStatusPage{Vs: &pb.ObjectRef{Name: name, Incarnation: accepted.GetIncarnation()}, Parent: proto.CloneOf(m.parent), AcceptedToken: accepted.GetToken(), VsState: runtime}
}

func (m *virtualView) RealStatus(idx int, now uint64, publication []byte, result *adaptiveState) *pb.RealRuntime {
	state := m.states[idx]
	deadline := m.deadlines[idx]
	healthy := deadline > now
	enabled := healthy && *state.AdminEnabled
	weight := uint32(0)
	if enabled {
		weight = state.ConfiguredWeight
	}
	row := &pb.RealRuntime{Real: proto.CloneOf(state.Real), AdminEnabled: *state.AdminEnabled, Health: pb.Availability_AVAILABILITY_AVAILABLE, HealthEligible: &healthy, EffectiveEnabled: &enabled, ConfiguredWeight: state.ConfiguredWeight, SelectorWeight: &weight, Publication: publication}
	if m.scheduler == pb.Scheduler_SCHEDULER_WLC {
		if result == nil {
			row.SelectorWeight = nil
		} else if enabled {
			weight = result.SelectorWeight(state.Real, weight)
		}
	}
	if healthy {
		row.DeadlineMs = &deadline
	}
	return row
}

func (m *adaptiveState) SetReadiness(runtime *pb.VsRuntime, selection bool, adoption pb.Adoption) {
	publication := runtime.Publication
	adopted := adoption == pb.Adoption_ADOPTION_ADOPTED
	ready := func(scope pb.ReadinessScope, value bool) {
		runtime.Readiness = append(runtime.Readiness, &pb.ReadinessGroup{Scope: scope, Availability: pb.Availability_AVAILABILITY_AVAILABLE, Ready: &value, Provenance: publication})
	}
	ready(pb.ReadinessScope_READINESS_SCOPE_SELECTION, selection)
	ready(pb.ReadinessScope_READINESS_SCOPE_SESSION, true)
	if adoption == pb.Adoption_ADOPTION_UNAVAILABLE {
		runtime.Readiness = append(runtime.Readiness, &pb.ReadinessGroup{
			Scope:        pb.ReadinessScope_READINESS_SCOPE_PUBLICATION,
			Availability: pb.Availability_AVAILABILITY_UNAVAILABLE,
		})
	} else {
		ready(pb.ReadinessScope_READINESS_SCOPE_PUBLICATION, adopted)
	}
	adaptive := runtime.Wlc.Mode == pb.Scheduler_SCHEDULER_WLC
	applicable := m != nil && m.weights != nil
	wlcReady := applicable && !m.activationFailed && adopted
	if wlcReady && m.FailedTicket != 0 {
		slots := unsafe.Slice(m.record.Samples.Get(), m.record.SampleCount)
		for idx := range slots {
			if atomic.LoadUint64(&slots[idx].Ticket) == m.FailedTicket+1 {
				wlcReady = false
				break
			}
		}
	}
	if adaptive {
		runtime.Wlc.Availability = pb.Availability_AVAILABILITY_UNAVAILABLE
		if m != nil {
			freshness := pb.WlcFreshness_WLC_FRESHNESS_FALLBACK
			if applicable {
				freshness = pb.WlcFreshness_WLC_FRESHNESS_FRESH
				if m.invalid > 0 || m.activationFailed {
					freshness = pb.WlcFreshness_WLC_FRESHNESS_DEGRADED
				}
			}
			runtime.Wlc = &pb.WlcStatus{Availability: pb.Availability_AVAILABILITY_AVAILABLE, Mode: runtime.Wlc.Mode, Freshness: freshness, Applicable: &applicable, SampleId: bytes.Clone(m.sample), ConfirmationId: bytes.Clone(m.confirmation), InputPublication: bytes.Clone(m.inputPublication), ResultPublication: bytes.Clone(m.publication), Cohort: bytes.Clone(m.cohort), Adoption: adoption}
		}
		ready(pb.ReadinessScope_READINESS_SCOPE_WLC, wlcReady)
	}
	ready(pb.ReadinessScope_READINESS_SCOPE_SERVING, selection && adopted && (!adaptive || wlcReady))
}
