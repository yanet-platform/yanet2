package pdump_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	pdump "github.com/yanet-platform/yanet2/modules/pdump/controlplane"
	pdumpfb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpfb/v1"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	ring "github.com/yanet-platform/yanet2/objects/ring/controlplane"
)

// testRingCapacity is the smallest capacity a ring may have to be linked,
// for a test that does not care about the capacity check itself.
const testRingCapacity = pdumpshm.MinRingCapacity

// fakeRing is one ring the fake ring owner knows: its handle, its
// capacity and the leases held on it.
type fakeRing struct {
	handle pdump.RingHandle
	// capacity is the ring's per-worker capacity; zero means the pdump
	// minimum.
	capacity uint32
	// acquireErr, when set, makes a lease request fail with this error
	// instead of granting a lease, for a test that pins how an owner
	// failure other than a gone handle gets mapped.
	acquireErr error

	mu     sync.Mutex
	leases int
}

// newFakeRing returns a ring of the capacity, zero meaning the pdump
// minimum, under the handle.
func newFakeRing(handle pdump.RingHandle, capacity uint32) *fakeRing {
	return &fakeRing{
		handle:   handle,
		capacity: capacity,
	}
}

// fakeRingOwner is an in-memory fake ring owner.
type fakeRingOwner struct {
	mu         sync.Mutex
	rings      map[string]*fakeRing
	nextHandle pdump.RingHandle
	// afterLookupHandle, when set, runs at the end of a handle lookup,
	// after it decided its answer, so a test can simulate the registry
	// changing between a service's lookup and its subsequent acquire.
	afterLookupHandle func()
}

func newFakeRingOwner() *fakeRingOwner {
	return &fakeRingOwner{rings: map[string]*fakeRing{}}
}

// register creates a named ring of the capacity, zero meaning the pdump
// minimum, for a test to bind a config to.
//
// Registering a name again is a ring deleted and created again under the
// same name: the new ring gets a new handle.
func (m *fakeRingOwner) register(name string, capacity uint32) *fakeRing {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.nextHandle++
	entry := newFakeRing(m.nextHandle, capacity)
	m.rings[name] = entry
	return entry
}

func (m *fakeRingOwner) ReclaimDeferred() {}

// unregister removes a ring from lookup without invalidating existing
// leases.
func (m *fakeRingOwner) unregister(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rings, name)
}

func (m *fakeRingOwner) LookupHandle(name string) (pdump.RingHandle, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.rings[name]
	var handle pdump.RingHandle
	if ok {
		handle = entry.handle
	}
	if m.afterLookupHandle != nil {
		m.afterLookupHandle()
	}
	return handle, ok
}

func (m *fakeRingOwner) Acquire(name string, handle pdump.RingHandle) (pdump.RingLease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.rings[name]
	if !ok || entry.handle != handle {
		return nil, fmt.Errorf("ring %q handle %d no longer exists: %w", name, handle, ring.ErrHandleGone)
	}
	if entry.acquireErr != nil {
		return nil, entry.acquireErr
	}

	entry.mu.Lock()
	entry.leases++
	entry.mu.Unlock()
	return &fakeLease{entry: entry}, nil
}

// leaseCount returns the number of active, not yet released, leases on the
// named ring.
func (m *fakeRingOwner) leaseCount(name string) int {
	m.mu.Lock()
	entry := m.rings[name]
	m.mu.Unlock()
	if entry == nil {
		return 0
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()
	return entry.leases
}

// heldLeases returns the number of active leases on every ring.
func (m *fakeRingOwner) heldLeases() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	held := 0
	for _, entry := range m.rings {
		entry.mu.Lock()
		held += entry.leases
		entry.mu.Unlock()
	}
	return held
}

// fakeLease is a lease the fake ring owner grants: it blocks nothing, and
// counts as held until released.
type fakeLease struct {
	entry *fakeRing
	once  sync.Once
}

func (m *fakeLease) Capacity() uint32 {
	if m.entry.capacity != 0 {
		return m.entry.capacity
	}
	return testRingCapacity
}

func (m *fakeLease) Release() {
	m.once.Do(func() {
		m.entry.mu.Lock()
		m.entry.leases--
		m.entry.mu.Unlock()
	})
}

// fakeModule is a published module whose state lives only in Go memory.
type fakeModule struct {
	settings pdump.Settings
	// refusals is how many frees report the module still referenced.
	refusals atomic.Int32
	freed    atomic.Bool
}

// Free refuses while refusals remain, then marks the module freed.
func (m *fakeModule) Free() error {
	if m.refusals.Add(-1) >= 0 {
		return cpconfig.ErrStillReferenced
	}
	m.freed.Store(true)
	return nil
}

// fakeBackend publishes fakeModules and remembers every one it built and
// every name it deleted. An update of a blocked name waits until the test
// releases it.
type fakeBackend struct {
	mu      sync.Mutex
	modules []*fakeModule
	deleted []string
	blocks  map[string]*updateBlock

	updateCalls int
	deleteErr   error
	updateErr   error
}

// updateBlock holds an update of one name inside the backend.
type updateBlock struct {
	entered chan struct{}
	release chan struct{}
}

// blockUpdate makes the next update of the name wait, and returns the
// channel closed once it entered the backend together with its release.
func (m *fakeBackend) blockUpdate(name string) (<-chan struct{}, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.blocks == nil {
		m.blocks = map[string]*updateBlock{}
	}
	block := &updateBlock{entered: make(chan struct{}), release: make(chan struct{})}
	m.blocks[name] = block

	return block.entered, sync.OnceFunc(func() { close(block.release) })
}

func (m *fakeBackend) UpdateModule(name string, settings pdump.Settings) (pdump.Module, error) {
	m.mu.Lock()
	m.updateCalls++
	block := m.blocks[name]
	delete(m.blocks, name)
	m.mu.Unlock()
	if block != nil {
		close(block.entered)
		<-block.release
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.updateErr != nil {
		return nil, m.updateErr
	}

	module := &fakeModule{settings: settings}
	m.modules = append(m.modules, module)
	return module, nil
}

func (m *fakeBackend) DeleteModule(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.deleted = append(m.deleted, name)
	return m.deleteErr
}

// Deleted returns the names deleted so far, in order.
func (m *fakeBackend) Deleted() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([]string(nil), m.deleted...)
}

// Last returns the module published most recently.
func (m *fakeBackend) Last() *fakeModule {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.modules[len(m.modules)-1]
}

// UpdateCalls returns backend entries, including updates that fail.
func (m *fakeBackend) UpdateCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.updateCalls
}

// setRequest delivers a patch through the same codec as a gRPC call.
func setRequest(name string, patch pdumpfb.Patch) *pdumpfb.SetConfigRequest {
	return fbtest.Receive(pdumpfb.NewSetConfigRequest(name, patch))
}

// showRequest targets a single published capture.
func showRequest(name string) *pdumpfb.ShowConfigRequest {
	return fbtest.Receive(pdumpfb.NewShowConfigRequest(name))
}

// setRing applies a ring_name-only create or update to the named config.
func setRing(t *testing.T, service *pdump.PdumpService, name, ringName string) {
	t.Helper()

	_, err := service.SetConfig(t.Context(), setRequest(name, pdumpfb.Patch{RingName: []byte(ringName)}))
	require.NoError(t, err)
}

// newTestService returns a PdumpService over a fake backend and ring owner
// with one registered ring, "A", at the pdump minimum capacity.
func newTestService(t *testing.T) (service *pdump.PdumpService, backend *fakeBackend, owner *fakeRingOwner) {
	t.Helper()

	backend = &fakeBackend{}
	owner = newFakeRingOwner()
	owner.register("A", 0)
	service = pdump.NewPdumpService(backend, owner)
	return service, backend, owner
}

// Test_PdumpService_RateLimit_PreservesAbsentAndAcceptsExplicitZero verifies
// that partial updates retain the limit and an explicit zero disables it.
func Test_PdumpService_RateLimit_PreservesAbsentAndAcceptsExplicitZero(t *testing.T) {
	for _, tc := range []struct {
		name    string
		initial *pdumpfb.Patch
		config  pdumpfb.Patch
		want    uint64
	}{
		{name: "new config is unlimited", config: pdumpfb.Patch{RingName: []byte("A")}, want: 0},
		{name: "sets capture rate", initial: &pdumpfb.Patch{RingName: []byte("A")}, config: pdumpfb.Patch{RatePPS: new(uint64(10000))}, want: 10000},
		{name: "absent rate preserves limit", initial: &pdumpfb.Patch{RingName: []byte("A"), RatePPS: new(uint64(10000))}, config: pdumpfb.Patch{Filter: []byte("udp")}, want: 10000},
		{name: "accepts maximum capture rate", initial: &pdumpfb.Patch{RingName: []byte("A")}, config: pdumpfb.Patch{RatePPS: new(uint64(pdumpfb.MaxRatePPS))}, want: pdumpfb.MaxRatePPS},
		{name: "explicit zero disables limit", initial: &pdumpfb.Patch{RingName: []byte("A"), RatePPS: new(uint64(10000))}, config: pdumpfb.Patch{RatePPS: new(uint64(0))}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, backend, _ := newTestService(t)
			if tc.initial != nil {
				_, err := service.SetConfig(t.Context(), setRequest("capture", *tc.initial))
				require.NoError(t, err)
				if tc.initial.RatePPS != nil {
					require.Equal(t, *tc.initial.RatePPS, backend.Last().settings.RatePPS)
				}
			}
			_, err := service.SetConfig(t.Context(), setRequest("capture", tc.config))
			require.NoError(t, err)
			require.Equal(t, tc.want, backend.Last().settings.RatePPS)
			response, err := service.ShowConfig(t.Context(), showRequest("capture"))
			require.NoError(t, err)
			require.Equal(t, &tc.want, fbtest.Receive(response).Config(nil).RatePps())
		})
	}
}

// Test_PdumpService_SetConfig_UnchangedKeepsPublication verifies that
// equivalent full, partial and defaulted updates publish nothing and free
// nothing.
func Test_PdumpService_SetConfig_UnchangedKeepsPublication(t *testing.T) {
	for _, tc := range []struct {
		name    string
		initial pdumpfb.Patch
		update  pdumpfb.Patch
	}{
		{
			name:    "identical full request",
			initial: pdumpfb.Patch{Filter: []byte("tcp"), Mode: new(uint32(2)), Snaplen: new(uint32(128)), RingName: []byte("A"), RatePPS: new(uint64(1000))},
			update:  pdumpfb.Patch{Filter: []byte("tcp"), Mode: new(uint32(2)), Snaplen: new(uint32(128)), RingName: []byte("A"), RatePPS: new(uint64(1000))},
		},
		{
			name:    "partial request keeps omitted fields",
			initial: pdumpfb.Patch{Filter: []byte("udp"), RingName: []byte("A"), RatePPS: new(uint64(1000))},
			update:  pdumpfb.Patch{Filter: []byte("udp")},
		},
		{
			name:    "empty update keeps all fields",
			initial: pdumpfb.Patch{Filter: []byte("udp"), RingName: []byte("A"), RatePPS: new(uint64(1000))},
			update:  pdumpfb.Patch{},
		},
		{
			name:    "explicit defaults equal initial defaults",
			initial: pdumpfb.Patch{RingName: []byte("A")},
			update:  pdumpfb.Patch{Filter: []byte(""), Mode: new(uint32(0)), Snaplen: new(uint32(pdumpshm.DefaultSnaplen)), RingName: []byte("A"), RatePPS: new(uint64(0))},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, backend, owner := newTestService(t)
			_, err := service.SetConfig(t.Context(), setRequest("capture", tc.initial))
			require.NoError(t, err)
			module := backend.Last()

			for range 3 {
				_, err := service.SetConfig(t.Context(), setRequest("capture", tc.update))
				require.NoError(t, err)
			}

			require.Equal(t, 1, backend.UpdateCalls())
			require.False(t, module.freed.Load())
			require.Zero(t, owner.heldLeases(), "a published config links its ring and holds no lease")
		})
	}
}

// Test_PdumpService_SetConfig_ChangedSettingsPublish verifies that changing any
// effective capture setting replaces the published module.
func Test_PdumpService_SetConfig_ChangedSettingsPublish(t *testing.T) {
	for _, tc := range []struct {
		name   string
		update pdumpfb.Patch
	}{
		{name: "filter clears", update: pdumpfb.Patch{Filter: []byte("")}},
		{name: "mode changes", update: pdumpfb.Patch{Mode: new(uint32(2))}},
		{name: "snaplen changes", update: pdumpfb.Patch{Snaplen: new(uint32(256))}},
		{name: "ring changes", update: pdumpfb.Patch{RingName: []byte("B")}},
		{name: "rate changes", update: pdumpfb.Patch{RatePPS: new(uint64(2000))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, backend, owner := newTestService(t)
			owner.register("B", 0)
			_, err := service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{Filter: []byte("tcp"), RingName: []byte("A"), RatePPS: new(uint64(1000))}))
			require.NoError(t, err)
			module := backend.Last()

			_, err = service.SetConfig(t.Context(), setRequest("capture", tc.update))

			require.NoError(t, err)
			require.Equal(t, 2, backend.UpdateCalls())
			require.NotSame(t, module, backend.Last())
			require.True(t, module.freed.Load())
			require.Zero(t, owner.heldLeases(), "no ring may stay held once the config is published")
		})
	}
}

// Test_PdumpService_SetConfig_UnchangedMissingRingIsRejected verifies that an
// identical request still requires its bound ring to exist in the registry.
func Test_PdumpService_SetConfig_UnchangedMissingRingIsRejected(t *testing.T) {
	service, backend, owner := newTestService(t)
	setRing(t, service, "capture", "A")
	module := backend.Last()
	owner.unregister("A")

	_, err := service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{RingName: []byte("A")}))
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Equal(t, 1, backend.UpdateCalls())
	require.False(t, module.freed.Load())
}

// Test_PdumpService_SetConfig_UnchangedPreservesRateBucket verifies that
// repeating a positive-rate config preserves native credit and allocation,
// even after worker time advances or becomes unavailable.
func Test_PdumpService_SetConfig_UnchangedPreservesRateBucket(t *testing.T) {
	fixture := newTestBackend(t)
	service := pdump.NewPdumpService(fixture.backend, fixture.rings)
	t.Cleanup(func() {
		_, err := service.DeleteConfig(t.Context(), fbtest.Receive(pdumpfb.NewDeleteConfigRequest("capture")))
		require.NoError(t, err)
	})
	request := setRequest("capture", pdumpfb.Patch{RingName: []byte("capture-ring"), RatePPS: new(uint64(32001))})
	fixture.setWorkerTime(t, 123_456_789)
	_, err := service.SetConfig(t.Context(), request)
	require.NoError(t, err)
	published := fixture.readRate(t, "capture")
	require.True(t, published.HasBucket)
	require.Equal(t, uint64(123_456_789), published.EDT)
	allocated := shmalloc.FreeSize(&fixture.owner.Agent.BlockAllocator)

	for _, timestamp := range []uint64{987_654_321, 0} {
		fixture.setWorkerTime(t, timestamp)
		_, err = service.SetConfig(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, published, fixture.readRate(t, "capture"))
		require.Equal(t, allocated, shmalloc.FreeSize(&fixture.owner.Agent.BlockAllocator))
	}
}

// Test_PdumpService_SetConfig_RefusalKeepsPublishedConfig verifies that a
// filter the compiler refuses reports an invalid argument and an exhausted
// agent its exhaustion, leaving the published config and its capture rate
// as they were.
func Test_PdumpService_SetConfig_RefusalKeepsPublishedConfig(t *testing.T) {
	cases := []struct {
		name    string
		config  pdumpfb.Patch
		exhaust bool
		code    codes.Code
	}{
		{name: "filter syntax error", config: pdumpfb.Patch{Filter: []byte("tcp port")}, code: codes.InvalidArgument},
		{name: "exhausted agent", config: pdumpfb.Patch{Filter: []byte("udp")}, exhaust: true, code: codes.ResourceExhausted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newTestBackend(t)
			service := pdump.NewPdumpService(fixture.backend, fixture.rings)
			t.Cleanup(func() {
				_, err := service.DeleteConfig(t.Context(), fbtest.Receive(pdumpfb.NewDeleteConfigRequest("capture")))
				require.NoError(t, err)
			})
			fixture.setWorkerTime(t, 123_456_789)
			_, err := service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{Filter: []byte("ip"), RingName: []byte("capture-ring"), RatePPS: new(uint64(32001))}))
			require.NoError(t, err)
			published := fixture.readRate(t, "capture")
			if tc.exhaust {
				restore := nativetest.LeaveOnly(t, &fixture.owner.Agent.BlockAllocator)
				defer restore()
			}

			_, err = service.SetConfig(t.Context(), setRequest("capture", tc.config))

			require.Equal(t, tc.code, status.Code(err))
			show, err := service.ShowConfig(t.Context(), showRequest("capture"))
			require.NoError(t, err)
			require.Equal(t, "ip", string(fbtest.Receive(show).Config(nil).Filter()))
			require.Equal(t, published, fixture.readRate(t, "capture"))
		})
	}
}

// Test_PdumpService_ShowConfig_UnknownName verifies that showing a name that
// was never configured reports NotFound.
func Test_PdumpService_ShowConfig_UnknownName(t *testing.T) {
	service := pdump.NewPdumpService(&fakeBackend{}, newFakeRingOwner())

	_, err := service.ShowConfig(t.Context(), showRequest("missing"))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_PdumpService_SetConfig_RejectsEmptyRingNameOnUpdate verifies that an
// update carrying an explicitly empty ring_name is rejected with its own
// message, distinct from the create case, and leaves the config untouched.
func Test_PdumpService_SetConfig_RejectsEmptyRingNameOnUpdate(t *testing.T) {
	service, _, owner := newTestService(t)

	setRing(t, service, "capture", "A")
	before, err := service.ShowConfig(t.Context(), showRequest("capture"))
	require.NoError(t, err)

	_, err = service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{RingName: []byte("")}))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.NotContains(t, status.Convert(err).Message(), "create a config",
		"the update case must not reuse the create message")

	require.Zero(t, owner.heldLeases(), "the rejected update must hold no ring")
	after, err := service.ShowConfig(t.Context(), showRequest("capture"))
	require.NoError(t, err)
	require.Same(t, before, after)
}

// Test_PdumpService_SetConfig_CreateRefused verifies that a create request
// refused for any reason leaves nothing behind: no candidate ring keeps a
// lease, the config stays absent, and the backend is touched only when its
// own update is the reason for the refusal.
func Test_PdumpService_SetConfig_CreateRefused(t *testing.T) {
	cases := []struct {
		name            string
		config          pdumpfb.Patch
		setup           func(owner *fakeRingOwner, backend *fakeBackend)
		code            codes.Code
		updateAttempted bool
	}{
		{
			name:   "missing ring_name",
			config: pdumpfb.Patch{},
			code:   codes.InvalidArgument,
		},
		{
			name:   "empty ring_name",
			config: pdumpfb.Patch{RingName: []byte("")},
			code:   codes.InvalidArgument,
		},
		{
			name:   "ring_name not found",
			config: pdumpfb.Patch{RingName: []byte("missing")},
			code:   codes.NotFound,
		},
		{
			name:   "handle gone between the lookup and the acquire",
			config: pdumpfb.Patch{RingName: []byte("A")},
			setup: func(owner *fakeRingOwner, backend *fakeBackend) {
				owner.afterLookupHandle = func() {
					owner.rings["A"].handle++ // simulate a delete and recreate racing the lookup
				}
			},
			code: codes.NotFound,
		},
		{
			name:   "acquire failure other than a gone handle",
			config: pdumpfb.Patch{RingName: []byte("A")},
			setup: func(owner *fakeRingOwner, backend *fakeBackend) {
				owner.rings["A"].acquireErr = errors.New("owner is shutting down")
			},
			code: codes.Internal,
		},
		{
			name:   "ring below the minimum capacity",
			config: pdumpfb.Patch{RingName: []byte("small")},
			setup: func(owner *fakeRingOwner, backend *fakeBackend) {
				owner.register("small", testRingCapacity/2)
			},
			code: codes.InvalidArgument,
		},
		{
			name:   "ring below the minimum capacity is refused even for a small snaplen",
			config: pdumpfb.Patch{RingName: []byte("smaller"), Snaplen: new(uint32(64))},
			setup: func(owner *fakeRingOwner, backend *fakeBackend) {
				owner.register("smaller", testRingCapacity/2)
			},
			code: codes.InvalidArgument,
		},
		{
			name:   "backend update fails",
			config: pdumpfb.Patch{RingName: []byte("A")},
			setup: func(owner *fakeRingOwner, backend *fakeBackend) {
				backend.updateErr = errors.New("failed to compile filter")
			},
			code:            codes.Internal,
			updateAttempted: true,
		},
		{
			name:   "missing worker time is retryable",
			config: pdumpfb.Patch{RingName: []byte("A"), RatePPS: new(uint64(1000))},
			setup: func(owner *fakeRingOwner, backend *fakeBackend) {
				backend.updateErr = fmt.Errorf("failed to create module config: %w", pdumpshm.ErrNoTime)
			},
			code:            codes.Unavailable,
			updateAttempted: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeBackend{}
			owner := newFakeRingOwner()
			owner.register("A", 0)
			if tc.setup != nil {
				tc.setup(owner, backend)
			}
			service := pdump.NewPdumpService(backend, owner)

			_, err := service.SetConfig(t.Context(), setRequest("capture", tc.config))

			require.Equal(t, tc.code, status.Code(err))
			wantUpdateCalls := 0
			if tc.updateAttempted {
				wantUpdateCalls = 1
			}
			require.Equal(t, wantUpdateCalls, backend.UpdateCalls())
			require.Zero(t, owner.heldLeases(), "no candidate ring must keep a lease")

			_, err = service.ShowConfig(t.Context(), showRequest("capture"))
			require.Equal(t, codes.NotFound, status.Code(err))
		})
	}
}

// Test_PdumpService_SetConfig_HoldsNewRingUntilPublished verifies that a
// configuration newly linking a ring holds the ring exactly as long as its
// publication runs: a published configuration links the ring, which keeps
// it from a delete by itself, and holds no lease.
func Test_PdumpService_SetConfig_HoldsNewRingUntilPublished(t *testing.T) {
	service, backend, owner := newTestService(t)
	entered, release := backend.blockUpdate("capture")

	// Cleanups run last-registered first: the blocked update is released
	// before the group is waited for.
	var group errgroup.Group
	t.Cleanup(func() { _ = group.Wait() })
	t.Cleanup(release)
	group.Go(func() error {
		_, err := service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{RingName: []byte("A")}))
		return err
	})
	<-entered

	require.Equal(t, 1, owner.leaseCount("A"), "the unpublished configuration must hold its ring")

	release()
	require.NoError(t, group.Wait())
	require.Zero(t, owner.leaseCount("A"), "a published configuration holds no lease")
}

// Test_PdumpService_SetConfig_KeptRingTakesNoLease verifies that an update
// keeping the bound ring, whether it changes a setting or nothing, takes no
// lease: the published configuration already links the ring.
func Test_PdumpService_SetConfig_KeptRingTakesNoLease(t *testing.T) {
	service, backend, owner := newTestService(t)

	setRing(t, service, "capture", "A")

	_, err := service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{Filter: []byte("tcp")}))
	require.NoError(t, err)
	require.Equal(t, 2, backend.UpdateCalls())

	_, err = service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{Filter: []byte("tcp")}))
	require.NoError(t, err)

	require.Equal(t, 2, backend.UpdateCalls(), "an unchanged update must publish nothing")
	require.Zero(t, owner.leaseCount("A"), "an update keeping the ring must take no lease")
}

// Test_PdumpService_Bind_AcceptsExactMinimumCapacity verifies that a ring
// of exactly the pdump minimum capacity is accepted even at the largest
// snaplen.
func Test_PdumpService_Bind_AcceptsExactMinimumCapacity(t *testing.T) {
	backend := &fakeBackend{}
	owner := newFakeRingOwner()
	owner.register("minimum", 0)
	service := pdump.NewPdumpService(backend, owner)

	_, err := service.SetConfig(t.Context(), setRequest("fits", pdumpfb.Patch{RingName: []byte("minimum"), Snaplen: new(uint32(65535))}))
	require.NoError(t, err, "a ring of the minimum capacity must take the largest snaplen")
}

// Test_PdumpService_SetConfig_RefusedRebindKeepsConfigAndRings verifies
// that a rebind, or a same-ring update, refused for any reason leaves the
// configuration on its original ring with its settings, and holds no lease
// on any ring.
func Test_PdumpService_SetConfig_RefusedRebindKeepsConfigAndRings(t *testing.T) {
	cases := []struct {
		name     string
		ringName string
		snaplen  uint32 // 0 means the request carries no snaplen
		setup    func(owner *fakeRingOwner, backend *fakeBackend)
		code     codes.Code
	}{
		{
			name:     "ring absent",
			ringName: "missing",
			code:     codes.NotFound,
		},
		{
			name:     "ring too small",
			ringName: "B",
			setup: func(owner *fakeRingOwner, backend *fakeBackend) {
				owner.register("B", testRingCapacity/2)
			},
			code: codes.InvalidArgument,
		},
		{
			name:     "publish fails",
			ringName: "B",
			setup: func(owner *fakeRingOwner, backend *fakeBackend) {
				owner.register("B", 0)
				backend.updateErr = errors.New("compile failed")
			},
			code: codes.Internal,
		},
		{
			name:     "same-ring publish fails",
			ringName: "A", // kept, not rebound
			snaplen:  20,
			setup: func(owner *fakeRingOwner, backend *fakeBackend) {
				backend.updateErr = errors.New("compile failed")
			},
			code: codes.Internal,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service, backend, owner := newTestService(t)

			_, err := service.SetConfig(t.Context(), setRequest("p1", pdumpfb.Patch{RingName: []byte("A"), Snaplen: new(uint32(10))}))
			require.NoError(t, err)
			before, err := service.ShowConfig(t.Context(), showRequest("p1"))
			require.NoError(t, err)

			if tc.setup != nil {
				tc.setup(owner, backend)
			}

			config := pdumpfb.Patch{RingName: []byte(tc.ringName)}
			if tc.snaplen != 0 {
				config.Snaplen = new(tc.snaplen)
			}
			_, err = service.SetConfig(t.Context(), setRequest("p1", config))

			require.Equal(t, tc.code, status.Code(err))
			require.Zero(t, owner.heldLeases(), "no ring may stay held after a refusal")
			after, err := service.ShowConfig(t.Context(), showRequest("p1"))
			require.NoError(t, err)
			require.Same(t, before, after)
		})
	}
}

// Test_PdumpService_SetConfig_MergesCarriedFieldsOverPublishedConfig
// verifies that an update keeps the fields it does not carry and publishes
// the merged settings.
func Test_PdumpService_SetConfig_MergesCarriedFieldsOverPublishedConfig(t *testing.T) {
	service, backend, _ := newTestService(t)

	_, err := service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{
		Filter:   []byte("udp"),
		Mode:     new(uint32(2)),
		Snaplen:  new(uint32(256)),
		RingName: []byte("A"),
	}))
	require.NoError(t, err)

	_, err = service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{Filter: []byte("tcp")}))
	require.NoError(t, err)

	want := pdump.Settings{Filter: "tcp", Mode: 2, Snaplen: 256, RingName: "A"}
	require.Equal(t, want, backend.Last().settings)

	response, err := service.ShowConfig(t.Context(), showRequest("capture"))
	require.NoError(t, err)
	config := fbtest.Receive(response).Config(nil)
	require.Equal(t, want.Filter, string(config.Filter()))
	require.Equal(t, &want.Mode, config.Mode())
	require.Equal(t, &want.Snaplen, config.Snaplen())
	require.Equal(t, want.RingName, string(config.RingName()))
	require.Equal(t, &want.RatePPS, config.RatePps())
}

// Test_PdumpService_SetConfig_AppliesCarriedEmptyAndZeroValues verifies
// that a carried empty filter clears the stored one and a carried zero mode
// restores the default mode.
func Test_PdumpService_SetConfig_AppliesCarriedEmptyAndZeroValues(t *testing.T) {
	service, _, _ := newTestService(t)

	setRing(t, service, "defaults", "A")
	defaults, err := service.ShowConfig(t.Context(), showRequest("defaults"))
	require.NoError(t, err)

	_, err = service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{Filter: []byte("udp"), Mode: new(uint32(2)), RingName: []byte("A")}))
	require.NoError(t, err)
	_, err = service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{Filter: []byte(""), Mode: new(uint32(0))}))
	require.NoError(t, err)

	response, err := service.ShowConfig(t.Context(), showRequest("capture"))
	require.NoError(t, err)
	config := fbtest.Receive(response).Config(nil)
	require.NotNil(t, config.Filter())
	require.Empty(t, config.Filter())
	require.Equal(t, fbtest.Receive(defaults).Config(nil).Mode(), config.Mode())
	require.Equal(t, new(pdumpshm.DefaultMode), config.Mode())
}

// Test_PdumpService_DeleteConfig_Refused verifies that a refused delete maps
// its error kind to the status code and leaves the config in place.
func Test_PdumpService_DeleteConfig_Refused(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code codes.Code
	}{
		{
			name: "referenced by a chain",
			err:  fmt.Errorf("module 'pdump:capture' not found in chain 'chain0': %w", cpconfig.ErrMissingModule),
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
			backend := &fakeBackend{deleteErr: tc.err}
			owner := newFakeRingOwner()
			owner.register("A", 0)
			service := pdump.NewPdumpService(backend, owner)
			setRing(t, service, "capture", "A")

			_, err := service.DeleteConfig(t.Context(), fbtest.Receive(pdumpfb.NewDeleteConfigRequest("capture")))
			require.Equal(t, tc.code, status.Code(err))

			_, err = service.ShowConfig(t.Context(), showRequest("capture"))
			require.NoError(t, err)
		})
	}
}

// Test_PdumpService_ShowConfig_DoesNotWaitForPublish verifies that reading a
// config does not wait while an update of that name is inside the backend.
func Test_PdumpService_ShowConfig_DoesNotWaitForPublish(t *testing.T) {
	service, backend, _ := newTestService(t)
	setRing(t, service, "capture", "A")

	// Cleanups run last-registered first: the blocked update is released
	// before the group is waited for.
	var group errgroup.Group
	t.Cleanup(func() { _ = group.Wait() })
	entered, release := backend.blockUpdate("capture")
	t.Cleanup(release)
	group.Go(func() error {
		_, err := service.SetConfig(t.Context(), setRequest("capture", pdumpfb.Patch{Filter: []byte("tcp")}))
		return err
	})
	<-entered

	shown := make(chan *xgrpc.FlatBuffer[pdumpfb.ShowConfigResponse], 1)
	group.Go(func() error {
		response, err := service.ShowConfig(t.Context(), showRequest("capture"))
		shown <- response
		return err
	})

	select {
	case response := <-shown:
		require.Empty(t, fbtest.Receive(response).Config(nil).Filter(), "the blocked update must stay unpublished")
	case <-time.After(5 * time.Second):
		t.Fatal("ShowConfig waited for the blocked update")
	}

	release()
	require.NoError(t, group.Wait())
}

// Test_PdumpService_SetConfig_DoesNotSerializeNames verifies that an update
// of one name runs while an update of another name is inside the backend.
func Test_PdumpService_SetConfig_DoesNotSerializeNames(t *testing.T) {
	service, backend, _ := newTestService(t)

	// Cleanups run last-registered first: the blocked update is released
	// before the group is waited for.
	var group errgroup.Group
	t.Cleanup(func() { _ = group.Wait() })
	entered, release := backend.blockUpdate("blocked")
	t.Cleanup(release)
	group.Go(func() error {
		_, err := service.SetConfig(t.Context(), setRequest("blocked", pdumpfb.Patch{RingName: []byte("A")}))
		return err
	})
	<-entered

	otherDone := make(chan struct{})
	group.Go(func() error {
		defer close(otherDone)
		_, err := service.SetConfig(t.Context(), setRequest("other", pdumpfb.Patch{RingName: []byte("A")}))
		return err
	})
	select {
	case <-otherDone:
	case <-time.After(5 * time.Second):
		t.Fatal("an update of another name waited for the blocked one")
	}

	release()
	require.NoError(t, group.Wait())
}
