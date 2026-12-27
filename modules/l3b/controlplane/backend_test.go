package l3b_test

import (
	"errors"
	"math"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	controlplane "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v1"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

var errFakeRing = errors.New("ring update failed")

// waitForBackendSignal waits for a channel barrier and fails on a deadlock.
func waitForBackendSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("backend did not reach the channel barrier")
	}
}

// waitForBackendResult bounds assertions while teardown still joins the call.
func waitForBackendResult(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("backend call did not complete")
		return nil
	}
}

// backendWorkers releases owned barriers before joining every started call.
type backendWorkers struct {
	releases    []func()
	completions []<-chan struct{}
}

// newBackendWorkers joins calls before previously registered fixture cleanup.
func newBackendWorkers(t *testing.T, barriers ...chan struct{}) *backendWorkers {
	t.Helper()
	m := &backendWorkers{}
	for _, barrier := range barriers {
		var releaseOnce sync.Once
		m.releases = append(m.releases, func() {
			releaseOnce.Do(func() { close(barrier) })
		})
	}
	t.Cleanup(func() {
		for _, release := range m.releases {
			release()
		}
		for _, completion := range m.completions {
			<-completion
		}
	})
	return m
}

// Start registers a call for teardown before launching it asynchronously.
func (m *backendWorkers) Start(call func()) <-chan struct{} {
	completion := make(chan struct{})
	m.completions = append(m.completions, completion)
	go func() {
		defer close(completion)
		call()
	}()
	return completion
}

// Run buffers the result so teardown can join an unobserved call.
func (m *backendWorkers) Run(call func() error) <-chan error {
	result := make(chan error, 1)
	m.Start(func() { result <- call() })
	return result
}

// Release opens an owned barrier at most once, including during teardown.
func (m *backendWorkers) Release(idx int) {
	m.releases[idx]()
}

// fakeSharedMemory exposes barriers and injected failures without C allocations.
type fakeSharedMemory struct {
	Hook     func(string) error
	Services []*fakeVirtualService
	Tables   []*fakeSessionTable
}

// Call runs an operation's configured barrier or failure hook.
func (m *fakeSharedMemory) Call(operation string) error {
	if m.Hook != nil {
		return m.Hook(operation)
	}
	return nil
}

func (m *fakeSharedMemory) WorkerCount() uint32 { return 1 }

func (m *fakeSharedMemory) CreateSessionTable(name string, workers uint16, size uint32) (controlplane.SessionTableHandle, error) {
	if err := m.Call("create-table"); err != nil {
		return nil, err
	}
	table := &fakeSessionTable{Operations: m, SessionIndexSize: size}
	m.Tables = append(m.Tables, table)
	return table, nil
}

func (m *fakeSharedMemory) CreateVirtualService(name string, config objectshm.VirtualServiceConfig, table controlplane.SessionTableHandle) (controlplane.VirtualServiceHandle, error) {
	if err := m.Call("create-service"); err != nil {
		return nil, err
	}
	service := &fakeVirtualService{Operations: m}
	m.Services = append(m.Services, service)
	return service, nil
}

func (m *fakeSharedMemory) DeleteVirtualService(name string, table controlplane.SessionTableHandle) error {
	return m.Call("delete-service")
}

func (m *fakeSharedMemory) NewModuleConfig(name string) (controlplane.ModuleHandle, error) {
	if err := m.Call("create-module"); err != nil {
		return nil, err
	}
	return &fakeModule{Operations: m}, nil
}

func (m *fakeSharedMemory) UpdateModules(modules []*layout.CpModule) error {
	return m.Call("publish-module")
}

// fakeVirtualService distinguishes refused frees from successful destruction.
type fakeVirtualService struct {
	Operations   *fakeSharedMemory
	FreeCalls    atomic.Int32
	Refusals     atomic.Int32
	Destructions atomic.Int32
	Sessions     []objectshm.Session
	NextCursor   uint64
	CurrentTime  uint64
}

func (m *fakeVirtualService) Free() error {
	if err := m.Operations.Call("free-service"); err != nil {
		return err
	}
	m.FreeCalls.Add(1)
	if m.Refusals.Load() > 0 {
		m.Refusals.Add(-1)
		return cpconfig.ErrStillReferenced
	}
	m.Destructions.Add(1)
	return nil
}

func (m *fakeVirtualService) Publish() error { return m.Operations.Call("publish-service") }
func (m *fakeVirtualService) UpdateRing(indexes []uint32) error {
	return m.Operations.Call("update-ring")
}
func (m *fakeVirtualService) CheckMutable() error { return nil }

func (m *fakeVirtualService) SetRealServerState(index uint32, enabled bool) error {
	return m.Operations.Call("set-state")
}
func (m *fakeVirtualService) ReadSessions(cursor uint64, limit uint32) ([]objectshm.Session, uint64, uint64, error) {
	if err := m.Operations.Call("read-sessions"); err != nil {
		return nil, 0, 0, err
	}
	return m.Sessions, m.NextCursor, m.CurrentTime, nil
}

// fakeSessionTable records a table's lifetime across service generations.
type fakeSessionTable struct {
	Operations       *fakeSharedMemory
	SessionIndexSize uint32
	FreeCalls        atomic.Int32
	Destructions     atomic.Int32
}

func (m *fakeSessionTable) Free() error {
	if err := m.Operations.Call("free-table"); err != nil {
		return err
	}
	m.FreeCalls.Add(1)
	m.Destructions.Add(1)
	return nil
}

// fakeModule supports module barriers without entering the C publication path.
type fakeModule struct{ Operations *fakeSharedMemory }

func (m *fakeModule) Free() error { return m.Operations.Call("free-module") }
func (m *fakeModule) Update(rules []moduleshm.DestinationFilterRule) error {
	return m.Operations.Call("update-module")
}
func (m *fakeModule) Module() *layout.CpModule { return nil }

// recordingModuleOps records real module submissions without changing ownership.
type recordingModuleOps struct {
	controlplane.SharedMemoryOps
	Modules          []*recordedModule
	Submissions      [][]unsafe.Pointer
	PublicationError error
}

func (m *recordingModuleOps) NewModuleConfig(name string) (controlplane.ModuleHandle, error) {
	module, err := m.SharedMemoryOps.NewModuleConfig(name)
	if err != nil {
		return nil, err
	}
	recorded := &recordedModule{
		ModuleHandle: module,
	}
	m.Modules = append(m.Modules, recorded)
	return recorded, nil
}

func (m *recordingModuleOps) UpdateModules(modules []*layout.CpModule) error {
	tokens := make([]unsafe.Pointer, len(modules))
	for idx, module := range modules {
		tokens[idx] = unsafe.Pointer(module)
	}
	m.Submissions = append(m.Submissions, tokens)
	if m.PublicationError != nil {
		return m.PublicationError
	}
	return m.SharedMemoryOps.UpdateModules(modules)
}

// recordedModule separates destruction attempts from successful C reclamation.
//
// Comparison tokens are snapshots taken before reclamation. Destruction counts
// belong to individual allocations, independent of reused addresses.
type recordedModule struct {
	controlplane.ModuleHandle
	Token        unsafe.Pointer
	Updates      [][]moduleshm.DestinationFilterRule
	FreeCalls    int
	FreeResults  []error
	Destructions int
}

func (m *recordedModule) Update(rules []moduleshm.DestinationFilterRule) error {
	if err := m.ModuleHandle.Update(rules); err != nil {
		return err
	}
	m.Token = unsafe.Pointer(m.Module())
	m.Updates = append(m.Updates, append([]moduleshm.DestinationFilterRule(nil), rules...))
	return nil
}

func (m *recordedModule) Free() error {
	m.FreeCalls++
	hadAllocation := m.ModuleHandle.Module() != nil
	err := m.ModuleHandle.Free()
	m.FreeResults = append(m.FreeResults, err)
	if err != nil {
		return err
	}
	if hadAllocation {
		m.Destructions++
	}
	return nil
}

// AssertRetired accepts only a C reference refusal or one successful destruction.
func (m *recordedModule) AssertRetired(t *testing.T) {
	t.Helper()
	require.Positive(t, m.FreeCalls)
	require.Len(t, m.FreeResults, m.FreeCalls)
	var successes int
	for _, err := range m.FreeResults {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, cpconfig.ErrStillReferenced)
		}
	}
	require.LessOrEqual(t, successes, 1)
	require.Equal(t, successes, m.Destructions)
}

// capturingServiceOps retains the real service handle for C-backed inspection.
type capturingServiceOps struct {
	controlplane.SharedMemoryOps
	Agent              *testAgent
	Service            *capturedService
	Fail               string
	ConstructedEnabled []bool
}

func (m *capturingServiceOps) CreateVirtualService(name string, config objectshm.VirtualServiceConfig, table controlplane.SessionTableHandle) (controlplane.VirtualServiceHandle, error) {
	sharedTable, ok := table.(*objectshm.SessionTable)
	if !ok {
		return nil, errors.New("capture adapter requires a real session table")
	}
	object, err := objectshm.NewVirtualService(m.Agent.Agent, name, config, sharedTable)
	if err != nil {
		return nil, err
	}
	captured := &capturedService{VirtualService: object, Agent: m.Agent, Table: sharedTable, Fail: m.Fail}
	info, err := captured.Inspect()
	if err != nil {
		return nil, errors.Join(err, object.Free())
	}
	m.ConstructedEnabled = nil
	for _, real := range info.RealServers {
		m.ConstructedEnabled = append(m.ConstructedEnabled, real.Enabled)
	}
	m.Service = captured
	return m.Service, nil
}

// capturedService publishes and reads through the same agent as its allocation.
type capturedService struct {
	*objectshm.VirtualService
	Agent *testAgent
	Table *objectshm.SessionTable
	Fail  string
}

func (m *capturedService) Publish() error {
	if m.Fail == "publish-service" {
		return errFakeRing
	}
	return cpconfig.UpdateObjects(m.Agent.Instance, []*layout.CpObject{m.Object(), m.Table.Object()}, cpconfig.WithDelivery(m.Agent.dataplane.Deliver))
}

func (m *capturedService) UpdateRing(indexes []uint32) error {
	if m.Fail == "update-ring" {
		return errFakeRing
	}
	return m.VirtualService.UpdateRing(indexes)
}

func (m *capturedService) CheckMutable() error { return nil }

func (m *capturedService) SetRealServerState(index uint32, enabled bool) error {
	if m.Fail == "set-state" {
		return errFakeRing
	}
	return m.VirtualService.SetRealServerState(index, enabled)
}

func (m *capturedService) ReadSessions(cursor uint64, limit uint32) ([]objectshm.Session, uint64, uint64, error) {
	return m.VirtualService.ReadSessions(m.Agent.Instance, cursor, limit)
}

// newTestBackend returns a shared-memory backend over a harness with the l3b
// module and its objects loaded.
func newTestBackend(t *testing.T) controlplane.Backend {
	t.Helper()
	backend, _, _ := newTestBackendFixture(t)
	return backend
}

// newTestAgent returns a real shared-memory agent owned by the test harness.
func newTestAgent(t *testing.T) *testAgent {
	t.Helper()
	_, agent, _ := newTestBackendFixture(t)
	return agent
}

// newTestBackendFixture returns a real backend and its accounting/worker owners.
func newTestBackendFixture(t *testing.T) (controlplane.Backend, *testAgent, *testDataplane) {
	t.Helper()

	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(64 * datasize.MB),
		DPMemory:    uint64(4 * datasize.MB),
		Workers:     1,
		Modules:     []string{"l3b", "blackhole"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
	owner, err := agent.Attach(harness.Instance(), "l3b-backend-test", uint64(16*datasize.MB))
	require.NoError(t, err)
	wrapped := &testAgent{Agent: owner, dataplane: harness}
	return controlplane.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver)), wrapped, &testDataplane{Dataplane: harness}
}

// stalledPublishOps pauses real publication while retaining C-backed reads.
type stalledPublishOps struct {
	controlplane.SharedMemoryOps
	Entered chan struct{}
	Release chan struct{}
}

func (m *stalledPublishOps) CreateVirtualService(name string, config objectshm.VirtualServiceConfig, table controlplane.SessionTableHandle) (controlplane.VirtualServiceHandle, error) {
	service, err := m.SharedMemoryOps.CreateVirtualService(name, config, table)
	if err != nil {
		return nil, err
	}
	return &stalledPublishService{VirtualServiceHandle: service, Operations: m}, nil
}

// stalledPublishService blocks before publication, leaving accepted state live.
type stalledPublishService struct {
	controlplane.VirtualServiceHandle
	Operations *stalledPublishOps
}

func (m *stalledPublishService) Publish() error {
	if m.Operations.Entered != nil {
		close(m.Operations.Entered)
		<-m.Operations.Release
	}
	return m.VirtualServiceHandle.Publish()
}

// Test_Backend_RealSessions_DuringReplacement verifies that a C-backed
// session read finishes while a replacement waits before shared-memory publish.
func Test_Backend_RealSessions_DuringReplacement(t *testing.T) {
	operations := &stalledPublishOps{SharedMemoryOps: newTestAgent(t).Operations()}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
	_, _, _, err := backend.ListSessions("vs0", 0, 1)
	require.NoError(t, err)
	operations.Entered = make(chan struct{})
	operations.Release = make(chan struct{})
	workers := newBackendWorkers(t, operations.Release)
	mutation := workers.Run(func() error {
		return backend.UpdateService(serviceView(serviceWithRealServer("vs0")))
	})
	waitForBackendSignal(t, operations.Entered)
	read := workers.Run(func() error {
		_, _, _, err := backend.ListSessions("vs0", 0, 1)
		return err
	})
	require.NoError(t, waitForBackendResult(t, read))
	workers.Release(0)
	require.NoError(t, waitForBackendResult(t, mutation))
}

// Test_Backend_UpdateRealServer_IndexOutOfRange verifies that a real server
// index past the service's real servers is reported as InvalidArgument.
func Test_Backend_UpdateRealServer_IndexOutOfRange(t *testing.T) {
	backend := newTestBackend(t)
	require.NoError(t, backend.CreateService(serviceView(sampleService("vs0"))))

	err := backend.UpdateRealServerState("vs0", 0, false)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	err = backend.UpdateRealServerWeight("vs0", 0, 1)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// Test_Backend_CreateService_FilterErrorNotNested verifies that an invalid
// source filter network is reported as InvalidArgument without a nested status.
func Test_Backend_CreateService_FilterErrorNotNested(t *testing.T) {
	backend := newTestBackend(t)
	service := sampleService("vs0")
	service.SourceFilterRules = []*l3bfb.SourceFilterRuleT{{
		Net6s: []*commonfb.IPv6NetworkT{commonfb.NewIPv6Network(xnetip.MustParseNetwork6("2001:db8::/ffff:0:ffff::"))},
	}}

	err := backend.CreateService(serviceView(service))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.NotContains(t, status.Convert(err).Message(), "rpc error")
}

// Test_Backend_FilterRangeBounds verifies that both filter directions reject
// reversed or oversized ranges before publishing a replacement.
func Test_Backend_FilterRangeBounds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to uint32
		valid    bool
	}{
		{"entire range", 0, 65535, true},
		{"last value", 65535, 65535, true},
		{"reversed", 1, 0, false},
		{"oversized end", 1, 65536, false},
		{"oversized start and end", 65536, 65536, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := controlplane.NewBackendWithSharedMemory(&fakeSharedMemory{})
			service := sampleService("svc")
			require.NoError(t, backend.CreateService(serviceView(service)))
			service.SourceFilterRules = []*l3bfb.SourceFilterRuleT{{
				PortRanges: []*filterfb.PortRangeT{{From: tc.from, To: tc.to}},
			}}
			config := &l3bfb.ModuleConfigT{Name: "test", DestinationFilterRules: []*l3bfb.DestinationFilterRuleT{{
				Service: "svc", ProtoRanges: []*filterfb.ProtoRangeT{{From: tc.from, To: tc.to}},
			}}}
			serviceErr := backend.UpdateService(serviceView(service))
			configErr := backend.UpdateModuleConfig(moduleView(config))
			if tc.valid {
				require.NoError(t, serviceErr)
				require.NoError(t, configErr)
			} else {
				require.Equal(t, codes.InvalidArgument, status.Code(serviceErr))
				require.Equal(t, codes.InvalidArgument, status.Code(configErr))
				require.Empty(t, backend.ListModuleConfigs())
			}
		})
	}
}

// Test_Backend_MaskClassAtBothEntrypoints verifies that the source filter of
// a service and the destination rules of a module configuration refuse a mask
// with a hole inside either IPv6 half in every network of a rule and in every
// rule, accept independently contiguous halves, and leave the arena, the
// published generation and the published services as they were on a refusal.
func Test_Backend_MaskClassAtBothEntrypoints(t *testing.T) {
	nets4 := func(cidrs ...string) []*commonfb.IPv4NetworkT {
		networks := make([]*commonfb.IPv4NetworkT, 0, len(cidrs))
		for _, cidr := range cidrs {
			networks = append(networks, commonfb.NewIPv4Network(xnetip.MustParseNetwork4(cidr)))
		}
		return networks
	}
	nets6 := func(cidrs ...string) []*commonfb.IPv6NetworkT {
		networks := make([]*commonfb.IPv6NetworkT, 0, len(cidrs))
		for _, cidr := range cidrs {
			networks = append(networks, commonfb.NewIPv6Network(xnetip.MustParseNetwork6(cidr)))
		}
		return networks
	}
	for _, tc := range []struct {
		name       string
		net4s      []*commonfb.IPv4NetworkT
		net6s      []*commonfb.IPv6NetworkT
		secondRule bool
		refused    bool
	}{
		{name: "IPv4 hole", net4s: nets4("192.0.2.0/255.0.255.0"), refused: true},
		{name: "IPv6 first half hole", net6s: nets6("2001:db8::/ffff:0:ffff::"), refused: true},
		{name: "IPv6 second half hole", net6s: nets6("2001:db8::/ffff:ffff:0:0:0:ffff::"), refused: true},
		{name: "IPv6 gap between the halves", net6s: nets6("2001:db8::/ffff:ffff:0:0:ffff:ffff::")},
		{name: "IPv4 hole in the second network", net4s: nets4("192.0.2.0/24", "192.0.2.0/255.0.255.0"), refused: true},
		{name: "IPv6 first half hole in the second network", net6s: nets6("2001:db8::/64", "2001:db8::/ffff:0:ffff::"), refused: true},
		{name: "IPv6 second half hole in the second network", net6s: nets6("2001:db8::/64", "2001:db8::/ffff:ffff:0:0:0:ffff::"), refused: true},
		{name: "two valid IPv4 networks", net4s: nets4("192.0.2.0/24", "198.51.100.0/24")},
		{name: "two valid IPv6 networks", net6s: nets6("2001:db8::/64", "2001:db8:1::/64")},
		{name: "IPv6 gap between the halves in the second network", net6s: nets6("2001:db8::/64", "2001:db8::/ffff:ffff:0:0:ffff:ffff::")},
		{name: "IPv4 hole in the second rule", net4s: nets4("192.0.2.0/255.0.255.0"), secondRule: true, refused: true},
		{name: "IPv6 first half hole in the second rule", net6s: nets6("2001:db8::/ffff:0:ffff::"), secondRule: true, refused: true},
		{name: "IPv6 second half hole in the second rule", net6s: nets6("2001:db8::/ffff:ffff:0:0:0:ffff::"), secondRule: true, refused: true},
		{name: "IPv4 prefix and IPv6 gap between the halves in the second rule", net4s: nets4("192.0.2.0/24"), net6s: nets6("2001:db8::/ffff:ffff:0:0:ffff:ffff::"), secondRule: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, owner, harness := newTestBackendFixture(t)
			require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("svc"))))
			before, err := inspectService(backend, "svc")
			require.NoError(t, err)
			capacity, generation := owner.BlockAllocatorFreeSize(), harness.PublishedGeneration()

			source := []*l3bfb.SourceFilterRuleT{{Net4s: tc.net4s, Net6s: tc.net6s}}
			destination := []*l3bfb.DestinationFilterRuleT{{Service: "svc", Net4s: tc.net4s, Net6s: tc.net6s}}
			if tc.secondRule {
				source = []*l3bfb.SourceFilterRuleT{{}, source[0]}
				destination = []*l3bfb.DestinationFilterRuleT{{Service: "svc"}, destination[0]}
			}
			service := serviceWithRealServer("masked")
			service.SourceFilterRules = source
			config := &l3bfb.ModuleConfigT{Name: "test", DestinationFilterRules: destination}

			errService := backend.CreateService(serviceView(service))
			errModule := backend.UpdateModuleConfig(moduleView(config))
			after, err := inspectService(backend, "svc")
			require.NoError(t, err)
			require.Equal(t, before, after)
			if tc.refused {
				require.Equal(t, codes.InvalidArgument, status.Code(errService))
				require.Equal(t, codes.InvalidArgument, status.Code(errModule))
				require.Equal(t, capacity, owner.BlockAllocatorFreeSize())
				require.Equal(t, generation, harness.PublishedGeneration())
				require.Equal(t, []string{"svc"}, backend.ListServices())
				require.Empty(t, backend.ListModuleConfigs())
				return
			}
			require.NoError(t, errService)
			require.NoError(t, errModule)
		})
	}
}

// Test_Backend_CreateService_SessionCapacity verifies raw forwarding and rejection
// before shared-memory work, including when the requested name already exists.
func Test_Backend_CreateService_SessionCapacity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		size  uint32
		valid bool
	}{
		{"zero selects default", 0, true},
		{"minimum positive rounds natively", 1, true},
		{"minimum native size", 16, true},
		{"non power of two", 1000, true},
		{"maximum admitted input", 1073741824, true},
		{"above maximum", 1073741825, false},
		{"maximum uint32", math.MaxUint32, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operations := &fakeSharedMemory{}
			backend := controlplane.NewBackendWithSharedMemory(operations)
			require.NoError(t, backend.CreateService(serviceView(sampleService("existing"))))
			var calls []string
			operations.Hook = func(operation string) error {
				calls = append(calls, operation)
				return nil
			}
			request := sampleService("candidate")
			request.SessionIndexSize = tc.size
			err := backend.CreateService(serviceView(request))
			if tc.valid {
				require.NoError(t, err)
				require.Len(t, operations.Tables, 2)
				require.Equal(t, tc.size, operations.Tables[1].SessionIndexSize)
			} else {
				require.Equal(t, codes.InvalidArgument, status.Code(err))
				require.Empty(t, calls)
				require.Len(t, operations.Tables, 1)
				require.Len(t, operations.Services, 1)
				require.Equal(t, []string{"existing"}, backend.ListServices())
			}
			require.Equal(t, tc.size, request.SessionIndexSize)

			calls = nil
			request.Name = "existing"
			err = backend.CreateService(serviceView(request))
			if tc.valid {
				require.Equal(t, codes.AlreadyExists, status.Code(err))
			} else {
				require.Equal(t, codes.InvalidArgument, status.Code(err))
			}
			require.Empty(t, calls)
		})
	}
}

// Test_Backend_CreateService_InvalidCapacitySkipsReclamation verifies that an
// invalid request leaves even reclaimable retired handles untouched.
func Test_Backend_CreateService_InvalidCapacitySkipsReclamation(t *testing.T) {
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	require.NoError(t, backend.CreateService(serviceView(sampleService("vs0"))))
	retired := operations.Services[0]
	retired.Refusals.Store(1)
	require.NoError(t, backend.UpdateService(serviceView(sampleService("vs0"))))
	require.Zero(t, retired.Destructions.Load())
	retired.Refusals.Store(0)
	freeCalls := retired.FreeCalls.Load()
	request := sampleService("vs1")
	request.SessionIndexSize = math.MaxUint32
	require.Equal(t, codes.InvalidArgument, status.Code(backend.CreateService(serviceView(request))))
	require.Equal(t, freeCalls, retired.FreeCalls.Load())
	require.Zero(t, retired.Destructions.Load())
	request.SessionIndexSize = 16
	require.NoError(t, backend.CreateService(serviceView(request)))
	require.EqualValues(t, 1, retired.Destructions.Load())
}

// Test_Backend_UpdateService_PreservesSessionCapacity verifies that the creation
// bound does not add resizing or validation to the legacy replacement path.
func Test_Backend_UpdateService_PreservesSessionCapacity(t *testing.T) {
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	request := sampleService("vs0")
	request.SessionIndexSize = 16
	require.NoError(t, backend.CreateService(serviceView(request)))
	table := operations.Tables[0]
	request.SessionIndexSize = math.MaxUint32
	require.NoError(t, backend.UpdateService(serviceView(request)))
	require.Len(t, operations.Tables, 1)
	require.Same(t, table, operations.Tables[0])
	require.Equal(t, uint32(16), table.SessionIndexSize)
	require.Zero(t, table.Destructions.Load())
}

// Test_Backend_CreateService_SmallCapacity verifies that default and small
// positive requests still construct and publish through the native path.
func Test_Backend_CreateService_SmallCapacity(t *testing.T) {
	for _, tc := range []struct {
		name string
		size uint32
	}{
		{"default", 0},
		{"minimum positive", 1},
		{"minimum native size", 16},
		{"non power of two", 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newTestBackend(t)
			request := serviceWithRealServer("vs0")
			request.SessionIndexSize = tc.size
			require.NoError(t, backend.CreateService(serviceView(request)))
			view, err := inspectService(backend, "vs0")
			require.NoError(t, err)
			require.False(t, view.RealServers[0].Enabled)
			require.Equal(t, tc.size, request.SessionIndexSize)
			require.NoError(t, backend.DeleteService("vs0"))
		})
	}
}

// Test_Backend_CreateService_InvalidCapacityPreservesNativeState verifies that
// rejected creation cannot consume arena space or replace accepted native state.
func Test_Backend_CreateService_InvalidCapacityPreservesNativeState(t *testing.T) {
	backend, agent, harness := newTestBackendFixture(t)
	request := serviceWithRealServer("existing")
	request.SessionIndexSize = 16
	require.NoError(t, backend.CreateService(serviceView(request)))
	t.Cleanup(func() { require.NoError(t, backend.DeleteService("existing")) })
	before, err := inspectService(backend, "existing")
	require.NoError(t, err)
	require.False(t, before.RealServers[0].Enabled)
	capacity := agent.BlockAllocatorFreeSize()
	generation, err := harness.PublishedExecutionContext(0)
	require.NoError(t, err)
	require.NotZero(t, generation)
	for _, name := range []string{"absent", "existing"} {
		for _, size := range []uint32{1073741825, math.MaxUint32} {
			request := sampleService(name)
			request.SessionIndexSize = size
			require.Equal(t, codes.InvalidArgument, status.Code(backend.CreateService(serviceView(request))))
			require.Equal(t, capacity, agent.BlockAllocatorFreeSize())
			after, err := inspectService(backend, "existing")
			require.NoError(t, err)
			require.Equal(t, before, after)
			current, err := harness.PublishedExecutionContext(0)
			require.NoError(t, err)
			require.Equal(t, generation, current)
			require.Equal(t, []string{"existing"}, backend.ListServices())
		}
	}
}

// serviceWithRealServer returns a descriptor with one IPv4 destination.
func serviceWithRealServer(name string) *l3bfb.VirtualServiceT {
	service := sampleService(name)
	service.RealServers = []*l3bfb.RealServerT{{
		DestinationAddress: []byte{192, 0, 2, 1},
		SourceNetwork:      commonfb.NewIPNetwork(xnetip.MustParseNetwork("198.51.100.0/24")),
	}}
	return service
}

// Test_Backend_Reads_DuringStalledMutations verifies that all four read
// methods finish against published state while shared-memory work is stalled.
func Test_Backend_Reads_DuringStalledMutations(t *testing.T) {
	cases := []struct {
		name         string
		operation    string
		expectedMask uint32
		mutate       func(controlplane.Backend) error
	}{
		{"create allocation", "create-table", 0xff, func(backend controlplane.Backend) error {
			return backend.CreateService(serviceView(sampleService("vs1")))
		}},
		{"replacement publication", "publish-service", 0xff, func(backend controlplane.Backend) error {
			replacement := serviceWithRealServer("vs0")
			replacement.HashMask = 0x55
			return backend.UpdateService(serviceView(replacement))
		}},
		{"module publication", "publish-module", 0xff, func(backend controlplane.Backend) error {
			return backend.UpdateModuleConfig(moduleView(&l3bfb.ModuleConfigT{Name: "cfg1"}))
		}},
		{"deletion", "delete-service", 0xff, func(backend controlplane.Backend) error {
			return backend.DeleteService("vs0")
		}},
		{"state update", "set-state", 0xff, func(backend controlplane.Backend) error {
			return backend.UpdateRealServerState("vs0", 0, false)
		}},
		{"ring rebuild", "update-ring", 0xff, func(backend controlplane.Backend) error {
			return backend.UpdateRealServerWeight("vs0", 0, 2)
		}},
		{"retired free", "free-service", 0x55, func(backend controlplane.Backend) error {
			replacement := serviceWithRealServer("vs0")
			replacement.HashMask = 0x55
			return backend.UpdateService(serviceView(replacement))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			operations := &fakeSharedMemory{}
			backend := controlplane.NewBackendWithSharedMemory(operations)
			require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
			require.NoError(t, backend.UpdateRealServerState("vs0", 0, true))
			require.NoError(t, backend.UpdateModuleConfig(moduleView(&l3bfb.ModuleConfigT{Name: "cfg0"})))

			entered := make(chan struct{})
			release := make(chan struct{})
			workers := newBackendWorkers(t, release)
			operations.Hook = func(operation string) error {
				if operation == tc.operation {
					close(entered)
					<-release
				}
				return nil
			}
			mutation := workers.Run(func() error { return tc.mutate(backend) })
			waitForBackendSignal(t, entered)

			reads := workers.Run(func() error {
				if names := backend.ListServices(); len(names) != 1 || names[0] != "vs0" {
					return errors.New("service list changed before publication")
				}
				if names := backend.ListModuleConfigs(); len(names) != 1 || names[0] != "cfg0" {
					return errors.New("module list changed before publication")
				}
				response, err := inspectService(backend, "vs0")
				if err != nil {
					return err
				}
				if response == nil || response.HashMask != tc.expectedMask || len(response.RealServers) != 1 || response.RealServers[0].Weight != 1 || !response.RealServers[0].Enabled {
					return errors.New("inspection observed an unfinished mutation")
				}
				_, _, _, err = backend.ListSessions("vs0", 0, 0)
				return err
			})
			require.NoError(t, waitForBackendResult(t, reads))
			workers.Release(0)
			require.NoError(t, waitForBackendResult(t, mutation))
			if tc.operation == "set-state" || tc.operation == "update-ring" {
				response, err := inspectService(backend, "vs0")
				require.NoError(t, err)
				require.Len(t, response.RealServers, 1)
				expectedWeight := uint32(1)
				if tc.operation == "update-ring" {
					expectedWeight = 2
				}
				require.Equal(t, tc.operation != "set-state", response.RealServers[0].Enabled)
				require.Equal(t, expectedWeight, response.RealServers[0].Weight)
			}
		})
	}
}

// Test_Backend_UpdateModuleConfig_PreservesAcceptedHandles verifies that only
// accepted replacements retire old handles and unrelated modules stay published.
func Test_Backend_UpdateModuleConfig_PreservesAcceptedHandles(t *testing.T) {
	publicationError := errors.New("module publication rejected")
	for _, tc := range []struct {
		name             string
		publicationError error
	}{
		{name: "accepted replacement retains the unrelated module"},
		{name: "rejected replacement retains both accepted modules", publicationError: publicationError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := newTestAgent(t)
			operations := &recordingModuleOps{SharedMemoryOps: agent.Operations()}
			backend := controlplane.NewBackendWithSharedMemory(operations)
			require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
			firstConfig := &l3bfb.ModuleConfigT{
				Name:                   "cfg0",
				DestinationFilterRules: []*l3bfb.DestinationFilterRuleT{{Service: "vs0"}},
			}
			require.NoError(t, backend.UpdateModuleConfig(moduleView(firstConfig)))
			first := operations.Modules[0]
			require.NotNil(t, first.Token)
			require.ElementsMatch(t, []unsafe.Pointer{first.Token}, operations.Submissions[0])
			secondConfig := &l3bfb.ModuleConfigT{
				Name:                   "cfg1",
				DestinationFilterRules: []*l3bfb.DestinationFilterRuleT{{Service: "vs0"}},
			}
			require.NoError(t, backend.UpdateModuleConfig(moduleView(secondConfig)))
			unrelated := operations.Modules[1]
			require.NotNil(t, unrelated.Token)
			require.ElementsMatch(t, []unsafe.Pointer{first.Token, unrelated.Token}, operations.Submissions[1])

			operations.PublicationError = tc.publicationError
			err := backend.UpdateModuleConfig(moduleView(&l3bfb.ModuleConfigT{Name: "cfg0"}))
			if tc.publicationError == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, publicationError)
			}
			require.Len(t, operations.Modules, 3)
			require.Len(t, operations.Submissions, 3)
			replacement := operations.Modules[2]
			require.NotNil(t, replacement.Token)
			require.Len(t, replacement.Updates, 1)
			require.Empty(t, replacement.Updates[0])
			require.ElementsMatch(t, []unsafe.Pointer{replacement.Token, unrelated.Token}, operations.Submissions[2])
			require.Equal(t, []string{"cfg0", "cfg1"}, backend.ListModuleConfigs())
			var registry []string
			for _, config := range agent.ModuleConfigs(t) {
				registry = append(registry, config.Type+"/"+config.Name)
			}
			require.ElementsMatch(t, []string{"l3b/cfg0", "l3b/cfg1"}, registry)
			require.Zero(t, unrelated.FreeCalls)
			require.Zero(t, unrelated.Destructions)
			retained, retired := replacement, first
			if tc.publicationError != nil {
				retained, retired = first, replacement
				require.Equal(t, 1, replacement.FreeCalls)
				require.Equal(t, 1, replacement.Destructions)
			}
			require.Zero(t, retained.FreeCalls)
			require.Zero(t, retained.Destructions)
			require.Equal(t, 1, retired.FreeCalls)
			retired.AssertRetired(t)

			operations.PublicationError = nil
			require.NoError(t, backend.UpdateModuleConfig(moduleView(&l3bfb.ModuleConfigT{Name: "cfg1"})))
			require.Len(t, operations.Modules, 4)
			require.Len(t, operations.Submissions, 4)
			secondReplacement := operations.Modules[3]
			require.NotNil(t, secondReplacement.Token)
			require.ElementsMatch(
				t,
				[]unsafe.Pointer{retained.Token, secondReplacement.Token},
				operations.Submissions[3],
			)
			require.Equal(t, []string{"cfg0", "cfg1"}, backend.ListModuleConfigs())
			registry = nil
			for _, config := range agent.ModuleConfigs(t) {
				registry = append(registry, config.Type+"/"+config.Name)
			}
			require.ElementsMatch(t, []string{"l3b/cfg0", "l3b/cfg1"}, registry)
			require.Zero(t, retained.FreeCalls)
			require.Zero(t, retained.Destructions)
			require.Zero(t, secondReplacement.FreeCalls)
			require.Zero(t, secondReplacement.Destructions)
			retired.AssertRetired(t)
			unrelated.AssertRetired(t)
		})
	}
}

// Test_Backend_UpdateModuleConfig_IdenticalReplayReplacesGeneration
// verifies that replaying identical content republishes a fresh module
// generation.
func Test_Backend_UpdateModuleConfig_IdenticalReplayReplacesGeneration(t *testing.T) {
	_, agent, harness := newTestBackendFixture(t)
	operations := &recordingModuleOps{SharedMemoryOps: agent.Operations()}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))

	config := func() *l3bfb.ModuleConfigT {
		return &l3bfb.ModuleConfigT{
			Name:                   "cfg0",
			DestinationFilterRules: []*l3bfb.DestinationFilterRuleT{{Service: "vs0"}},
		}
	}
	generation := harness.PublishedGeneration()
	require.NoError(t, backend.UpdateModuleConfig(moduleView(config())))
	require.Greater(t, harness.PublishedGeneration(), generation)
	generation = harness.PublishedGeneration()
	first := operations.Modules[0]
	require.NotNil(t, first.Token)
	require.ElementsMatch(t, []unsafe.Pointer{first.Token}, operations.Submissions[0])
	require.Len(t, first.Updates, 1)
	require.Len(t, first.Updates[0], 1)
	require.Empty(t, first.Updates[0][0].Net6s)
	require.Empty(t, first.Updates[0][0].Net4s)
	require.Empty(t, first.Updates[0][0].ProtoRanges)
	require.Equal(t, "vs0", first.Updates[0][0].VirtualService)

	require.NoError(t, backend.UpdateModuleConfig(moduleView(config())))
	require.Greater(t, harness.PublishedGeneration(), generation)
	require.Len(t, operations.Modules, 2)
	require.Len(t, operations.Submissions, 2)
	replay := operations.Modules[1]
	require.NotNil(t, replay.Token)
	require.NotEqual(t, first.Token, replay.Token)
	require.ElementsMatch(t, []unsafe.Pointer{replay.Token}, operations.Submissions[1])
	require.Len(t, replay.Updates, 1)
	require.Equal(t, first.Updates, replay.Updates)
	require.Equal(t, []string{"cfg0"}, backend.ListModuleConfigs())
	var registry []string
	for _, config := range agent.ModuleConfigs(t) {
		registry = append(registry, config.Type+"/"+config.Name)
	}
	require.ElementsMatch(t, []string{"l3b/cfg0"}, registry)
	require.Zero(t, replay.FreeCalls)
	require.Zero(t, replay.Destructions)
	require.Equal(t, 1, first.FreeCalls)
	require.Equal(t, 1, first.Destructions)
	first.AssertRetired(t)
}

// Test_Backend_RuntimeUpdates_AdvanceSnapshot verifies that successful mutations
// retain each server's state and configured weight through re-enabling.
func Test_Backend_RuntimeUpdates_AdvanceSnapshot(t *testing.T) {
	backend := controlplane.NewBackendWithSharedMemory(&fakeSharedMemory{})
	service := serviceWithRealServer("vs0")
	service.RealServers = append(service.RealServers, &l3bfb.RealServerT{
		DestinationAddress: netip.MustParseAddr("2001:db8:1::2").AsSlice(),
		SourceNetwork:      commonfb.NewIPNetwork(xnetip.MustParseNetwork("2001:db8:2::/64")),
	})
	require.NoError(t, backend.CreateService(serviceView(service)))
	for _, tc := range []struct {
		name    string
		mutate  func() error
		enabled bool
		weight  uint32
	}{
		{name: "new service starts disabled with unit weight", weight: 1},
		{
			name:   "disabling preserves the configured weight",
			mutate: func() error { return backend.UpdateRealServerState("vs0", 1, false) },
			weight: 1,
		},
		{
			name:   "weight update advances the disabled service snapshot",
			mutate: func() error { return backend.UpdateRealServerWeight("vs0", 1, 7) },
			weight: 7,
		},
		{
			name:    "re-enabling preserves the updated weight",
			mutate:  func() error { return backend.UpdateRealServerState("vs0", 1, true) },
			enabled: true,
			weight:  7,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mutate != nil {
				require.NoError(t, tc.mutate())
			}
			response, err := inspectService(backend, "vs0")
			require.NoError(t, err)
			require.Len(t, response.RealServers, 2)
			require.Equal(t, []byte{192, 0, 2, 1}, response.RealServers[0].DestinationAddress)
			require.False(t, response.RealServers[0].Enabled)
			require.Equal(t, uint32(1), response.RealServers[0].Weight)
			require.Equal(t, netip.MustParseAddr("2001:db8:1::2").AsSlice(), response.RealServers[1].DestinationAddress)
			require.Equal(t, tc.enabled, response.RealServers[1].Enabled)
			require.Equal(t, tc.weight, response.RealServers[1].Weight)
		})
	}
}

// Test_Backend_GetService_PreservesDescriptorsAcrossReplacement verifies that
// every address, source mask and server position survives snapshot publication.
func Test_Backend_GetService_PreservesDescriptorsAcrossReplacement(t *testing.T) {
	type serverDescriptor struct {
		Destination   string
		SourceNetwork string
		SourceAddress string
		SourceMask    string
	}
	backend := controlplane.NewBackendWithSharedMemory(&fakeSharedMemory{})
	cases := []struct {
		name      string
		hashMask  uint32
		indexMask uint32
		servers   []serverDescriptor
	}{
		{
			name:      "creation retains interleaved IPv4 and IPv6 descriptors",
			hashMask:  0x19,
			indexMask: 0x0f,
			servers: []serverDescriptor{
				{"192.0.2.11", "198.51.100.0/25", "198.51.100.0", "255.255.255.128"},
				{"2001:db8:10::1234", "2001:db8:100::/64", "2001:db8:100::", "ffff:ffff:ffff:ffff::"},
				{"203.0.113.57", "10.42.7.96/27", "10.42.7.96", "255.255.255.224"},
				{"2001:db8:20::abcd", "2001:db8:200:3:4:5::/96", "2001:db8:200:3:4:5::", "ffff:ffff:ffff:ffff:ffff:ffff::"},
			},
		},
		{
			name:      "replacement advances all descriptors and their order",
			hashMask:  0x2b,
			indexMask: 0x07,
			servers: []serverDescriptor{
				{"2001:db8:30::4567", "2001:db8:300:8:9::/80", "2001:db8:300:8:9::", "ffff:ffff:ffff:ffff:ffff::"},
				{"198.51.100.219", "172.16.9.192/26", "172.16.9.192", "255.255.255.192"},
				{"2001:db8:40::89ab", "2001:db8:400:9:a:b:c::/112", "2001:db8:400:9:a:b:c::", "ffff:ffff:ffff:ffff:ffff:ffff:ffff::"},
				{"192.0.2.99", "10.99.1.4/30", "10.99.1.4", "255.255.255.252"},
			},
		},
	}
	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := sampleService("vs0")
			service.HashMask = tc.hashMask
			service.IndexMask = tc.indexMask
			for _, descriptor := range tc.servers {
				service.RealServers = append(service.RealServers, &l3bfb.RealServerT{
					DestinationAddress: netip.MustParseAddr(descriptor.Destination).AsSlice(),
					SourceNetwork: commonfb.NewIPNetwork(
						xnetip.MustParseNetwork(descriptor.SourceNetwork),
					),
				})
			}
			if idx == 0 {
				require.NoError(t, backend.CreateService(serviceView(service)))
			} else {
				require.NoError(t, backend.UpdateService(serviceView(service)))
			}
			snapshot, err := backend.GetService("vs0")
			require.NoError(t, err)
			response := fbtest.Receive(snapshot)
			require.Equal(t, tc.hashMask, response.HashMask())
			require.Equal(t, tc.indexMask, response.IndexMask())
			require.Equal(t, len(tc.servers), response.RealServersLength())
			for idx, descriptor := range tc.servers {
				var realServer l3bfb.RealServerState
				require.True(t, response.RealServers(&realServer, idx))
				require.Equal(t, netip.MustParseAddr(descriptor.Destination).AsSlice(), realServer.DestinationAddressBytes())
				require.NotNil(t, realServer.SourceNetwork(nil))
				sourceNetwork, err := realServer.SourceNetwork(nil).ToNetwork()
				require.NoError(t, err)
				require.Equal(t, netip.MustParseAddr(descriptor.SourceAddress).AsSlice(), sourceNetwork.Addr().AsSlice())
				require.Equal(t, netip.MustParseAddr(descriptor.SourceMask).AsSlice(), sourceNetwork.Mask().AsSlice())
				require.Equal(t, uint32(1), realServer.Weight())
				require.False(t, realServer.Enabled())
			}
		})
	}
}

// Test_Backend_ListSessions_PropagatesLeasedPage verifies that an admitted read
// returns its old generation's complete page, cursor and time after replacement.
func Test_Backend_ListSessions_PropagatesLeasedPage(t *testing.T) {
	const expectedCursor uint64 = 0x102030405060708
	const expectedTime uint64 = 1_723_456_789_012_345_678
	expectedSessions := []objectshm.Session{
		{
			SourceAddress: netip.MustParseAddr("203.0.113.101"),
			SourcePort:    42319,
			RealAddress:   netip.MustParseAddr("192.0.2.71"),
			ExpiresAt:     expectedTime + 5_000_000_000,
		},
		{
			SourceAddress: netip.MustParseAddr("2001:db8:ff::456"),
			SourcePort:    53487,
			RealAddress:   netip.MustParseAddr("2001:db8:1::99"),
			ExpiresAt:     expectedTime + 7_000_000_000,
		},
	}
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	service := serviceWithRealServer("vs0")
	service.RealServers[0].DestinationAddress = []byte{192, 0, 2, 71}
	service.RealServers = append(service.RealServers, &l3bfb.RealServerT{
		DestinationAddress: netip.MustParseAddr("2001:db8:1::99").AsSlice(),
		SourceNetwork:      commonfb.NewIPNetwork(xnetip.MustParseNetwork("2001:db8:2::/64")),
	})
	require.NoError(t, backend.CreateService(serviceView(service)))
	oldService := operations.Services[0]
	oldService.Sessions = append([]objectshm.Session(nil), expectedSessions...)
	oldService.NextCursor = expectedCursor
	oldService.CurrentTime = expectedTime
	entered := make(chan struct{})
	release := make(chan struct{})
	workers := newBackendWorkers(t, release)
	operations.Hook = func(operation string) error {
		if operation == "read-sessions" {
			close(entered)
			<-release
		}
		return nil
	}
	var sessions []objectshm.Session
	var nextCursor, currentTime uint64
	read := workers.Run(func() error {
		var err error
		sessions, nextCursor, currentTime, err = backend.ListSessions("vs0", 0x91, 2)
		return err
	})
	waitForBackendSignal(t, entered)
	replacement := workers.Run(func() error {
		return backend.UpdateService(serviceView(serviceWithRealServer("vs0")))
	})
	require.NoError(t, waitForBackendResult(t, replacement))
	require.Equal(t, int32(0), oldService.FreeCalls.Load())
	workers.Release(0)
	require.NoError(t, waitForBackendResult(t, read))
	require.Equal(t, expectedSessions, sessions)
	require.Equal(t, expectedCursor, nextCursor)
	require.Equal(t, expectedTime, currentTime)
}

// Test_Backend_SessionRead_RetainsBothHandles verifies that deletion cannot
// free either object reached by a reader admitted before replacement.
func Test_Backend_SessionRead_RetainsBothHandles(t *testing.T) {
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
	oldService, table := operations.Services[0], operations.Tables[0]
	oldService.Refusals.Store(1)

	entered := make(chan struct{})
	release := make(chan struct{})
	workers := newBackendWorkers(t, release)
	operations.Hook = func(operation string) error {
		if operation == "read-sessions" {
			close(entered)
			<-release
		}
		return nil
	}
	read := workers.Run(func() error {
		_, _, _, err := backend.ListSessions("vs0", 0, 1)
		return err
	})
	waitForBackendSignal(t, entered)
	replacement := workers.Run(func() error {
		return backend.UpdateService(serviceView(serviceWithRealServer("vs0")))
	})
	require.NoError(t, waitForBackendResult(t, replacement))
	deletion := workers.Run(func() error { return backend.DeleteService("vs0") })
	require.NoError(t, waitForBackendResult(t, deletion))
	names := make(chan []string, 1)
	listed := workers.Start(func() { names <- backend.ListServices() })
	waitForBackendSignal(t, listed)
	require.Empty(t, <-names)
	require.Equal(t, int32(0), oldService.FreeCalls.Load())
	require.Equal(t, int32(0), table.FreeCalls.Load())
	workers.Release(0)
	require.NoError(t, waitForBackendResult(t, read))
	require.Equal(t, int32(0), oldService.FreeCalls.Load())
	require.Equal(t, int32(0), table.FreeCalls.Load())
	firstRetry := workers.Run(func() error { return backend.CreateService(serviceView(sampleService("vs1"))) })
	require.NoError(t, waitForBackendResult(t, firstRetry))
	require.Equal(t, int32(1), oldService.FreeCalls.Load())
	require.Equal(t, int32(1), table.FreeCalls.Load())
	secondRetry := workers.Run(func() error { return backend.CreateService(serviceView(sampleService("vs2"))) })
	require.NoError(t, waitForBackendResult(t, secondRetry))
	require.Equal(t, int32(2), oldService.FreeCalls.Load())
	require.Equal(t, int32(1), table.FreeCalls.Load())
}

// Test_Backend_SessionReadError_ReleasesBothHandles verifies that a reader error
// releases both leases and the next deletion reclaims both allocations.
func Test_Backend_SessionReadError_ReleasesBothHandles(t *testing.T) {
	readError := errors.New("session reader failed")
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
	oldService, table := operations.Services[0], operations.Tables[0]
	require.NoError(t, backend.CreateService(serviceView(sampleService("trigger1"))))
	entered := make(chan struct{})
	release := make(chan struct{})
	workers := newBackendWorkers(t, release)
	operations.Hook = func(operation string) error {
		if operation == "read-sessions" {
			close(entered)
			<-release
			return readError
		}
		return nil
	}
	read := workers.Run(func() error {
		_, _, _, err := backend.ListSessions("vs0", 0, 1)
		return err
	})
	waitForBackendSignal(t, entered)
	mutation := workers.Run(func() error {
		if err := backend.UpdateService(serviceView(serviceWithRealServer("vs0"))); err != nil {
			return err
		}
		return backend.DeleteService("vs0")
	})
	require.NoError(t, waitForBackendResult(t, mutation))
	names := make(chan []string, 1)
	listed := workers.Start(func() { names <- backend.ListServices() })
	waitForBackendSignal(t, listed)
	require.Equal(t, []string{"trigger1"}, <-names)
	require.Equal(t, int32(0), oldService.FreeCalls.Load())
	require.Equal(t, int32(0), table.FreeCalls.Load())
	require.Equal(t, int32(0), oldService.Destructions.Load())
	require.Equal(t, int32(0), table.Destructions.Load())
	workers.Release(0)
	require.ErrorIs(t, waitForBackendResult(t, read), readError)
	require.Equal(t, int32(0), oldService.FreeCalls.Load())
	require.Equal(t, int32(0), table.FreeCalls.Load())
	firstRetry := workers.Run(func() error { return backend.DeleteService("trigger1") })
	require.NoError(t, waitForBackendResult(t, firstRetry))
	require.Equal(t, int32(1), oldService.FreeCalls.Load())
	require.Equal(t, int32(1), table.FreeCalls.Load())
	require.Equal(t, int32(1), oldService.Destructions.Load())
	require.Equal(t, int32(1), table.Destructions.Load())
	secondRetry := workers.Run(func() error { return backend.CreateService(serviceView(sampleService("trigger2"))) })
	require.NoError(t, waitForBackendResult(t, secondRetry))
	require.Equal(t, int32(1), oldService.FreeCalls.Load())
	require.Equal(t, int32(1), table.FreeCalls.Load())
	require.Equal(t, int32(1), oldService.Destructions.Load())
	require.Equal(t, int32(1), table.Destructions.Load())
}

// Test_Backend_OverlappingSessionReaders_RetainSharedTable verifies that
// replacement and deletion retain the table through both service generations.
func Test_Backend_OverlappingSessionReaders_RetainSharedTable(t *testing.T) {
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
	oldService, table := operations.Services[0], operations.Tables[0]

	oldEntered := make(chan struct{})
	oldRelease := make(chan struct{})
	newEntered := make(chan struct{})
	newRelease := make(chan struct{})
	workers := newBackendWorkers(t, oldRelease, newRelease)
	var readCount atomic.Int32
	operations.Hook = func(operation string) error {
		if operation == "read-sessions" {
			if readCount.Add(1) == 1 {
				close(oldEntered)
				<-oldRelease
			} else {
				close(newEntered)
				<-newRelease
			}
		}
		return nil
	}
	oldRead := workers.Run(func() error {
		_, _, _, err := backend.ListSessions("vs0", 0, 1)
		return err
	})
	waitForBackendSignal(t, oldEntered)
	replacement := workers.Run(func() error {
		return backend.UpdateService(serviceView(serviceWithRealServer("vs0")))
	})
	require.NoError(t, waitForBackendResult(t, replacement))
	newService := operations.Services[1]
	newRead := workers.Run(func() error {
		_, _, _, err := backend.ListSessions("vs0", 0, 1)
		return err
	})
	waitForBackendSignal(t, newEntered)
	deletion := workers.Run(func() error { return backend.DeleteService("vs0") })
	require.NoError(t, waitForBackendResult(t, deletion))
	require.Equal(t, int32(0), oldService.FreeCalls.Load())
	require.Equal(t, int32(0), newService.FreeCalls.Load())
	require.Equal(t, int32(0), table.FreeCalls.Load())

	workers.Release(0)
	require.NoError(t, waitForBackendResult(t, oldRead))
	firstRetry := workers.Run(func() error { return backend.CreateService(serviceView(sampleService("trigger1"))) })
	require.NoError(t, waitForBackendResult(t, firstRetry))
	require.Equal(t, int32(1), oldService.FreeCalls.Load())
	require.Equal(t, int32(0), newService.FreeCalls.Load())
	require.Equal(t, int32(0), table.FreeCalls.Load())

	workers.Release(1)
	require.NoError(t, waitForBackendResult(t, newRead))
	require.Equal(t, int32(0), table.FreeCalls.Load())
	secondRetry := workers.Run(func() error { return backend.CreateService(serviceView(sampleService("trigger2"))) })
	require.NoError(t, waitForBackendResult(t, secondRetry))
	require.Equal(t, int32(1), newService.FreeCalls.Load())
	require.Equal(t, int32(1), table.FreeCalls.Load())
	thirdRetry := workers.Run(func() error { return backend.CreateService(serviceView(sampleService("trigger3"))) })
	require.NoError(t, waitForBackendResult(t, thirdRetry))
	require.Equal(t, int32(1), oldService.FreeCalls.Load())
	require.Equal(t, int32(1), newService.FreeCalls.Load())
	require.Equal(t, int32(1), table.FreeCalls.Load())
}

// Test_Backend_DeferredFree_RetriesAnyRefusal verifies that a release refused
// for a reason other than a live generation stays owned, is retried by the
// next mutation and completes exactly once.
func Test_Backend_DeferredFree_RetriesAnyRefusal(t *testing.T) {
	transient := errors.New("teardown unavailable")
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
	service, table := operations.Services[0], operations.Tables[0]

	var refusals atomic.Int32
	refusals.Store(2)
	var attempts atomic.Int32
	operations.Hook = func(operation string) error {
		if operation != "free-service" {
			return nil
		}
		attempts.Add(1)
		if refusals.Load() > 0 {
			refusals.Add(-1)
			return transient
		}
		return nil
	}

	require.NoError(t, backend.DeleteService("vs0"))
	require.Equal(t, int32(1), attempts.Load())
	require.Equal(t, int32(0), service.FreeCalls.Load())
	require.Equal(t, int32(1), table.FreeCalls.Load())

	require.NoError(t, backend.CreateService(serviceView(sampleService("trigger1"))))
	require.Equal(t, int32(2), attempts.Load())
	require.Equal(t, int32(0), service.FreeCalls.Load())

	require.NoError(t, backend.CreateService(serviceView(sampleService("trigger2"))))
	require.Equal(t, int32(1), service.FreeCalls.Load())
	require.Equal(t, int32(1), service.Destructions.Load())

	require.NoError(t, backend.CreateService(serviceView(sampleService("trigger3"))))
	require.Equal(t, int32(3), attempts.Load())
	require.Equal(t, int32(1), service.Destructions.Load())
	require.Equal(t, int32(1), table.FreeCalls.Load())
}

// Test_Backend_GetService_AfterDelete verifies that inspection of a deleted
// service reports NotFound after the deletion returns.
func Test_Backend_GetService_AfterDelete(t *testing.T) {
	backend := controlplane.NewBackendWithSharedMemory(&fakeSharedMemory{})
	require.NoError(t, backend.CreateService(serviceView(sampleService("vs0"))))
	require.NoError(t, backend.DeleteService("vs0"))
	_, err := backend.GetService("vs0")
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_Backend_DeleteService_RetryPreservesReplacement verifies that the retry
// leaves another publisher's table and service in the same generation.
func Test_Backend_DeleteService_RetryPreservesReplacement(t *testing.T) {
	backend, owner, dataplane := newTestBackendFixture(t)
	request := serviceWithRealServer("svc")
	require.NoError(t, backend.CreateService(serviceView(request)))
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	module, err := cpconfig.NewBlackhole(owner.Agent, "table-holder")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, objectshm.SessionTableObjectType, "svc")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module}, options...))
	require.Equal(t, codes.FailedPrecondition, status.Code(backend.DeleteService("svc")))
	require.NoError(t, cpconfig.DeleteModule(owner.Instance, "blackhole", "table-holder", options...))
	require.NoError(t, cpconfig.FreeBlackhole(module))

	replacementOwner, err := agent.Attach(owner.Instance, "replacement", uint64(16*datasize.MB))
	require.NoError(t, err)
	replacement := controlplane.NewBackend(replacementOwner, options...)
	require.NoError(t, replacement.CreateService(serviceView(request)))
	generation := dataplane.PublishedGeneration()
	err = backend.DeleteService("svc")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, generation, dataplane.PublishedGeneration())
	require.Equal(t, []string{"svc"}, backend.ListServices())

	require.NoError(t, replacement.DeleteService("svc"))
	require.NoError(t, backend.DeleteService("svc"))
	require.Empty(t, backend.ListServices())
}

// Test_Backend_GetService_ReturnsConfiguredIndexMask verifies that inspection
// retains the configured scheduler mask when using the normal agent adapter.
func Test_Backend_GetService_ReturnsConfiguredIndexMask(t *testing.T) {
	backend := newTestBackend(t)
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
	response, err := inspectService(backend, "vs0")
	require.NoError(t, err)
	require.Equal(t, uint32(0x0f), response.IndexMask)
}

// Test_Backend_CreateService_PublishesRealIndexMask verifies that the captured
// C allocation contains the configured nonzero scheduler mask.
func Test_Backend_CreateService_PublishesRealIndexMask(t *testing.T) {
	agent := newTestAgent(t)
	operations := &capturingServiceOps{
		SharedMemoryOps: agent.Operations(),
		Agent:           agent,
	}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	service := serviceWithRealServer("vs0")
	service.IndexMask = 0x0f
	require.NoError(t, backend.CreateService(serviceView(service)))
	require.NotNil(t, operations.Service)
	info, err := operations.Service.Inspect()
	require.NoError(t, err)
	require.Equal(t, uint32(0x0f), info.IndexMask)
}

// Test_Backend_RealOps_RejectWrappedTable verifies that an unsupported table
// handle reports an error before the real agent is accessed.
func Test_Backend_RealOps_RejectWrappedTable(t *testing.T) {
	operations := controlplane.NewSharedMemoryOps(nil)
	_, err := operations.CreateVirtualService("vs0", objectshm.VirtualServiceConfig{}, &fakeSessionTable{})
	require.ErrorContains(t, err, "invalid session table handle")
}

// Test_Backend_SchedulerError_PublishesAppliedState verifies that a failed
// ring rebuild still exposes the already applied state or weight change.
func Test_Backend_SchedulerError_PublishesAppliedState(t *testing.T) {
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
	require.NoError(t, backend.UpdateRealServerState("vs0", 0, true))
	operations.Hook = func(operation string) error {
		if operation == "update-ring" {
			return errFakeRing
		}
		return nil
	}
	err := backend.UpdateRealServerState("vs0", 0, false)
	require.Equal(t, codes.Internal, status.Code(err))
	response, err := inspectService(backend, "vs0")
	require.NoError(t, err)
	require.False(t, response.RealServers[0].Enabled)

	err = backend.UpdateRealServerWeight("vs0", 0, 7)
	require.Equal(t, codes.Internal, status.Code(err))
	response, err = inspectService(backend, "vs0")
	require.NoError(t, err)
	require.Equal(t, uint32(7), response.RealServers[0].Weight)
}

// Test_Backend_GetService_ReturnsIndependentStorage verifies that callers
// cannot alter later inspection results through a returned response.
func Test_Backend_GetService_ReturnsIndependentStorage(t *testing.T) {
	backend := controlplane.NewBackendWithSharedMemory(&fakeSharedMemory{})
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
	response, err := inspectService(backend, "vs0")
	require.NoError(t, err)
	response.RealServers[0].DestinationAddress[0] = 0
	response.RealServers[0].Weight = 99
	response.RealServers[0].SourceNetwork = nil
	response, err = inspectService(backend, "vs0")
	require.NoError(t, err)
	require.Equal(t, byte(192), response.RealServers[0].DestinationAddress[0])
	require.Equal(t, uint32(1), response.RealServers[0].Weight)
	require.NotNil(t, response.RealServers[0].SourceNetwork)
}

// Test_Backend_Writers_SerializeAcrossPublicationAndFree verifies that a bounded
// probe observes no second allocation while the first writer publishes or frees.
func Test_Backend_Writers_SerializeAcrossPublicationAndFree(t *testing.T) {
	for _, phase := range []string{"publish-service", "free-service"} {
		t.Run(phase, func(t *testing.T) {
			operations := &fakeSharedMemory{}
			backend := controlplane.NewBackendWithSharedMemory(operations)
			require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
			entered := make(chan struct{})
			release := make(chan struct{})
			workers := newBackendWorkers(t, release)
			secondEntered := make(chan struct{})
			var blockOnce sync.Once
			operations.Hook = func(operation string) error {
				if operation == phase {
					blockOnce.Do(func() {
						close(entered)
						<-release
					})
				}
				if operation == "create-table" {
					close(secondEntered)
				}
				return nil
			}
			first := workers.Run(func() error {
				return backend.UpdateService(serviceView(serviceWithRealServer("vs0")))
			})
			waitForBackendSignal(t, entered)
			started := make(chan struct{})
			second := workers.Run(func() error {
				close(started)
				return backend.CreateService(serviceView(sampleService("vs1")))
			})
			waitForBackendSignal(t, started)
			select {
			case <-secondEntered:
				t.Fatal("second writer entered shared-memory allocation")
			case <-time.After(100 * time.Millisecond):
			}
			names := make(chan []string, 1)
			listed := workers.Start(func() { names <- backend.ListServices() })
			waitForBackendSignal(t, listed)
			require.Equal(t, []string{"vs0"}, <-names)
			workers.Release(0)
			require.NoError(t, waitForBackendResult(t, first))
			require.NoError(t, waitForBackendResult(t, second))
		})
	}
}

// Test_Backend_CreateService_ConcurrentSameName verifies that competing creates
// retain one accepted descriptor and its handles until explicit deletion.
func Test_Backend_CreateService_ConcurrentSameName(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hashMask uint32
	}{
		{"equal descriptors", 0xff},
		{"different descriptors", 0x55},
	} {
		t.Run(tc.name, func(t *testing.T) {
			operations := &fakeSharedMemory{}
			backend := controlplane.NewBackendWithSharedMemory(operations)
			winner := serviceWithRealServer("vs0")
			winner.SessionIndexSize = 16
			contender := serviceWithRealServer("vs0")
			contender.SessionIndexSize = 16
			contender.HashMask = tc.hashMask
			require.NoError(t, (fbtest.Receive(l3bfb.NewCreateServiceRequest(winner))).Validate())
			require.NoError(t, (fbtest.Receive(l3bfb.NewCreateServiceRequest(contender))).Validate())
			entered := make(chan struct{})
			release := make(chan struct{})
			workers := newBackendWorkers(t, release)
			extraAllocation := make(chan struct{}, 1)
			var tableCalls, serviceCalls, publications atomic.Int32
			operations.Hook = func(operation string) error {
				var allocationCalls int32
				switch operation {
				case "create-table":
					allocationCalls = tableCalls.Add(1)
				case "create-service":
					allocationCalls = serviceCalls.Add(1)
				case "publish-service":
					if publications.Add(1) == 1 {
						close(entered)
						<-release
					}
				}
				if allocationCalls > 1 {
					select {
					case extraAllocation <- struct{}{}:
					default:
					}
				}
				return nil
			}
			var firstError, contenderError error
			first := workers.Start(func() { firstError = backend.CreateService(serviceView(winner)) })
			waitForBackendSignal(t, entered)
			require.NotEmpty(t, operations.Services)
			require.NotEmpty(t, operations.Tables)
			firstService, firstTable := operations.Services[0], operations.Tables[0]
			started := make(chan struct{})
			second := workers.Start(func() {
				close(started)
				contenderError = backend.CreateService(serviceView(contender))
			})
			waitForBackendSignal(t, started)
			contenderProgress := false
			select {
			case <-second:
				contenderProgress = true
			case <-extraAllocation:
				contenderProgress = true
			case <-time.After(100 * time.Millisecond):
			}
			workers.Release(0)
			waitForBackendSignal(t, first)
			waitForBackendSignal(t, second)
			names := backend.ListServices()
			snapshot, snapshotError := inspectService(backend, "vs0")
			beforeDelete := [4]int32{
				firstService.FreeCalls.Load(), firstService.Destructions.Load(),
				firstTable.FreeCalls.Load(), firstTable.Destructions.Load(),
			}
			deleteError := backend.DeleteService("vs0")
			afterDelete := [4]int32{
				firstService.FreeCalls.Load(), firstService.Destructions.Load(),
				firstTable.FreeCalls.Load(), firstTable.Destructions.Load(),
			}
			t.Run("no contender progress observed during publication probe", func(t *testing.T) {
				require.False(t, contenderProgress)
			})
			t.Run("first create wins and contender already exists", func(t *testing.T) {
				require.Equal(t, []codes.Code{codes.OK, codes.AlreadyExists}, []codes.Code{
					status.Code(firstError), status.Code(contenderError),
				})
			})
			t.Run("only winner allocates and publishes", func(t *testing.T) {
				require.Equal(t, [2]int32{1, 1}, [2]int32{tableCalls.Load(), serviceCalls.Load()})
				require.Len(t, operations.Tables, 1)
				require.Len(t, operations.Services, 1)
				require.Equal(t, int32(1), publications.Load())
				require.Equal(t, []string{"vs0"}, names)
			})
			t.Run("winner snapshot is preserved", func(t *testing.T) {
				require.NoError(t, snapshotError)
				expected := &l3bfb.GetServiceResponseT{
					HashMask:  0xff,
					IndexMask: 0x0f,
					RealServers: []*l3bfb.RealServerStateT{{
						DestinationAddress: []byte{192, 0, 2, 1},
						SourceNetwork:      commonfb.NewIPNetwork(xnetip.MustParseNetwork("198.51.100.0/24")),
						Weight:             1,
						Enabled:            false,
					}},
				}
				require.Equal(t, expected, snapshot)
			})
			t.Run("winner handles remain owned before deletion", func(t *testing.T) {
				require.Equal(t, [4]int32{}, beforeDelete)
			})
			t.Run("deletion frees each winner handle exactly once", func(t *testing.T) {
				require.NoError(t, deleteError)
				require.Equal(t, [4]int32{1, 1, 1, 1}, afterDelete)
			})
		})
	}
}

// Test_Backend_FailedPublication_KeepsPublishedView verifies that a failed
// replacement and a failed new publish leave the prior visible names intact.
func Test_Backend_FailedPublication_KeepsPublishedView(t *testing.T) {
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	require.NoError(t, backend.CreateService(serviceView(serviceWithRealServer("vs0"))))
	operations.Hook = func(operation string) error {
		if operation == "publish-service" || operation == "publish-module" {
			return errFakeRing
		}
		return nil
	}
	replacement := serviceWithRealServer("vs0")
	replacement.HashMask = 0x55
	require.Error(t, backend.UpdateService(serviceView(replacement)))
	require.Error(t, backend.CreateService(serviceView(sampleService("vs1"))))
	require.Error(t, backend.UpdateModuleConfig(moduleView(&l3bfb.ModuleConfigT{Name: "cfg1"})))
	require.Equal(t, []string{"vs0"}, backend.ListServices())
	require.Empty(t, backend.ListModuleConfigs())
	response, err := inspectService(backend, "vs0")
	require.NoError(t, err)
	require.Equal(t, uint32(0xff), response.HashMask)
	require.Equal(t, int32(1), operations.Services[1].FreeCalls.Load())
	require.Equal(t, int32(1), operations.Services[2].FreeCalls.Load())
	require.Equal(t, int32(1), operations.Tables[1].FreeCalls.Load())
}

// requireRealStates compares accepted state with C records and installed indexes.
func requireRealStates(t *testing.T, backend controlplane.Backend, service *capturedService, enabled []bool, weights, ring []uint32) {
	t.Helper()
	response, err := inspectService(backend, "vs0")
	require.NoError(t, err)
	info, err := service.Inspect()
	require.NoError(t, err)
	require.Len(t, response.RealServers, len(enabled))
	require.Len(t, info.RealServers, len(enabled))
	for idx, active := range enabled {
		require.Equal(t, active, response.RealServers[idx].Enabled)
		require.Equal(t, active, info.RealServers[idx].Enabled)
		require.Equal(t, weights[idx], response.RealServers[idx].Weight)
		require.Equal(t, info.RealServers[idx].DestinationAddress.AsSlice(), response.RealServers[idx].DestinationAddress)
	}
	value := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).VirtualService
	indexes := append([]uint32{}, unsafe.Slice(value.RealRing.ServerIndexes.Get(), value.RealRing.Count)...)
	require.Equal(t, ring, indexes)
}

// Test_Backend_RingExhaustionRecoversByReplacement verifies that an exhausted
// ring retains accepted weights and replacement reuses the same session table.
func Test_Backend_RingExhaustionRecoversByReplacement(t *testing.T) {
	owner := newTestAgent(t)
	operations := &capturingServiceOps{SharedMemoryOps: owner.Operations(), Agent: owner}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	request := serviceWithRealServer("vs0")
	require.NoError(t, backend.CreateService(serviceView(request)))
	require.NoError(t, backend.UpdateRealServerState("vs0", 0, true))
	previous := operations.Service
	value := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(previous.Object())).VirtualService
	table := value.SessionTable.Get()
	value.RealRing.Sequence = ^uint32(0) - 3
	require.NoError(t, backend.UpdateRealServerWeight("vs0", 0, 2))
	require.Equal(t, ^uint32(0)-1, value.RealRing.Sequence)
	require.Equal(t, codes.Internal, status.Code(backend.UpdateRealServerWeight("vs0", 0, 3)))
	require.Equal(t, []uint32{0, 0}, unsafe.Slice(value.RealRing.ServerIndexes.Get(), value.RealRing.Count))
	view, err := inspectService(backend, "vs0")
	require.NoError(t, err)
	require.EqualValues(t, 3, view.RealServers[0].Weight)
	require.NoError(t, backend.UpdateService(serviceView(request)))
	current := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(operations.Service.Object())).VirtualService
	require.Same(t, table, current.SessionTable.Get())
	require.Equal(t, []uint32{0, 0, 0}, unsafe.Slice(current.RealRing.ServerIndexes.Get(), current.RealRing.Count))
	require.Less(t, current.RealRing.Sequence, ^uint32(0)-1)
	require.NoError(t, backend.DeleteService("vs0"))
}

// Test_Backend_Replacement_RealIdentityContinuity verifies that only accepted
// surviving keys retain overrides and that construction never enables a real.
func Test_Backend_Replacement_RealIdentityContinuity(t *testing.T) {
	agent := newTestAgent(t)
	operations := &capturingServiceOps{SharedMemoryOps: agent.Operations(), Agent: agent}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	first := serviceWithRealServer("vs0").RealServers[0]
	second := &l3bfb.RealServerT{
		DestinationAddress: netip.MustParseAddr("2001:db8::1").AsSlice(),
		SourceNetwork:      commonfb.NewIPNetwork(xnetip.MustParseNetwork("2001:db8:2::/64")),
	}
	third := &l3bfb.RealServerT{
		DestinationAddress: netip.MustParseAddr("192.0.2.2").AsSlice(),
		SourceNetwork:      first.SourceNetwork,
	}
	request := sampleService("vs0")
	request.RealServers = []*l3bfb.RealServerT{first, second}
	require.NoError(t, backend.CreateService(serviceView(request)))
	require.Equal(t, []bool{false, false}, operations.ConstructedEnabled)
	requireRealStates(t, backend, operations.Service, []bool{false, false}, []uint32{1, 1}, []uint32{})

	for _, weight := range []uint32{0, 3} {
		require.NoError(t, backend.UpdateRealServerWeight("vs0", 0, weight))
		requireRealStates(t, backend, operations.Service, []bool{false, false}, []uint32{weight, 1}, []uint32{})
	}
	require.NoError(t, backend.UpdateRealServerWeight("vs0", 1, 0))
	require.NoError(t, backend.UpdateRealServerState("vs0", 0, true))
	require.NoError(t, backend.UpdateRealServerState("vs0", 1, true))

	for _, tc := range []struct {
		name          string
		reals         []*l3bfb.RealServerT
		enabled       []bool
		weights, ring []uint32
	}{
		{"reorder retains enabled positive and zero weights", []*l3bfb.RealServerT{second, first}, []bool{true, true}, []uint32{0, 3}, []uint32{1, 1, 1}},
		{"new key cannot inherit enabled position", []*l3bfb.RealServerT{third, second, first}, []bool{false, true, true}, []uint32{1, 0, 3}, []uint32{2, 2, 2}},
		{"committed removal forgets the override", []*l3bfb.RealServerT{third, second}, []bool{false, true}, []uint32{1, 0}, []uint32{}},
		{"readded key starts disabled with default weight", []*l3bfb.RealServerT{first, second, third}, []bool{false, true, false}, []uint32{1, 0, 1}, []uint32{}},
		{"empty membership clears selection", nil, nil, nil, []uint32{}},
		{"readdition after empty has no survivors", []*l3bfb.RealServerT{first, second}, []bool{false, false}, []uint32{1, 1}, []uint32{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request.RealServers = tc.reals
			require.NoError(t, backend.UpdateService(serviceView(request)))
			for _, enabled := range operations.ConstructedEnabled {
				require.False(t, enabled)
			}
			requireRealStates(t, backend, operations.Service, tc.enabled, tc.weights, tc.ring)
		})
	}
	require.NoError(t, backend.UpdateRealServerState("vs0", 0, true))
	require.NoError(t, backend.UpdateRealServerWeight("vs0", 0, 7))
	require.NoError(t, backend.UpdateRealServerWeight("vs0", 1, 5))
	first.SourceNetwork = commonfb.NewIPNetwork(xnetip.MustParseNetwork("203.0.113.0/24"))
	require.NoError(t, backend.UpdateService(serviceView(request)))
	requireRealStates(t, backend, operations.Service, []bool{true, false}, []uint32{7, 5}, []uint32{0, 0, 0, 0, 0, 0, 0})
	info, err := operations.Service.Inspect()
	require.NoError(t, err)
	require.Equal(t, xnetip.MustParseNetwork("203.0.113.0/24"), info.RealServers[0].SourceNet)
	response, err := inspectService(backend, "vs0")
	require.NoError(t, err)
	require.Equal(t, commonfb.NewIPNetwork(info.RealServers[0].SourceNet), response.RealServers[0].SourceNetwork)
	require.NoError(t, backend.DeleteService("vs0"))
	require.NoError(t, backend.CreateService(serviceView(request)))
	requireRealStates(t, backend, operations.Service, []bool{false, false}, []uint32{1, 1}, []uint32{})
}

// Test_Backend_Replacement_FailurePreservesRealState verifies that unpublished
// candidates cannot change selection or the source of later state carryover.
func Test_Backend_Replacement_FailurePreservesRealState(t *testing.T) {
	for _, failure := range []string{"set-state", "update-ring", "publish-service"} {
		t.Run(failure, func(t *testing.T) {
			agent := newTestAgent(t)
			operations := &capturingServiceOps{SharedMemoryOps: agent.Operations(), Agent: agent}
			backend := controlplane.NewBackendWithSharedMemory(operations)
			request := serviceWithRealServer("vs0")
			require.NoError(t, backend.CreateService(serviceView(request)))
			require.NoError(t, backend.UpdateRealServerState("vs0", 0, true))
			require.NoError(t, backend.UpdateRealServerWeight("vs0", 0, 3))
			previous := operations.Service
			operations.Fail = failure
			capacity := agent.BlockAllocatorFreeSize()
			for range 3 {
				require.ErrorIs(t, backend.UpdateService(serviceView(request)), errFakeRing)
				require.Equal(t, capacity, agent.BlockAllocatorFreeSize())
				requireRealStates(t, backend, previous, []bool{true}, []uint32{3}, []uint32{0, 0, 0})
			}

			operations.Fail = "publish-service"
			require.ErrorIs(t, backend.UpdateService(serviceView(sampleService("vs0"))), errFakeRing)
			operations.Fail = ""
			require.NoError(t, backend.UpdateService(serviceView(request)))
			requireRealStates(t, backend, operations.Service, []bool{true}, []uint32{3}, []uint32{0, 0, 0})
			require.NoError(t, backend.UpdateService(serviceView(sampleService("vs0"))))
			operations.Fail = "publish-service"
			require.ErrorIs(t, backend.UpdateService(serviceView(request)), errFakeRing)
			operations.Fail = ""
			require.NoError(t, backend.UpdateService(serviceView(request)))
			requireRealStates(t, backend, operations.Service, []bool{false}, []uint32{1}, []uint32{})
		})
	}
}

// Test_Backend_RealKeys_RejectDuplicatesBeforeAllocation verifies that duplicate
// destinations reject whole candidates while native and mapped IPv4 stay distinct.
func Test_Backend_RealKeys_RejectDuplicatesBeforeAllocation(t *testing.T) {
	for _, address := range []string{"192.0.2.1", "2001:db8::1", "::ffff:192.0.2.1"} {
		t.Run(address, func(t *testing.T) {
			operations := &fakeSharedMemory{}
			backend := controlplane.NewBackendWithSharedMemory(operations)
			request := serviceWithRealServer("vs0")
			real := request.RealServers[0]
			real.DestinationAddress = netip.MustParseAddr(address).AsSlice()
			if netip.MustParseAddr(address).Is6() {
				real.SourceNetwork = commonfb.NewIPNetwork(xnetip.MustParseNetwork("2001:db8::/64"))
			}
			request.RealServers = append(request.RealServers, real)
			require.Equal(t, codes.InvalidArgument, status.Code(backend.CreateService(serviceView(request))))
			require.Empty(t, operations.Tables)
			require.Empty(t, operations.Services)
			request.RealServers = request.RealServers[:1]
			require.NoError(t, backend.CreateService(serviceView(request)))
			require.NoError(t, backend.UpdateRealServerWeight("vs0", 0, 7))
			request.RealServers = append(request.RealServers, real)
			require.Equal(t, codes.InvalidArgument, status.Code(backend.UpdateService(serviceView(request))))
			require.Len(t, operations.Services, 1)
			response, err := inspectService(backend, "vs0")
			require.NoError(t, err)
			require.Equal(t, uint32(7), response.RealServers[0].Weight)
		})
	}
	operations := &fakeSharedMemory{}
	backend := controlplane.NewBackendWithSharedMemory(operations)
	request := serviceWithRealServer("vs0")
	require.NoError(t, backend.CreateService(serviceView(request)))
	require.NoError(t, backend.UpdateRealServerState("vs0", 0, true))
	request.RealServers = append(request.RealServers, &l3bfb.RealServerT{
		DestinationAddress: netip.MustParseAddr("::ffff:192.0.2.1").AsSlice(),
		SourceNetwork:      commonfb.NewIPNetwork(xnetip.MustParseNetwork("2001:db8::/64")),
	})
	require.NoError(t, backend.UpdateService(serviceView(request)))
	response, err := inspectService(backend, "vs0")
	require.NoError(t, err)
	require.True(t, response.RealServers[0].Enabled)
	require.False(t, response.RealServers[1].Enabled)
}

// serviceView gives a backend fixture the same service as the RPC handler.
func serviceView(service *l3bfb.VirtualServiceT) *l3bfb.VirtualService {
	return fbtest.Receive(l3bfb.NewCreateServiceRequest(service)).Service(nil)
}

// moduleView gives a backend fixture the same filter rules as the RPC handler.
func moduleView(config *l3bfb.ModuleConfigT) *l3bfb.ModuleConfig {
	return fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(config)).Config(nil)
}

// inspectService decodes a private copy of the published snapshot.
func inspectService(backend controlplane.Backend, name string) (*l3bfb.GetServiceResponseT, error) {
	snapshot, err := backend.GetService(name)
	if err != nil {
		return nil, err
	}
	return fbtest.Receive(snapshot).UnPack(), nil
}
