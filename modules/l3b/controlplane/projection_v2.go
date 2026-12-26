package l3b

import (
	"bytes"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// The accepted export owns the state. This immutable index is local to one attachment.
type virtualView struct {
	inputs                     map[string]*pb.RealServerState
	Export                     []byte
	record                     *layout.L3bVirtualServiceObject
	incarnation, revision      [32]byte
	parent                     *pb.ObjectRef
	scheduler                  pb.Scheduler
	power, slots               uint32
	states                     []pb.AcceptedRealState
	order                      []int // worker index to canonical state index
	deadlines                  []uint64
	selectionUntil, inputUntil uint64
	input                      [32]byte
}

func (m *virtualView) Bind(record *layout.L3bVirtualServiceObject) {
	m.record, m.incarnation, m.revision = record, record.Incarnation, record.MutationToken
}

func (m *ModulePublisher) virtualView(generation *zone.Generation, name string) (*virtualView, *layout.L3bVirtualServiceObject, error) {
	key := acceptedKey(pb.Kind_KIND_VIRTUAL_SERVICE, name)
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

func (m *ModulePublisher) projectVirtual(service *pb.VirtualService, slots uint32, states []pb.AcceptedRealState, inputs map[string]*pb.RealServerState) (*virtualView, error) {
	byKey, err := identity.IndexRealStates(states)
	if err != nil || len(byKey) != len(service.GetReals().GetMembers()) {
		return nil, status.Error(codes.Unavailable, "inconsistent accepted real states")
	}
	view := &virtualView{parent: service.Parent, scheduler: service.GetScheduler(), power: service.GetWlcPower(), slots: slots,
		states: states, order: make([]int, len(states)), deadlines: make([]uint64, len(states))}
	if inputs == nil && m.views[service.Name] != nil {
		inputs = m.views[service.Name].inputs
	}
	view.inputs = make(map[string]*pb.RealServerState, len(states))
	for _, member := range service.GetReals().GetMembers() {
		state := byKey[identity.Endpoint(member.Key)]
		if state == nil {
			return nil, status.Error(codes.Unavailable, "missing accepted real")
		}
		id := string(state.Real.Incarnation)
		row := inputs[id]
		if row == nil || !bytes.Equal(row.AssignmentId, member.AssignmentId) {
			row = &pb.RealServerState{Real: state.Real, AdminEnabled: *state.AdminEnabled, Weight: state.ConfiguredWeight, AssignmentId: member.AssignmentId, Token: identity.NewToken()}
		} else if row.AdminEnabled != *state.AdminEnabled {
			row = proto.CloneOf(row)
			row.AdminEnabled = *state.AdminEnabled
		}
		view.inputs[id] = row
		state.ConfiguredWeight = row.Weight
	}
	return view.Project(service, byKey)
}

func (m *virtualView) Project(service *pb.VirtualService, byKey map[identity.EndpointKey]*pb.AcceptedRealState) (*virtualView, error) {
	states := m.states
	now, err := objectshm.MonotonicMillis()
	if err != nil {
		return nil, publicationError(err)
	}
	positions := make(map[*pb.AcceptedRealState]int, len(states))
	for idx := range states {
		state := &states[idx]
		positions[state] = idx
		var deadline uint64
		if row := m.inputs[string(state.Real.Incarnation)]; row != nil && row.Enabled && row.ValidUntilMs > now {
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
	for idx, member := range service.GetReals().GetMembers() {
		state := byKey[identity.Endpoint(member.Key)]
		if state == nil || len(state.Real.Incarnation) != 32 {
			return nil, status.Error(codes.Unavailable, "missing native real identity")
		}
		m.order[idx] = positions[state]
	}
	if m.scheduler == pb.Scheduler_SCHEDULER_WLC {
		m.input = m.wlcInput(now)
	}
	return m, nil
}

func (m *virtualView) MatchesRecord(record *layout.L3bVirtualServiceObject) bool {
	return record != nil && m != nil && m.record == record && m.incarnation == record.Incarnation && m.revision == record.MutationToken &&
		uint64(len(m.states)) == uint64(record.VirtualService.RealServerCount)
}

func (m *virtualView) Record() *layout.L3bVirtualServiceObject { return m.record }

func (m *virtualView) OrderedState(idx int) *pb.AcceptedRealState { return &m.states[m.order[idx]] }

func (m *virtualView) InputWindow() ([32]byte, uint64) { return m.input, m.inputUntil }
