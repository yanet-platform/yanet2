package l3b

import (
	"bytes"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// The accepted export owns the state. This immutable index is local to one attachment.
type virtualView struct {
	Inputs                     map[string]*pb.RealServerStateT
	Export                     []byte
	record                     *layout.L3bVirtualServiceObject
	Incarnation, Revision      [32]byte
	parent                     *pb.ObjectRefT
	scheduler                  pb.Scheduler
	power, slots               uint32
	States                     []pb.AcceptedRealT
	order                      []int // worker index to canonical state index
	deadlines                  []uint64
	selectionUntil, inputUntil uint64
	input                      [32]byte
}

func (m *virtualView) Bind(record *layout.L3bVirtualServiceObject) {
	m.record, m.Incarnation, m.Revision = record, record.Incarnation, record.MutationToken
}

func (m *ModulePublisher) virtualView(generation *zone.Generation, name string) (*virtualView, *layout.L3bVirtualServiceObject, error) {
	key := acceptedKey(pb.KindVirtualService, name)
	object := generation.LookupObject(acceptedType, key)
	view := m.views[name]
	if object == nil && view == nil {
		return nil, nil, status.Error(codes.NotFound, name)
	}
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
	// Pinning chooses the projection on either side of the WLC commit.
	if m.publishingView.MatchesRecord(record) {
		view = m.publishingView
	}
	if !view.MatchesRecord(record) || len(view.Export) == 0 {
		return nil, nil, status.Error(codes.Unavailable, "virtual service projection unavailable")
	}
	table := generation.LookupObject(objectshm.SessionTableObjectType, key)
	if table == nil || record.VirtualService.SessionTable.Get() != (*layout.L3bSessionTableObject)(unsafe.Pointer(table)) {
		return nil, nil, status.Error(codes.Unavailable, "inconsistent session table")
	}
	return view, record, nil
}

func (m *ModulePublisher) projectVirtual(service *pb.VirtualServiceT, slots uint32, states []pb.AcceptedRealT, inputs map[string]*pb.RealServerStateT) (*virtualView, error) {
	byKey, err := identity.IndexRealStates(states)
	if err != nil || len(byKey) != len(service.Reals.Members) {
		return nil, status.Error(codes.Unavailable, "inconsistent accepted real states")
	}
	view := &virtualView{parent: service.Parent, scheduler: pb.Value(service.Scheduler), power: pb.Value(service.WlcPower), slots: slots,
		States: states, order: make([]int, len(states)), deadlines: make([]uint64, len(states))}
	if inputs == nil && m.views[service.Name] != nil {
		inputs = m.views[service.Name].Inputs
	}
	view.Inputs = make(map[string]*pb.RealServerStateT, len(states))
	for _, member := range service.Reals.Members {
		state := byKey[identity.Endpoint(member.Key)]
		if state == nil {
			return nil, status.Error(codes.Unavailable, "missing accepted real")
		}
		id := string(state.Real.Incarnation)
		row := inputs[id]
		if row == nil || !bytes.Equal(row.AssignmentId, member.AssignmentId) {
			row = &pb.RealServerStateT{Real: state.Real, AdminEnabled: *state.AdminEnabled, Weight: state.ConfiguredWeight, AssignmentId: member.AssignmentId, Token: identity.NewToken()}
		} else if row.AdminEnabled != *state.AdminEnabled {
			row = pb.Clone(row, pb.GetRootAsRealServerState)
			row.AdminEnabled = *state.AdminEnabled
		}
		view.Inputs[id] = row
		state.ConfiguredWeight = row.Weight
	}
	return view.Project(service, byKey)
}

func (m *virtualView) Project(service *pb.VirtualServiceT, byKey map[identity.EndpointKey]*pb.AcceptedRealT) (*virtualView, error) {
	states := m.States
	now, err := objectshm.MonotonicMillis()
	if err != nil {
		return nil, publicationError(err)
	}
	positions := make(map[*pb.AcceptedRealT]int, len(states))
	for idx := range states {
		state := &states[idx]
		positions[state] = idx
		var deadline uint64
		if row := m.Inputs[string(state.Real.Incarnation)]; row != nil && row.Enabled && row.ValidUntilMs > now {
			deadline = row.ValidUntilMs
		}
		m.deadlines[idx] = deadline
		if deadline == 0 || !*state.AdminEnabled || state.ConfiguredWeight == 0 {
			continue
		}
		// Selection lasts until the last expiry. The first expiry changes WLC input.
		m.selectionUntil = max(m.selectionUntil, deadline)
		if m.inputUntil == 0 || deadline < m.inputUntil {
			m.inputUntil = deadline
		}
	}
	for idx, member := range service.Reals.Members {
		state := byKey[identity.Endpoint(member.Key)]
		if state == nil || len(state.Real.Incarnation) != 32 {
			return nil, status.Error(codes.Unavailable, "missing native real identity")
		}
		m.order[idx] = positions[state]
	}
	if m.scheduler == pb.SchedulerWlc {
		m.input = m.wlcInput(now)
	}
	return m, nil
}

func (m *virtualView) MatchesRecord(record *layout.L3bVirtualServiceObject) bool {
	return record != nil && m != nil && m.record == record && m.Incarnation == record.Incarnation && m.Revision == record.MutationToken &&
		uint64(len(m.States)) == uint64(record.VirtualService.RealServerCount)
}

func (m *virtualView) Record() *layout.L3bVirtualServiceObject { return m.record }

func (m *virtualView) OrderedState(idx int) *pb.AcceptedRealT { return &m.States[m.order[idx]] }

func (m *virtualView) InputWindow() ([32]byte, uint64) { return m.input, m.inputUntil }
