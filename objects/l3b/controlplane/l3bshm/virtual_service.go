//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"math"
	"slices"
	"strconv"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// VirtualService owns its allocation but borrows its session table.
//
// The caller serializes mutations and destruction and keeps the table alive
// until both dataplane generations and Go readers have released this service.
type VirtualService struct {
	instance *zone.Instance
	object   *layout.L3bVirtualServiceObject
	table    *SessionTable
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
	return buildVirtualService(owner, name, config, table)
}

// NewReplacement borrows the table registered with the previous service.
//
// The caller pins the source generation through publication and keeps the
// table registered in the successor. Its original agent owns it throughout.
func NewReplacement(owner *agent.Agent, generation *zone.Generation, name string, config VirtualServiceConfig) (*VirtualService, error) {
	previous := generation.LookupObject(VirtualServiceObjectType, name)
	table := generation.LookupObject(SessionTableObjectType, name)
	if previous == nil || table == nil || table.Entity.Agent.Get() == nil ||
		table.Entity.Agent.Get().CpConfig.Get() != owner.Instance.Cp {
		return nil, fmt.Errorf("missing local service or table for %q", name)
	}
	object := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(previous))
	shared := (*layout.L3bSessionTableObject)(unsafe.Pointer(table))
	if object.VirtualService.SessionTable.Get() != shared {
		return nil, fmt.Errorf("inconsistent session table for %q", name)
	}
	return buildVirtualService(owner, name, config, &SessionTable{instance: owner.Instance, object: shared})
}

// RealErrors is the real-scoped prefix of enum l3b_outcome after forwarded.
func RealErrors() []string {
	return []string{"encap_length", "encap_buffer", "real_disabled", "invalid_pin", "deadline", "session_insert", "session_refresh", "session_copy", "session_rebind", "revalidation", "reverse_expired"}
}

// ForwardingErrors follows enum l3b_outcome in both module and VS groups.
func ForwardingErrors() []string {
	return append(RealErrors(), "ring_empty", "selector_failure", "session_read", "filter_rejected")
}

// ServiceMetrics preserves the terminal reason offsets after the input pair.
func ServiceMetrics() []string {
	return append(append([]string{"incoming"}, ForwardingErrors()...), "forwarded", "drop")
}

// RealMetrics preserves the terminal reason offsets after the output pair.
func RealMetrics() []string {
	return append(append([]string{"forwarded"}, RealErrors()...), "incoming", "drop")
}

func buildVirtualService(owner *agent.Agent, name string, config VirtualServiceConfig, table *SessionTable) (_ *VirtualService, err error) {
	tableObject := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
	if len(config.RealServers) > math.MaxUint32 || len(config.SourceFilterRules) > math.MaxUint32 {
		return nil, fmt.Errorf("service exceeds the shared-memory array bounds")
	}
	if config.SchedulerFlags&SchedulerCounter != 0 && (tableObject.WorkerCursors.IsNil() || tableObject.WorkerCount == 0 || uint64(tableObject.WorkerCount) != owner.Instance.Dp.WorkerCount) {
		return nil, fmt.Errorf("missing WRR cursor for %q", name)
	}
	for idx, real := range config.RealServers {
		valid := real.Type == IPv4 && real.DestinationAddress.Is4() && real.SourceNet.Is4() ||
			real.Type == IPv6 && real.DestinationAddress.Is6() && real.SourceNet.Is6()
		if !valid || real.SourceOffset > 16 {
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
	m := &VirtualService{instance: owner.Instance, object: object, table: table}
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
		if !config.SessionTimeouts.Resolved && *timeout == 0 {
			*timeout = 60_000
		}
	}
	if _, err := cpconfig.RegisterCounter(&object.CpObject.LinkCounterRegistry, "packets", 1); err != nil {
		return nil, err
	}
	forwarding, realMetrics := ServiceMetrics(), RealMetrics()
	count := uint64(len(forwarding)) + uint64(value.RealServerCount)*uint64(len(realMetrics))
	if err := cpconfig.ReserveCounters(&object.CpObject.CounterRegistry, count); err != nil {
		return nil, err
	}
	value.CounterIncoming, err = cpconfig.RegisterCounter(&object.CpObject.CounterRegistry, forwarding[0], 2)
	if err != nil {
		return nil, err
	}
	for _, metric := range forwarding[1:] {
		if _, err := cpconfig.RegisterCounter(&object.CpObject.CounterRegistry, metric, 2); err != nil {
			return nil, err
		}
	}
	if value.RealServerCount != 0 {
		counters, ok := shmalloc.AllocArray[uint64](context, uint64(value.RealServerCount))
		if !ok {
			return nil, shmalloc.ErrNoMemory
		}
		value.RealCounterIds.Set(&counters[0])
		var buffer [len(layout.Counter{}.Name)]byte
		prefix := buffer[:copy(buffer[:], "real/")]
		for idx := range counters {
			var counterName []byte
			if incarnation := config.RealServers[idx].Incarnation; incarnation != [32]byte{} {
				counterName = hex.AppendEncode(prefix, incarnation[:])
			} else {
				counterName = strconv.AppendInt(prefix, int64(idx), 10)
			}
			counters[idx], err = cpconfig.RegisterPairGroup(&object.CpObject.CounterRegistry, counterName, realMetrics[1:])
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
		order := make([]uint32, len(reals))
		for idx, real := range config.RealServers {
			order[idx] = uint32(idx)
			reals[idx].Type = layout.IpFamily(real.Type)
			reals[idx].State = layout.RealState(layout.L3bRealDisabled)
			reals[idx].Incarnation = real.Incarnation
			reals[idx].EligibleUntilMs = real.EligibleUntilMs
			if real.Port != nil {
				reals[idx].PortPresent = 1
				reals[idx].Port = *real.Port
			}
			// C union members share offset zero.
			if real.Type == IPv4 {
				(*layout.Net4Addr)(unsafe.Pointer(&reals[idx].SourceAddr)).Bytes = real.SourceNet.Addr().As4()
				(*layout.Net4Addr)(unsafe.Pointer(&reals[idx].DestinationAddr)).Bytes = real.DestinationAddress.As4()
			} else {
				(*layout.Net6Addr)(unsafe.Pointer(&reals[idx].SourceAddr)).Bytes = real.SourceNet.Addr().As16()
				reals[idx].SourceOffset = real.SourceOffset
				if real.SourceOffset == 0 {
					reals[idx].SourceOffset = 8
				}
				(*layout.Net6Addr)(unsafe.Pointer(&reals[idx].DestinationAddr)).Bytes = real.DestinationAddress.As16()
			}
		}
		// Keep the authored positions used by the ring, samples and counters.
		slices.SortFunc(order, func(left, right uint32) int {
			return bytes.Compare(reals[left].Incarnation[:], reals[right].Incarnation[:])
		})
		for idx, position := range order {
			reals[idx].ByIncarnation = position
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

// FreeRetired releases one unpublished L3B object, including its export.
//
// The publisher holds the allocating agent and serializes destruction.
// A service borrows its table, which must be retired separately.
func FreeRetired(ctx context.Context, instance *zone.Instance, object *layout.CpObject) error {
	switch shm.String(object.Type[:]) {
	case VirtualServiceObjectType:
		service := VirtualService{instance: instance, object: (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))}
		return service.FreeContext(ctx)
	case SessionTableObjectType:
		table := SessionTable{instance: instance, object: (*layout.L3bSessionTableObject)(unsafe.Pointer(object))}
		return table.FreeContext(ctx)
	default:
		return fmt.Errorf("unexpected L3B object type %q", shm.String(object.Type[:]))
	}
}

// DiscardUnpublished frees a rejected candidate while its sole writer holds
// the allocating agent. Never use it for a previously published service.
func (m *VirtualService) DiscardUnpublished() bool {
	if atomic.LoadUint64(&m.object.CpObject.Entity.ConfigItem.Refcnt) != 0 {
		return false
	}
	m.destroy()
	return true
}

// Free preserves the handle when a generation still references the service.
func (m *VirtualService) Free() error {
	return m.FreeContext(context.Background())
}

// FreeContext keeps the handle for retry if the caller stops waiting.
func (m *VirtualService) FreeContext(ctx context.Context) error {
	if m.object == nil {
		return nil
	}
	if err := cpconfig.TryDestroyEntityContext(ctx, m.instance, &m.object.CpObject.Entity); err != nil {
		return err
	}
	owner := m.object.CpObject.Entity.Agent.Get()
	m.destroy()
	cpconfig.DestroyReleasedContext(ctx, m.instance, owner)
	return nil
}

const maxSampleKeys = shmalloc.MaxSize / uint64(unsafe.Sizeof(layout.L3sKey{}))

// ReserveSamples allocates shared WLC keys and per-worker counts before publication.
// Free also releases a partially built set after an allocation failure.
func (m *VirtualService) ReserveSamples(capacity uint64) error {
	object := m.object
	table := object.VirtualService.SessionTable.Get()
	if table == nil || table.WorkerCount == 0 || capacity == 0 || capacity > 2*uint64(math.MaxUint32) || object.SampleCount != 0 {
		return fmt.Errorf("invalid sample geometry")
	}
	if capacity > math.MaxUint32 || capacity > maxSampleKeys {
		return shmalloc.ErrNoMemory
	}
	memory := &object.CpObject.Entity.MemoryContext
	slots, ok := shmalloc.AllocArray[layout.L3bSample](memory, uint64(table.WorkerCount))
	if !ok {
		return shmalloc.ErrNoMemory
	}
	clear(slots)
	object.Samples.Set(&slots[0])
	object.SampleCount = table.WorkerCount
	seen, ok := shmalloc.AllocArray[layout.L3sKey](memory, capacity)
	if !ok {
		return shmalloc.ErrNoMemory
	}
	clear(seen)
	slots[0].Seen.Set(&seen[0])
	slots[0].Capacity = capacity
	positions, ok := shmalloc.AllocArray[uint32](memory, 2*capacity)
	if !ok {
		return shmalloc.ErrNoMemory
	}
	clear(positions)
	for idx := range slots {
		slot := &slots[idx]
		slot.Seen.Set(&seen[0])
		slot.Positions.Set(&positions[0])
		slot.Capacity = capacity
		counts, ok := shmalloc.AllocArray[uint64](memory, uint64(object.VirtualService.RealServerCount))
		if !ok {
			return shmalloc.ErrNoMemory
		}
		slot.Counts.Set(unsafe.SliceData(counts))
	}
	return nil
}

func (m *VirtualService) destroy() {
	object := m.object
	value := &object.VirtualService
	context := &object.CpObject.Entity.MemoryContext
	if pointer := object.Samples.Get(); pointer != nil {
		slots := unsafe.Slice(pointer, object.SampleCount)
		for idx := range slots {
			slot := &slots[idx]
			if counts := slot.Counts.Get(); counts != nil {
				shmalloc.FreeArray(context, unsafe.Slice(counts, value.RealServerCount))
			}
		}
		if seen := slots[0].Seen.Get(); seen != nil {
			shmalloc.FreeArray(context, unsafe.Slice(seen, slots[0].Capacity))
		}
		if positions := slots[0].Positions.Get(); positions != nil {
			shmalloc.FreeArray(context, unsafe.Slice(positions, 2*slots[0].Capacity))
		}
		shmalloc.FreeArray(context, slots)
	}
	FreePolicy(object)
	classify.FreeNet4(&value.ClassifierIp4.SrcAttr)
	classify.FreePort(&value.ClassifierIp4.PortAttr)
	classify.FreeJoin(&value.ClassifierIp4.RootJoint)
	classify.FreeDecode(&value.ClassifierIp4.RuleMap)
	classify.FreeNet6(&value.ClassifierIp6.SrcAttr)
	classify.FreePort(&value.ClassifierIp6.PortAttr)
	classify.FreeJoin(&value.ClassifierIp6.RootJoint)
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

// BuildPolicy attaches a private classifier to an unpublished Service record.
func BuildPolicy(owner *agent.Agent, record *layout.L3bVirtualServiceObject, key string, rules []aclshm.ACLRule) error {
	if len(rules) == 0 {
		return nil
	}
	module, err := aclshm.NewPolicy(owner, "l3b", key, rules)
	if err != nil {
		return err
	}
	counts, ok := shmalloc.AllocArray[uint64](&record.CpObject.Entity.MemoryContext, uint64(len(rules))*2)
	if !ok {
		aclshm.FreePolicy((*layout.AclModuleConfig)(unsafe.Pointer(module)))
		return shmalloc.ErrNoMemory
	}
	clear(counts)
	record.PolicyConfig.Set((*layout.AclModuleConfig)(unsafe.Pointer(module)))
	record.PolicyCounts.Set(&counts[0])
	return nil
}

// FreePolicy releases an embedded ACL only after the parent has drained readers.
func FreePolicy(record *layout.L3bVirtualServiceObject) {
	if config := record.PolicyConfig.Get(); config != nil {
		shmalloc.FreeArray(&record.CpObject.Entity.MemoryContext, unsafe.Slice(record.PolicyCounts.Get(), config.TargetCount*2))
		aclshm.FreePolicy(config)
	}
}

// FreeBatch releases retired services before their separately retired tables.
func FreeBatch(batch cpconfig.Retirement, object *layout.CpObject) bool {
	if !batch.Take(&object.Entity) {
		return false
	}
	switch shm.String(object.Type[:]) {
	case VirtualServiceObjectType:
		m := VirtualService{object: (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))}
		m.destroy()
		return true
	case SessionTableObjectType:
		m := SessionTable{object: (*layout.L3bSessionTableObject)(unsafe.Pointer(object))}
		return m.destroy() == nil
	default:
		return false
	}
}
