//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"fmt"
	"math"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// VirtualService owns its allocation but borrows its session table.
//
// The caller serializes mutations and destruction and keeps the table alive
// until both dataplane generations and Go readers have released this service.
type VirtualService struct {
	object *layout.L3bVirtualServiceObject
	table  *SessionTable
}

// NewVirtualService builds the service without publishing either object.
func NewVirtualService(owner *agent.Agent, name string, config VirtualServiceConfig, table *SessionTable) (_ *VirtualService, err error) {
	if err := cpconfig.CheckObjectNames(VirtualServiceObjectType, name); err != nil {
		return nil, err
	}
	if table == nil || table.Object() == nil {
		return nil, fmt.Errorf("missing session table")
	}
	tableObject := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
	if tableObject.CpObject.Entity.Agent.Get() != owner.Agent {
		return nil, fmt.Errorf("session table belongs to another agent")
	}
	if len(config.RealServers) > math.MaxUint32 || len(config.SourceFilterRules) > math.MaxUint32 {
		return nil, fmt.Errorf("service exceeds the shared-memory array bounds")
	}
	for idx, real := range config.RealServers {
		valid := real.Type == IPv4 && real.DestinationAddress.Is4() && real.SourceNet.Is4() ||
			real.Type == IPv6 && real.DestinationAddress.Is6() && real.SourceNet.Is6()
		if !valid {
			return nil, fmt.Errorf("real server %d: unsupported tunnel type or mismatched address families", idx)
		}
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
	m := &VirtualService{object: object, table: table}
	defer func() {
		if err != nil {
			m.destroy()
		}
	}()
	context := &object.CpObject.Entity.MemoryContext
	value := &object.VirtualService
	value.SchedulerHashMask = config.HashMask
	value.SchedulerIndexMask = config.IndexMask
	value.SchedulerFlags = config.SchedulerFlags
	value.Flags = config.Flags
	value.DscpFlags = config.DSCPFlags
	value.RealServerCount = uint32(len(config.RealServers))
	value.RealRing.Capacity = config.RingCapacity
	value.SessionTable.Set(tableObject)
	value.SessionTimeouts = layout.L3bSessionTimeouts{
		Tcp: config.SessionTimeouts.TCP, TcpSyn: config.SessionTimeouts.TCPSyn,
		TcpSynAck: config.SessionTimeouts.TCPSynAck, TcpFin: config.SessionTimeouts.TCPFin,
		Udp: config.SessionTimeouts.UDP, Other: config.SessionTimeouts.Other,
	}
	for _, timeout := range []*uint32{&value.SessionTimeouts.Tcp, &value.SessionTimeouts.TcpSyn, &value.SessionTimeouts.TcpSynAck, &value.SessionTimeouts.TcpFin, &value.SessionTimeouts.Udp, &value.SessionTimeouts.Other} {
		if *timeout == 0 {
			*timeout = 60_000
		}
	}
	if _, err := cpconfig.RegisterCounter(&object.CpObject.LinkCounterRegistry, "packets", 1); err != nil {
		return nil, err
	}
	for _, counter := range []struct {
		Name string
		ID   *uint64
	}{
		{"incoming", &value.CounterIncoming}, {"filter_rejected", &value.CounterFilterRejected},
		{"ring_empty", &value.CounterRingEmpty}, {"real_disabled", &value.CounterRealDisabled},
		{"icmp_replied", &value.CounterIcmpReplied},
	} {
		id, err := cpconfig.RegisterCounter(&object.CpObject.CounterRegistry, counter.Name, 2)
		if err != nil {
			return nil, err
		}
		*counter.ID = id
	}
	if value.RealServerCount != 0 {
		counters, ok := shmalloc.AllocArray[uint64](context, uint64(value.RealServerCount))
		if !ok {
			return nil, shmalloc.ErrNoMemory
		}
		value.RealCounterIds.Set(&counters[0])
		for idx := range counters {
			counters[idx], err = cpconfig.RegisterCounter(&object.CpObject.CounterRegistry, fmt.Sprintf("real/%d", idx), 2)
			if err != nil {
				return nil, err
			}
		}
		reals, ok := shmalloc.AllocArray[layout.RealServer](context, uint64(value.RealServerCount))
		if !ok {
			return nil, shmalloc.ErrNoMemory
		}
		clear(reals)
		value.RealServers.Set(&reals[0])
		for idx, real := range config.RealServers {
			reals[idx].Type = layout.IpFamily(real.Type)
			reals[idx].State = layout.RealState(layout.L3bRealDisabled)
			// C union members share offset zero; their generated views retain
			// the C address/mask placement rather than assuming a Go union.
			if real.Type == IPv4 {
				network := (*layout.Net4)(unsafe.Pointer(&reals[idx].SourceNet))
				network.Addr = real.SourceNet.Addr().As4()
				network.Mask = real.SourceNet.Mask().As4()
				(*layout.Net4Addr)(unsafe.Pointer(&reals[idx].DestinationAddr)).Bytes = real.DestinationAddress.As4()
			} else {
				network := (*layout.Net6)(unsafe.Pointer(&reals[idx].SourceNet))
				network.Addr = real.SourceNet.Addr().As16()
				network.Mask = real.SourceNet.Mask().As16()
				(*layout.Net6Addr)(unsafe.Pointer(&reals[idx].DestinationAddr)).Bytes = real.DestinationAddress.As16()
			}
		}
	}
	if config.RingCapacity != 0 {
		indexes, ok := shmalloc.AllocArray[uint32](context, uint64(config.RingCapacity))
		if !ok {
			return nil, shmalloc.ErrNoMemory
		}
		clear(indexes)
		value.RealRing.ServerIndexes.Set(&indexes[0])
	}
	if len(config.SourceFilterRules) != 0 {
		if err := buildSource(value, &object.CpObject.Entity, config.SourceFilterRules); err != nil {
			return nil, err
		}
		value.SourceFilterRuleCount = uint32(len(config.SourceFilterRules))
	}
	return m, nil
}

// Object exposes the service for publication without transferring ownership.
func (m *VirtualService) Object() *layout.CpObject {
	if m.object == nil {
		return nil
	}
	return &m.object.CpObject
}

// Free preserves the handle when a generation still references the service.
func (m *VirtualService) Free() error {
	if m.object == nil {
		return nil
	}
	if err := cpconfig.TryDestroyObject(&m.object.CpObject); err != nil {
		return err
	}
	owner := m.object.CpObject.Entity.Agent.Get()
	m.destroy()
	cpconfig.DestroyReleased(owner)
	return nil
}

func (m *VirtualService) destroy() {
	object := m.object
	value := &object.VirtualService
	context := &object.CpObject.Entity.MemoryContext
	classify.FreeNet4(&value.ClassifierIp4.SrcAttr, &object.CpObject.Entity)
	classify.FreePort(&value.ClassifierIp4.PortAttr)
	classify.FreeJoin(&value.ClassifierIp4.RootJoint, &object.CpObject.Entity)
	classify.FreeDecode(&value.ClassifierIp4.RuleMap)
	classify.FreeNet6(&value.ClassifierIp6.SrcAttr, &object.CpObject.Entity)
	classify.FreePort(&value.ClassifierIp6.PortAttr)
	classify.FreeJoin(&value.ClassifierIp6.RootJoint, &object.CpObject.Entity)
	classify.FreeDecode(&value.ClassifierIp6.RuleMap)
	if pointer := value.RealServers.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, value.RealServerCount))
	}
	if pointer := value.RealCounterIds.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, value.RealServerCount))
	}
	if pointer := value.RealRing.ServerIndexes.Get(); pointer != nil {
		shmalloc.FreeArray(context, unsafe.Slice(pointer, value.RealRing.Capacity))
	}
	owner := object.CpObject.Entity.Agent.Get()
	cpconfig.FiniObject(&object.CpObject)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), unsafe.Sizeof(*object))
	m.object = nil
	m.table = nil
}
