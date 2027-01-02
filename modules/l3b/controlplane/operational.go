package l3b

import (
	"bytes"
	"context"
	"maps"
	"math"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

type realInput struct {
	State          *pb.RealServerStateT
	WorkerDeadline uint64
}

func (m *virtualView) CreatedStates(previous *virtualView) []*pb.RealServerStateT {
	var rows []*pb.RealServerStateT
	for _, idx := range m.order {
		id := string(m.States[idx].Real.Incarnation)
		if previous == nil || previous.Inputs[id].State == nil {
			rows = append(rows, pb.Clone(m.Inputs[id].State, pb.GetRootAsRealServerState))
		}
	}
	return rows
}

// ListRealServerStates pins topology across pages, allowing newer probe results.
func (m *ModulePublisher) ListRealServerStates(ctx context.Context, req *pb.ListRealServerStatesRequestT) (*pb.ListRealServerStatesResponseT, error) {
	if err := m.validateRequest(req); err != nil {
		return nil, err
	}
	limit, err := m.policy.Records(req.Limit)
	if err != nil {
		return nil, err
	}
	cursor, err := m.openCursor(realCursor, pb.KindVirtualService, req.Cursor, positionSize)
	if err != nil {
		return nil, err
	}
	wait, cancel := context.WithTimeout(ctx, m.policy.AdmissionWait)
	defer cancel()
	if err := m.state.Acquire(wait, 1); err != nil {
		return nil, admissionError(ctx)
	}
	defer m.state.Release(1)
	gen, err := m.pinPublished(wait, false)
	if err != nil {
		if wait.Err() != nil {
			return nil, admissionError(ctx)
		}
		return nil, err
	}
	defer gen.ReleaseContext(wait)
	view, _, err := m.virtualView(gen, req.Vs.Name)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(req.Vs.Incarnation, view.Incarnation[:]) {
		return nil, status.Error(codes.Aborted, "virtual service replaced")
	}
	pos, err := cursorPosition(cursor, view.Revision[:], len(view.States))
	if err != nil {
		return nil, err
	}
	resp := &pb.ListRealServerStatesResponseT{End: &pb.PageEndT{}}
	remaining := m.policy.ResponseBytes - cursorOverhead - positionSize - 16
	for pos < len(view.States) && len(resp.States) < min(limit, m.policy.ScanSteps) {
		row := view.Inputs[string(view.States[pos].Real.Incarnation)].State
		remaining -= statusField(pb.Size(row))
		if remaining < 0 {
			if len(resp.States) == 0 {
				return nil, status.Error(codes.ResourceExhausted, "real state exceeds page budget")
			}
			break
		}
		resp.States = append(resp.States, pb.Clone(row, pb.GetRootAsRealServerState))
		pos++
	}
	resp.End.Complete = pos == len(view.States)
	if !resp.End.Complete {
		resp.End.NextCursor = m.positionCursor(realCursor, pb.KindVirtualService, view.Revision[:], pos)
	}
	return resp, nil
}

func realFailure(err error) *pb.RealServerErrorT {
	return &pb.RealServerErrorT{Code: int32(status.Code(err)), Reason: status.Convert(err).Message()}
}

// BatchUpdateRealServerState commits independent groups in request order.
func (m *ModulePublisher) BatchUpdateRealServerState(ctx context.Context, req *pb.BatchUpdateRealServerStateRequestT) (*pb.BatchUpdateRealServerStateResponseT, error) {
	if err := m.validateRequest(req); err != nil {
		return nil, err
	}
	resp := &pb.BatchUpdateRealServerStateResponseT{}
	for _, group := range req.Groups {
		result := &pb.RealServerUpdateResultT{Vs: group.Vs}
		for _, target := range group.Targets {
			if target == nil {
				target = &pb.SetOperationalStateT{}
			}
			result.Targets = append(result.Targets, &pb.RealServerUpdateTargetT{Real: target.Real})
		}
		if err := m.updateInputs(ctx, group, result); err != nil {
			result.Error = realFailure(err)
			for _, row := range result.Targets {
				if row.Error == nil && row.Conflict == nil {
					row.Token, row.NotApplied = nil, true
				}
			}
		}
		resp.Results = append(resp.Results, result)
	}
	return resp, nil
}

func (m *ModulePublisher) updateInputs(ctx context.Context, group *pb.BatchUpdateRealServerStateGroupT, result *pb.RealServerUpdateResultT) error {
	if err := group.Validate(); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	gen, err := m.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer m.release()
	defer m.finishWrite(ctx, gen)
	name := group.Vs.Name
	view, _, err := m.virtualView(gen, name)
	if err != nil {
		return err
	}
	if !bytes.Equal(group.Vs.Incarnation, view.Incarnation[:]) {
		return status.Error(codes.Aborted, "virtual service replaced")
	}
	var next map[string]realInput
	seen := map[string]bool{}
	for idx, target := range group.Targets {
		row := result.Targets[idx]
		if err := target.Validate(); err != nil {
			row.Error = realFailure(status.Error(codes.InvalidArgument, err.Error()))
			continue
		}
		id := string(target.Real.Incarnation)
		if seen[id] {
			return status.Error(codes.InvalidArgument, "duplicate real")
		}
		seen[id] = true
		input := view.Inputs[id]
		current := input.State
		switch {
		case current == nil || !pb.Equal(current.Real, target.Real) || !bytes.Equal(current.AssignmentId, target.AssignmentId):
			row.Error = realFailure(status.Error(codes.FailedPrecondition, "assignment changed"))
		case !bytes.Equal(current.Token, target.ExpectedToken):
			row.Conflict = pb.Clone(current, pb.GetRootAsRealServerState)
		case target.Sequence <= current.Sequence:
			row.Error = realFailure(status.Error(codes.Aborted, "stale sequence"))
		default:
			if next == nil {
				next = maps.Clone(view.Inputs)
			}
			updated := pb.Clone(current, pb.GetRootAsRealServerState)
			updated.Enabled, updated.Weight, updated.ValidUntilMs = pb.Value(target.Enabled), pb.Value(target.Weight), pb.Value(target.ValidUntilMs)
			updated.Token, updated.Sequence = identity.NewToken(), target.Sequence
			if !updated.Enabled {
				input.WorkerDeadline = 0
			}
			input.State = updated
			next[id] = input
			row.Token = bytes.Clone(updated.Token)
		}
	}
	if next == nil {
		return nil
	}
	// Sample once per group. Reading worker time first bounds the lease
	// even if the boot clock read is delayed.
	var workerNow, bootNow uint64
	var sampled bool
	for id := range seen {
		input, ok := next[id]
		if !ok || !input.State.Enabled || input.State.ValidUntilMs == view.Inputs[id].State.ValidUntilMs {
			continue
		}
		if !sampled {
			workerNow, err = objectshm.WorkerMillis(m.owner.Instance)
			if err != nil {
				return publicationError(err)
			}
			bootNow, err = objectshm.MonotonicMillis()
			if err != nil {
				return publicationError(err)
			}
			sampled = true
		}
		input.WorkerDeadline = 0
		if until := input.State.ValidUntilMs; until > bootNow {
			remaining := until - bootNow
			if remaining > math.MaxUint64/1_000_000-workerNow {
				return status.Error(codes.Unavailable, "health lease exceeds worker clock range")
			}
			input.WorkerDeadline = workerNow + remaining
		}
		next[id] = input
	}
	_, err = m.publishVirtual(ctx, gen, name, view.Incarnation[:], view.Export, virtualUpdate{Inputs: next})
	return err
}
