package pdump_test

import (
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	pdump "github.com/yanet-platform/yanet2/modules/pdump/controlplane"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/internal/cbpf"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/internal/cbpftest"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	ring "github.com/yanet-platform/yanet2/objects/ring/controlplane"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// adapts the real ring service's concrete lease to the capture contract
type realRingOwner struct {
	*ring.RingService
}

func (m *realRingOwner) Acquire(name string, handle pdump.RingHandle) (pdump.RingLease, error) {
	lease, err := m.RingService.Acquire(name, handle)
	if err != nil {
		return nil, err
	}
	return &realRingLease{Lease: lease}, nil
}

// exposes the leased ring's capacity without changing ownership
type realRingLease struct {
	*ring.Lease
}

func (m *realRingLease) Capacity() uint32 { return m.Object().Capacity() }

// backendFixture is a real backend and ring service over a one-worker
// dataplane, with a published capture ring.
type backendFixture struct {
	dataplane *nativetest.Dataplane
	owner     *agent.Agent
	backend   pdump.Backend
	rings     pdump.RingOwner
}

// newTestBackend returns a real one-worker backend with a published capture ring.
func newTestBackend(t *testing.T) *backendFixture {
	t.Helper()
	cbpftest.Preload(t)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Modules:     []string{pdumpshm.ModuleType},
		ObjectTypes: []string{ringshm.ObjectType},
	})
	owner, err := agent.Attach(dataplane.Instance(), "pdump-backend-test", uint64(16*datasize.MB))
	require.NoError(t, err)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	ringService := ring.NewRingService(owner, ring.WithUpdateOptions(delivery))
	_, err = ringService.CreateRing(t.Context(), fbtest.Receive(ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name:     "capture-ring",
		Capacity: uint64(pdumpshm.MinRingCapacity),
	})))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := ringService.DeleteRing(t.Context(), fbtest.Receive(ringfb.NewDeleteRingRequest("capture-ring")))
		require.NoError(t, err)
	})
	return &backendFixture{
		dataplane: dataplane,
		owner:     owner,
		backend:   pdump.NewBackend(owner, cbpf.NewCompiler(), delivery),
		rings:     &realRingOwner{RingService: ringService},
	}
}

// setWorkerTime publishes the time the workers run at, zero for none.
func (m *backendFixture) setWorkerTime(t *testing.T, nanoseconds uint64) {
	t.Helper()
	require.NoError(t, m.dataplane.SetTime(time.Unix(0, int64(nanoseconds))))
}

// rateSnapshot is the capture rate's token bucket a published pdump
// configuration holds, zero for none.
type rateSnapshot struct {
	Cost      uint64
	Cap       uint64
	EDT       uint64
	HasBucket bool
}

// readRate reads the capture rate of the published pdump configuration of
// the name through a pinned generation.
func (m *backendFixture) readRate(t *testing.T, name string) rateSnapshot {
	t.Helper()
	generation, err := m.dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	module := generation.LookupModule(pdumpshm.ModuleType, name)
	require.NotNil(t, module, "pdump configuration %q is not published", name)
	bucket := (*layout.PdumpModuleConfig)(unsafe.Pointer(module)).RateBucket.Get()
	if bucket == nil {
		return rateSnapshot{}
	}
	return rateSnapshot{Cost: bucket.Cost, Cap: bucket.Cap, EDT: atomic.LoadUint64(&bucket.Edt), HasBucket: true}
}

// Test_Backend_UpdateModule_PublishesCaptureRate verifies that production
// publication anchors credit to worker time, rejects missing time without
// replacement, and permits an unlimited replacement before clock readiness.
func Test_Backend_UpdateModule_PublishesCaptureRate(t *testing.T) {
	fixture := newTestBackend(t)
	backend := fixture.backend
	modules := []pdump.Module{}
	t.Cleanup(func() {
		if len(modules) != 0 {
			assert.NoError(t, backend.DeleteModule("capture"))
		}
		for _, module := range modules {
			assert.NoError(t, module.Free())
		}
	})
	const timestamp = uint64(123_456_789)
	settings := pdump.Settings{
		Filter:   "ip",
		Mode:     1,
		Snaplen:  128,
		RingName: "capture-ring",
		RatePPS:  32001,
	}
	fixture.setWorkerTime(t, timestamp)
	module, err := backend.UpdateModule("capture", settings)
	require.NoError(t, err, "positive rate publishes with worker time")
	modules = append(modules, module)
	published := fixture.readRate(t, "capture")
	require.Equal(t, rateSnapshot{
		Cost: 31250, Cap: 1_031_250, EDT: timestamp, HasBucket: true,
	}, published,
		"fresh credit is anchored exactly to published worker time",
	)

	fixture.setWorkerTime(t, 0)
	module, err = backend.UpdateModule("capture", settings)
	require.ErrorIs(t, err, pdumpshm.ErrNoTime, "missing worker time rejects a positive replacement")
	require.Nil(t, module, "failed replacement returns no module handle")
	require.Equal(t, published, fixture.readRate(t, "capture"), "failed replacement preserves the published snapshot")

	settings.RatePPS = 0
	module, err = backend.UpdateModule("capture", settings)
	require.NoError(t, err, "zero rate succeeds without worker time")
	modules = append(modules, module)
	require.Equal(t, rateSnapshot{}, fixture.readRate(t, "capture"), "zero rate is unlimited without a bucket")
}
