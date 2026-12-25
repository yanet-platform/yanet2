package l3boperator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"

	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

type PolicyCheck func(ServingTarget, map[string]bool, []byte) error

// One module and its complete set of contributing VSes for the VIP.
type ServingTarget struct {
	bindings    int
	CheckPolicy PolicyCheck
	Module      *pb.ObjectRef
	ModuleToken []byte
	Publication []byte
	Services    []ServingVS
}

type ServingVS struct {
	Ref        *pb.ObjectRef
	Parent     *pb.ObjectRef
	Token      []byte
	Activation []byte
	Scheduler  pb.Scheduler
	Reals      []*pb.RealRef
	beforeBind bool
}

var ErrIncomplete = errors.New("incomplete or inconsistent serving evidence")
var errIncomplete = ErrIncomplete
var errModuleChanged = fmt.Errorf("module token changed: %w", errIncomplete)
var errPublicationChanged = fmt.Errorf("publication changed: %w", errIncomplete)

func (m *ServingVS) MarkBeforeBind() { m.beforeBind = true }

// CheckServing returns a local health deadline in the CP clock domain. The caller
// separately checks intent, VIP admission, quorum and the announcement lease.
func CheckServing(ctx context.Context, client pb.L3BServiceClient, target ServingTarget, nowMS func() uint64) (uint64, error) {
	return checkServing(ctx, client, target, nowMS, nil)
}

func checkServing(ctx context.Context, client pb.L3BServiceClient, target ServingTarget, nowMS func() uint64, observe func(ServingVS, *pb.RealRuntime) error) (uint64, error) {
	if target.Module == nil || target.Module.Validate() != nil || len(target.ModuleToken) == 0 ||
		len(target.Publication) == 0 || len(target.Services) == 0 || nowMS == nil {
		return 0, errIncomplete
	}
	workers, cohort, err := target.ReadWorkers(ctx, client)
	if err != nil {
		return 0, fmt.Errorf("initial worker status: %w", err)
	}
	until := ^uint64(0)
	seen := map[string]bool{}
	for _, vs := range target.Services {
		if seen[vs.Ref.GetName()] {
			return 0, errIncomplete
		}
		seen[vs.Ref.GetName()] = true
		deadline, err := vs.ReadReals(ctx, client, target.Publication, cohort, observe)
		if err != nil {
			return 0, fmt.Errorf("real status for %s: %w", vs.Ref.GetName(), err)
		}
		until = min(until, deadline)
	}
	last, current, err := target.ReadWorkers(ctx, client)
	if err != nil {
		return 0, fmt.Errorf("final worker status: %w", err)
	}
	if !maps.Equal(last, workers) || !bytes.Equal(current, cohort) || (until != 0 && nowMS() >= until) || ctx.Err() != nil {
		return 0, errIncomplete
	}
	if target.CheckPolicy != nil {
		if err := target.CheckPolicy(target, last, current); err != nil {
			return 0, fmt.Errorf("service policy: %w", err)
		}
		if ctx.Err() != nil || (until != 0 && nowMS() >= until) {
			return 0, errIncomplete
		}
	}
	return until, nil
}

// Module counters can span one page per binding, even without worker rows.
const defaultPageBudget = 65_536
const maxCursorBytes = 1024

func statusPages(budget int, read func([]byte) (*pb.PageEnd, error)) error {
	return scanStatusPages(budget, nil, read)
}

func scanStatusPages(budget int, done func() bool, read func([]byte) (*pb.PageEnd, error)) error {
	seen := map[string]bool{}
	var cursor []byte
	for len(seen) < budget {
		end, err := read(cursor)
		if err != nil {
			return err
		}
		cursor = end.GetNextCursor()
		if end == nil || end.Complete != (len(cursor) == 0) || len(cursor) > maxCursorBytes || seen[string(cursor)] {
			return errIncomplete
		}
		if end.Complete || (done != nil && done()) {
			return nil
		}
		seen[string(cursor)] = true
	}
	return errIncomplete
}

func (m ServingTarget) ReadWorkers(ctx context.Context, client pb.L3BServiceClient) (map[string]bool, []byte, error) {
	workers := map[string]bool{}
	var cohort []byte
	err := statusPages(max(defaultPageBudget, m.bindings+2), func(cursor []byte) (*pb.PageEnd, error) {
		reply, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{
			Name:   m.Module.Name,
			Cursor: cursor,
		})
		if err != nil {
			return nil, err
		}
		p := reply.GetPage()
		if proto.Equal(p.GetObject(), m.Module) && len(p.GetAcceptedToken()) != 0 && !bytes.Equal(p.AcceptedToken, m.ModuleToken) {
			return nil, errModuleChanged
		}
		if proto.Equal(p.GetObject(), m.Module) && bytes.Equal(p.GetAcceptedToken(), m.ModuleToken) && len(p.GetTargetPublication()) != 0 &&
			(p.Adoption == pb.Adoption_ADOPTION_PENDING && len(p.Cohort) != 0 || p.Adoption == pb.Adoption_ADOPTION_ADOPTED && !bytes.Equal(p.TargetPublication, m.Publication)) {
			return nil, errPublicationChanged
		}
		if p == nil || !proto.Equal(p.Object, m.Module) || !bytes.Equal(p.AcceptedToken, m.ModuleToken) ||
			!bytes.Equal(p.TargetPublication, m.Publication) || p.Adoption != pb.Adoption_ADOPTION_ADOPTED ||
			len(p.Cohort) == 0 || (cohort != nil && !bytes.Equal(cohort, p.Cohort)) {
			return nil, fmt.Errorf("module adoption %s: %w", p.GetAdoption(), errIncomplete)
		}
		cohort = p.Cohort
		for _, worker := range p.Workers {
			id := string(worker.GetWorkerId())
			if id == "" || workers[id] || worker.Adoption != pb.Adoption_ADOPTION_ADOPTED || !bytes.Equal(worker.Publication, m.Publication) {
				return nil, errIncomplete
			}
			workers[id] = true
		}
		return p.End, nil
	})
	if err == nil && len(workers) == 0 {
		err = errIncomplete
	}
	return workers, cohort, err
}

func (m ServingVS) ReadReals(ctx context.Context, client pb.L3BServiceClient, publication, cohort []byte, observe func(ServingVS, *pb.RealRuntime) error) (uint64, error) {
	if m.Ref == nil || m.Ref.Validate() != nil || m.Parent == nil || m.Parent.Validate() != nil || len(m.Token) == 0 || len(m.Activation) == 0 {
		return 0, errIncomplete
	}
	remaining := map[string]*pb.RealRef{}
	for _, ref := range m.Reals {
		id := string(ref.GetIncarnation())
		if id == "" || remaining[id] != nil || ref.Validate() != nil {
			return 0, errIncomplete
		}
		remaining[id] = ref
	}
	var until uint64
	var applied *pb.WlcStatus
	selectable := true
	// The first page may contain only the VS counters.
	err := statusPages(max(4096, len(remaining)+1), func(cursor []byte) (*pb.PageEnd, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reply, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{
			Name:        m.Ref.Name,
			Incarnation: m.Ref.Incarnation,
			Cursor:      cursor,
		})
		if err != nil {
			return nil, err
		}
		p := reply.GetPage()
		if proto.Equal(p.GetVs(), m.Ref) && bytes.Equal(p.GetAcceptedToken(), m.Token) && len(p.GetVsState().GetPublication()) != 0 && !bytes.Equal(p.VsState.Publication, publication) {
			return nil, errPublicationChanged
		}
		if p == nil || !proto.Equal(p.Vs, m.Ref) || !proto.Equal(p.Parent, m.Parent) || !bytes.Equal(p.AcceptedToken, m.Token) ||
			!m.ready(p.VsState, publication, cohort, &selectable) {
			return nil, errIncomplete
		}
		if m.Scheduler == pb.Scheduler_SCHEDULER_WLC {
			// Confirming equal weights changes the sample but neither publication.
			result := p.VsState.Wlc
			if applied != nil && (!bytes.Equal(applied.InputPublication, result.InputPublication) ||
				!bytes.Equal(applied.ResultPublication, result.ResultPublication)) {
				return nil, errIncomplete
			}
			applied = result
		}
		for _, real := range p.Reals {
			id := string(real.GetReal().GetIncarnation())
			if remaining[id] == nil || !proto.Equal(remaining[id], real.Real) || !bytes.Equal(real.Publication, publication) {
				return nil, errIncomplete
			}
			delete(remaining, id)
			if observe != nil {
				if err := observe(m, real); err != nil {
					return nil, err
				}
			}
			if real.Health == pb.Availability_AVAILABILITY_AVAILABLE && real.AdminEnabled && real.GetHealthEligible() &&
				real.GetEffectiveEnabled() && real.GetSelectorWeight() > 0 {
				until = max(until, real.GetDeadlineMs())
			}
		}
		return p.End, nil
	})
	if err != nil {
		return 0, err
	}
	if len(remaining) != 0 {
		return 0, errIncomplete
	}
	// A complete negative observation must update quorum even without a selector.
	if !selectable || until == 0 {
		if observe != nil {
			return 0, nil
		}
		return 0, errIncomplete
	}
	return until, nil
}

func (m ServingVS) ready(s *pb.VsRuntime, publication, cohort []byte, selectable *bool) bool {
	if s == nil || !bytes.Equal(s.Publication, publication) || !bytes.Equal(s.HealthActivationId, m.Activation) ||
		s.Wlc == nil || s.Wlc.Mode != m.Scheduler {
		return false
	}
	// An unlinked WLC service cannot collect a sample until it is bound.
	waiting := m.beforeBind && m.Scheduler == pb.Scheduler_SCHEDULER_WLC &&
		s.Wlc.Availability == pb.Availability_AVAILABILITY_UNAVAILABLE
	wlcUnready := false
	seen := map[pb.ReadinessScope]bool{}
	for _, g := range s.Readiness {
		if g == nil || seen[g.Scope] || g.Availability != pb.Availability_AVAILABILITY_AVAILABLE || g.Ready == nil || !bytes.Equal(g.Provenance, publication) {
			return false
		}
		if waiting && (g.Scope == pb.ReadinessScope_READINESS_SCOPE_WLC || g.Scope == pb.ReadinessScope_READINESS_SCOPE_SERVING) {
			if g.GetReady() {
				return false
			}
		} else if !m.beforeBind && m.Scheduler == pb.Scheduler_SCHEDULER_WLC && g.Scope == pb.ReadinessScope_READINESS_SCOPE_WLC && !g.GetReady() {
			// A bound fallback still supplies health observations for hysteresis.
			wlcUnready = true
			*selectable = false
		} else if !g.GetReady() {
			if g.Scope != pb.ReadinessScope_READINESS_SCOPE_SELECTION && g.Scope != pb.ReadinessScope_READINESS_SCOPE_SERVING {
				return false
			}
			*selectable = false
		}
		seen[g.Scope] = true
	}
	if !seen[pb.ReadinessScope_READINESS_SCOPE_SELECTION] || !seen[pb.ReadinessScope_READINESS_SCOPE_SESSION] ||
		!seen[pb.ReadinessScope_READINESS_SCOPE_PUBLICATION] || !seen[pb.ReadinessScope_READINESS_SCOPE_SERVING] {
		return false
	}
	switch m.Scheduler {
	case pb.Scheduler_SCHEDULER_HASH, pb.Scheduler_SCHEDULER_WRR:
		return true
	case pb.Scheduler_SCHEDULER_WLC:
		if waiting || wlcUnready {
			return seen[pb.ReadinessScope_READINESS_SCOPE_WLC]
		}
		// A retained result can predate the current publication. Only an
		// unchanged result carries a separate confirmation.
		result := s.Wlc
		return seen[pb.ReadinessScope_READINESS_SCOPE_WLC] && result.Availability == pb.Availability_AVAILABILITY_AVAILABLE &&
			result.GetApplicable() && result.Adoption == pb.Adoption_ADOPTION_ADOPTED && bytes.Equal(result.Cohort, cohort) &&
			(result.Freshness == pb.WlcFreshness_WLC_FRESHNESS_FRESH || result.Freshness == pb.WlcFreshness_WLC_FRESHNESS_DEGRADED) &&
			len(result.SampleId) != 0 && len(result.InputPublication) != 0 && len(result.ResultPublication) != 0
	default:
		return false
	}
}
