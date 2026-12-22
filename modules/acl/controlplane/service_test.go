package acl_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/xnetip"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/grpcmetrics"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/testutils/memnet"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

const metricsConcurrencyTestTimeout = 5 * time.Second

// concurrencyWaitTimeout bounds the wait for a channel signal in a
// concurrency test. Reaching it means the operation under test stalled
// where it must not, so the test fails instead of hanging forever.
const concurrencyWaitTimeout = 5 * time.Second

// waitOnChan waits for ch to fire, failing the test if concurrencyWaitTimeout
// elapses first.
func waitOnChan(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal(msg)
	}
}

// fakeHandle is an in-memory implementation of acl.ModuleHandle for tests.
type fakeHandle struct {
	mu         sync.Mutex
	name       string
	rules      []aclshm.ACLRule
	fw4MapName string
	fw6MapName string
	freeCount  int
}

func (m *fakeHandle) Free() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.freeCount++
	return nil
}

// FreeCount returns how many times Free has been called, so a test can
// assert a handle was freed exactly once and never left dangling.
func (m *fakeHandle) FreeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.freeCount
}

// Name returns the config name assigned when the handle was allocated.
func (m *fakeHandle) Name() string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.name
}

// Rules returns a copy of the rules the handle was constructed with.
func (m *fakeHandle) Rules() []aclshm.ACLRule {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]aclshm.ACLRule(nil), m.rules...)
}

func (m *fakeHandle) Module() *layout.CpModule {
	return nil
}

func (m *fakeHandle) GetInfo() *aclshm.ConfigInfo {
	return &aclshm.ConfigInfo{
		CompilationTimeNs:  42,
		FilterRuleCountIp4: 7,
	}
}

// fakeBackend is an in-memory implementation of acl.Backend for tests.
type fakeBackend struct {
	mu           sync.Mutex
	modules      map[string]*fakeHandle
	created      []*fakeHandle
	publishCalls int
	newModuleErr error
	updateErr    error
	deleteErr    error
	deleteCalls  int
	instance     *zone.Instance
}

type updateBlock struct {
	entered chan struct{}
	release chan struct{}
}

// blockingUpdateBackend can pause one UpdateModule call without holding the
// fake backend mutex, allowing concurrent metrics collection in the test.
type blockingUpdateBackend struct {
	*fakeBackend

	blockMu   sync.Mutex
	nextBlock *updateBlock
}

// blockingPinBackend pauses one Pin call after metrics capture their
// metadata snapshot, allowing deletion to race with metric collection.
type blockingPinBackend struct {
	*fakeBackend
	blockMu   sync.Mutex
	nextBlock *updateBlock
}

func newBlockingUpdateBackend() *blockingUpdateBackend {
	return &blockingUpdateBackend{fakeBackend: newFakeBackend()}
}

func (m *blockingUpdateBackend) blockNextUpdate() (<-chan struct{}, func()) {
	m.blockMu.Lock()
	defer m.blockMu.Unlock()

	block := &updateBlock{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m.nextBlock = block

	return block.entered, sync.OnceFunc(func() {
		close(block.release)
	})
}

func (m *blockingUpdateBackend) UpdateModule(handle acl.ModuleHandle) error {
	m.blockMu.Lock()
	block := m.nextBlock
	m.nextBlock = nil
	m.blockMu.Unlock()

	if block != nil {
		close(block.entered)
		<-block.release
	}

	return m.fakeBackend.UpdateModule(handle)
}

func newBlockingPinBackend(instance *zone.Instance) *blockingPinBackend {
	backend := newFakeBackend()
	backend.instance = instance
	return &blockingPinBackend{fakeBackend: backend}
}

func (m *blockingPinBackend) blockNextPin() (<-chan struct{}, func()) {
	m.blockMu.Lock()
	defer m.blockMu.Unlock()

	block := &updateBlock{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m.nextBlock = block

	return block.entered, sync.OnceFunc(func() {
		close(block.release)
	})
}

func (m *blockingPinBackend) Pin() (*zone.Generation, error) {
	m.blockMu.Lock()
	block := m.nextBlock
	m.nextBlock = nil
	m.blockMu.Unlock()

	if block != nil {
		close(block.entered)
		<-block.release
	}

	return m.fakeBackend.Pin()
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		modules: map[string]*fakeHandle{},
	}
}

// newMetricsSnapshotHarness returns the instance of a one-worker dataplane
// whose device port0 runs the empty ACL configurations acl0, a, b, c and
// d, in this order, in the one chain of its input pipeline.
func newMetricsSnapshotHarness(testingTB testing.TB) *zone.Instance {
	testingTB.Helper()

	dataplane := nativetest.NewDataplane(testingTB, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		DPMemory:    uint64(64 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{"acl"},
		DeviceTypes: []string{"plain"},
	})
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)

	owner, err := agent.Attach(instance, "acl-metrics-snapshot", uint64(64*datasize.MB))
	require.NoError(testingTB, err)

	moduleNames := []string{"acl0", "a", "b", "c", "d"}
	moduleConfigs := make([]*layout.CpModule, 0, len(moduleNames))
	for _, name := range moduleNames {
		moduleConfig, moduleErr := aclshm.NewConfig(owner, name, nil, "", "")
		require.NoError(testingTB, moduleErr)
		testingTB.Cleanup(func() { _ = aclshm.FreeConfig(moduleConfig) })
		moduleConfigs = append(moduleConfigs, moduleConfig)
	}
	require.NoError(testingTB, cpconfig.UpdateModules(instance, moduleConfigs, deliver))

	require.NoError(testingTB, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "function0",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{
				Name: "chain0",
				Modules: func() []cpconfig.ChainModuleConfig {
					modules := make([]cpconfig.ChainModuleConfig, 0, len(moduleNames))
					for _, name := range moduleNames {
						modules = append(modules, cpconfig.ChainModuleConfig{
							Type: "acl",
							Name: name,
						})
					}
					return modules
				}(),
			},
		}},
	}}, deliver))
	require.NoError(testingTB, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{
		Name:      "pipeline0",
		Functions: []string{"function0"},
	}}, deliver))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "pipeline0", Weight: 1}},
	})
	require.NoError(testingTB, err)
	require.NoError(testingTB, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver))

	return instance
}

func (m *fakeBackend) NewModule(
	name string,
	rules []aclshm.ACLRule,
	fw4MapName, fw6MapName string,
) (acl.ModuleHandle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.newModuleErr != nil {
		return nil, m.newModuleErr
	}

	h := &fakeHandle{
		name:       name,
		rules:      rules,
		fw4MapName: fw4MapName,
		fw6MapName: fw6MapName,
	}
	m.created = append(m.created, h)
	return h, nil
}

// CreatedHandles returns every handle NewModule has ever produced, in
// creation order, so a test can audit that each was freed exactly once.
func (m *fakeBackend) CreatedHandles() []*fakeHandle {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]*fakeHandle(nil), m.created...)
}

func (m *fakeBackend) UpdateModule(handle acl.ModuleHandle) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.updateErr != nil {
		return m.updateErr
	}

	if unwrapped := unwrapFakeHandle(handle); unwrapped != nil {
		m.modules[unwrapped.Name()] = unwrapped
	}
	m.publishCalls++
	return nil
}

func (m *fakeBackend) DeleteModule(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.deleteErr != nil {
		return m.deleteErr
	}
	if _, ok := m.modules[name]; !ok {
		// Like the dataplane, which runs no module under the name.
		return cpconfig.ErrNotFound
	}

	m.deleteCalls++
	delete(m.modules, name)
	return nil
}

// Pin pins the generation the backend's instance publishes now, or
// returns an empty generation when the backend serves no dataplane.
func (m *fakeBackend) Pin() (*zone.Generation, error) {
	m.mu.Lock()
	instance := m.instance
	m.mu.Unlock()

	if instance == nil {
		return &zone.Generation{}, nil
	}
	return instance.Pin()
}

// PublishCalls returns the number of UpdateModule calls observed.
func (m *fakeBackend) PublishCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.publishCalls
}

// SetNewModuleErr arms the next NewModule call to return err.
func (m *fakeBackend) SetNewModuleErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.newModuleErr = err
}

// SetUpdateErr arms the next UpdateModule call to return err.
func (m *fakeBackend) SetUpdateErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.updateErr = err
}

// SetDeleteErr makes every DeleteModule call return err.
func (m *fakeBackend) SetDeleteErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.deleteErr = err
}

// ModuleCount returns the number of currently registered module handles.
func (m *fakeBackend) ModuleCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return len(m.modules)
}

func unwrapFakeHandle(handle acl.ModuleHandle) *fakeHandle {
	switch typedHandle := handle.(type) {
	case *fakeHandle:
		return typedHandle
	default:
		return nil
	}
}

func assertAllHandlesFreed(t *testing.T, backend *fakeBackend) {
	t.Helper()

	for idx, handle := range backend.CreatedHandles() {
		assert.Equal(t, 1, handle.FreeCount(), "allocated handle %d must be freed exactly once", idx)
	}
}

// DeleteCalls returns the number of successful DeleteModule calls.
func (m *fakeBackend) DeleteCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.deleteCalls
}

// compileBlock synchronizes one blocked compile with the test: entered
// signals that the compile inside NewModule has started, release lets it
// return.
type compileBlock struct {
	entered chan struct{}
	release chan struct{}
}

// compileBlockingBackend wraps fakeBackend so a test can arm a specific
// config name's next NewModule compile to block until released, proving
// overlap or ordering between compiles via channel synchronization instead
// of timing. Every NewModule call, blocked or not, is recorded in
// entryOrder for tests that only need to assert relative ordering.
type compileBlockingBackend struct {
	*fakeBackend

	mu      sync.Mutex
	entries []string
	blocks  map[string]*compileBlock
}

func newCompileBlockingBackend() *compileBlockingBackend {
	return &compileBlockingBackend{
		fakeBackend: newFakeBackend(),
		blocks:      map[string]*compileBlock{},
	}
}

// blockCompile arms the next NewModule compile for name to block until the
// returned release function is called. The returned channel closes once
// that call has entered the compile.
func (m *compileBlockingBackend) blockCompile(name string) (<-chan struct{}, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()

	block := &compileBlock{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m.blocks[name] = block

	return block.entered, sync.OnceFunc(func() {
		close(block.release)
	})
}

// recordEntry logs that the compile for name has started and returns and
// consumes any block armed for name.
func (m *compileBlockingBackend) recordEntry(name string) *compileBlock {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.entries = append(m.entries, name)
	block := m.blocks[name]
	delete(m.blocks, name)

	return block
}

// entryOrder returns the config names in the order their compiles
// started.
func (m *compileBlockingBackend) entryOrder() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]string(nil), m.entries...)
}

func (m *compileBlockingBackend) NewModule(
	name string,
	rules []aclshm.ACLRule,
	fw4MapName, fw6MapName string,
) (acl.ModuleHandle, error) {
	block := m.recordEntry(name)
	if block != nil {
		close(block.entered)
		<-block.release
	}
	return m.fakeBackend.NewModule(name, rules, fw4MapName, fw6MapName)
}

func newTestService(b acl.Backend) *acl.ACLService {
	return acl.NewACLService(b)
}

func testLabeler(_ string, req any) metrics.Labels {
	switch request := req.(type) {
	case *aclpb.UpdateConfigRequest:
		return metrics.Labels{"config": request.GetName()}
	case *aclpb.DeleteConfigRequest:
		return metrics.Labels{"config": request.GetName()}
	case *aclpb.ShowConfigRequest:
		return metrics.Labels{"config": request.GetName()}
	default:
		return nil
	}
}

func findMetricWithLabels(all []*commonpb.Metric, name string, want map[string]string) *commonpb.Metric {
	for _, metric := range all {
		if metric.GetName() != name {
			continue
		}

		labels := map[string]string{}
		for _, label := range metric.GetLabels() {
			labels[label.GetName()] = label.GetValue()
		}

		matches := true
		for key, value := range want {
			if labels[key] != value {
				matches = false
				break
			}
		}
		if matches {
			return metric
		}
	}

	return nil
}

// TestUpdateConfigCounter verifies that a rule counter reaches the backend.
func TestUpdateConfigCounter(t *testing.T) {
	tests := []struct {
		name     string
		rules    []*aclpb.Rule
		wantCnts []string
	}{
		{
			name: "single rule with counter",
			rules: []*aclpb.Rule{
				{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Counter: "counterA"},
			},
			wantCnts: []string{"counterA"},
		},
		{
			name: "multiple rules preserve order and values",
			rules: []*aclpb.Rule{
				{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Counter: "first"},
				{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Counter: "second"},
				{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Counter: "third"},
			},
			wantCnts: []string{"first", "second", "third"},
		},
		{
			name: "empty counter is preserved as empty",
			rules: []*aclpb.Rule{
				{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Counter: ""},
			},
			wantCnts: []string{""},
		},
		{
			name: "mixed empty and non-empty counters",
			rules: []*aclpb.Rule{
				{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Counter: "named"},
				{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Counter: ""},
				{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Counter: "also-named"},
			},
			wantCnts: []string{"named", "", "also-named"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newFakeBackend()
			svc := newTestService(backend)
			_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
				Name:  "acl0",
				Rules: tc.rules,
			})
			require.NoError(t, err)

			created := backend.CreatedHandles()
			require.Len(t, created, 1)
			handle := created[0]
			require.Len(t, handle.Rules(), len(tc.wantCnts))
			for idx, want := range tc.wantCnts {
				assert.Equal(t, want, handle.Rules()[idx].Counter)
			}
		})
	}
}

// TestUpdateConfig_Idempotency verifies that calling UpdateConfig twice with
// identical rules does not publish a second time.
func TestUpdateConfig_Idempotency(t *testing.T) {
	b := newFakeBackend()
	svc := newTestService(b)

	req := &aclpb.UpdateConfigRequest{
		Name:  "acl0",
		Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}},
	}

	_, err := svc.UpdateConfig(t.Context(), req)
	require.NoError(t, err)

	publishBefore := b.PublishCalls()

	_, err = svc.UpdateConfig(t.Context(), req)
	require.NoError(t, err)

	publishAfter := b.PublishCalls()

	assert.Equal(t, publishBefore, publishAfter, "second call with identical rules must not publish")
}

// TestUpdateConfigClassifiesUpdateError verifies that a module update
// failing with the generation install's linked-object refusal surfaces
// as FailedPrecondition naming the missing map, while any other update
// failure stays Internal.
//
// A client typo in fwtable_name_v4 must be distinguishable from a
// control-plane failure, mirroring the fwstate update path.
func TestUpdateConfigClassifiesUpdateError(t *testing.T) {
	request := &aclpb.UpdateConfigRequest{
		Name:          "acl0",
		Rules:         []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_CHECK_STATE}}}},
		FwtableNameV4: "missing-map",
		FwtableNameV6: "missing-map6",
	}

	t.Run("linked object not found", func(t *testing.T) {
		b := newFakeBackend()
		svc := newTestService(b)
		b.SetUpdateErr(fmt.Errorf(
			"linked object 'fwstate_map_v4:missing-map' not found for module 'acl:acl0': %w",
			cpconfig.ErrMissingObject,
		))

		_, err := svc.UpdateConfig(t.Context(), request)
		require.Error(t, err)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.Contains(t, err.Error(), "missing-map")
		assertAllHandlesFreed(t, b)
	})

	t.Run("other failure", func(t *testing.T) {
		b := newFakeBackend()
		svc := newTestService(b)
		b.SetUpdateErr(errors.New("dp_config_wait_for_gen timed out"))

		_, err := svc.UpdateConfig(t.Context(), request)
		require.Error(t, err)
		assert.Equal(t, codes.Internal, status.Code(err))
		assertAllHandlesFreed(t, b)
	})
}

// TestUpdateConfig_ErrorPropagation verifies that a backend failure from
// NewModule returns codes.Internal and leaves the service config unchanged.
func TestUpdateConfig_ErrorPropagation(t *testing.T) {
	b := newFakeBackend()
	svc := newTestService(b)

	// Pre-populate a config so we can verify it is unchanged after the error.
	initialRules := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}
	_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
		Name:  "acl0",
		Rules: initialRules,
	})
	require.NoError(t, err)

	// Confirm the initial config exists.
	_, err = svc.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: "acl0"})
	require.NoError(t, err)

	// Inject an error for the next NewModule call.
	b.SetNewModuleErr(assert.AnError)

	_, err = svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
		Name:  "acl0",
		Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}},
	})
	require.Error(t, err)
	s, ok := status.FromError(err)
	require.True(t, ok)
	assert.Equal(t, codes.Internal, s.Code())

	// The original config must still be present and unchanged.
	resp, err := svc.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: "acl0"})
	require.NoError(t, err)
	require.Len(t, resp.Rules, len(initialRules))
	for idx := range initialRules {
		assert.True(t, proto.Equal(initialRules[idx], resp.Rules[idx]), "config rules must not have changed after failed update")
	}
}

// newNativeService returns an ACL service publishing through the real
// backend on an agent of the memory limit, attached to a one-worker
// dataplane that loads the acl module and the fwstate map types.
func newNativeService(t *testing.T, agentMemory datasize.ByteSize) *acl.ACLService {
	t.Helper()

	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(64 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{"acl"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "acl", uint64(agentMemory))
	require.NoError(t, err)
	return acl.NewACLService(acl.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
}

// Test_ACLService_UpdateConfig_ReportsRefusalStatuses verifies that an
// update the real backend refuses reports the status of the refusal's
// kind: an invalid rule or an over-long name as an invalid argument,
// exhausted agent memory as exhausted resources and a link to a map no
// generation publishes as a failed precondition.
func Test_ACLService_UpdateConfig_ReportsRefusalStatuses(t *testing.T) {
	pass := []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}
	counted := make([]*aclpb.Rule, 65536)
	for idx := range counted {
		counted[idx] = &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: pass, Counter: fmt.Sprintf("counter-%d", idx)}
	}

	cases := []struct {
		name        string
		agentMemory datasize.ByteSize
		request     *aclpb.UpdateConfigRequest
		code        codes.Code
	}{
		{
			name:        "more actions than a target holds",
			agentMemory: 16 * datasize.MB,
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{{
					Kind:       aclpb.RuleKind_RULE_KIND_L2,
					VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{
						{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}, {Kind: aclpb.ActionKind_ACTION_KIND_COUNT},
						{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}, {Kind: aclpb.ActionKind_ACTION_KIND_COUNT},
						{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}, {Kind: aclpb.ActionKind_ACTION_KIND_COUNT},
						{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}, {Kind: aclpb.ActionKind_ACTION_KIND_COUNT},
						{Kind: aclpb.ActionKind_ACTION_KIND_PASS},
					}}},
			},
			code: codes.InvalidArgument,
		},
		{
			name:        "over-long counter name",
			agentMemory: 16 * datasize.MB,
			request: &aclpb.UpdateConfigRequest{
				Name:  "acl0",
				Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: pass, Counter: strings.Repeat("c", 128)}},
			},
			code: codes.InvalidArgument,
		},
		{
			name:        "over-long device name",
			agentMemory: 16 * datasize.MB,
			request: &aclpb.UpdateConfigRequest{
				Name:  "acl0",
				Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: pass, Devices: []*filterpb.Device{{Name: strings.Repeat("d", 80)}}}},
			},
			code: codes.InvalidArgument,
		},
		{
			name:        "agent memory exhausted",
			agentMemory: 8 * datasize.MB,
			request:     &aclpb.UpdateConfigRequest{Name: "acl0", Rules: counted},
			code:        codes.ResourceExhausted,
		},
		{
			name:        "unpublished fwstate map",
			agentMemory: 16 * datasize.MB,
			request: &aclpb.UpdateConfigRequest{
				Name:          "acl0",
				Rules:         []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_CHECK_STATE}}}},
				FwtableNameV4: "no-such-map",
			},
			code: codes.FailedPrecondition,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := newNativeService(t, tc.agentMemory)

			_, err := service.UpdateConfig(t.Context(), tc.request)
			require.Equal(t, tc.code, status.Code(err), "error: %v", err)

			_, err = service.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: "acl0"})
			require.Equal(t, codes.NotFound, status.Code(err), "a refused update publishes nothing")
		})
	}
}

// TestUpdateConfig_RuleKind verifies that updates preserve empty conditions and reject out-of-layer fields.
func TestUpdateConfig_RuleKind(t *testing.T) {
	pass := []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}
	anyPorts := []*filterpb.PortRange{{From: 0, To: 65535}}
	cases := []struct {
		name    string
		rule    *aclpb.Rule
		want    *aclpb.Rule
		code    codes.Code
		message string
	}{
		{
			name: "unspecified kind is rejected",
			rule: &aclpb.Rule{Actions: pass},
			code: codes.InvalidArgument, message: "rule kind is required",
		}, {
			name: "l3 preserves an absent destination",
			rule: &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L3, Actions: pass, Sources4: []*commonpb.IPv4Network{mustV4Network("10.0.0.0/8")}},
			want: &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L3, Actions: pass, Sources4: []*commonpb.IPv4Network{mustV4Network("10.0.0.0/8")}},
		}, {
			name: "L3 rejects UDP even without a subtype",
			rule: &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L3, Actions: pass, Transports: []*aclpb.Transport{{Protocol: &aclpb.Transport_Udp{Udp: &aclpb.Udp{}}}}},
			code: codes.InvalidArgument, message: "require an l4 rule",
		}, {
			name: "l2 rejects networks",
			rule: &aclpb.Rule{
				Kind:     aclpb.RuleKind_RULE_KIND_L2,
				Actions:  pass,
				Sources4: []*commonpb.IPv4Network{mustV4Network("10.0.0.0/8")},
			},
			code:    codes.InvalidArgument,
			message: "no network condition",
		},
		{
			name: "l3 rejects ports",
			rule: &aclpb.Rule{
				Kind:          aclpb.RuleKind_RULE_KIND_L3,
				Actions:       pass,
				Sources4:      []*commonpb.IPv4Network{mustV4Network("10.0.0.0/8")},
				SrcPortRanges: anyPorts,
			},
			code:    codes.InvalidArgument,
			message: "require an l4 rule",
		},
		{
			name: "l3 rejects transport byte conditions",
			rule: &aclpb.Rule{
				Kind:       aclpb.RuleKind_RULE_KIND_L3,
				Actions:    pass,
				Sources4:   []*commonpb.IPv4Network{mustV4Network("10.0.0.0/8")},
				Transports: []*aclpb.Transport{{Protocol: &aclpb.Transport_Tcp{Tcp: &aclpb.Tcp{Syn: &[]bool{true}[0]}}}},
			},
			code:    codes.InvalidArgument,
			message: "require an l4 rule",
		},
		{
			name: "an unknown kind number is a client error",
			rule: &aclpb.Rule{
				Kind:    aclpb.RuleKind(99),
				Actions: pass,
			},
			code:    codes.InvalidArgument,
			message: "unknown rule kind",
		},
		{
			name: "l2 matches non-ip packets of its devices",
			rule: &aclpb.Rule{
				Kind:    aclpb.RuleKind_RULE_KIND_L2,
				Actions: pass,
				Devices: []*filterpb.Device{{Name: "port0"}},
			},
			want: &aclpb.Rule{
				Kind:    aclpb.RuleKind_RULE_KIND_L2,
				Actions: pass,
				Devices: []*filterpb.Device{{Name: "port0"}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := newNativeService(t, 16*datasize.MB)
			_, err := service.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "acl0", Rules: []*aclpb.Rule{tc.rule}})
			if tc.code != 0 {
				require.Equal(t, tc.code, status.Code(err), "error: %v", err)
				require.Contains(t, err.Error(), tc.message)
				return
			}
			require.NoError(t, err)

			// The shown form of the rule - the legacy ranges the
			// typed transports convert into - reapplies: an edited
			// export of a valid rule stays valid.
			if tc.want != nil {
				shown, err := service.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: "acl0"})
				require.NoError(t, err)
				require.True(t, proto.Equal(tc.want, shown.Rules[0]))
				_, err = service.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "acl0", Rules: shown.Rules})
				require.NoError(t, err, "the shown form of a valid rule reapplies")
			}
		})
	}
}

// TestConvertRules_RejectsUnknownActionKind ensures unrecognized action kinds
// become a client error rather than silently mapping to ALLOW.
func TestConvertRules_RejectsUnknownActionKind(t *testing.T) {
	svc := newTestService(newFakeBackend())
	_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
		Name:  "acl0",
		Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind(999)}}}},
	})
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func mustV4Network(s string) *commonpb.IPv4Network {
	return commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4(s))
}

// mustV6Network builds an IPv6Network from a test literal in the CIDR or
// address/mask form.
func mustV6Network(s string) *commonpb.IPv6Network {
	return commonpb.NewIPv6NetworkFrom6(xnetip.MustParseNetwork6(s))
}

// TestUpdateConfig_TypedNetworkLists verifies that a rule carrying only
// typed network lists decodes into the per-family filter values.
//
// The IPv6 destination uses a mask with a hole exactly at the /64
// boundary, which the CIDR form cannot express.
func TestUpdateConfig_TypedNetworkLists(t *testing.T) {
	backend := newFakeBackend()
	svc := newTestService(backend)

	source4 := mustV4Network("192.0.2.0/24")
	destination4 := mustV4Network("198.51.100.0/24")
	source6 := mustV6Network("2001:db8::/32")
	destination6 := mustV6Network("2001:db8:1::/ffff:ffff:ffff:0:ffff::")

	_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
		Name: "acl0",
		Rules: []*aclpb.Rule{{
			Kind:          aclpb.RuleKind_RULE_KIND_L4,
			VlanRanges:    []*filterpb.VlanRange{{To: 4095}},
			Actions:       []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}},
			Sources4:      []*commonpb.IPv4Network{source4},
			Sources6:      []*commonpb.IPv6Network{source6},
			Destinations4: []*commonpb.IPv4Network{destination4},
			Destinations6: []*commonpb.IPv6Network{destination6},
		}},
	})
	require.NoError(t, err)

	handles := backend.CreatedHandles()
	require.Len(t, handles, 1)
	rules := handles[0].Rules()
	require.Len(t, rules, 1)

	assert.Equal(t, []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")}, rules[0].Src4s)
	assert.Equal(t, []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8::/32")}, rules[0].Src6s)
	assert.Equal(t, []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("198.51.100.0/24")}, rules[0].Dst4s)
	assert.Equal(t, []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::/ffff:ffff:ffff:0:ffff::")}, rules[0].Dst6s)
}

// TestUpdateConfig_RejectsTypedOutOfClassMasks verifies that masks outside
// the compiler classes are rejected before reaching the backend.
func TestUpdateConfig_RejectsTypedOutOfClassMasks(t *testing.T) {
	tests := []struct {
		name string
		rule *aclpb.Rule
	}{
		{
			name: "non-contiguous IPv4",
			rule: &aclpb.Rule{
				Kind:       aclpb.RuleKind_RULE_KIND_L4,
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Actions:    []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}},
				Sources4:   []*commonpb.IPv4Network{mustV4Network("192.0.2.0/255.0.255.0")},
			},
		},
		{
			name: "IPv6 hole inside a half",
			rule: &aclpb.Rule{
				Kind:       aclpb.RuleKind_RULE_KIND_L4,
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Actions:    []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}},
				Sources6:   []*commonpb.IPv6Network{mustV6Network("2001:db8::/ffff:0:ffff::")},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend := newFakeBackend()
			svc := newTestService(backend)

			_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
				Name:  "acl0",
				Rules: []*aclpb.Rule{tc.rule},
			})
			require.Error(t, err)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.Equal(t, 0, backend.PublishCalls(), "backend must not be asked to publish")
		})
	}
}

// TestDeleteConfig_UnknownConfig verifies that DeleteConfig reports
// codes.NotFound for a config name neither the service nor the dataplane
// holds.
func TestDeleteConfig_UnknownConfig(t *testing.T) {
	backend := newFakeBackend()
	svc := newTestService(backend)

	_, err := svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: "missing"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestDeleteConfig_LiveNameTombstones verifies that deleting a name with a
// live published config succeeds, removes the backend module, and makes a
// second delete return NotFound.
func TestDeleteConfig_LiveNameTombstones(t *testing.T) {
	backend := newFakeBackend()
	svc := newTestService(backend)

	name := "acl0"
	_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
		Name:  name,
		Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}},
	})
	require.NoError(t, err)

	_, err = svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: name})
	require.NoError(t, err)
	assert.Equal(t, 0, backend.ModuleCount(), "delete must remove the backend module")
	assert.Equal(t, 1, backend.DeleteCalls())

	_, err = svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: name})
	require.Equal(t, codes.NotFound, status.Code(err), "deleting an already-deleted name must report NotFound")
}

// TestDeleteConfig_Refused verifies that a refused delete maps its error kind
// to the status code and leaves the config in place.
func TestDeleteConfig_Refused(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code codes.Code
	}{
		{
			name: "referenced by a chain",
			err:  fmt.Errorf("module 'acl:acl0' not found in chain 'chain0': %w", cpconfig.ErrMissingModule),
			code: codes.FailedPrecondition,
		},
		{
			name: "backend failure",
			err:  errors.New("dp_config_wait_for_gen timed out"),
			code: codes.Internal,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := newFakeBackend()
			svc := newTestService(backend)

			_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
				Name:  "acl0",
				Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}},
			})
			require.NoError(t, err)

			backend.SetDeleteErr(tc.err)
			_, err = svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: "acl0"})
			require.Equal(t, tc.code, status.Code(err))

			_, err = svc.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: "acl0"})
			require.NoError(t, err)
		})
	}
}

// TestDeleteConfig_WaitsBehindInFlightCreate verifies that a DeleteConfig
// racing an UpdateConfig that is creating a brand-new name waits for the
// create to finish instead of returning NotFound while compilation is in
// flight. This test forces that window with compileBlockingBackend and
// asserts that the delete resolves after the create publishes, then removes
// the config it just published.
func TestDeleteConfig_WaitsBehindInFlightCreate(t *testing.T) {
	backend := newCompileBlockingBackend()
	svc := newTestService(backend)

	name := "new-config"
	rules := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}

	entered, release := backend.blockCompile(name)
	t.Cleanup(release)

	updateDone := make(chan error, 1)
	go func() {
		_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: name, Rules: rules})
		updateDone <- err
	}()

	waitOnChan(t, entered, "create did not reach the compile")

	deleteDone := make(chan error, 1)
	go func() {
		_, err := svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: name})
		deleteDone <- err
	}()

	// If deleteDone fires here, DeleteConfig resolved without
	// waiting for the create's compile to release the name's lock, which is
	// only possible through the liveness-keyed pre-check this test guards
	// against.
	select {
	case err := <-deleteDone:
		t.Fatalf("DeleteConfig returned (err=%v) before the racing create released its compile", err)
	case <-time.After(100 * time.Millisecond):
	}

	release()

	select {
	case err := <-updateDone:
		require.NoError(t, err)
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal("UpdateConfig did not finish after release")
	}

	select {
	case err := <-deleteDone:
		require.NoError(t, err, "the delete must succeed once it can see the create's published config")
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal("DeleteConfig did not finish after the racing create released its compile")
	}

	assert.Equal(t, 0, backend.ModuleCount(), "the racing delete must remove the published module")
	assert.Equal(t, 1, backend.DeleteCalls(), "the racing delete must reach the backend once")

	assert.Equal(t, 1, backend.PublishCalls(), "the create must have published its module before the delete could act on it")

	created := backend.CreatedHandles()
	require.Len(t, created, 1, "the racing create must have produced exactly one handle")
	assert.Equal(t, 1, created[0].FreeCount(), "the delete must free the just-published handle exactly once")
}

// TestUpdateConfig_ResurrectsThroughTombstone verifies that Update, Delete,
// then Update of the same name restores the config: Show returns the
// resurrected rules, List reports the name exactly once, and cleanup frees
// every handle the fakeBackend produced exactly once.
func TestUpdateConfig_ResurrectsThroughTombstone(t *testing.T) {
	backend := newFakeBackend()
	svc := newTestService(backend)

	name := "acl0"
	firstRules := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}
	_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: name, Rules: firstRules})
	require.NoError(t, err)

	_, err = svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: name})
	require.NoError(t, err)

	_, err = svc.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: name})
	require.Equal(t, codes.NotFound, status.Code(err), "a deleted name must read back as not found")

	newRules := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}}
	_, err = svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: name, Rules: newRules})
	require.NoError(t, err)

	resp, err := svc.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: name})
	require.NoError(t, err)
	require.Len(t, resp.Rules, len(newRules))
	for idx := range newRules {
		assert.True(t, proto.Equal(newRules[idx], resp.Rules[idx]), "Show must return the resurrected config's rules")
	}

	listResp, err := svc.ListConfigs(t.Context(), &aclpb.ListConfigsRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{name}, listResp.Configs, "List must report the resurrected name exactly once")

	require.Len(t, backend.CreatedHandles(), 2)
	_, err = svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: name})
	require.NoError(t, err)
	listResp, err = svc.ListConfigs(t.Context(), &aclpb.ListConfigsRequest{})
	require.NoError(t, err)
	assert.Empty(t, listResp.Configs)
	assertAllHandlesFreed(t, backend)
}

// TestUpdateConfig_ConcurrentRace exercises UpdateConfig and ShowConfig under
// concurrent access to surface data races under go test -race.
func TestUpdateConfig_ConcurrentRace(t *testing.T) {
	svc := newTestService(newFakeBackend())

	var wg errgroup.Group
	for range 8 {
		wg.Go(func() error {
			name := "acl0"
			_, _ = svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
				Name:  name,
				Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}},
			})
			_, _ = svc.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: name})
			_, _ = svc.ListConfigs(t.Context(), &aclpb.ListConfigsRequest{})
			return nil
		})
	}

	require.NoError(t, wg.Wait())
}

// TestMetrics_DoesNotWaitForUpdateConfig verifies that metrics collection is
// not stalled by a blocked backend update.
func TestMetrics_DoesNotWaitForUpdateConfig(t *testing.T) {
	backend := newBlockingUpdateBackend()
	svc := acl.NewACLService(backend, acl.WithMetrics(grpcmetrics.NewFactory(
		grpcmetrics.WithLabeler(testLabeler),
	)))

	_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
		Name:  "acl0",
		Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}},
	})
	require.NoError(t, err)

	// The fake backend has no dataplane config, so record a gRPC series first
	// to verify that Metrics returns actual data while the update is blocked.
	_, err = svc.UnaryServerInterceptor()(
		t.Context(),
		&aclpb.ShowConfigRequest{Name: "acl0"},
		&grpc.UnaryServerInfo{FullMethod: aclpb.ACLService_ShowConfig_FullMethodName},
		func(context.Context, any) (any, error) {
			return &aclpb.ShowConfigResponse{}, nil
		},
	)
	require.NoError(t, err)

	updateEntered, releaseUpdate := backend.blockNextUpdate()
	t.Cleanup(releaseUpdate)

	updateDone := make(chan error, 1)
	go func() {
		_, updateErr := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
			Name: "acl0",
			Rules: []*aclpb.Rule{{
				Kind:       aclpb.RuleKind_RULE_KIND_L2,
				VlanRanges: []*filterpb.VlanRange{{To: 4095}},
				Actions: []*aclpb.Action{{
					Kind: aclpb.ActionKind_ACTION_KIND_DENY,
				}},
			}},
		})
		updateDone <- updateErr
	}()

	select {
	case <-updateEntered:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("UpdateConfig did not reach the blocked backend update")
	}

	type metricsResult struct {
		count int
		err   error
	}
	metricsDone := make(chan metricsResult, 1)
	go func() {
		collected, metricsErr := svc.Metrics(t.Context())
		metricsDone <- metricsResult{count: len(collected), err: metricsErr}
	}()

	select {
	case result := <-metricsDone:
		require.NoError(t, result.err)
		assert.Greater(t, result.count, 0)
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("metrics collection waited for UpdateConfig")
	}

	releaseUpdate()
	select {
	case updateErr := <-updateDone:
		require.NoError(t, updateErr)
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("UpdateConfig did not finish after the backend was released")
	}
}

func TestMetricsSnapshotTracksConfigLifecycle(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newBlockingPinBackend(instance)
	svc := newTestService(backend)

	_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
		Name:  "acl0",
		Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}},
	})
	require.NoError(t, err)

	pinEntered, releasePin := backend.blockNextPin()
	t.Cleanup(releasePin)

	type metricsResult struct {
		metrics []*commonpb.Metric
		err     error
	}
	metricsDone := make(chan metricsResult, 1)
	go func() {
		collected, metricsErr := svc.Metrics(t.Context())
		metricsDone <- metricsResult{metrics: collected, err: metricsErr}
	}()

	select {
	case <-pinEntered:
	case <-time.After(metricsConcurrencyTestTimeout):
		releasePin()
		t.Fatal("Metrics did not reach the blocked pin")
	}

	if _, err := svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: "acl0"}); err != nil {
		releasePin()
		t.Fatalf("DeleteConfig failed while Metrics was blocked: %v", err)
	}
	releasePin()

	var result metricsResult
	select {
	case result = <-metricsDone:
	case <-time.After(metricsConcurrencyTestTimeout):
		releasePin()
		t.Fatal("Metrics did not finish after the pin was released")
	}
	require.NoError(t, result.err)
	compilationTime := findMetricWithLabels(
		result.metrics,
		"acl_compilation_time_ns",
		map[string]string{"config": "acl0"},
	)
	require.NotNil(t, compilationTime)
	assert.Equal(t, float64(42), compilationTime.GetGauge())
	ruleCount := findMetricWithLabels(
		result.metrics,
		"acl_filter_rule_count_ip4",
		map[string]string{"config": "acl0"},
	)
	require.NotNil(t, ruleCount)
	assert.Equal(t, float64(7), ruleCount.GetGauge())

	afterDelete, err := svc.Metrics(t.Context())
	require.NoError(t, err)
	assert.Nil(t, findMetricWithLabels(
		afterDelete,
		"acl_compilation_time_ns",
		map[string]string{"config": "acl0"},
	))
	assert.NotNil(t, findMetricWithLabels(
		result.metrics,
		"acl_compilation_time_ns",
		map[string]string{"config": "acl0"},
	), "a returned metrics snapshot must remain immutable")
}

// TestMetricsSnapshotOrderingSurvivesConcurrentBarrage verifies that once a
// concurrent barrage of UpdateConfig and DeleteConfig calls across several
// config names has fully joined, the public metrics snapshot's config-name
// set equals the ListConfigs result exactly. Concurrent updates and deletes
// must not publish a stale snapshot after a later mutation. The test checks
// the settled state without relying on a particular scheduling interleaving.
func TestMetricsSnapshotOrderingSurvivesConcurrentBarrage(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newFakeBackend()
	backend.instance = instance
	svc := newTestService(backend)

	names := []string{"a", "b", "c", "d"}
	rules := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}

	var wg errgroup.Group
	for round := range 60 {
		name := names[round%len(names)]
		wg.Go(func() error {
			if round%3 == 0 {
				_, _ = svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: name})
			} else {
				_, _ = svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: name, Rules: rules})
			}
			return nil
		})
	}
	require.NoError(t, wg.Wait())

	listResponse, err := svc.ListConfigs(t.Context(), &aclpb.ListConfigsRequest{})
	require.NoError(t, err)
	wantNames := make(map[string]struct{}, len(listResponse.Configs))
	for _, name := range listResponse.Configs {
		wantNames[name] = struct{}{}
	}

	collected, err := svc.Metrics(t.Context())
	require.NoError(t, err)
	gotNames := map[string]struct{}{}
	for _, metric := range collected {
		if metric.GetName() != "acl_compilation_time_ns" {
			continue
		}
		for _, label := range metric.GetLabels() {
			if label.GetName() == "config" {
				gotNames[label.GetValue()] = struct{}{}
			}
		}
	}

	assert.Equal(t, wantNames, gotNames,
		"public metrics config set must match ListConfigs after the barrage settles")
}

// TestUpdateConfig_CompilesInParallel verifies that UpdateConfig calls for
// different names compile concurrently: both are proven to be inside
// compiles at the same time via channel synchronization, not timing.
func TestUpdateConfig_CompilesInParallel(t *testing.T) {
	backend := newCompileBlockingBackend()
	svc := newTestService(backend)

	rules := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}

	enteredA, releaseA := backend.blockCompile("a")
	enteredB, releaseB := backend.blockCompile("b")
	t.Cleanup(releaseA)
	t.Cleanup(releaseB)

	doneA := make(chan error, 1)
	doneB := make(chan error, 1)
	go func() {
		_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "a", Rules: rules})
		doneA <- err
	}()
	go func() {
		_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "b", Rules: rules})
		doneB <- err
	}()

	// Neither release fires until both signal that they are inside
	// compile, so a pass here proves the two compiles overlapped.
	waitOnChan(t, enteredA, "config \"a\" did not reach the compile")
	waitOnChan(t, enteredB, "config \"b\" did not reach the compile")

	releaseA()
	releaseB()

	select {
	case err := <-doneA:
		require.NoError(t, err)
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal("UpdateConfig for \"a\" did not finish after release")
	}
	select {
	case err := <-doneB:
		require.NoError(t, err)
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal("UpdateConfig for \"b\" did not finish after release")
	}
}

// TestShowAndListConfigs_DoNotWaitForCompile verifies that ShowConfig
// returns the old published state, and ListConfigs completes, while another
// UpdateConfig call is parked inside a compile. Under a single global mutex
// both would hang until the compile released it.
func TestShowAndListConfigs_DoNotWaitForCompile(t *testing.T) {
	backend := newCompileBlockingBackend()
	svc := newTestService(backend)

	initialRules := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}
	_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "a", Rules: initialRules})
	require.NoError(t, err)

	newRules := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}}
	entered, release := backend.blockCompile("a")
	t.Cleanup(release)

	updateDone := make(chan error, 1)
	go func() {
		_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "a", Rules: newRules})
		updateDone <- err
	}()

	waitOnChan(t, entered, "update did not reach the compile")

	type showResult struct {
		resp *aclpb.ShowConfigResponse
		err  error
	}
	showDone := make(chan showResult, 1)
	go func() {
		resp, err := svc.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: "a"})
		showDone <- showResult{resp, err}
	}()

	select {
	case result := <-showDone:
		require.NoError(t, result.err)
		require.Len(t, result.resp.Rules, len(initialRules))
		for idx := range initialRules {
			assert.True(t, proto.Equal(initialRules[idx], result.resp.Rules[idx]),
				"ShowConfig must return the old published state while a compile is in flight")
		}
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal("ShowConfig waited for the in-flight compile")
	}

	listDone := make(chan error, 1)
	go func() {
		_, err := svc.ListConfigs(t.Context(), &aclpb.ListConfigsRequest{})
		listDone <- err
	}()

	select {
	case err := <-listDone:
		require.NoError(t, err)
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal("ListConfigs waited for the in-flight compile")
	}

	release()

	select {
	case err := <-updateDone:
		require.NoError(t, err)
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal("UpdateConfig did not finish after release")
	}
}

// TestUpdateConfig_SameNameSerializes verifies that two UpdateConfig calls
// for the same name serialize: the second cannot reach the compile until the
// first has released the per-name lock, which is proven by lock acquisition
// order rather than a sleep-based race check.
func TestUpdateConfig_SameNameSerializes(t *testing.T) {
	backend := newCompileBlockingBackend()
	svc := newTestService(backend)

	rulesA := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}
	rulesB := []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}}

	enteredFirst, releaseFirst := backend.blockCompile("a")

	doneFirst := make(chan error, 1)
	go func() {
		_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "a", Rules: rulesA})
		doneFirst <- err
	}()

	waitOnChan(t, enteredFirst, "first update did not reach the compile")

	// Arm a second block before starting the second call: since the first
	// block was already consumed, this block will only fire once the second
	// call reaches the compile on its own turn.
	enteredSecond, releaseSecond := backend.blockCompile("a")
	t.Cleanup(releaseSecond)

	doneSecond := make(chan error, 1)
	go func() {
		_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: "a", Rules: rulesB})
		doneSecond <- err
	}()

	releaseFirst()

	select {
	case err := <-doneFirst:
		require.NoError(t, err)
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal("first UpdateConfig did not finish after release")
	}

	// The second call can only reach the compile by acquiring the per-name
	// lock, which the first call releases only when it returns above — so
	// this signal firing at all proves the ordering, not merely its timing.
	waitOnChan(t, enteredSecond, "second update did not reach the compile after the first finished")

	releaseSecond()

	select {
	case err := <-doneSecond:
		require.NoError(t, err)
	case <-time.After(concurrencyWaitTimeout):
		t.Fatal("second UpdateConfig did not finish after release")
	}

	assert.Equal(t, []string{"a", "a"}, backend.entryOrder())

	resp, err := svc.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: "a"})
	require.NoError(t, err)
	require.Len(t, resp.Rules, len(rulesB))
	for idx := range rulesB {
		assert.True(t, proto.Equal(rulesB[idx], resp.Rules[idx]))
	}
}

// TestUpdateAndDeleteConfig_NoDoubleFree verifies that concurrent
// UpdateConfig and DeleteConfig calls racing on the same name never free a
// handle twice or free a handle that remains active.
func TestUpdateAndDeleteConfig_NoDoubleFree(t *testing.T) {
	backend := newFakeBackend()
	svc := newTestService(backend)

	name := "a"
	_, err := svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
		Name:  name,
		Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}},
	})
	require.NoError(t, err)

	var wg errgroup.Group
	for idx := range 20 {
		wg.Go(func() error {
			if idx%2 == 0 {
				_, _ = svc.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{
					Name:  name,
					Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}},
				})
			} else {
				_, _ = svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: name})
			}
			return nil
		})
	}
	require.NoError(t, wg.Wait())

	listResp, err := svc.ListConfigs(t.Context(), &aclpb.ListConfigsRequest{})
	require.NoError(t, err)
	if len(listResp.Configs) > 0 {
		require.Equal(t, []string{name}, listResp.Configs)
		_, err = svc.DeleteConfig(t.Context(), &aclpb.DeleteConfigRequest{Name: name})
		require.NoError(t, err)
	}
	assertAllHandlesFreed(t, backend)
}

// Test_ACLService_TransportRoundTrip verifies that editing a counter through
// the packed representation preserves the transport match.
func Test_ACLService_TransportRoundTrip(t *testing.T) {
	backend := newFakeBackend()
	network := memnet.NewNetwork()
	listener := network.Listen("acl")
	server := grpc.NewServer(grpc.UnaryInterceptor(xgrpc.ValidateUnaryInterceptor()))
	aclpb.RegisterACLServiceServer(server, newTestService(backend))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	connection, err := grpc.NewClient("passthrough:///acl",
		grpc.WithContextDialer(network.Dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := aclpb.NewACLServiceClient(connection)
	const name = "edge"
	update := func(t *testing.T, rules ...*aclpb.Rule) {
		t.Helper()
		_, err := client.UpdateConfig(t.Context(), &aclpb.UpdateConfigRequest{Name: name, Rules: rules})
		require.NoError(t, err)
	}
	readRules := func(t *testing.T) []*aclpb.Rule {
		t.Helper()
		shown, err := client.ShowConfig(t.Context(), &aclpb.ShowConfigRequest{Name: name})
		require.NoError(t, err)
		return shown.Rules
	}
	network4 := []*commonpb.IPv4Network{mustV4Network("0.0.0.0/0")}
	tcp := func(flags *aclpb.Tcp) *aclpb.Transport {
		return &aclpb.Transport{Protocol: &aclpb.Transport_Tcp{Tcp: flags}}
	}
	ack := tcp(&aclpb.Tcp{Ack: new(true)})
	clearACK := tcp(&aclpb.Tcp{Ack: new(false)})
	rst := tcp(&aclpb.Tcp{Rst: new(true)})
	udpHeader := &aclpb.Transport{Protocol: &aclpb.Transport_Udp{Udp: &aclpb.Udp{}}}
	udpNumber := &aclpb.Transport{Protocol: &aclpb.Transport_IpProtocol{IpProtocol: 17}}
	cases := []struct {
		name       string
		transports []*aclpb.Transport
		protocol   uint32
		selected   func(uint32) bool
		later      bool
	}{
		{"TCP established", []*aclpb.Transport{ack, rst}, 6, func(flags uint32) bool { return flags&0x14 != 0 }, false},
		{"TCP header with either ACK value", []*aclpb.Transport{ack, clearACK}, 6, func(uint32) bool { return true }, false},
		{"UDP header", []*aclpb.Transport{udpHeader}, 17, func(subtype uint32) bool { return subtype == 0 }, false},
		{"UDP number", []*aclpb.Transport{udpNumber}, 17, func(uint32) bool { return true }, true},
		{"UDP number includes header alternative", []*aclpb.Transport{udpHeader, udpNumber}, 17, func(uint32) bool { return true }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule := &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L4, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Sources4: network4, Destinations4: network4, Counter: "before", Transports: tc.transports}
			start := len(backend.CreatedHandles())
			update(t, rule)
			shown := readRules(t)
			require.Len(t, shown, 1)
			require.Empty(t, shown[0].Transports)
			require.NotEmpty(t, shown[0].ProtoRanges)
			shown[0].Counter = "after"
			update(t, shown...)

			handles := backend.CreatedHandles()[start:]
			require.Len(t, handles, 2)
			before, after := handles[0].Rules(), handles[1].Rules()
			require.Len(t, before, 1)
			require.Len(t, after, 1)
			require.Empty(t, before[0].ProtoRanges)
			require.True(t, proto.Equal(
				&aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L4, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Transports: tc.transports},
				&aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L4, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Transports: before[0].Transports},
			))
			require.Empty(t, after[0].Transports)
			savedRanges := after[0].ProtoRanges
			for subtype := range uint32(256) {
				value := uint16(tc.protocol<<8 | subtype)
				matched := slices.ContainsFunc(savedRanges, func(span filter.ProtoRange) bool {
					return span.From <= value && value <= span.To
				})
				require.Equal(t, tc.selected(subtype), matched, "subtype %d", subtype)
			}
			require.Equal(t, tc.later, len(aclshm.SplitProtoRanges(savedRanges).Plain) != 0)
			require.Equal(t, "before", before[0].Counter)
			require.Equal(t, "after", after[0].Counter)
		})
	}

	t.Run("equivalent updates keep the published configuration", func(t *testing.T) {
		rule := &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L4, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Sources4: network4, Destinations4: network4, Transports: []*aclpb.Transport{ack, rst}}
		update(t, rule)
		published := backend.PublishCalls()

		slices.Reverse(rule.Transports)
		update(t, rule)
		require.Equal(t, published, backend.PublishCalls())

		update(t, readRules(t)...)
		require.Equal(t, published, backend.PublishCalls())
	})

	t.Run("mixed formats preserve previous config", func(t *testing.T) {
		legacy := &aclpb.UpdateConfigRequest{Name: name, Rules: []*aclpb.Rule{
			{Kind: aclpb.RuleKind_RULE_KIND_L4, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Sources4: network4, Destinations4: network4},
			{Kind: aclpb.RuleKind_RULE_KIND_L4, VlanRanges: []*filterpb.VlanRange{{To: 4095}}, Sources4: network4, Destinations4: network4, ProtoRanges: []*filterpb.ProtoRange{{From: 4353, To: 4354}}},
		}}
		update(t, legacy.Rules...)
		mixed := proto.CloneOf(legacy)
		mixed.Rules[1].Transports = []*aclpb.Transport{udpHeader}
		_, err := client.UpdateConfig(t.Context(), mixed)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "rules[1]: transports and proto_ranges cannot both be set")
		shown := readRules(t)
		require.Len(t, shown, len(legacy.Rules))
		for idx, rule := range legacy.Rules {
			require.True(t, proto.Equal(rule, shown[idx]))
		}
	})
}
