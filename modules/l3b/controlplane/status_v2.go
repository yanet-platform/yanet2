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
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func publicationID(instance uint32, generation *layout.CpConfigGen) []byte {
	return publicationDigest(instance, generation.CounterEpochsExhausted, generation.Gen)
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

func observeWorkers(config *layout.DpConfig, generation *layout.CpConfigGen, observe func(int, []byte, pb.Adoption)) (pb.Adoption, []byte) {
	cohort := sha256.New()
	adoption := workerAdoption(config, generation, func(idx int, worker *layout.DpWorker, state pb.Adoption) {
		identity := workerIdentity(config, idx, worker)
		cohort.Write(identity[:])
		if observe != nil {
			observe(idx, identity[:], state)
		}
	})
	if adoption == pb.Adoption_ADOPTION_UNAVAILABLE {
		return adoption, nil
	}
	return adoption, cohort.Sum(nil)
}

// Both status responses use one-byte tags for the page and its nested messages.
func statusField(size int) int { return 1 + protowire.SizeBytes(size) }

// Reserve a whole group before sampling. A group that cannot fit even on
// an empty page is unavailable; a smaller one can wait for the next page.
func (m operationPolicy) reserveCounters(left *int, source counterSource, width int) (counterSource, bool) {
	if len(source.storages) > m.CounterCells/width {
		return counterSource{publication: source.publication}, true
	}
	cost := len(source.storages) * width
	if cost > *left {
		return counterSource{}, false
	}
	*left -= cost
	return source, true
}

func (m *ModulePublisher) statusFits(size, end, total int) bool {
	completion := proto.Size(&pb.PageEnd{Complete: true})
	if end != total {
		completion = statusField(cursorOverhead + positionSize)
	}
	return statusField(size+statusField(completion)) <= m.policy.ResponseBytes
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
	page, err := m.publicationStatus(pb.Kind_KIND_SERVICE, request.GetName(), request.GetCursor(), request.GetLimit())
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
	page, err := m.publicationStatus(pb.Kind_KIND_MODULE_CONFIG, request.GetName(), request.GetCursor(), request.GetLimit())
	if err != nil {
		return nil, err
	}
	return &pb.GetModuleConfigStatusResponse{Page: page}, nil
}

func (m *ModulePublisher) publicationStatus(kind pb.Kind, name string, cursor []byte, requested uint32) (*pb.PublicationStatusPage, error) {
	limit, err := m.policy.records(requested)
	if err != nil {
		return nil, err
	}
	cursor, err = m.openCursor(statusCursor, kind, cursor, positionSize)
	if err != nil {
		return nil, err
	}
	generation, err := m.pinPublished(false)
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	if generation.Gen == nil {
		return nil, status.Error(codes.Unavailable, "no published generation")
	}
	var accepted *pb.AcceptedVersion
	var module *layout.ModuleConfig
	if kind == pb.Kind_KIND_MODULE_CONFIG {
		module, err = moduleRecord(generation, name)
		if err == nil {
			accepted = m.version(module.Incarnation[:], module.MutationToken[:])
		}
	} else {
		var snapshot *pb.SnapshotPage
		snapshot, err = m.acceptedPage(generation, kind, name)
		accepted = snapshot.GetAccepted()
	}
	if err != nil {
		if len(cursor) != 0 && status.Code(err) == codes.NotFound {
			return nil, status.Error(codes.Aborted, "service no longer exists")
		}
		return nil, err
	}
	revision := m.objectRevision(name, accepted, 0)
	config := m.owner.Instance.Dp
	count := int(config.WorkerCount)
	header := 0
	var echoes []layout.L3bEchoGroup
	if module != nil {
		header = 2 // Totals and reasons can continue independently of worker rows.
		echoes = unsafe.Slice(module.EchoGroups.Get(), module.EchoGroupCount)
	}
	// Keep traversal positions independent of runtime adoption and reachability.
	size := max(count, len(echoes))
	position, err := cursorPosition(cursor, revision, header+size)
	if err != nil {
		return nil, err
	}
	start := max(0, position-header)
	var positions []zone.ModulePosition
	active, known := true, true
	needCounters := position < header || start < len(echoes)
	if needCounters {
		positions, known = cpconfig.BoundedModulePositions(generation, "l3b", name, uint64(m.policy.CounterCells), false)
		active = len(positions) != 0
	} else if module != nil {
		active, known = cpconfig.ModuleParticipation(generation, "l3b", name, uint64(m.policy.CounterCells))
	}
	// Each position includes at most one worker and one Echo counter group.
	stop := min(start+min(limit, m.policy.ScanSteps), size)
	publication := publicationID(config.InstanceIdx, generation.Gen)
	page := &pb.PublicationStatusPage{
		Object:        &pb.ObjectRef{Name: name, Incarnation: accepted.GetIncarnation()},
		AcceptedToken: accepted.GetToken(), TargetPublication: publication[:],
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
	if !active {
		if known && page.Adoption == pb.Adoption_ADOPTION_ADOPTED {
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
		counters.publication = publication
		if count > 0 && len(positions) <= left/count {
			counters = nativeCounters(generation, &module.CpModule.CounterRegistry, accepted.Incarnation, publication, "", positions)
		}
		for position < header {
			semantic, metrics := "module", []string{"rx", "tx", "drop"}
			if position == 1 {
				semantic, metrics = "module:reasons", l3bshm.ReasonNames(module)
			}
			source, fits := m.policy.reserveCounters(&left, counters, len(metrics))
			if !fits {
				break
			}
			page.Groups = append(page.Groups, source.group(semantic, metrics...))
			position++
		}
	}
	workers := page.Workers
	page.Workers = nil
	used, end := proto.Size(page), start
	for position >= header && end < stop {
		var group *pb.CounterGroup
		if end < len(echoes) {
			source, fits := m.policy.reserveCounters(&left, counters, 1)
			if !fits {
				break
			}
			group = source.echo(&echoes[end])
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
	if m.owner.Instance.Cp.CpConfigGen.Load() != generation.Gen {
		return nil, pb.ErrPublicationChanged
	}
	return page, nil
}

// GetVirtualServiceStatus binds continuation to the accepted configuration.
func (m *ModulePublisher) GetVirtualServiceStatus(ctx context.Context, request *pb.GetVirtualServiceStatusRequest) (*pb.GetVirtualServiceStatusResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	limit, err := m.policy.records(request.GetLimit())
	if err != nil {
		return nil, err
	}
	cursor, err := m.openCursor(statusCursor, pb.Kind_KIND_VIRTUAL_SERVICE, request.GetCursor(), positionSize)
	if err != nil {
		return nil, err
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Release(1)
	generation, err := m.pinPublished(false)
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	name := request.GetName()
	view, object, err := m.virtualView(generation, name)
	if err != nil {
		if len(request.GetCursor()) > 0 && status.Code(err) == codes.NotFound {
			return nil, status.Error(codes.Aborted, "service no longer exists")
		}
		return nil, err
	}
	accepted := m.version(object.Incarnation[:], object.MutationToken[:])
	if request.Incarnation != nil && !bytes.Equal(accepted.GetIncarnation(), request.GetIncarnation()) {
		return nil, status.Error(codes.Aborted, "virtual service replaced")
	}
	slots, states := view.slots, view.states
	revision := m.objectRevision(name, accepted, 0)
	position, err := cursorPosition(cursor, revision, 1+len(states))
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
	now, err := objectshm.MonotonicMillis()
	if err != nil {
		return nil, publicationError(err)
	}
	adoption, cohort := observeWorkers(m.owner.Instance.Dp, generation.Gen, nil)
	result := m.adaptive[name]
	if result != nil && (!result.matches(object, m.selectors[name]) || result.input != view.input || (view.inputUntil != 0 && now >= view.inputUntil) ||
		adoption == pb.Adoption_ADOPTION_UNAVAILABLE || !validSessionLayers(table, front, m.owner.Instance.Dp.WorkerCount, slots) ||
		sampleIndex(generation.Gen, object, nil) == 0 || (result.weights != nil && !bytes.Equal(result.cohort, cohort))) {
		result = nil
	}
	runtime := &pb.VsRuntime{Publication: publication, FrontSlots: slots, HealthActivationId: bytes.Clone(view.activation),
		Cleanup: &pb.CleanupStatus{Availability: pb.Availability_AVAILABILITY_NOT_APPLICABLE},
		Wlc:     &pb.WlcStatus{Mode: view.scheduler, Availability: pb.Availability_AVAILABILITY_NOT_APPLICABLE}}
	// Physical allocations include expired slots awaiting reuse. A failed
	// concurrent allocation can temporarily overshoot the capacity.
	if occupied := atomic.LoadUint32(&front.KeyCursor); occupied <= slots {
		runtime.FrontOccupiedSlots = &occupied
	}
	if back := front.Next.Load(); back != nil {
		runtime.BackSlots = new(back.IndexSize)
	}
	page := &pb.VsStatusPage{Vs: &pb.ObjectRef{Name: name, Incarnation: accepted.GetIncarnation()}, Parent: proto.CloneOf(view.parent), AcceptedToken: accepted.GetToken(), VsState: runtime}
	left := m.policy.CounterCells
	counters := counterSource{publication: publication}
	if generation.Gen.ConfigGenEctxCount <= uint64(left) {
		counters = nativeCounters(generation, &object.CpObject.CounterRegistry, accepted.Incarnation, publication, key, nil)
	}
	if position == 0 {
		metrics := objectshm.ServiceMetrics()
		source, _ := m.policy.reserveCounters(&left, counters, len(metrics))
		page.Groups = append(page.Groups, source.group("vs", metrics...))
	}
	selection := view.selectionUntil > now
	setReadiness(runtime, result, selection, adoption)
	end, used := start, proto.Size(page)
	for end < len(states) && end-start < min(limit, m.policy.ScanSteps) {
		source, fits := m.policy.reserveCounters(&left, counters, len(realMetrics))
		if !fits {
			break
		}
		state := states[end]
		deadline := view.deadlines[end]
		healthy := deadline > now
		enabled := healthy && *state.AdminEnabled
		weight := uint32(0)
		if enabled {
			weight = state.ConfiguredWeight
		}
		if view.scheduler == pb.Scheduler_SCHEDULER_WLC {
			weight = min(weight, 100)
			if result != nil && result.weights != nil {
				weight = result.weights[selectorIdentity(state.Real)]
			}
		}
		row := &pb.RealRuntime{Real: proto.CloneOf(state.Real), AdminEnabled: *state.AdminEnabled, Health: pb.Availability_AVAILABILITY_AVAILABLE, HealthEligible: &healthy, EffectiveEnabled: &enabled, ConfiguredWeight: state.ConfiguredWeight, SelectorWeight: &weight, Publication: publication}
		if healthy {
			row.DeadlineMs = &deadline
		}
		row.Quorum = m.health[name].quorum(endpoint(row.Real.Key), view.activation, now)
		group := source.real(row.Real)
		used += statusField(proto.Size(row)) + statusField(proto.Size(group))
		if !m.statusFits(used, end+1, len(states)) {
			break
		}
		page.Reals = append(page.Reals, row)
		page.Groups = append(page.Groups, group)
		end++
	}
	page.End = &pb.PageEnd{Complete: end == len(states)}
	if !page.End.Complete {
		if end == start && len(page.Groups) == 0 {
			return nil, status.Error(codes.ResourceExhausted, "real status exceeds page budget")
		}
		page.End.NextCursor = m.positionCursor(statusCursor, pb.Kind_KIND_VIRTUAL_SERVICE, revision, 1+end)
	}
	if statusField(proto.Size(page)) > m.policy.ResponseBytes {
		return nil, status.Error(codes.ResourceExhausted, "virtual service status exceeds page budget")
	}
	if m.owner.Instance.Cp.CpConfigGen.Load() != generation.Gen {
		return nil, pb.ErrPublicationChanged
	}
	return &pb.GetVirtualServiceStatusResponse{Page: page}, nil
}

func setReadiness(runtime *pb.VsRuntime, result *adaptiveState, selection bool, adoption pb.Adoption) {
	publication := runtime.Publication
	adopted := adoption == pb.Adoption_ADOPTION_ADOPTED
	ready := func(scope pb.ReadinessScope, value bool) {
		runtime.Readiness = append(runtime.Readiness, &pb.ReadinessGroup{Scope: scope, Availability: pb.Availability_AVAILABILITY_AVAILABLE, Ready: &value, Provenance: publication})
	}
	ready(pb.ReadinessScope_READINESS_SCOPE_SELECTION, selection)
	ready(pb.ReadinessScope_READINESS_SCOPE_SESSION, true)
	ready(pb.ReadinessScope_READINESS_SCOPE_PUBLICATION, adopted)
	adaptive := runtime.Wlc.Mode == pb.Scheduler_SCHEDULER_WLC
	applicable := result != nil && result.weights != nil
	wlcReady := applicable && !result.activationFailed && adopted
	if adaptive {
		runtime.Wlc.Availability = pb.Availability_AVAILABILITY_UNAVAILABLE
		if result != nil {
			freshness := pb.WlcFreshness_WLC_FRESHNESS_FALLBACK
			if applicable {
				freshness = pb.WlcFreshness_WLC_FRESHNESS_FRESH
				if result.invalid > 0 || result.activationFailed {
					freshness = pb.WlcFreshness_WLC_FRESHNESS_DEGRADED
				}
			}
			runtime.Wlc = &pb.WlcStatus{Availability: pb.Availability_AVAILABILITY_AVAILABLE, Mode: runtime.Wlc.Mode, Freshness: freshness, Applicable: &applicable, SampleId: bytes.Clone(result.sample), ConfirmationId: bytes.Clone(result.confirmation), InputPublication: bytes.Clone(result.inputPublication), ResultPublication: bytes.Clone(result.publication), Cohort: bytes.Clone(result.cohort), Adoption: adoption}
		}
		ready(pb.ReadinessScope_READINESS_SCOPE_WLC, wlcReady)
	}
	ready(pb.ReadinessScope_READINESS_SCOPE_SERVING, selection && adopted && (!adaptive || wlcReady))
}
