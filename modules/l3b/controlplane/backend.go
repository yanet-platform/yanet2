package l3b

import (
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/bindings/go/filterpbconv/v1"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/cpobject"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Backend abstracts the shared-memory operations behind the l3b service.
type Backend interface {
	// CreateService creates a named virtual service.
	CreateService(service *l3bpb.VirtualService) error
	// UpdateService replaces an existing named virtual service.
	UpdateService(service *l3bpb.VirtualService) error
	// DeleteService removes a named virtual service.
	DeleteService(name string) error
	// ListServices returns the names of all virtual services.
	ListServices() []string
	// UpdateModuleConfig installs destination filters and services into a
	// named module configuration and publishes it.
	UpdateModuleConfig(config *l3bpb.ModuleConfig) error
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
	) ([]l3bobjectshm.Session, uint64, uint64, error)
	// GetService returns an owned snapshot of accepted configuration and state.
	//
	// Runtime state and weights become visible after the shared-memory call
	// returns, including applied changes when a ring rebuild fails.
	GetService(service string) (*l3bpb.GetServiceResponse, error)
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
	Free() error
	Publish() error
	UpdateRing([]uint32) error
	SetRealServerState(uint32, bool) error
	ReadSessions(uint64, uint32) ([]l3bobjectshm.Session, uint64, uint64, error)
}

// ModuleHandle is a module configuration owned by the backend.
type ModuleHandle interface {
	Free() error
	Module() *layout.CpModule
}

// SharedMemoryOps separates allocation and publication from backend bookkeeping.
type SharedMemoryOps interface {
	WorkerCount() uint32
	CreateSessionTable(string, uint16, uint32) (SessionTableHandle, error)
	CreateVirtualService(string, l3bobjectshm.VirtualServiceConfig, SessionTableHandle) (VirtualServiceHandle, error)
	DeleteVirtualService(string) error
	NewModuleConfig(string, []l3bshm.DestinationFilterRule) (ModuleHandle, error)
	DeleteSessionTable(string) error
	UpdateModules([]*layout.CpModule) error
}

type agentOps struct {
	agent   *agent.Agent
	options []cpconfig.UpdateOption
}

func (m agentOps) WorkerCount() uint32 { return uint32(m.agent.Instance.Dp.WorkerCount) }
func (m agentOps) CreateSessionTable(name string, workers uint16, size uint32) (SessionTableHandle, error) {
	return l3bobjectshm.NewSessionTable(m.agent, name, workers, size, 0)
}
func (m agentOps) CreateVirtualService(name string, config l3bobjectshm.VirtualServiceConfig, table SessionTableHandle) (VirtualServiceHandle, error) {
	sharedTable, ok := table.(*l3bobjectshm.SessionTableObject)
	if !ok {
		return nil, fmt.Errorf("invalid session table handle for virtual service %q: %T", name, table)
	}
	object, err := l3bobjectshm.NewVirtualService(m.agent, name, sharedTable, config)
	if err != nil {
		return nil, err
	}
	return agentService{object: object, operations: m}, nil
}
func (m agentOps) DeleteVirtualService(name string) error {
	return cpconfig.DeleteObject(m.agent.Instance, l3bobjectshm.VirtualServiceObjectType, name, m.options...)
}
func (m agentOps) DeleteSessionTable(name string) error {
	err := cpconfig.DeleteObject(m.agent.Instance, l3bobjectshm.SessionTableObjectType, name, m.options...)
	if errors.Is(err, cpconfig.ErrNotFound) {
		return errors.Join(err, cerrors.NotFound)
	}
	return err
}
func (m agentOps) NewModuleConfig(name string, rules []l3bshm.DestinationFilterRule) (ModuleHandle, error) {
	module, err := l3bshm.NewModule(m.agent, name, rules)
	if err != nil {
		return nil, err
	}
	return &nativeModule{module: module}, nil
}
func (m agentOps) UpdateModules(modules []*layout.CpModule) error {
	return cpconfig.UpdateModules(m.agent.Instance, modules, m.options...)
}

type nativeModule struct{ module *layout.CpModule }

func (m *nativeModule) Module() *layout.CpModule { return m.module }
func (m *nativeModule) Free() error {
	if m.module == nil {
		return nil
	}
	if err := l3bshm.FreeModule(m.module); err != nil {
		return err
	}
	m.module = nil
	return nil
}

type agentService struct {
	object     *l3bobjectshm.VirtualServiceObject
	operations agentOps
}

func (m agentService) Free() error    { return m.object.Free() }
func (m agentService) Publish() error { return m.operations.Publish(m.object) }
func (m agentOps) Publish(object *l3bobjectshm.VirtualServiceObject) error {
	return object.Publish(m.agent, m.options...)
}
func (m agentOps) ReadSessions(object *l3bobjectshm.VirtualServiceObject, cursor uint64, limit uint32) ([]l3bobjectshm.Session, uint64, uint64, error) {
	return object.ReadSessions(m.agent, cursor, limit)
}
func (m agentService) UpdateRing(indexes []uint32) error { return m.object.UpdateRing(indexes) }
func (m agentService) SetRealServerState(index uint32, enabled bool) error {
	return m.object.SetRealServerState(index, enabled)
}
func (m agentService) ReadSessions(cursor uint64, limit uint32) ([]l3bobjectshm.Session, uint64, uint64, error) {
	return m.operations.ReadSessions(m.object, cursor, limit)
}

type retirementAgent struct{ operations SharedMemoryOps }

func (m retirementAgent) DeleteObject(objectType, name string) error {
	return m.operations.DeleteSessionTable(name)
}
func (m retirementAgent) DeleteModuleConfig(moduleType, name string) error { return nil }

type retainedHandle struct {
	handle  freeable
	readers atomic.Int64
}

// Free leaves still-referenced allocations available for a later retry.
func (m *retainedHandle) Free() error {
	if m.HasReaders() {
		return cerrors.ErrStillReferenced
	}
	return m.handle.Free()
}

// HasReaders gates destruction while a reader can still reach the allocation.
func (m *retainedHandle) HasReaders() bool { return m.readers.Load() != 0 }

// Admit keeps the allocation alive for a reader admitted under the view lock.
func (m *retainedHandle) Admit() { m.readers.Add(1) }

// Release ends a reader's lease without freeing memory.
func (m *retainedHandle) Release() {
	m.readers.Add(-1)
}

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
	config       l3bobjectshm.VirtualServiceConfig
	// Configured weights survive disabling and re-enabling real servers.
	weights []uint32
	// Traffic state changes precede ring rebuilding; disabled servers leave the
	// ring only after a successful rebuild.
	enabled []bool
}

// Replace commits a published generation and returns the superseded allocation.
func (m *managedService) Replace(
	object *retainedHandle,
	config l3bobjectshm.VirtualServiceConfig,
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
func (m *managedService) ReplacementState(config l3bobjectshm.VirtualServiceConfig) ([]uint32, []bool) {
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
	if int(realServerIndex) >= len(m.weights) {
		return fmt.Errorf("%w: %d", errRealServerIndexOutOfRange, realServerIndex)
	}

	if weight > l3bpb.MaxRealServerWeight {
		weight = l3bpb.MaxRealServerWeight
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

// Snapshot builds an owned response from accepted config and applied state.
//
// Stored weights remain visible even when a ring rebuild fails.
func (m *managedService) Snapshot() *l3bpb.GetServiceResponse {
	realServers := make([]*l3bpb.RealServerState, 0, len(m.config.RealServers))
	for idx, real := range m.config.RealServers {
		realServers = append(realServers, &l3bpb.RealServerState{
			DestinationAddress: real.DestinationAddress.AsSlice(),
			SourceNetwork:      commonpb.NewIPNetworkFrom(real.SourceNet),
			Weight:             m.weights[idx],
			Enabled:            m.enabled[idx],
		})
	}
	return &l3bpb.GetServiceResponse{
		HashMask:    m.config.HashMask,
		IndexMask:   m.config.IndexMask,
		RealServers: realServers,
	}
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
	snapshots map[string]*l3bpb.GetServiceResponse
	configs   map[string]*managedConfig

	objects *cpobject.Objects
}

// NewBackend operates on real shared memory through the supplied agent.
func NewBackend(owner *agent.Agent, options ...cpconfig.UpdateOption) Backend {
	return NewBackendWithSharedMemory(NewSharedMemoryOps(owner, options...))
}

// NewSharedMemoryOps publishes through the native agent and delivery options.
func NewSharedMemoryOps(owner *agent.Agent, options ...cpconfig.UpdateOption) agentOps {
	return agentOps{agent: owner, options: options}
}

// NewBackendWithSharedMemory serializes writes independently of reads.
func NewBackendWithSharedMemory(operations SharedMemoryOps) *backend {
	return &backend{
		operations: operations,
		objects:    cpobject.NewObjects(retirementAgent{operations: operations}, l3bobjectshm.SessionTableObjectType),
		services:   map[string]*managedService{},
		snapshots:  map[string]*l3bpb.GetServiceResponse{},
		configs:    map[string]*managedConfig{},
	}
}

// reclaimDeferred retries pending table deletions and frees after readers drain.
func (m *backend) reclaimDeferred() { m.objects.Reclaim() }

func (m *backend) deferOrFree(handle freeable)   { m.retire(&retainedHandle{handle: handle}) }
func (m *backend) retire(handle *retainedHandle) { m.objects.ParkOrFree(handle) }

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

func (m *backend) CreateService(service *l3bpb.VirtualService) error {
	if service.GetSessionIndexSize() > l3bpb.MaxSessionIndexSize {
		return status.Errorf(codes.InvalidArgument, "session_index_size must be at most %d", l3bpb.MaxSessionIndexSize)
	}
	name := service.GetName()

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
		name, uint16(workerCount), service.GetSessionIndexSize(),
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

	m.objects.Displace(name)
	managed := &managedService{sessionTable: &retainedHandle{handle: table}}
	managed.Replace(&retainedHandle{handle: object}, config, weights, enabled)
	m.mu.Lock()
	m.services[name] = managed
	m.snapshots[name] = managed.Snapshot()
	m.mu.Unlock()
	return nil
}

func (m *backend) UpdateService(service *l3bpb.VirtualService) error {
	name := service.GetName()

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

	// State and weight follow surviving destination addresses across replacement.
	//
	// shortcut: address-keyed session pins can revive on explicit re-enable;
	// incarnation isolation requires incarnation-aware resolution.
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
	m.retire(oldObject)
	return nil
}

// publishService builds a fresh virtual service object under the given name,
// installs its administrative state and scheduler ring before publication.
//
// The service borrows the session table, and the caller holds the writer lock.
func (m *backend) publishService(
	config l3bobjectshm.VirtualServiceConfig,
	name string,
	table SessionTableHandle,
	weights []uint32,
	enabled []bool,
) (VirtualServiceHandle, error) {
	object, err := m.operations.CreateVirtualService(name, config, table)
	if err != nil {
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

	if err := m.operations.DeleteVirtualService(name); err != nil {
		if errors.Is(err, cpconfig.ErrObjectLinked) {
			return status.Errorf(codes.FailedPrecondition, "failed to delete virtual service %q: %v", name, err)
		}
		return fmt.Errorf("failed to delete virtual service %q: %w", name, err)
	}

	// The service and table remain owned until readers and generations drain.
	m.mu.Lock()
	delete(m.services, name)
	delete(m.snapshots, name)
	m.mu.Unlock()
	object, table := existing.Handles()
	m.reclaimDeferred()
	m.retire(object)
	m.objects.Retire(name, table, "")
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

func (m *backend) UpdateModuleConfig(config *l3bpb.ModuleConfig) error {
	name := config.GetName()

	m.writerMu.Lock()
	defer m.writerMu.Unlock()

	// Resolve the service each rule names before building anything; the
	// rules themselves carry the names into the module configuration.
	rules := make([]l3bshm.DestinationFilterRule, 0, len(config.GetDestinationFilterRules()))
	for _, rule := range config.GetDestinationFilterRules() {
		serviceName := rule.GetService()
		if _, ok := m.service(serviceName); !ok {
			return status.Errorf(codes.NotFound, "unknown virtual service %q", serviceName)
		}

		net6s, err := filterpbconv.ToNet6sFromNetworks(rule.GetNet6S())
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "invalid net6s: %s", status.Convert(err).Message())
		}
		net4s, err := filterpbconv.ToNet4sFromNetworks(rule.GetNet4S())
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "invalid net4s: %s", status.Convert(err).Message())
		}
		protoRanges, err := filterpbconv.ToProtoRanges(rule.GetProtoRanges())
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "invalid proto ranges: %s", status.Convert(err).Message())
		}

		rules = append(rules, l3bshm.DestinationFilterRule{
			Net6s:          net6s,
			Net4s:          net4s,
			ProtoRanges:    protoRanges,
			VirtualService: serviceName,
		})
	}

	m.reclaimDeferred()

	// A module configuration is immutable once published: build a fresh one
	// per update and retire the module it replaces.
	module, err := m.operations.NewModuleConfig(name, rules)
	if err != nil {
		return fmt.Errorf("failed to create module config %q: %w", name, err)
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
) ([]l3bobjectshm.Session, uint64, uint64, error) {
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

func (m *backend) GetService(service string) (*l3bpb.GetServiceResponse, error) {
	m.mu.RLock()
	snapshot, ok := m.snapshots[service]
	m.mu.RUnlock()
	if !ok {
		return nil, status.Errorf(codes.NotFound, "virtual service %q not found", service)
	}
	return proto.Clone(snapshot).(*l3bpb.GetServiceResponse), nil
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

func buildVirtualServiceConfig(
	service *l3bpb.VirtualService,
) (l3bobjectshm.VirtualServiceConfig, error) {
	invalid := func(reason string) error {
		return status.Errorf(codes.InvalidArgument, "invalid virtual service %q: %s", service.GetName(), reason)
	}

	policy := service.GetSessionTimeouts()

	realServers := make([]l3bobjectshm.RealServer, 0, len(service.GetRealServers()))
	seen := map[netip.Addr]struct{}{}
	for _, server := range service.GetRealServers() {
		destinationAddress, ok := netip.AddrFromSlice(server.GetDestinationAddress())
		if !ok {
			return l3bobjectshm.VirtualServiceConfig{}, invalid("real server destination address is not a valid 4- or 16-byte IP address")
		}
		if _, ok := seen[destinationAddress]; ok {
			return l3bobjectshm.VirtualServiceConfig{}, invalid("duplicate real server destination address")
		}
		seen[destinationAddress] = struct{}{}

		sourceNet, err := server.GetSourceNetwork().ToNetwork()
		if err != nil {
			return l3bobjectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf("invalid real server source network: %v", err))
		}

		family := l3bobjectshm.IPv4
		if destinationAddress.Is6() {
			family = l3bobjectshm.IPv6
		}

		// The tunnel family selects which union members the dataplane
		// serializes; a mixed pair would read the wrong bytes or panic
		// on the address conversion below.
		sourceNetAddr := sourceNet.Addr()
		if sourceNetAddr.Is4() != destinationAddress.Is4() {
			return l3bobjectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf(
				"real server %d pairs a %s destination with a %s source network",
				len(realServers), familyLabel(destinationAddress), familyLabel(sourceNetAddr),
			))
		}

		realServers = append(realServers, l3bobjectshm.RealServer{
			Type:               family,
			DestinationAddress: destinationAddress,
			SourceNet:          sourceNet,
		})
	}

	sourceFilterRules := make([]l3bobjectshm.SourceFilterRule, 0, len(service.GetSourceFilterRules()))
	for _, rule := range service.GetSourceFilterRules() {
		net6s, err := filterpbconv.ToNet6sFromNetworks(rule.GetNet6S())
		if err != nil {
			return l3bobjectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf("invalid source net6s: %s", status.Convert(err).Message()))
		}
		net4s, err := filterpbconv.ToNet4sFromNetworks(rule.GetNet4S())
		if err != nil {
			return l3bobjectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf("invalid source net4s: %s", status.Convert(err).Message()))
		}
		portRanges, err := filterpbconv.ToPortRanges(rule.GetPortRanges())
		if err != nil {
			return l3bobjectshm.VirtualServiceConfig{}, invalid(fmt.Sprintf("invalid source port ranges: %s", status.Convert(err).Message()))
		}

		sourceFilterRules = append(sourceFilterRules, l3bobjectshm.SourceFilterRule{
			Net6s:      net6s,
			Net4s:      net4s,
			PortRanges: portRanges,
		})
	}

	return l3bobjectshm.VirtualServiceConfig{
		SourceFilterRules: sourceFilterRules,
		RealServers:       realServers,
		HashMask:          service.GetHashMask(),
		IndexMask:         service.GetIndexMask(),
		RingCapacity:      uint32(len(realServers)) * l3bpb.MaxRealServerWeight,
		SchedulerFlags:    service.GetSchedulerFlags(),
		Flags:             service.GetFlags(),
		DSCPFlags:         service.GetDscpFlags(),
		SessionTimeouts: l3bobjectshm.SessionTimeouts{
			TCP:       policy.GetTcp(),
			TCPSyn:    policy.GetTcpSyn(),
			TCPSynAck: policy.GetTcpSynAck(),
			TCPFin:    policy.GetTcpFin(),
			UDP:       policy.GetUdp(),
			Other:     policy.GetOther(),
		},
	}, nil
}
