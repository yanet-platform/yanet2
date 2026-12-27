package l3b

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/xnetip"
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/cpobject"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v1"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Backend abstracts the shared-memory operations behind the l3b service.
type Backend interface {
	// CreateService creates a named virtual service.
	CreateService(service *l3bfb.VirtualService) error
	// UpdateService replaces an existing named virtual service.
	UpdateService(service *l3bfb.VirtualService) error
	// DeleteService removes a named virtual service.
	DeleteService(name string) error
	// ListServices returns the names of all virtual services.
	ListServices() []string
	// UpdateModuleConfig installs destination filters and services into a
	// named module configuration and publishes it.
	UpdateModuleConfig(config *l3bfb.ModuleConfig) error
	// ListModuleConfigs returns the names of all module configurations.
	ListModuleConfigs() []string
	// UpdateRealServerState enables or disables a real server within a
	// named virtual service.
	UpdateRealServerState(service string, realServerIndex uint32, enabled bool) error
	// UpdateRealServerWeight sets the weight of a real server within a named
	// virtual service and rebuilds its scheduler ring.
	UpdateRealServerWeight(service string, realServerIndex uint32, weight uint32) error
	// ListSessions pages through the session records of a named virtual
	// service. Returns the page, the continuation token (0 when complete)
	// and the dataplane time the deadlines are relative to.
	ListSessions(
		service string,
		cursor uint64,
		limit uint32,
	) ([]objectshm.Session, uint64, uint64, error)
	// GetService returns an immutable snapshot of accepted configuration and state.
	//
	// Runtime state and weights become visible after the shared-memory call
	// returns, including applied changes when a ring rebuild fails.
	GetService(service string) (*xgrpc.FlatBuffer[l3bfb.GetServiceResponse], error)
}

// freeable is anything this backend owns whose destruction a live
// configuration generation can refuse.
type freeable interface {
	Free() error
}

// SessionTableHandle is a session table owned by the backend.
type SessionTableHandle interface {
	Free() error
}

// VirtualServiceHandle is a service object owned by the backend.
type VirtualServiceHandle interface {
	CheckMutable() error
	Free() error
	Publish() error
	UpdateRing([]uint32) error
	SetRealServerState(uint32, bool) error
	ReadSessions(uint64, uint32) ([]objectshm.Session, uint64, uint64, error)
}

// ModuleHandle is a module configuration owned by the backend.
type ModuleHandle interface {
	Free() error
	Update([]moduleshm.DestinationFilterRule) error
	Module() *layout.CpModule
}

// SharedMemoryOps separates allocation and publication from backend bookkeeping.
type SharedMemoryOps interface {
	WorkerCount() uint32
	CreateSessionTable(string, uint16, uint32) (SessionTableHandle, error)
	CreateVirtualService(string, objectshm.VirtualServiceConfig, SessionTableHandle) (VirtualServiceHandle, error)
	DeleteVirtualService(string, SessionTableHandle) error
	NewModuleConfig(string) (ModuleHandle, error)
	UpdateModules([]*layout.CpModule) error
}

type retainedHandle struct {
	handle  freeable
	readers atomic.Int64
}

// Free leaves still-referenced allocations available for a later retry.
//
// A reader admitted before retirement keeps the allocation alive.
func (m *retainedHandle) Free() error {
	if m.readers.Load() != 0 {
		return cpconfig.ErrStillReferenced
	}
	return m.handle.Free()
}

// Admit keeps the allocation alive for a reader admitted under the view lock.
func (m *retainedHandle) Admit() { m.readers.Add(1) }

// Release ends a reader's lease without freeing memory.
func (m *retainedHandle) Release() { m.readers.Add(-1) }

// VirtualService requires a handle wrapping a service allocation.
func (m *retainedHandle) VirtualService() VirtualServiceHandle {
	return m.handle.(VirtualServiceHandle)
}

// SessionTable requires a handle wrapping a session-table allocation.
func (m *retainedHandle) SessionTable() SessionTableHandle {
	return m.handle.(SessionTableHandle)
}

type managedService struct {
	object *retainedHandle
	// Deletion retires the shared table; destruction waits for admitted readers
	// and every referencing configuration generation to drain.
	sessionTable *retainedHandle
	config       objectshm.VirtualServiceConfig
	// Configured weights survive disabling and re-enabling real servers.
	weights []uint32
	// Traffic state changes precede ring rebuilding; disabled servers leave the
	// ring only after a successful rebuild.
	enabled []bool
}

// Replace commits a published generation and returns the superseded allocation.
func (m *managedService) Replace(
	object *retainedHandle,
	config objectshm.VirtualServiceConfig,
	weights []uint32,
	enabled []bool,
) *retainedHandle {
	previous := m.object
	m.object = object
	m.config = config
	m.weights = weights
	m.enabled = enabled
	return previous
}

// ReplacementState carries overrides only from the current accepted membership.
func (m *managedService) ReplacementState(config objectshm.VirtualServiceConfig) ([]uint32, []bool) {
	previous := map[netip.Addr]int{}
	for idx, real := range m.config.RealServers {
		previous[real.DestinationAddress] = idx
	}
	weights := defaultWeights(len(config.RealServers))
	enabled := make([]bool, len(weights))
	for idx, real := range config.RealServers {
		if oldIndex, ok := previous[real.DestinationAddress]; ok {
			weights[idx] = m.weights[oldIndex]
			enabled[idx] = m.enabled[oldIndex]
		}
	}
	return weights, enabled
}

// PublishTarget selects the generation affected by serialized runtime updates.
func (m *managedService) PublishTarget() VirtualServiceHandle {
	return m.object.VirtualService()
}

// SessionTable returns the table every service published under this name pins
// flows into.
func (m *managedService) SessionTable() SessionTableHandle {
	return m.sessionTable.SessionTable()
}

// AdmitSessionRead leases both objects reached by a session read.
func (m *managedService) AdmitSessionRead() (*retainedHandle, *retainedHandle) {
	m.object.Admit()
	m.sessionTable.Admit()
	return m.object, m.sessionTable
}

// Handles returns both objects owned by a deleted service.
func (m *managedService) Handles() (*retainedHandle, *retainedHandle) {
	return m.object, m.sessionTable
}

var errRealServerIndexOutOfRange = errors.New("real server index out of range")

// SetRealServerState applies a traffic state change before rebuilding the ring.
//
// A failed ring rebuild keeps the applied state visible.
func (m *managedService) SetRealServerState(
	realServerIndex uint32,
	enabled bool,
) error {
	if err := m.PublishTarget().CheckMutable(); err != nil {
		return err
	}
	if int(realServerIndex) >= len(m.enabled) {
		return fmt.Errorf("%w: %d", errRealServerIndexOutOfRange, realServerIndex)
	}

	if err := m.PublishTarget().SetRealServerState(realServerIndex, enabled); err != nil {
		return err
	}

	m.enabled[realServerIndex] = enabled
	return m.rebuildRing()
}

// SetRealServerWeight stores a bounded weight before rebuilding the ring.
//
// A failed ring rebuild keeps the configured weight visible.
func (m *managedService) SetRealServerWeight(
	realServerIndex uint32,
	weight uint32,
) error {
	if err := m.PublishTarget().CheckMutable(); err != nil {
		return err
	}
	if int(realServerIndex) >= len(m.weights) {
		return fmt.Errorf("%w: %d", errRealServerIndexOutOfRange, realServerIndex)
	}

	if weight > l3bfb.MaxRealServerWeight {
		weight = l3bfb.MaxRealServerWeight
	}

	m.weights[realServerIndex] = weight
	return m.rebuildRing()
}

// rebuildRing attempts to install weighted scheduling over enabled servers.
//
// An empty ring drops new flows. Recovery requires a successful rebuild with
// at least one enabled server whose configured weight is positive.
func (m *managedService) rebuildRing() error {
	effective := make([]uint32, len(m.weights))
	for idx, weight := range m.weights {
		if m.enabled[idx] {
			effective[idx] = weight
		}
	}
	return m.PublishTarget().UpdateRing(RingFromWeights(effective))
}

// Snapshot builds an immutable response from accepted config and applied state.
//
// Stored weights remain visible even when a ring rebuild fails.
func (m *managedService) Snapshot() *xgrpc.FlatBuffer[l3bfb.GetServiceResponse] {
	builder := flatbuffers.NewBuilder(0)
	servers := make([]flatbuffers.UOffsetT, len(m.config.RealServers))
	for idx, real := range m.config.RealServers {
		destination := builder.CreateByteVector(real.DestinationAddress.AsSlice())
		source := commonfb.NewIPNetwork(real.SourceNet).Pack(builder)
		l3bfb.RealServerStateStart(builder)
		l3bfb.RealServerStateAddDestinationAddress(builder, destination)
		l3bfb.RealServerStateAddSourceNetwork(builder, source)
		l3bfb.RealServerStateAddWeight(builder, m.weights[idx])
		l3bfb.RealServerStateAddEnabled(builder, m.enabled[idx])
		servers[idx] = l3bfb.RealServerStateEnd(builder)
	}
	states := builder.CreateVectorOfTables(servers)
	l3bfb.GetServiceResponseStart(builder)
	l3bfb.GetServiceResponseAddHashMask(builder, m.config.HashMask)
	l3bfb.GetServiceResponseAddIndexMask(builder, m.config.IndexMask)
	l3bfb.GetServiceResponseAddRealServers(builder, states)
	builder.Finish(l3bfb.GetServiceResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[l3bfb.GetServiceResponse](builder)
}

type managedConfig struct {
	module ModuleHandle
}

// Module returns the shared-memory handle of the module configuration.
func (m *managedConfig) Module() *layout.CpModule {
	return m.module.Module()
}

// Retire returns the module configuration for deferred destruction.
func (m *managedConfig) Retire() freeable {
	return m.module
}

// backend keeps readers independent of serialized shared-memory mutations.
type backend struct {
	operations SharedMemoryOps

	writerMu  sync.Mutex
	mu        sync.RWMutex
	services  map[string]*managedService
	snapshots map[string]*xgrpc.FlatBuffer[l3bfb.GetServiceResponse]
	configs   map[string]*managedConfig

	// Retired handles wait for both Go readers and C generations to drain.
	//
	// Later mutations retry reclamation; reader completion never frees memory.
	objects cpobject.Objects
}

// NewBackend operates on real shared memory through the supplied agent.
func NewBackend(agent *agent.Agent, options ...cpconfig.UpdateOption) Backend {
	return NewBackendWithSharedMemory(NewSharedMemoryOps(agent, options...))
}

// NewSharedMemoryOps publishes native objects and preserves partial deletions.
func NewSharedMemoryOps(agent *agent.Agent, options ...cpconfig.UpdateOption) *agentOps {
	return &agentOps{Agent: agent, UpdateOptions: options, deleting: map[string]bool{}}
}

// NewBackendWithSharedMemory serializes writes independently of reads.
func NewBackendWithSharedMemory(operations SharedMemoryOps) *backend {
	return &backend{
		operations: operations,
		services:   map[string]*managedService{},
		snapshots:  map[string]*xgrpc.FlatBuffer[l3bfb.GetServiceResponse]{},
		configs:    map[string]*managedConfig{},
	}
}

// reclaimDeferred retries retired handles once their Go readers have drained.
//
// The caller holds the writer lock, and no reader lock spans a free.
func (m *backend) reclaimDeferred() {
	m.objects.Reclaim()
}

// deferOrFree releases a handle no reader can reach, or parks its refusal.
//
// The caller holds the writer lock.
func (m *backend) deferOrFree(handle freeable) {
	m.objects.ParkOrFree(&retainedHandle{handle: handle})
}

func (m *backend) releaseSessionRead(service, table *retainedHandle) {
	service.Release()
	table.Release()
}

func (m *backend) service(name string) (*managedService, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	service, ok := m.services[name]
	return service, ok
}

func (m *backend) CreateService(service *l3bfb.VirtualService) error {
	if service.SessionIndexSize() > l3bfb.MaxSessionIndexSize {
		return status.Errorf(codes.InvalidArgument, "session_index_size must be at most %d", l3bfb.MaxSessionIndexSize)
	}
	name := string(service.Name())

	m.writerMu.Lock()
	defer m.writerMu.Unlock()

	if _, ok := m.service(name); ok {
		return status.Errorf(codes.AlreadyExists, "virtual service %q already exists", name)
	}

	m.reclaimDeferred()

	// The descriptor is validated before any shared memory is taken, so a
	// rejected request costs the agent's arena nothing.
	config, err := buildVirtualServiceConfig(service)
	if err != nil {
		return err
	}

	workerCount := m.operations.WorkerCount()
	table, err := m.operations.CreateSessionTable(
		name, uint16(workerCount), service.SessionIndexSize(),
	)
	if err != nil {
		return fmt.Errorf("failed to create session table %q: %w", name, err)
	}

	weights := defaultWeights(len(config.RealServers))
	enabled := make([]bool, len(weights))
	object, err := m.publishService(config, name, table, weights, enabled)
	if err != nil {
		// A failed candidate leaves its table outside the published view.
		m.deferOrFree(table)
		return err
	}

	managed := &managedService{sessionTable: &retainedHandle{handle: table}}
	managed.Replace(&retainedHandle{handle: object}, config, weights, enabled)
	m.mu.Lock()
	m.services[name] = managed
	m.snapshots[name] = managed.Snapshot()
	m.mu.Unlock()
	return nil
}

func (m *backend) UpdateService(service *l3bfb.VirtualService) error {
	name := string(service.Name())

	m.writerMu.Lock()
	defer m.writerMu.Unlock()

	existing, ok := m.service(name)
	if !ok {
		return status.Errorf(codes.NotFound, "virtual service %q not found", name)
	}

	m.reclaimDeferred()

	config, err := buildVirtualServiceConfig(service)
	if err != nil {
		return err
	}

	// State and weight follow surviving destination addresses across
	// replacement. Address-keyed session pins can revive on explicit
	// re-enable.
	weights, enabled := existing.ReplacementState(config)
	object, err := m.publishService(config, name, existing.SessionTable(), weights, enabled)
	if err != nil {
		return err
	}

	// The upsert swapped the registry slot atomically; the superseded service
	// stays alive until admitted readers and referencing generations drain.
	m.mu.Lock()
	oldObject := existing.Replace(&retainedHandle{handle: object}, config, weights, enabled)
	m.snapshots[name] = existing.Snapshot()
	m.mu.Unlock()
	m.deferOrFree(oldObject)
	return nil
}

// publishService builds a fresh virtual service object under the given name,
// installs its administrative state and scheduler ring before publication.
//
// The service borrows the session table, and the caller holds the writer lock.
func (m *backend) publishService(
	config objectshm.VirtualServiceConfig,
	name string,
	table SessionTableHandle,
	weights []uint32,
	enabled []bool,
) (VirtualServiceHandle, error) {
	object, err := m.operations.CreateVirtualService(name, config, table)
	if err != nil {
		if errors.Is(err, errServiceDeleting) {
			return nil, status.Errorf(codes.FailedPrecondition, "virtual service %q has an incomplete deletion", name)
		}
		return nil, fmt.Errorf("failed to create virtual service %q: %w", name, err)
	}

	effective := make([]uint32, len(weights))
	for idx, active := range enabled {
		if !active {
			continue
		}
		if err := object.SetRealServerState(uint32(idx), true); err != nil {
			m.deferOrFree(object)
			return nil, fmt.Errorf("failed to initialize real server state: %w", err)
		}
		effective[idx] = weights[idx]
	}
	if err := object.UpdateRing(RingFromWeights(effective)); err != nil {
		m.deferOrFree(object)
		return nil, fmt.Errorf("failed to populate real server ring: %w", err)
	}

	if err := object.Publish(); err != nil {
		m.deferOrFree(object)
		return nil, fmt.Errorf("failed to publish virtual service %q: %w", name, err)
	}

	return object, nil
}

func (m *backend) DeleteService(name string) error {
	m.writerMu.Lock()
	defer m.writerMu.Unlock()

	existing, ok := m.service(name)
	if !ok {
		return status.Errorf(codes.NotFound, "virtual service %q not found", name)
	}

	if err := m.operations.DeleteVirtualService(name, existing.SessionTable()); err != nil {
		if errors.Is(err, cpconfig.ErrObjectLinked) || errors.Is(err, cpconfig.ErrObjectReplaced) {
			return status.Errorf(codes.FailedPrecondition, "failed to delete virtual service %q: %v", name, err)
		}
		return fmt.Errorf("failed to delete virtual service %q: %w", name, err)
	}

	// The service and table remain owned until readers and generations drain.
	m.mu.Lock()
	delete(m.services, name)
	delete(m.snapshots, name)
	m.mu.Unlock()
	m.reclaimDeferred()
	object, table := existing.Handles()
	m.deferOrFree(object)
	m.deferOrFree(table)
	return nil
}

func (m *backend) ListServices() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.services))
	for name := range m.services {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (m *backend) UpdateModuleConfig(config *l3bfb.ModuleConfig) error {
	name := string(config.Name())

	m.writerMu.Lock()
	defer m.writerMu.Unlock()

	// Resolve the service each rule names before building anything; the
	// rules themselves carry the names into the module configuration.
	rules := make([]moduleshm.DestinationFilterRule, 0, config.DestinationFilterRulesLength())
	var rule l3bfb.DestinationFilterRule
	for idx := range config.DestinationFilterRulesLength() {
		config.DestinationFilterRules(&rule, idx)
		serviceName := string(rule.Service())
		service, ok := m.service(serviceName)
		if !ok {
			return status.Errorf(codes.NotFound, "unknown virtual service %q", serviceName)
		}
		if err := service.PublishTarget().CheckMutable(); err != nil {
			if errors.Is(err, errServiceDeleting) {
				return status.Errorf(codes.FailedPrecondition, "virtual service %q has an incomplete deletion", serviceName)
			}
			return fmt.Errorf("failed to check virtual service %q: %w", serviceName, err)
		}

		net6s, err := networks6(rule.Net6sLength(), rule.Net6s)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "invalid net6s: %v", err)
		}
		net4s, err := networks4(rule.Net4sLength(), rule.Net4s)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "invalid net4s: %v", err)
		}
		protoRanges := make(filter.ProtoRanges, rule.ProtoRangesLength())
		var interval filterfb.ProtoRange
		for idx := range protoRanges {
			rule.ProtoRanges(&interval, idx)
			from, to := interval.From(), interval.To()
			if from > to || to > math.MaxUint16 {
				return status.Errorf(codes.InvalidArgument, "invalid protocol range %d..%d", from, to)
			}
			protoRanges[idx] = filter.ProtoRange{From: uint16(from), To: uint16(to)}
		}

		rules = append(rules, moduleshm.DestinationFilterRule{
			Net6s:          net6s,
			Net4s:          net4s,
			ProtoRanges:    protoRanges,
			VirtualService: serviceName,
		})
	}

	m.reclaimDeferred()

	// A module configuration is immutable once published: build a fresh one
	// per update and retire the module it replaces.
	module, err := m.operations.NewModuleConfig(name)
	if err != nil {
		return fmt.Errorf("failed to create module config %q: %w", name, err)
	}
	if err := module.Update(rules); err != nil {
		m.deferOrFree(module)
		return fmt.Errorf("failed to update module config %q: %w", name, err)
	}

	managed := &managedConfig{module: module}
	previous, ok := m.configs[name]

	modules := make([]*layout.CpModule, 0, len(m.configs)+1)
	for configName, current := range m.configs {
		if configName != name {
			modules = append(modules, current.Module())
		}
	}
	modules = append(modules, managed.Module())
	if err := m.operations.UpdateModules(modules); err != nil {
		m.deferOrFree(module)
		return fmt.Errorf("failed to update module config %q: %w", name, err)
	}

	m.mu.Lock()
	m.configs[name] = managed
	m.mu.Unlock()
	if ok {
		m.deferOrFree(previous.Retire())
	}
	return nil
}

func (m *backend) ListModuleConfigs() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.configs))
	for name := range m.configs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (m *backend) UpdateRealServerState(
	service string,
	realServerIndex uint32,
	enabled bool,
) error {
	m.writerMu.Lock()
	defer m.writerMu.Unlock()

	existing, ok := m.service(service)
	if !ok {
		return status.Errorf(codes.NotFound, "virtual service %q not found", service)
	}

	m.reclaimDeferred()

	err := existing.SetRealServerState(realServerIndex, enabled)
	m.mu.Lock()
	m.snapshots[service] = existing.Snapshot()
	m.mu.Unlock()
	if err != nil {
		code := codes.Internal
		if errors.Is(err, errRealServerIndexOutOfRange) {
			code = codes.InvalidArgument
		} else if errors.Is(err, errServiceDeleting) {
			code = codes.FailedPrecondition
		}
		return status.Errorf(
			code,
			"failed to set the state of real server %d of %q: %v", realServerIndex, service, err,
		)
	}
	return nil
}

func (m *backend) UpdateRealServerWeight(
	service string,
	realServerIndex uint32,
	weight uint32,
) error {
	m.writerMu.Lock()
	defer m.writerMu.Unlock()

	existing, ok := m.service(service)
	if !ok {
		return status.Errorf(codes.NotFound, "virtual service %q not found", service)
	}

	m.reclaimDeferred()

	err := existing.SetRealServerWeight(realServerIndex, weight)
	m.mu.Lock()
	m.snapshots[service] = existing.Snapshot()
	m.mu.Unlock()
	if err != nil {
		code := codes.Internal
		if errors.Is(err, errRealServerIndexOutOfRange) {
			code = codes.InvalidArgument
		} else if errors.Is(err, errServiceDeleting) {
			code = codes.FailedPrecondition
		}
		return status.Errorf(
			code,
			"failed to set the weight of real server %d of %q: %v", realServerIndex, service, err,
		)
	}
	return nil
}

// familyLabel names the address family of an address for error messages.
func familyLabel(address netip.Addr) string {
	if address.Is4() {
		return "IPv4"
	}
	return "IPv6"
}

func (m *backend) ListSessions(
	service string,
	cursor uint64,
	limit uint32,
) ([]objectshm.Session, uint64, uint64, error) {
	m.mu.Lock()

	existing, ok := m.services[service]
	if !ok {
		m.mu.Unlock()
		return nil, 0, 0, status.Errorf(codes.NotFound, "virtual service %q not found", service)
	}
	object, table := existing.AdmitSessionRead()
	m.mu.Unlock()
	defer m.releaseSessionRead(object, table)

	if limit == 0 {
		limit = defaultSessionPageLimit
	}
	if limit > maxSessionPageLimit {
		limit = maxSessionPageLimit
	}
	return object.VirtualService().ReadSessions(cursor, limit)
}

func (m *backend) GetService(service string) (*xgrpc.FlatBuffer[l3bfb.GetServiceResponse], error) {
	m.mu.RLock()
	snapshot, ok := m.snapshots[service]
	m.mu.RUnlock()
	if !ok {
		return nil, status.Errorf(codes.NotFound, "virtual service %q not found", service)
	}
	return snapshot, nil
}

const (
	// defaultSessionPageLimit bounds a ListSessions page when the caller
	// asks for no explicit limit.
	defaultSessionPageLimit = 1000
	// maxSessionPageLimit caps a requested page so a huge limit cannot
	// translate into a huge allocation.
	maxSessionPageLimit = 100000
)

// defaultWeights returns one weight per real server, defaulting to 1.
func defaultWeights(realServerCount int) []uint32 {
	weights := make([]uint32, realServerCount)
	for idx := range weights {
		weights[idx] = 1
	}
	return weights
}

// RingFromWeights expands per-server weights into a weighted-round-robin
// scheduler ring: each server index appears as many times as its weight, but
// the occurrences are interleaved so a heavy server is spread evenly across
// the ring rather than clustered.
func RingFromWeights(weights []uint32) []uint32 {
	var total uint32
	for _, weight := range weights {
		total += weight
	}
	if total == 0 {
		return nil
	}

	// Classic interleaved WRR: accumulate each weight every step, emit the
	// server with the largest accumulated value, then subtract the total from
	// it. This yields an evenly distributed sequence.
	current := make([]int64, len(weights))
	ring := make([]uint32, 0, total)
	for range total {
		for idx := range weights {
			current[idx] += int64(weights[idx])
		}

		best := 0
		for idx := range weights {
			if current[idx] > current[best] {
				best = idx
			}
		}

		ring = append(ring, uint32(best))
		current[best] -= int64(total)
	}
	return ring
}

func networks4(count int, read func(*commonfb.IPv4Network, int) bool) ([]xnetip.Contiguous[xnetip.Network4], error) {
	networks := make([]xnetip.Contiguous[xnetip.Network4], count)
	var network commonfb.IPv4Network
	for idx := range networks {
		read(&network, idx)
		block, err := network.ToContiguous()
		if err != nil {
			return nil, fmt.Errorf("network[%d]: %w", idx, err)
		}
		networks[idx] = block
	}
	return networks, nil
}

func networks6(count int, read func(*commonfb.IPv6Network, int) bool) ([]xnetip.BiContiguous, error) {
	networks := make([]xnetip.BiContiguous, count)
	var network commonfb.IPv6Network
	for idx := range networks {
		read(&network, idx)
		block, err := network.ToBiContiguous()
		if err != nil {
			return nil, fmt.Errorf("network[%d]: %w", idx, err)
		}
		networks[idx] = block
	}
	return networks, nil
}

func buildVirtualServiceConfig(
	service *l3bfb.VirtualService,
) (objectshm.VirtualServiceConfig, error) {
	invalid := func(reason string) error {
		return status.Errorf(codes.InvalidArgument, "invalid virtual service %q: %s", string(service.Name()), reason)
	}

	var timeouts objectshm.SessionTimeouts
	if policy := service.SessionTimeouts(nil); policy != nil {
		timeouts = objectshm.SessionTimeouts{
			TCP: policy.Tcp(), TCPSyn: policy.TcpSyn(), TCPSynAck: policy.TcpSynAck(),
			TCPFin: policy.TcpFin(), UDP: policy.Udp(), Other: policy.Other(),
		}
	}

	realServers := make([]objectshm.RealServer, 0, service.RealServersLength())
	seen := map[netip.Addr]struct{}{}
	var server l3bfb.RealServer
	for idx := range service.RealServersLength() {
		service.RealServers(&server, idx)
		destinationAddress, ok := netip.AddrFromSlice(server.DestinationAddressBytes())
		if !ok {
			return objectshm.VirtualServiceConfig{}, invalid("real server destination address is not a valid 4- or 16-byte IP address")
		}
		if _, ok := seen[destinationAddress]; ok {
			return objectshm.VirtualServiceConfig{}, invalid("duplicate real server destination address")
		}
		seen[destinationAddress] = struct{}{}

		sourceNet, err := server.SourceNetwork(nil).ToNetwork()
		if err != nil {
			return objectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf("invalid real server source network: %v", err))
		}

		family := objectshm.IPv4
		if destinationAddress.Is6() {
			family = objectshm.IPv6
		}

		// The tunnel family selects which union members the dataplane
		// serializes; a mixed pair would read the wrong bytes or panic
		// on the address conversion below.
		sourceNetAddr := sourceNet.Addr()
		if sourceNetAddr.Is4() != destinationAddress.Is4() {
			return objectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf(
				"real server %d pairs a %s destination with a %s source network",
				len(realServers), familyLabel(destinationAddress), familyLabel(sourceNetAddr),
			))
		}

		realServers = append(realServers, objectshm.RealServer{
			Type:               family,
			DestinationAddress: destinationAddress,
			SourceNet:          sourceNet,
		})
	}

	sourceFilterRules := make([]objectshm.SourceFilterRule, 0, service.SourceFilterRulesLength())
	var rule l3bfb.SourceFilterRule
	for idx := range service.SourceFilterRulesLength() {
		service.SourceFilterRules(&rule, idx)
		net6s, err := networks6(rule.Net6sLength(), rule.Net6s)
		if err != nil {
			return objectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf("invalid source net6s: %v", err))
		}
		net4s, err := networks4(rule.Net4sLength(), rule.Net4s)
		if err != nil {
			return objectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf("invalid source net4s: %v", err))
		}
		portRanges := make(filter.PortRanges, rule.PortRangesLength())
		var interval filterfb.PortRange
		for idx := range portRanges {
			rule.PortRanges(&interval, idx)
			from, to := interval.From(), interval.To()
			if from > to || to > math.MaxUint16 {
				return objectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf("invalid source port range %d..%d", from, to))
			}
			portRanges[idx] = filter.PortRange{From: uint16(from), To: uint16(to)}
		}

		sourceFilterRules = append(sourceFilterRules, objectshm.SourceFilterRule{
			Net6s:      net6s,
			Net4s:      net4s,
			PortRanges: portRanges,
		})
	}

	return objectshm.VirtualServiceConfig{
		SourceFilterRules: sourceFilterRules,
		RealServers:       realServers,
		HashMask:          service.HashMask(),
		IndexMask:         service.IndexMask(),
		RingCapacity:      uint32(len(realServers)) * l3bfb.MaxRealServerWeight,
		SchedulerFlags:    service.SchedulerFlags(),
		Flags:             service.Flags(),
		DSCPFlags:         service.DscpFlags(),
		SessionTimeouts:   timeouts,
	}, nil
}
