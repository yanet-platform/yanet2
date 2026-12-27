package pdump

import (
	"cmp"
	"net"
	"slices"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/internal/cbpftest"
	pdumpfb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpfb/v1"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// moduleArena is the memory every pdump agent of the module tests attaches
// with.
const moduleArena = 16 * datasize.MB

// acceptAll is a program that accepts every packet.
var acceptAll = []uint64{0x0000_0001_0000_00b7, 0x0000_0000_0000_0095}

// recordingBase is a module base that keeps the services added to it, logs
// to its logger and counts its closes.
type recordingBase struct {
	services map[string]func(*grpc.Server)
	closes   int
	log      *zap.Logger
}

// newRecordingBase returns a base with no service, logging to the logger.
func newRecordingBase(log *zap.Logger) *recordingBase {
	return &recordingBase{services: map[string]func(*grpc.Server){}, log: log}
}

func (m *recordingBase) Log() *zap.Logger {
	return m.log
}

func (m *recordingBase) AddService(name string, register func(*grpc.Server)) {
	m.services[name] = register
}

func (m *recordingBase) Close() error {
	m.closes++
	return nil
}

// serve serves the services added to the base on a local gRPC server until
// the test ends, and returns their clients.
func (m *recordingBase) serve(t *testing.T) (*ringfb.RingServiceClient, *pdumpfb.PdumpServiceClient) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(xgrpc.ValidateUnaryInterceptor()))
	for _, register := range m.services {
		register(server)
	}
	var group errgroup.Group
	group.Go(func() error { return server.Serve(listener) })
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, conn.Close())
		server.Stop()
		require.NoError(t, group.Wait())
	})
	return ringfb.NewRingServiceClient(conn), pdumpfb.NewPdumpServiceClient(conn)
}

// moduleDataplane is a dataplane of one worker that loads pdump, forward,
// the ring and the plain device type, with its device "port0".
type moduleDataplane struct {
	*nativetest.Dataplane
}

// newModuleDataplane starts a module dataplane with nothing published.
func newModuleDataplane(t *testing.T) *moduleDataplane {
	t.Helper()
	return &moduleDataplane{Dataplane: nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{pdumpshm.ModuleType, "forward"},
		ObjectTypes: []string{ringshm.ObjectType},
		DeviceTypes: []string{"plain"},
	})}
}

// delivery returns the option that hands a publication to the workers.
func (m *moduleDataplane) delivery() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// attach attaches an agent of the name, superseding an earlier one.
func (m *moduleDataplane) attach(t *testing.T, name string, memory datasize.ByteSize) *agent.Agent {
	t.Helper()
	owner, err := agent.Attach(m.Instance(), name, uint64(memory))
	require.NoError(t, err)
	return owner
}

// start builds a module as the pdump agent a fresh attach gives, with
// deliveries to the workers, over a base logging to the logger.
func (m *moduleDataplane) start(t *testing.T, log *zap.Logger) (*recordingBase, *agent.Agent) {
	t.Helper()
	base := newRecordingBase(log)
	owner := m.attach(t, "pdump", moduleArena)
	_, _, err := newModule(base, owner, DefaultConfig(), newModuleOptions([]Option{WithUpdateOptions(m.delivery())}))
	require.NoError(t, err)
	return base, owner
}

// publishRing publishes a ring of the name the owner builds, of the pdump
// minimum capacity.
func (m *moduleDataplane) publishRing(t *testing.T, owner *agent.Agent, name string) {
	t.Helper()
	ring, err := ringshm.NewRing(owner, name, pdumpshm.MinRingCapacity, ringshm.DefaultPublishBatch)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(m.Instance(), []*layout.CpObject{ring.Object()}, m.delivery()))
}

// publishCapture publishes a pdump configuration of the name the owner
// builds, linked to the ring.
func (m *moduleDataplane) publishCapture(t *testing.T, owner *agent.Agent, name, ring string) {
	t.Helper()
	module, err := pdumpshm.NewConfig(owner, name, pdumpshm.Config{
		Program: acceptAll, Mode: pdumpshm.DefaultMode, Ring: ring,
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(m.Instance(), []*layout.CpModule{module}, m.delivery()))
}

// publishRingConsumer publishes a forward configuration that links the ring.
//
// The configuration is always named "consumer", so a second call replaces
// the first. While it is published, a delete of the ring is refused.
func (m *moduleDataplane) publishRingConsumer(t *testing.T, owner *agent.Agent, ring string) {
	t.Helper()
	consumer, err := forwardshm.NewConfig(
		owner, "consumer", []forwardshm.ForwardRule{{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "consumer", Counter: "consumer"}},
	)
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(consumer, ringshm.ObjectType, ring)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(m.Instance(), []*layout.CpModule{consumer}, m.delivery()))
}

// reservations returns the memory limits of the pdump agents that still
// hold memory, the latest first.
func (m *moduleDataplane) reservations() []uint64 {
	for _, info := range m.Instance().Agents() {
		if info.Name == "pdump" {
			limits := make([]uint64, 0, len(info.Instances))
			for _, instance := range info.Instances {
				limits = append(limits, instance.MemoryLimit)
			}
			return limits
		}
	}
	return nil
}

// generation returns the published generation, released when the test
// ends.
func (m *moduleDataplane) generation(t *testing.T) *zone.Generation {
	t.Helper()
	generation, err := m.Instance().Pin()
	require.NoError(t, err)
	t.Cleanup(generation.Release)
	return generation
}

// published reports whether the published generation holds a ring of the
// name.
func (m *moduleDataplane) published(t *testing.T, name string) bool {
	t.Helper()
	exists, err := ringshm.Exists(m.Instance(), name)
	require.NoError(t, err)
	return exists
}

// Test_PdumpModule_StartupClearsPredecessors verifies that manual and
// replayed captures and unused rings disappear, returning every old arena
// reservation, on every restart, the ring and capture the previous
// module's services published included.
func Test_PdumpModule_StartupClearsPredecessors(t *testing.T) {
	cbpftest.Preload(t)
	dataplane := newModuleDataplane(t)
	for _, name := range []string{"manual", "operator"} {
		old := dataplane.attach(t, "pdump", moduleArena)
		dataplane.publishRing(t, old, name)
		dataplane.publishCapture(t, old, name, name)
		dataplane.publishRing(t, old, name+"-unused")
	}
	require.Len(t, dataplane.reservations(), 2)
	freeBefore := shmalloc.FreeSize(&dataplane.Instance().Cp.BlockAllocator)

	for range 3 {
		base, _ := dataplane.start(t, zap.NewNop())

		require.Empty(t, dataplane.generation(t).Modules())
		for _, name := range []string{"manual", "manual-unused", "operator", "operator-unused", "live"} {
			require.False(t, dataplane.published(t, name), "ring %q", name)
		}
		require.Equal(t, []uint64{uint64(moduleArena)}, dataplane.reservations())
		require.GreaterOrEqual(t,
			shmalloc.FreeSize(&dataplane.Instance().Cp.BlockAllocator),
			freeBefore+uintptr(15*datasize.MB),
		)

		// The module's services publish through its update options.
		rings, captures := base.serve(t)
		_, err := rings.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
			Name: "live", Capacity: uint64(pdumpshm.MinRingCapacity),
		}))
		require.NoError(t, err)
		_, err = captures.SetConfig(t.Context(), pdumpfb.NewSetConfigRequest("live", pdumpfb.Patch{
			RingName: []byte("live"),
		}))
		require.NoError(t, err)
		require.Zero(t, base.closes)
	}
}

// Test_PdumpModule_StartupPreservesFunctionShape verifies that only stale
// pdump positions disappear while chain identity, order, weights and
// pipelines survive.
func Test_PdumpModule_StartupPreservesFunctionShape(t *testing.T) {
	dataplane := newModuleDataplane(t)
	instance := dataplane.Instance()
	observerAgent := dataplane.attach(t, "observer", 4*datasize.MB)
	old := dataplane.attach(t, "pdump", moduleArena)
	dataplane.publishRing(t, old, "old-ring")
	dataplane.publishCapture(t, old, "old-capture", "old-ring")
	dataplane.publishRing(t, observerAgent, "foreign-ring")
	dataplane.publishCapture(t, observerAgent, "foreign-capture", "foreign-ring")
	forwardAgent := dataplane.attach(t, "forward", 4*datasize.MB)
	keep, err := forwardshm.NewConfig(
		forwardAgent, "keep", []forwardshm.ForwardRule{{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "keep", Counter: "keep"}},
	)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{keep}, dataplane.delivery()))
	err = cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{
		{Name: "function", Chains: []cpconfig.FunctionChainConfig{
			{Chain: cpconfig.ChainConfig{Name: "mixed", Modules: []cpconfig.ChainModuleConfig{
				{Type: "pdump", Name: "old-capture"}, {Type: "forward", Name: "keep"},
				{Type: "pdump", Name: "foreign-capture"}, {Type: "pdump", Name: "old-capture"},
			}}, Weight: 7},
			{Chain: cpconfig.ChainConfig{Name: "only", Modules: []cpconfig.ChainModuleConfig{
				{Type: "pdump", Name: "old-capture"},
			}}, Weight: 3},
			{Chain: cpconfig.ChainConfig{Name: "empty"}, Weight: 2},
		}},
		{Name: "unchanged", Chains: []cpconfig.FunctionChainConfig{
			{Chain: cpconfig.ChainConfig{Name: "foreign", Modules: []cpconfig.ChainModuleConfig{
				{Type: "pdump", Name: "foreign-capture"},
			}}, Weight: 9},
		}},
	}, dataplane.delivery())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "pipeline", Functions: []string{"function", "unchanged"}},
		{Name: "output"},
	}, dataplane.delivery()))

	dataplane.start(t, zap.NewNop())

	// A device running the pipeline shows where its chains run; it comes
	// only now, as no device may run a chain naming one module twice.
	device, err := cpconfig.NewPlainDevice(observerAgent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "pipeline", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, dataplane.delivery()))
	generation := dataplane.generation(t)
	functions := generation.Functions()
	slices.SortFunc(functions, func(left, right zone.Function) int {
		return cmp.Compare(left.Name, right.Name)
	})
	require.Equal(t, []zone.Function{
		{Name: "function", Chains: []zone.FunctionChain{
			{Name: "mixed", Weight: 7, Modules: []zone.ChainModule{
				{Type: "forward", Name: "keep"}, {Type: "pdump", Name: "foreign-capture"},
			}},
			{Name: "only", Weight: 3, Modules: []zone.ChainModule{}},
			{Name: "empty", Weight: 2, Modules: []zone.ChainModule{}},
		}},
		{Name: "unchanged", Chains: []zone.FunctionChain{
			{Name: "foreign", Weight: 9, Modules: []zone.ChainModule{{Type: "pdump", Name: "foreign-capture"}}},
		}},
	}, functions)
	var positions []zone.ModulePosition
	for _, moduleType := range []string{"forward", "pdump"} {
		positions = slices.AppendSeq(positions, generation.ModulePositions(moduleType))
	}
	require.Equal(t, []zone.ModulePosition{
		{Device: "port0", Pipeline: "pipeline", Function: "function", Chain: "mixed", ModuleType: "forward", ModuleName: "keep"},
		{Device: "port0", Pipeline: "pipeline", Function: "function", Chain: "mixed", ModuleType: "pdump", ModuleName: "foreign-capture"},
		{Device: "port0", Pipeline: "pipeline", Function: "unchanged", Chain: "foreign", ModuleType: "pdump", ModuleName: "foreign-capture"},
	}, positions, "the pipeline runs both functions as before")
}

// Test_PdumpModule_StartupRetainsForeignConsumerRing verifies that a
// non-pdump consumer protects its ring and old arena until a later startup
// can remove it, and that each startup warns about the ring it kept.
func Test_PdumpModule_StartupRetainsForeignConsumerRing(t *testing.T) {
	dataplane := newModuleDataplane(t)
	instance := dataplane.Instance()
	old := dataplane.attach(t, "pdump", moduleArena)
	dataplane.publishRing(t, old, "shared")
	dataplane.publishCapture(t, old, "old-capture", "shared")
	dataplane.publishRingConsumer(t, dataplane.attach(t, "forward", 4*datasize.MB), "shared")
	logCore, logs := observer.New(zap.WarnLevel)

	for idx := range 2 {
		dataplane.start(t, zap.New(logCore))

		require.True(t, dataplane.published(t, "shared"))
		require.Len(t, dataplane.reservations(), 2)
		if idx == 1 {
			require.NoError(t, cpconfig.DeleteModule(instance, "forward", "consumer", dataplane.delivery()))
		}
	}
	warnings := logs.FilterLevelExact(zap.WarnLevel).All()
	require.Len(t, warnings, 2)
	for _, warning := range warnings {
		require.Equal(t, "shared", warning.ContextMap()["ring"])
		require.NotEmpty(t, warning.ContextMap()["error"])
	}

	dataplane.start(t, zap.NewNop())
	require.False(t, dataplane.published(t, "shared"))
	require.Equal(t, []uint64{uint64(moduleArena)}, dataplane.reservations())
}

// Test_PdumpModule_CreateRingReplacesRetainedRing verifies that a plain
// create replaces the ring a startup retained for a published consumer,
// and that the predecessor's arena returns once that ring was its last
// published entity.
//
// The create succeeds where a delete of the name is refused for the
// consumer's link.
func Test_PdumpModule_CreateRingReplacesRetainedRing(t *testing.T) {
	dataplane := newModuleDataplane(t)
	old := dataplane.attach(t, "pdump", moduleArena)
	dataplane.publishRing(t, old, "shared")
	dataplane.publishCapture(t, old, "old-capture", "shared")
	dataplane.publishRingConsumer(t, dataplane.attach(t, "forward", 4*datasize.MB), "shared")
	base, _ := dataplane.start(t, zap.NewNop())
	require.True(t, dataplane.published(t, "shared"))
	require.Len(t, dataplane.reservations(), 2)
	require.ErrorIs(t, cpconfig.DeleteObject(
		dataplane.Instance(), ringshm.ObjectType, "shared", dataplane.delivery(),
	), cpconfig.ErrObjectLinked)

	rings, _ := base.serve(t)
	_, err := rings.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name: "shared", Capacity: uint64(pdumpshm.MinRingCapacity),
	}))
	require.NoError(t, err)
	require.True(t, dataplane.published(t, "shared"))

	response, err := rings.ListRings(t.Context(), ringfb.NewListRingsRequest())
	require.NoError(t, err)
	require.Equal(t, 1, response.RingsLength())
	var info ringfb.RingInfo
	require.True(t, response.Rings(&info, 0))
	require.Equal(t, "shared", string(info.Name()))
	require.Equal(t, []uint64{uint64(moduleArena)}, dataplane.reservations())
}

// Test_PdumpModule_FailedCleanupClosesBase verifies that a startup whose
// cleanup is refused fails with the refusal, closes its base and adds no
// service.
//
// Without the delivery option, the cleanup's first publication on this
// dataplane, whose workers run on request, is refused.
func Test_PdumpModule_FailedCleanupClosesBase(t *testing.T) {
	dataplane := newModuleDataplane(t)
	old := dataplane.attach(t, "pdump", moduleArena)
	dataplane.publishRing(t, old, "stale")
	base := newRecordingBase(zap.NewNop())

	service, rings, err := newModule(base, dataplane.attach(t, "pdump", moduleArena), DefaultConfig(), newModuleOptions(nil))

	require.ErrorIs(t, err, cpconfig.ErrNeedsDelivery)
	require.Nil(t, service)
	require.Nil(t, rings)
	require.Equal(t, 1, base.closes)
	require.Empty(t, base.services)
	require.True(t, dataplane.published(t, "stale"))
}

// Test_PdumpModule_RoundTrip verifies that both services share one
// connection and rejected patches leave the published capture intact.
func Test_PdumpModule_RoundTrip(t *testing.T) {
	cbpftest.Preload(t)
	dataplane := newModuleDataplane(t)
	base, _ := dataplane.start(t, zap.NewNop())
	rings, captures := base.serve(t)
	_, err := rings.CreateRing(t.Context(), ringfb.NewCreateRingRequest(&ringfb.CreateRingRequestT{
		Name: "ring", Capacity: uint64(pdumpshm.MinRingCapacity),
	}))
	require.NoError(t, err)
	_, err = captures.SetConfig(t.Context(), pdumpfb.NewSetConfigRequest("capture", pdumpfb.Patch{
		Filter: []byte("tcp"), RingName: []byte("ring"),
	}))
	require.NoError(t, err)
	list, err := captures.ListConfigs(t.Context(), pdumpfb.NewListConfigsRequest())
	require.NoError(t, err)
	require.Equal(t, 1, list.ConfigsLength())
	require.Equal(t, "capture", string(list.Configs(0)))

	for _, patch := range []pdumpfb.Patch{{RingName: []byte("")}, {Snaplen: new(uint32(0))}} {
		_, err = captures.SetConfig(t.Context(), pdumpfb.NewSetConfigRequest("capture", patch))
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	show, err := captures.ShowConfig(t.Context(), pdumpfb.NewShowConfigRequest("capture"))
	require.NoError(t, err)
	config := show.Config(nil)
	require.Equal(t, "tcp", string(config.Filter()))
	require.Equal(t, "ring", string(config.RingName()))
	require.Equal(t, new(pdumpshm.DefaultSnaplen), config.Snaplen())
	_, err = captures.DeleteConfig(t.Context(), pdumpfb.NewDeleteConfigRequest("capture"))
	require.NoError(t, err)
	_, err = rings.ShowRing(t.Context(), ringfb.NewShowRingRequest("ring"))
	require.NoError(t, err)
}
