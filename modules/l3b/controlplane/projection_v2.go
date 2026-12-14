package l3b

import (
	"bytes"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// The accepted export owns the state. This immutable index is local to one attachment.
type virtualView struct {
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

func (m *virtualView) bind(record *layout.L3bVirtualServiceObject) {
	m.record, m.incarnation, m.revision, m.exportSize = record, record.Incarnation, record.MutationToken, record.ExportSize
}

func (m *virtualView) matchesReals(service *layout.VirtualService) bool {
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
	if record == nil || view == nil || view.record != record || view.incarnation != record.Incarnation || view.revision != record.MutationToken ||
		record.AcceptedExport.IsNil() || view.exportSize != record.ExportSize || uint64(len(view.states)) != uint64(record.VirtualService.RealServerCount) {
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
	view := &virtualView{parent: service.Parent, scheduler: service.GetScheduler(), power: service.GetWlcPower(), slots: slots,
		states: states, order: make([]int, len(states)), deadlines: make([]uint64, len(states))}
	view.activation = m.activation(instance, m.health[service.Name], incarnation, byKey)
	if stream != nil && (len(view.activation) == 0 || !bytes.Equal(stream.Activation, view.activation)) {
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
	deadlines := stream.deadlines(now)
	positions := make(map[*pb.AcceptedRealState]int, len(states))
	for idx := range states {
		state := &states[idx]
		positions[state] = idx
		deadline := deadlines[endpoint(state.Real.Key)]
		view.deadlines[idx] = deadline
		if deadline == 0 || !*state.AdminEnabled || state.ConfiguredWeight == 0 {
			continue
		}
		// Selection lasts until the last expiry. The first expiry changes WLC input.
		view.selectionUntil = max(view.selectionUntil, deadline)
		if view.inputUntil == 0 || deadline < view.inputUntil {
			view.inputUntil = deadline
		}
	}
	for idx, member := range service.GetReals().GetMembers() {
		state := byKey[endpoint(member.Key)]
		if state == nil || len(state.Real.Incarnation) != 32 {
			return nil, status.Error(codes.Unavailable, "missing native real identity")
		}
		view.order[idx] = positions[state]
	}
	if view.scheduler == pb.Scheduler_SCHEDULER_WLC {
		view.input = view.wlcInput(now)
	}
	return view, nil
}
