//go:build linux && (amd64 || arm64)

package l3bobjectshm

import (
	"errors"
	"fmt"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// ErrInvalidService marks a refused service descriptor or live update.
var ErrInvalidService = errors.New("invalid l3b virtual service")

// ErrReleased marks an operation on a freed shared-memory object.
var ErrReleased = errors.New("l3b object is released")

// VirtualServiceObject owns a service, borrowing its independently held table.
type VirtualServiceObject struct {
	object *layout.L3bVirtualServiceObject
	name   string
}

// NewVirtualService builds disabled reals, counters and source classifiers.
//
// A failed build releases everything it allocated and leaves the table intact.
func NewVirtualService(owner *agent.Agent, name string, table *SessionTableObject, config VirtualServiceConfig) (_ *VirtualServiceObject, err error) {
	if err := cpconfig.CheckObjectNames(VirtualServiceObjectType, name); err != nil {
		return nil, err
	}
	if table == nil || table.View() == nil {
		return nil, fmt.Errorf("%w: nil session table", ErrInvalidService)
	}
	for idx, real := range config.RealServers {
		if real.Type == IPv4 && real.DestinationAddress.Is4() && real.SourceNet.Is4() {
			continue
		}
		if real.Type == IPv6 && real.DestinationAddress.Is6() && real.SourceNet.Is6() {
			continue
		}
		return nil, fmt.Errorf("%w: real server %d has mismatched tunnel address families", ErrInvalidService, idx)
	}
	object := (*layout.L3bVirtualServiceObject)(shmalloc.ContextAlloc(&owner.Agent.MemoryContext, unsafe.Sizeof(layout.L3bVirtualServiceObject{})))
	if object == nil {
		return nil, shmalloc.ErrNoMemory
	}
	*object = layout.L3bVirtualServiceObject{}
	if err := cpconfig.InitObject(&object.CpObject, owner, VirtualServiceObjectType, name); err != nil {
		shmalloc.ContextFree(&owner.Agent.MemoryContext, unsafe.Pointer(object), unsafe.Sizeof(*object))
		return nil, err
	}
	defer func() {
		if err != nil {
			destroyService(object)
		}
	}()
	if _, err := cpconfig.RegisterCounter(&object.CpObject.LinkCounterRegistry, "packets", 1); err != nil {
		return nil, err
	}
	service := &object.VirtualService
	service.SchedulerHashMask, service.SchedulerIndexMask = config.HashMask, config.IndexMask
	service.SchedulerFlags, service.Flags, service.DscpFlags = config.SchedulerFlags, config.Flags, config.DSCPFlags
	service.SessionTimeouts = layout.L3bSessionTimeouts{
		Tcp:       timeout(config.SessionTimeouts.TCP),
		TcpSyn:    timeout(config.SessionTimeouts.TCPSyn),
		TcpSynAck: timeout(config.SessionTimeouts.TCPSynAck),
		TcpFin:    timeout(config.SessionTimeouts.TCPFin),
		Udp:       timeout(config.SessionTimeouts.UDP),
		Other:     timeout(config.SessionTimeouts.Other),
	}
	counters := []struct {
		Name   string
		Target *uint64
	}{
		{"incoming", &service.CounterIncoming},
		{"filter_rejected", &service.CounterFilterRejected},
		{"ring_empty", &service.CounterRingEmpty},
		{"real_disabled", &service.CounterRealDisabled},
		{"icmp_replied", &service.CounterIcmpReplied},
	}
	for _, counter := range counters {
		if *counter.Target, err = cpconfig.RegisterCounter(&object.CpObject.CounterRegistry, counter.Name, 2); err != nil {
			return nil, err
		}
	}
	context := &object.CpObject.Entity.MemoryContext
	service.RealServerCount = uint32(len(config.RealServers))
	if service.RealServerCount > 0 {
		ids, ok := shmalloc.AllocArray[uint64](context, uint64(service.RealServerCount))
		if !ok {
			return nil, shmalloc.ErrNoMemory
		}
		service.RealCounterIds.Set(&ids[0])
		for idx := range ids {
			if ids[idx], err = cpconfig.RegisterCounter(&object.CpObject.CounterRegistry, fmt.Sprintf("real/%d", idx), 2); err != nil {
				return nil, err
			}
		}
		reals, ok := shmalloc.AllocArray[layout.RealServer](context, uint64(service.RealServerCount))
		if !ok {
			return nil, shmalloc.ErrNoMemory
		}
		clear(reals)
		service.RealServers.Set(&reals[0])
		for idx, real := range config.RealServers {
			target := &reals[idx]
			target.Type = layout.IpFamily(real.Type)
			target.State = layout.RealState(layout.L3bRealDisabled)
			if real.Type == IPv4 {
				source := (*[2][4]byte)(unsafe.Pointer(&target.SourceNet))
				source[0] = real.SourceNet.Addr().As4()
				source[1] = real.SourceNet.Mask().As4()
				*(*[4]byte)(unsafe.Pointer(&target.DestinationAddr)) = real.DestinationAddress.As4()
			} else {
				source := (*[2][16]byte)(unsafe.Pointer(&target.SourceNet))
				source[0] = real.SourceNet.Addr().As16()
				source[1] = real.SourceNet.Mask().As16()
				*(*[16]byte)(unsafe.Pointer(&target.DestinationAddr)) = real.DestinationAddress.As16()
			}
		}
	}
	service.RealRing.Capacity = config.RingCapacity
	if config.RingCapacity > 0 {
		indexes, ok := shmalloc.AllocArray[uint32](context, uint64(config.RingCapacity))
		if !ok {
			return nil, shmalloc.ErrNoMemory
		}
		clear(indexes)
		service.RealRing.ServerIndexes.Set(&indexes[0])
	}
	if err := buildSource(service, context, config.SourceFilterRules); err != nil {
		return nil, err
	}
	service.SessionTable.Set(table.View())
	return &VirtualServiceObject{object: object, name: name}, nil
}

func timeout(seconds uint32) uint32 {
	if seconds == 0 {
		return 60
	}
	return seconds
}

// Name returns the published service name.
func (m *VirtualServiceObject) Name() string { return m.name }

// Object returns the header published with the borrowed table, or nil after release.
func (m *VirtualServiceObject) Object() *layout.CpObject {
	if m.object == nil {
		return nil
	}
	return &m.object.CpObject
}

// View returns the service's shared-memory fields, or nil after release.
func (m *VirtualServiceObject) View() *layout.VirtualService {
	if m.object == nil {
		return nil
	}
	return &m.object.VirtualService
}

// Publish atomically upserts the service and its borrowed table together.
func (m *VirtualServiceObject) Publish(owner *agent.Agent, options ...cpconfig.UpdateOption) error {
	if m.object == nil {
		return ErrReleased
	}
	return cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{m.Object(), &m.object.VirtualService.SessionTable.Get().CpObject}, options...)
}

// ReadSessions returns live pins and the dataplane time of the observation.
func (m *VirtualServiceObject) ReadSessions(owner *agent.Agent, cursor uint64, limit uint32) ([]Session, uint64, uint64, error) {
	if m.object == nil {
		return nil, 0, 0, ErrReleased
	}
	now, ok := owner.Instance.CurrentTime()
	if !ok {
		return nil, 0, 0, fmt.Errorf("failed to read dataplane time")
	}
	sessions, next := ReadSessions(m.object.VirtualService.SessionTable.Get(), now, cursor, limit)
	return sessions, next, now, nil
}

// UpdateRing replaces the scheduler ring after validating every index.
//
// The owner serializes writers; atomic stores preserve the seqlock protocol.
func (m *VirtualServiceObject) UpdateRing(indexes []uint32) error {
	service := m.View()
	if service == nil {
		return ErrReleased
	}
	ring := &service.RealRing
	if len(indexes) > int(ring.Capacity) {
		return fmt.Errorf("%w: ring exceeds capacity", ErrInvalidService)
	}
	for _, idx := range indexes {
		if idx >= service.RealServerCount {
			return fmt.Errorf("%w: real index %d out of range", ErrInvalidService, idx)
		}
	}
	sequence := atomic.LoadUint32(&ring.Sequence)
	atomic.StoreUint32(&ring.Sequence, sequence+1)
	entries := unsafe.Slice(ring.ServerIndexes.Get(), ring.Capacity)
	for idx, value := range indexes {
		atomic.StoreUint32(&entries[idx], value)
	}
	atomic.StoreUint32(&ring.Count, uint32(len(indexes)))
	atomic.StoreUint32(&ring.Sequence, sequence+2)
	return nil
}

// SetRealServerState publishes a real's eligibility after validating its index.
func (m *VirtualServiceObject) SetRealServerState(index uint32, enabled bool) error {
	service := m.View()
	if service == nil {
		return ErrReleased
	}
	if index >= service.RealServerCount {
		return fmt.Errorf("%w: real index %d out of range", ErrInvalidService, index)
	}
	state := uint32(layout.L3bRealDisabled)
	if enabled {
		state = uint32(layout.L3bRealEnabled)
	}
	atomic.StoreUint32((*uint32)(&unsafe.Slice(service.RealServers.Get(), service.RealServerCount)[index].State), state)
	return nil
}

// Free releases a service no generation holds, leaving its table untouched.
func (m *VirtualServiceObject) Free() error {
	if m.object == nil {
		return nil
	}
	if err := cpconfig.TryDestroyObject(m.Object()); err != nil {
		return err
	}
	owner := m.object.CpObject.Entity.Agent.Get()
	destroyService(m.object)
	cpconfig.DestroyReleased(owner)
	m.object = nil
	return nil
}

func destroyService(object *layout.L3bVirtualServiceObject) {
	service := &object.VirtualService
	context := &object.CpObject.Entity.MemoryContext
	classify.FreeNet4(&service.ClassifierIp4.SrcAttr)
	classify.FreePort(&service.ClassifierIp4.PortAttr)
	classify.FreeJoin(&service.ClassifierIp4.RootJoint)
	classify.FreeDecode(&service.ClassifierIp4.RuleMap)
	classify.FreeNet6(&service.ClassifierIp6.SrcAttr)
	classify.FreePort(&service.ClassifierIp6.PortAttr)
	classify.FreeJoin(&service.ClassifierIp6.RootJoint)
	classify.FreeDecode(&service.ClassifierIp6.RuleMap)
	if pointer := service.RealRing.ServerIndexes.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, service.RealRing.Capacity))
	}
	if pointer := service.RealCounterIds.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, service.RealServerCount))
	}
	if pointer := service.RealServers.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, service.RealServerCount))
	}
	owner := object.CpObject.Entity.Agent.Get()
	cpconfig.FiniObject(&object.CpObject)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), unsafe.Sizeof(*object))
}
