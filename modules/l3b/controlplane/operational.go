package l3b

import (
	"bytes"
	"context"
	"maps"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
)

func (m *virtualView) createdStates(previous *virtualView) []*pb.RealServerState {
	var rows []*pb.RealServerState
	for _, idx := range m.order {
		id := string(m.states[idx].Real.Incarnation)
		if previous == nil || previous.inputs[id] == nil {
			rows = append(rows, proto.CloneOf(m.inputs[id]))
		}
	}
	return rows
}

// ListRealServerStates pins topology across pages, allowing newer probe results.
func (m *ModulePublisher) ListRealServerStates(ctx context.Context, req *pb.ListRealServerStatesRequest) (*pb.ListRealServerStatesResponse, error) {
	if err := m.validateRequest(req); err != nil {
		return nil, err
	}
	limit, err := m.policy.Records(req.Limit)
	if err != nil {
		return nil, err
	}
	cursor, err := m.openCursor(realCursor, pb.Kind_KIND_VIRTUAL_SERVICE, req.Cursor, positionSize)
	if err != nil {
		return nil, err
	}
	if err := m.admit(ctx, func(wait context.Context) error { return m.state.Acquire(wait, 1) }); err != nil {
		return nil, err
	}
	defer m.state.Release(1)
	gen, err := m.pinPublished(ctx, false)
	if err != nil {
		return nil, err
	}
	defer gen.ReleaseContext(ctx)
	view, _, err := m.virtualView(gen, req.Vs.Name)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(req.Vs.Incarnation, view.incarnation[:]) {
		return nil, status.Error(codes.Aborted, "virtual service replaced")
	}
	pos, err := cursorPosition(cursor, view.revision[:], len(view.states))
	if err != nil {
		return nil, err
	}
	resp := &pb.ListRealServerStatesResponse{End: &pb.PageEnd{}}
	remaining := m.policy.ResponseBytes - cursorOverhead - positionSize - 16
	for pos < len(view.states) && len(resp.States) < min(limit, m.policy.ScanSteps) {
		row := view.inputs[string(view.states[pos].Real.Incarnation)]
		remaining -= statusField(proto.Size(row))
		if remaining < 0 {
			if len(resp.States) == 0 {
				return nil, status.Error(codes.ResourceExhausted, "real state exceeds page budget")
			}
			break
		}
		resp.States = append(resp.States, proto.CloneOf(row))
		pos++
	}
	resp.End.Complete = pos == len(view.states)
	if !resp.End.Complete {
		resp.End.NextCursor = m.positionCursor(realCursor, pb.Kind_KIND_VIRTUAL_SERVICE, view.revision[:], pos)
	}
	return resp, nil
}

func realFailure(err error) *pb.RealServerError {
	return &pb.RealServerError{Code: int32(status.Code(err)), Reason: status.Convert(err).Message()}
}

// BatchUpdateRealServerState commits independent groups in request order.
func (m *ModulePublisher) BatchUpdateRealServerState(ctx context.Context, req *pb.BatchUpdateRealServerStateRequest) (*pb.BatchUpdateRealServerStateResponse, error) {
	if err := m.validateRequest(req); err != nil {
		return nil, err
	}
	resp := &pb.BatchUpdateRealServerStateResponse{}
	for _, group := range req.Groups {
		result := &pb.RealServerUpdateResult{Vs: group.GetVs()}
		for _, target := range group.GetTargets() {
			result.Targets = append(result.Targets, &pb.RealServerUpdateTarget{Real: target.GetReal()})
		}
		if err := m.updateInputs(ctx, group, result); err != nil {
			result.Error = realFailure(err)
			for _, row := range result.Targets {
				if row.Outcome == nil || row.GetToken() != nil {
					row.Outcome = &pb.RealServerUpdateTarget_NotApplied{NotApplied: true}
				}
			}
		}
		resp.Results = append(resp.Results, result)
	}
	return resp, nil
}

func (m *ModulePublisher) updateInputs(ctx context.Context, group *pb.BatchUpdateRealServerStateGroup, result *pb.RealServerUpdateResult) error {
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
	if !bytes.Equal(group.Vs.Incarnation, view.incarnation[:]) {
		return status.Error(codes.Aborted, "virtual service replaced")
	}
	var next map[string]*pb.RealServerState
	seen := map[string]bool{}
	for idx, target := range group.Targets {
		row := result.Targets[idx]
		if err := target.Validate(); err != nil {
			row.Outcome = &pb.RealServerUpdateTarget_Error{Error: realFailure(status.Error(codes.InvalidArgument, err.Error()))}
			continue
		}
		id := string(target.Real.Incarnation)
		if seen[id] {
			return status.Error(codes.InvalidArgument, "duplicate real")
		}
		seen[id] = true
		current := view.inputs[id]
		switch {
		case current == nil || !proto.Equal(current.Real, target.Real) || !bytes.Equal(current.AssignmentId, target.AssignmentId):
			row.Outcome = &pb.RealServerUpdateTarget_Error{Error: realFailure(status.Error(codes.FailedPrecondition, "assignment changed"))}
		case !bytes.Equal(current.Token, target.ExpectedToken):
			row.Outcome = &pb.RealServerUpdateTarget_Conflict{Conflict: proto.CloneOf(current)}
		case target.Sequence <= current.Sequence:
			row.Outcome = &pb.RealServerUpdateTarget_Error{Error: realFailure(status.Error(codes.Aborted, "stale sequence"))}
		default:
			if next == nil {
				next = maps.Clone(view.inputs)
			}
			updated := proto.CloneOf(current)
			updated.Enabled, updated.Weight, updated.ValidUntilMs = target.GetEnabled(), target.GetWeight(), target.GetValidUntilMs()
			updated.Token, updated.Sequence = identity.NewToken(), target.Sequence
			next[id] = updated
			row.Outcome = &pb.RealServerUpdateTarget_Token{Token: bytes.Clone(updated.Token)}
		}
	}
	if next == nil {
		return nil
	}
	_, err = m.publishVirtual(ctx, gen, name, view.incarnation[:], view.Export, virtualUpdate{Inputs: next})
	return err
}
