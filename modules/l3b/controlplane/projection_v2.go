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
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// The accepted export owns the state. This immutable index is local to one attachment.
type virtualView struct {
	config                     *pb.VirtualService
	descriptorSize             int
	members                    []*pb.Real
	record                     *layout.L3bVirtualServiceObject
	incarnation, revision      [32]byte
	exportSize                 uint64
	parent                     *pb.ObjectRef
	scheduler                  pb.Scheduler
	power, slots               uint32
	states                     []pb.AcceptedRealState
	order                      []int // worker index to canonical state index
	activation                 []byte
	deadlines                  []uint64
	selectionUntil, inputUntil uint64
	input                      [32]byte
}

func (m *virtualView) Bind(record *layout.L3bVirtualServiceObject) {
	m.record, m.incarnation, m.revision, m.exportSize = record, record.Incarnation, record.MutationToken, record.ExportSize
}

func (m *virtualView) MatchesReals(service *layout.VirtualService) bool {
	if uint64(len(m.order)) != uint64(service.RealServerCount) || service.RealServers.IsNil() != (len(m.order) == 0) {
		return false
	}
	reals := unsafe.Slice(service.RealServers.Get(), len(m.order))
	var previous [32]byte
	for idx, position := range m.order {
		real := &reals[idx]
		accepted := m.states[position].Real
		key := accepted.Key
		if !bytes.Equal(real.Incarnation[:], accepted.Incarnation) || real.PortPresent > 1 ||
			(real.PortPresent == 1) != (key.Port != nil) || uint32(real.Port) != key.GetPort() {
			return false
		}
		address := (*[16]byte)(unsafe.Pointer(&real.DestinationAddr))
		switch uint64(real.Type) {
		case layout.L3bIp4:
			if !bytes.Equal(address[:4], key.DestinationAddress) {
				return false
			}
		case layout.L3bIp6:
			if !bytes.Equal(address[:], key.DestinationAddress) {
				return false
			}
		default:
			return false
		}
		// Strict ordering of all N in-range entries also proves the permutation.
		if real.ByIncarnation >= service.RealServerCount {
			return false
		}
		identity := reals[real.ByIncarnation].Incarnation
		if bytes.Compare(previous[:], identity[:]) >= 0 {
			return false
		}
		previous = identity
	}
	return true
}

func (m *ModulePublisher) virtualView(generation *zone.Generation, name string) (*virtualView, *layout.L3bVirtualServiceObject, error) {
	key := acceptedKey(pb.Kind_KIND_VIRTUAL_SERVICE, name)
	object := generation.LookupObject(acceptedType, key)
	view := m.views[name]
	if object == nil && view == nil {
		return nil, nil, status.Error(codes.NotFound, name)
	}
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
	if !view.MatchesRecord(record) {
		return nil, nil, status.Error(codes.Unavailable, "virtual service projection unavailable")
	}
	table := generation.LookupObject(objectshm.SessionTableObjectType, key)
	if table == nil || record.VirtualService.SessionTable.Get() != (*layout.L3bSessionTableObject)(unsafe.Pointer(table)) {
		return nil, nil, status.Error(codes.Unavailable, "inconsistent session table")
	}
	return view, record, nil
}

func (m *ModulePublisher) projectVirtual(instance uint32, service *pb.VirtualService, slots uint32, states []pb.AcceptedRealState, incarnation []byte, stream *healthStream) (*virtualView, error) {
	byKey, err := indexRealStates(states)
	if err != nil || len(byKey) != len(service.GetReals().GetMembers()) {
		return nil, status.Error(codes.Unavailable, "inconsistent accepted real states")
	}
	view := &virtualView{config: service, members: make([]*pb.Real, len(states)), parent: service.Parent, scheduler: service.GetScheduler(), power: service.GetWlcPower(), slots: slots,
		states: states, order: make([]int, len(states)), deadlines: make([]uint64, len(states))}
	return view.Project(service, byKey, stream, m.activation(instance, m.health[service.Name], incarnation, byKey))
}

func (m *virtualView) Project(service *pb.VirtualService, byKey map[endpointKey]*pb.AcceptedRealState, stream *healthStream, activation []byte) (*virtualView, error) {
	m.activation = activation
	states := m.states
	if stream != nil && (len(m.activation) == 0 || !bytes.Equal(stream.Activation, m.activation)) {
		stream = nil
	}
	var now uint64
	if stream != nil {
		domain, err := objectshm.ClockDomain()
		if err != nil || domain != stream.Domain {
			return nil, status.Error(codes.Unavailable, "health clock domain changed")
		}
		now, err = objectshm.MonotonicMillis()
		if err != nil {
			return nil, publicationError(err)
		}
	}
	deadlines := stream.Deadlines(now)
	m.descriptorSize = proto.Size(&pb.VirtualServiceDescriptor{Config: service, InitialSessionSlots: &m.slots})
	positions := make(map[*pb.AcceptedRealState]int, len(states))
	for idx := range states {
		state := &states[idx]
		positions[state] = idx
		m.descriptorSize += statusField(proto.Size(&pb.SetWeight{Real: state.Real, Weight: new(permanentWeight(*state))}))
		m.descriptorSize += statusField(proto.Size(&pb.SetState{Real: state.Real, Enabled: state.AdminEnabled}))
		deadline := deadlines[endpoint(state.Real.Key)]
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
		state := byKey[endpoint(member.Key)]
		if state == nil || len(state.Real.Incarnation) != 32 {
			return nil, status.Error(codes.Unavailable, "missing native real identity")
		}
		m.order[idx] = positions[state]
		m.members[positions[state]] = member
	}
	if m.scheduler == pb.Scheduler_SCHEDULER_WLC {
		m.input = m.wlcInput(now)
	}
	return m, nil
}

func (m *virtualView) MatchesRecord(record *layout.L3bVirtualServiceObject) bool {
	return record != nil && m != nil && m.record == record && m.incarnation == record.Incarnation && m.revision == record.MutationToken &&
		!record.AcceptedExport.IsNil() && m.exportSize == record.ExportSize && uint64(len(m.states)) == uint64(record.VirtualService.RealServerCount)
}

func (m *virtualView) Record() *layout.L3bVirtualServiceObject { return m.record }

func (m *virtualView) OrderedState(idx int) *pb.AcceptedRealState { return &m.states[m.order[idx]] }

func (m *virtualView) InputWindow() ([32]byte, uint64) { return m.input, m.inputUntil }
