package dataplaneut

import (
	"math"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	cplain "github.com/yanet-platform/yanet2/devices/plain/bindings/go/cplain"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// TestHarnessLifecycle exercises construction, shared-memory access, and
// teardown of the Harness without running any packets.
// executionContextWorkers is the worker population every test below
// uses: two workers are the minimum that separates the worker that ran
// a round from a worker that never ran.
const executionContextWorkers = 2

// newExecutionContextHarness builds a two-worker harness with an
// otherwise empty topology. The generation-assignment protocol under
// test needs only generation switches, not packet-routing modules or
// device wiring.
func newExecutionContextHarness(t *testing.T) *Harness {
	t.Helper()

	harness, err := NewHarness(Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: executionContextWorkers,
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	return harness
}

// Test_WorkerExecutionContext_Bootstrap_FieldIsNullAndNothingAcked
// verifies that a fresh harness with no installs reports a zero
// published generation, no per-worker context in any worker's field,
// and no acknowledged generation on any worker.
func Test_WorkerExecutionContext_Bootstrap_FieldIsNullAndNothingAcked(t *testing.T) {
	harness := newExecutionContextHarness(t)

	require.Zero(t, harness.PublishedGeneration(), "no install ran, so no generation is published")
	for workerIdx := range executionContextWorkers {
		published, err := harness.PublishedExecutionContext(workerIdx)
		require.NoError(t, err)
		require.Zero(
			t,
			published,
			"worker %d must have no published context before any install",
			workerIdx,
		)
		assigned, err := harness.WorkerExecutionContext(workerIdx)
		require.NoError(t, err)
		require.Zero(
			t,
			assigned,
			"worker %d must hold no context before any install",
			workerIdx,
		)
		generation, err := harness.WorkerGeneration(workerIdx)
		require.NoError(t, err)
		require.Zero(
			t,
			generation,
			"worker %d must acknowledge nothing before any install",
			workerIdx,
		)
	}
}

// Test_WorkerExecutionContext_Install_AssignsPublishedContextToEveryWorker
// verifies that one empty-pipeline install assigns every worker,
// synchronously on return, the per-worker execution context of the
// newly published generation.
//
// Every acknowledgement must stay zero: an install switches contexts
// but only a round acknowledges, and no round has run.
func Test_WorkerExecutionContext_Install_AssignsPublishedContextToEveryWorker(t *testing.T) {
	harness := newExecutionContextHarness(t)

	require.NoError(t, harness.InstallEmptyPipeline("assigned"))

	require.NotZero(t, harness.PublishedGeneration(), "an install must publish a new generation")
	for workerIdx := range executionContextWorkers {
		published, err := harness.PublishedExecutionContext(workerIdx)
		require.NoError(t, err)
		require.NotZero(
			t,
			published,
			"worker %d must have a published context after an install",
			workerIdx,
		)
		assigned, err := harness.WorkerExecutionContext(workerIdx)
		require.NoError(t, err)
		require.Equal(
			t,
			published,
			assigned,
			"worker %d's field must already hold the published context on return from the install",
			workerIdx,
		)
		generation, err := harness.WorkerGeneration(workerIdx)
		require.NoError(t, err)
		require.Zero(
			t,
			generation,
			"worker %d must not acknowledge a generation without a round",
			workerIdx,
		)
	}
}

// Test_WorkerExecutionContext_Reinstall_ReassignsNewContextToEveryWorker
// verifies that a second install publishes a fresh per-worker context
// and every worker's field follows it, pinning re-assignment on every
// generation switch rather than a one-time bootstrap stamp.
func Test_WorkerExecutionContext_Reinstall_ReassignsNewContextToEveryWorker(t *testing.T) {
	harness := newExecutionContextHarness(t)

	require.NoError(t, harness.InstallEmptyPipeline("first"))
	firstGeneration := harness.PublishedGeneration()
	firstContexts := [executionContextWorkers]uintptr{}
	for workerIdx := range executionContextWorkers {
		published, err := harness.PublishedExecutionContext(workerIdx)
		require.NoError(t, err)
		firstContexts[workerIdx] = published
	}

	require.NoError(t, harness.InstallEmptyPipeline("second"))
	require.Greater(
		t,
		harness.PublishedGeneration(),
		firstGeneration,
		"a reinstall must advance the published generation",
	)

	for workerIdx := range executionContextWorkers {
		second, err := harness.PublishedExecutionContext(workerIdx)
		require.NoError(t, err)
		require.NotZero(
			t,
			second,
			"worker %d must have a published context after the second install",
			workerIdx,
		)
		require.NotEqual(
			t,
			firstContexts[workerIdx],
			second,
			"worker %d's second generation must publish a fresh context",
			workerIdx,
		)
		assigned, err := harness.WorkerExecutionContext(workerIdx)
		require.NoError(t, err)
		require.Equal(
			t,
			second,
			assigned,
			"worker %d's field must follow the second generation",
			workerIdx,
		)
	}
}

// Test_WorkerExecutionContext_Round_AcksAssignedGenerationOnThatWorkerOnly
// verifies that one round run on a single worker acknowledges exactly
// the published generation on that worker, while a worker that never
// ran keeps acknowledging zero.
func Test_WorkerExecutionContext_Round_AcksAssignedGenerationOnThatWorkerOnly(t *testing.T) {
	harness := newExecutionContextHarness(t)

	require.NoError(t, harness.InstallEmptyPipeline("round"))

	ethernet := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ipv4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("1.2.3.4"),
		DstIP:    net.ParseIP("10.0.0.5"),
	}
	icmp := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}
	packet := xpacket.LayersToPacket(t, &ethernet, &ipv4, &icmp)

	// The topology wires no device, so the round drops the packet; the
	// dropped packet proves the round processed input on worker 0.
	result, err := harness.HandlePacketsOnWorker(0, packet)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)

	acknowledged, err := harness.WorkerGeneration(0)
	require.NoError(t, err)
	require.Equal(
		t,
		harness.PublishedGeneration(),
		acknowledged,
		"worker 0 must acknowledge the published generation after its round",
	)
	idleAcknowledged, err := harness.WorkerGeneration(1)
	require.NoError(t, err)
	require.Zero(
		t,
		idleAcknowledged,
		"worker 1 never ran a round and must keep acknowledging zero",
	)
}

// Test_WorkerExecutionContext_InstallAfterRound_CompletesDespiteStaleAcknowledgement
// verifies that an install issued after a completed round returns even
// though the round left its worker acknowledging the generation it
// processed.
//
// No later round exists to move that acknowledgement, so the switch
// must not wait for one. This is the regression shape of a harness
// hanging on its first update after driving packets (#1881).
func Test_WorkerExecutionContext_InstallAfterRound_CompletesDespiteStaleAcknowledgement(t *testing.T) {
	// Teardown is owned here rather than by the shared fixture.
	//
	// When the probe below times out, the install stays blocked
	// inside the harness, and freeing the arena under it would turn
	// the timeout into a use-after-free — the failing binary leaks it
	// instead.
	harness, err := NewHarness(Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: executionContextWorkers,
	})
	require.NoError(t, err)
	installBlocked := false
	t.Cleanup(func() {
		if !installBlocked {
			harness.Free()
		}
	})

	require.NoError(t, harness.InstallEmptyPipeline("first"))

	ethernet := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ipv4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("1.2.3.4"),
		DstIP:    net.ParseIP("10.0.0.5"),
	}
	icmp := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}
	packet := xpacket.LayersToPacket(t, &ethernet, &ipv4, &icmp)

	// The topology wires no device, so the round drops the packet and
	// leaves worker 0 acknowledging the generation it just processed.
	result, err := harness.HandlePacketsOnWorker(0, packet)
	require.NoError(t, err)
	require.Len(t, result.Drop, 1)
	roundGeneration, err := harness.WorkerGeneration(0)
	require.NoError(t, err)
	require.Equal(
		t,
		harness.PublishedGeneration(),
		roundGeneration,
		"worker 0 must acknowledge the generation its round processed",
	)

	// The install must complete on its own: nothing drives another
	// round on this harness, so no further acknowledgement can arrive.
	done := make(chan error, 1)
	go func() {
		done <- harness.InstallEmptyPipeline("second")
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		installBlocked = true
		t.Fatal("install after a completed round never returned")
	}

	require.Greater(
		t,
		harness.PublishedGeneration(),
		roundGeneration,
		"a generation newer than the round's must be published",
	)

	// Only a round moves an acknowledgement, and none has run since:
	// completing the switch must not forge one.
	acknowledged, err := harness.WorkerGeneration(0)
	require.NoError(t, err)
	require.Equal(
		t,
		roundGeneration,
		acknowledged,
		"worker 0's acknowledgement must stay at the generation its round processed",
	)
	idleAcknowledged, err := harness.WorkerGeneration(1)
	require.NoError(t, err)
	require.Zero(
		t,
		idleAcknowledged,
		"worker 1 never ran a round and must keep acknowledging zero",
	)

	for workerIdx := range executionContextWorkers {
		published, err := harness.PublishedExecutionContext(workerIdx)
		require.NoError(t, err)
		assigned, err := harness.WorkerExecutionContext(workerIdx)
		require.NoError(t, err)
		require.Equal(
			t,
			published,
			assigned,
			"worker %d's field must hold the context published after the round",
			workerIdx,
		)
	}
}

// Test_WorkerExecutionContext_ConcurrentPublish_WaitsForInFlightRound
// verifies that a publish running while a round holds the round lock
// blocks until the round releases it, so no round can still touch the
// retired context when the old generation is freed.
func Test_WorkerExecutionContext_ConcurrentPublish_WaitsForInFlightRound(t *testing.T) {
	harness := newExecutionContextHarness(t)

	require.NoError(t, harness.InstallEmptyPipeline("before"))

	// Hold the round lock across the publish, exactly as a round holds
	// it across every context dereference: the install may retire the
	// old contexts only after this release.
	harness.holdRoundLock()

	publishDone := make(chan error, 1)
	go func() {
		publishDone <- harness.InstallEmptyPipeline("during")
	}()

	select {
	case err := <-publishDone:
		t.Fatalf("install completed while the round lock is held: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	harness.releaseRoundLock()
	require.NoError(t, <-publishDone)

	for workerIdx := range executionContextWorkers {
		published, err := harness.PublishedExecutionContext(workerIdx)
		require.NoError(t, err)
		assigned, err := harness.WorkerExecutionContext(workerIdx)
		require.NoError(t, err)
		require.Equal(
			t,
			published,
			assigned,
			"worker %d's field must hold the context published after the round lock was released",
			workerIdx,
		)
	}
}

func TestHarnessLifecycle(t *testing.T) {
	cfg := Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 1,
	}

	h, err := NewHarness(cfg)
	require.NoError(t, err)
	require.NotNil(t, h)
	defer h.Free()

	shm := h.SharedMemory()
	require.NotNil(t, shm)
}

// verifies that NewHarness rejects a packet recirculation limit outside
// the 4..256 range on the Go side instead of passing it to the C layer.
func Test_NewHarness_RejectsInvalidPacketRecircLimit(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		limit uint16
	}{
		{name: "below_minimum", limit: 3},
		{name: "above_maximum", limit: 257},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			harness, err := NewHarness(Config{
				CPMemory:          uint64(datasize.MB * 32),
				DPMemory:          uint64(datasize.MB * 4),
				WorkerCount:       1,
				PacketRecircLimit: testCase.limit,
			})
			require.Error(t, err)
			require.Nil(t, harness)
		})
	}
}

// Test_NewHarness_RefusesShortStorage verifies that storage shorter than
// both zones is refused before it reaches C.
func Test_NewHarness_RefusesShortStorage(t *testing.T) {
	const cpMemory, dpMemory = uint64(datasize.MB * 8), uint64(datasize.MB)
	mapping, err := unix.Mmap(-1, 0, int(cpMemory+dpMemory)-1, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Munmap(mapping)) })

	harness, err := NewHarness(Config{CPMemory: cpMemory, DPMemory: dpMemory, WorkerCount: 1, Storage: mapping})

	require.ErrorIs(t, err, ErrInvalidArgument)
	require.Nil(t, harness)
}

// Test_Harness_Deliver_RefusesOffsetOutsideControlPlaneZone verifies that
// a generation offset in the dataplane zone or past the storage is refused.
func Test_Harness_Deliver_RefusesOffsetOutsideControlPlaneZone(t *testing.T) {
	const cpMemory, dpMemory = uint64(datasize.MB * 8), uint64(datasize.MB)
	harness, err := NewHarness(Config{CPMemory: cpMemory, DPMemory: dpMemory, WorkerCount: 1})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	cases := []struct {
		name   string
		offset uint64
	}{
		{name: "offset in the dataplane zone", offset: dpMemory - 1},
		{name: "generation crossing the end", offset: cpMemory + dpMemory - 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, harness.Deliver(tc.offset), ErrInvalidArgument)
		})
	}
}

// udpFrame returns an Ethernet frame of an IPv4 UDP datagram without
// payload, which the dataplane parses.
func udpFrame() []byte {
	return []byte{
		0x02, 0, 0, 0, 0, 0x01, 0x02, 0, 0, 0, 0, 0x02, 0x08, 0x00,
		0x45, 0, 0, 28, 0, 0, 0, 0, 64, 17, 0, 0,
		192, 0, 2, 1, 198, 51, 100, 1,
		0x30, 0x39, 0, 53, 0, 8, 0, 0,
	}
}

// Test_Harness_HandleFramesOnDevice_RefusesOutOfRange verifies that a
// round on a worker or device outside the topology is refused before it
// reaches C.
func Test_Harness_HandleFramesOnDevice_RefusesOutOfRange(t *testing.T) {
	harness, err := NewHarness(Config{CPMemory: uint64(datasize.MB * 8), DPMemory: uint64(datasize.MB), WorkerCount: 1})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	cases := []struct {
		name   string
		worker int
		device uint16
	}{
		{name: "worker out of range", worker: 1},
		{name: "device out of range", device: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := harness.HandleFramesOnDevice(tc.worker, tc.device, udpFrame())

			require.ErrorIs(t, err, ErrInvalidArgument)
		})
	}
}

// TestTimeRoundTrip verifies that SetCurrentTime and CurrentTime agree and
// that AdvanceTime correctly accumulates the delta.
func TestTimeRoundTrip(t *testing.T) {
	cfg := Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB),
		WorkerCount: 1,
	}

	h, err := NewHarness(cfg)
	require.NoError(t, err)
	defer h.Free()

	epoch := time.Unix(0, 1_000_000_000)
	h.SetCurrentTime(epoch)
	got := h.CurrentTime()
	assert.Equal(t, epoch.UnixNano(), got.UnixNano())

	advanced := h.AdvanceTime(500 * time.Millisecond)
	assert.Equal(t, epoch.Add(500*time.Millisecond).UnixNano(), advanced.UnixNano())
	assert.Equal(t, advanced.UnixNano(), h.CurrentTime().UnixNano())
}

// TestAgentAttach checks that a control-plane agent can be attached to the
// shared-memory arena exposed by the harness.
func TestAgentAttach(t *testing.T) {
	cfg := Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB),
		WorkerCount: 1,
	}

	h, err := NewHarness(cfg)
	require.NoError(t, err)
	defer h.Free()

	shm := h.SharedMemory()
	agent, err := shm.AgentAttach("smoke-agent", 0, datasize.MB*2)
	require.NoError(t, err)
	require.NotNil(t, agent)
}

// TestNewHarness_WorkersLengthMismatch verifies that Config.Workers, when
// set, must have exactly WorkerCount entries — a mismatched length is
// rejected instead of silently misassigning or truncating workers.
func TestNewHarness_WorkersLengthMismatch(t *testing.T) {
	cfg := Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 2,
		Workers:     []WorkerSpec{{DeviceID: 0, QueueID: 0}},
	}

	h, err := NewHarness(cfg)
	require.Error(t, err)
	require.Nil(t, h)
}

// Verifies that NewHarness rejects a WorkerSpec.DeviceID at or beyond the
// configured device count instead of stamping dp_worker->device_id with a
// value that would later index the C-side per-device scheduling arrays out
// of bounds.
func TestNewHarness_WorkerDeviceIDOutOfRange(t *testing.T) {
	cfg := Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 2,
		Devices:     []string{"port0", "port1"},
		Workers: []WorkerSpec{
			{DeviceID: 0, QueueID: 0},
			{DeviceID: 5, QueueID: 0},
		},
	}

	h, err := NewHarness(cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds topology device count")
	require.Nil(t, h)
}

// TestHandleSegmentedPacketsOnDevice_InvalidDeviceID verifies that
// HandleSegmentedPacketsOnDevice rejects a deviceID at or beyond the
// harness's registered device count instead of stamping a packet that
// would index the C-side per-device scheduling arrays out of bounds.
func TestHandleSegmentedPacketsOnDevice_InvalidDeviceID(t *testing.T) {
	cfg := Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 1,
	}

	h, err := NewHarness(cfg)
	require.NoError(t, err)
	t.Cleanup(h.Free)

	result, err := h.HandleSegmentedPacketsOnDevice(0, 5, [][]byte{{0x00}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds topology device count")
	require.Nil(t, result)
}

// TestHandleSegmentedPacketsOnDevice_InvalidWorker verifies that
// HandleSegmentedPacketsOnDevice rejects a worker index at or beyond the
// harness's registered worker count instead of indexing the C-side worker
// array out of bounds.
func TestHandleSegmentedPacketsOnDevice_InvalidWorker(t *testing.T) {
	cfg := Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 1,
	}

	h, err := NewHarness(cfg)
	require.NoError(t, err)
	t.Cleanup(h.Free)

	result, err := h.HandleSegmentedPacketsOnDevice(3, 0, [][]byte{{0x00}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds topology worker count")
	require.Nil(t, result)
}

// TestHandlePacketsOnWorker_InvalidWorker verifies that HandlePacketsOnWorker
// rejects a worker index at or beyond the harness's registered worker count
// instead of indexing the C-side worker array out of bounds.
func TestHandlePacketsOnWorker_InvalidWorker(t *testing.T) {
	cfg := Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 1,
	}

	h, err := NewHarness(cfg)
	require.NoError(t, err)
	t.Cleanup(h.Free)

	result, err := h.HandlePacketsOnWorker(3)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds topology worker count")
	require.Nil(t, result)
}

// Test_HandleSegmentedPackets_ReportsParsedOffsets verifies that a result
// reports, beside the bytes of each packet, the header offsets the parser set
// on it.
func Test_HandleSegmentedPackets_ReportsParsedOffsets(t *testing.T) {
	h, err := NewHarness(Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 1,
	})
	require.NoError(t, err)
	t.Cleanup(h.Free)
	packet := xpacket.LayersToPacket(
		t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
		},
		&layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolICMPv4,
			SrcIP:    net.ParseIP("1.2.3.4"),
			DstIP:    net.ParseIP("10.0.0.5"),
		},
		&layers.ICMPv4{
			TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
		},
	)

	result, err := h.HandleSegmentedPackets([][]byte{packet.Data()})

	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.DropDescriptors, 1)
	require.Equal(t, uint16(14), result.DropDescriptors[0].NetworkOffset)
	require.Equal(t, uint16(34), result.DropDescriptors[0].TransportOffset)
}

// Test_HandleSegmentedPacketsWithHeadroom_LeavesAskedHeadroom verifies that
// a packet enters the round with the headroom asked for it and its bytes
// intact, and that a packet without an entry keeps the default.
func Test_HandleSegmentedPacketsWithHeadroom_LeavesAskedHeadroom(t *testing.T) {
	h, err := NewHarness(Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 1,
	})
	require.NoError(t, err)
	t.Cleanup(h.Free)
	frames := make([][]byte, 3)
	for idx := range frames {
		frames[idx] = make([]byte, 60)
		frames[idx][0] = byte(0x42 + idx)
	}
	built, err := h.HandleSegmentedPackets([][]byte{frames[2]})
	require.NoError(t, err)
	require.Len(t, built.DropDescriptors, 1)

	result, err := h.HandleSegmentedPacketsWithHeadroom(
		[]uint16{0, 40},
		[][]byte{frames[0]}, [][]byte{frames[1]}, [][]byte{frames[2]},
	)

	require.NoError(t, err)
	require.Equal(t, frames, result.Drop)
	headroom := make([]uint16, 0, len(result.DropDescriptors))
	for _, descriptor := range result.DropDescriptors {
		headroom = append(headroom, descriptor.Headroom)
	}
	require.Equal(
		t, []uint16{0, 40, built.DropDescriptors[0].Headroom}, headroom,
	)
}

// Test_HandleSegmentedPacketsWithHeadroom_RejectsInvalidHeadroom verifies
// that a round is refused when the headroom asked for cannot be left.
func Test_HandleSegmentedPacketsWithHeadroom_RejectsInvalidHeadroom(t *testing.T) {
	cases := []struct {
		name     string
		headroom []uint16
		message  string
	}{
		{
			name:     "more entries than packets",
			headroom: []uint16{0, 0},
			message:  "exceeds packets length",
		},
		{
			name:     "more headroom than a packet is built with",
			headroom: []uint16{math.MaxUint16},
			message:  "failed to limit packet headroom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, err := NewHarness(Config{
				CPMemory:    uint64(datasize.MB * 32),
				DPMemory:    uint64(datasize.MB * 4),
				WorkerCount: 1,
			})
			require.NoError(t, err)
			t.Cleanup(h.Free)

			result, err := h.HandleSegmentedPacketsWithHeadroom(
				tc.headroom, [][]byte{make([]byte, 60)},
			)

			require.ErrorContains(t, err, tc.message)
			require.Nil(t, result)
		})
	}
}

// Test_HandleSegmentedPacketsWithTailroom_LeavesAskedTailroom verifies that
// a packet enters the round with the tailroom asked for it and its bytes
// intact, and that a packet without an entry gets none.
func Test_HandleSegmentedPacketsWithTailroom_LeavesAskedTailroom(t *testing.T) {
	h, err := NewHarness(Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 1,
	})
	require.NoError(t, err)
	t.Cleanup(h.Free)
	frames := make([][]byte, 3)
	for idx := range frames {
		frames[idx] = make([]byte, 60)
		frames[idx][0] = byte(0x42 + idx)
	}

	result, err := h.HandleSegmentedPacketsWithTailroom(
		[]uint16{0, 40},
		[][]byte{frames[0]}, [][]byte{frames[1]}, [][]byte{frames[2]},
	)

	require.NoError(t, err)
	require.Equal(t, frames, result.Drop)
	tailroom := make([]uint16, 0, len(result.DropDescriptors))
	for _, descriptor := range result.DropDescriptors {
		tailroom = append(tailroom, descriptor.Tailroom)
	}
	require.Equal(t, []uint16{0, 40, 0}, tailroom)
}

// Test_HandleSegmentedPacketsWithTailroom_RejectsInvalidTailroom verifies
// that a round is refused when more tailroom entries than packets are given.
func Test_HandleSegmentedPacketsWithTailroom_RejectsInvalidTailroom(t *testing.T) {
	h, err := NewHarness(Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 1,
	})
	require.NoError(t, err)
	t.Cleanup(h.Free)

	result, err := h.HandleSegmentedPacketsWithTailroom(
		[]uint16{0, 0}, [][]byte{make([]byte, 60)},
	)

	require.ErrorContains(t, err, "exceeds packets length")
	require.Nil(t, result)
}

// Test_HandleSegmentedPackets_ReclaimLostPackets_KeepsListedPackets verifies
// that a round which reclaims the packets it left on no list still returns,
// and does not free, the packets it left on a list.
func Test_HandleSegmentedPackets_ReclaimLostPackets_KeepsListedPackets(t *testing.T) {
	h, err := NewHarness(Config{
		CPMemory:           uint64(datasize.MB * 32),
		DPMemory:           uint64(datasize.MB * 4),
		WorkerCount:        1,
		ReclaimLostPackets: true,
	})
	require.NoError(t, err)
	t.Cleanup(h.Free)
	frame := make([]byte, 60)
	frame[0] = 0x42

	result, err := h.HandleSegmentedPackets([][]byte{frame})

	require.NoError(t, err)
	require.Equal(t, [][]byte{frame}, result.Drop)
}

// TestHandleSegmentedPacketsOnDevice_ForwardDeviceScopedRule verifies that
// Config.Workers assigns each worker's own device and that
// HandleSegmentedPacketsOnDevice stamps the injected packet's ingress
// device, together letting a forward rule scoped to a non-zero device
// ("port1") demux the packet to that device's egress.
//
// The assertions bracket both knobs: WorkerCounters reads dp_worker's
// device_id back to prove Config.Workers was honored, and a baseline call
// through the pre-existing HandleSegmentedPackets (which still pins every
// packet to device 0) proves the same rule cannot match without the new
// injection knob.
func TestHandleSegmentedPacketsOnDevice_ForwardDeviceScopedRule(t *testing.T) {
	cfg := Config{
		CPMemory:      uint64(datasize.MB * 64),
		DPMemory:      uint64(datasize.MB * 4),
		WorkerCount:   2,
		Devices:       []string{"port0", "port1"},
		Modules:       []string{"forward"},
		DevicesToLoad: []string{"plain"},
		Workers: []WorkerSpec{
			{DeviceID: 0, QueueID: 0},
			{DeviceID: 1, QueueID: 0},
		},
	}
	h, err := NewHarness(cfg)
	require.NoError(t, err)
	t.Cleanup(h.Free)

	shm := h.SharedMemory()
	agent, err := shm.AgentAttach("device-inject-test", 0, datasize.MB*16)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	// Confirm the Workers config threaded through to the C-side dp_worker
	// fields: without it, both workers would read back device 0.
	workerCounters, err := shm.DPConfig(0).WorkerCounters()
	require.NoError(t, err)
	require.Len(t, workerCounters, 2)
	assert.Equal(t, uint32(0), workerCounters[0].DeviceID)
	assert.Equal(t, uint32(1), workerCounters[1].DeviceID)

	backend := forward.NewBackend(h.NativeAgent(t, agent), cpconfig.WithDelivery(h.NativeDelivery(t)))
	rule := forwardshm.ForwardRule{
		Target:  "port1",
		Mode:    forwardshm.ModeOut,
		Counter: "port1_rule",
		Devices: filter.Devices{{Name: "port1"}},
	}
	moduleHandle, err := backend.Update("demux", forward.RuleSet{Compiled: []forwardshm.ForwardRule{rule}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = moduleHandle.Free() })

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: "demux",
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name:    "demux_chain",
				Modules: []ffi.ChainModuleConfig{{Type: "forward", Name: "demux"}},
			},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      "demux",
		Functions: []string{"demux"},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "dummy_out"}))

	// Port 0 has no output pipeline: the rule never targets it, so an
	// unmatched packet has nowhere to go but drop.
	_, err = cplain.UpdateDevices(agent, []ffi.DeviceConfig{
		{
			Name:  "port0",
			Input: []ffi.DevicePipelineConfig{{Name: "demux", Weight: 1}},
		},
		{
			Name:   "port1",
			Input:  []ffi.DevicePipelineConfig{{Name: "demux", Weight: 1}},
			Output: []ffi.DevicePipelineConfig{{Name: "dummy_out", Weight: 1}},
		},
	})
	require.NoError(t, err)

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("1.2.3.4"),
		DstIP:    net.ParseIP("10.0.0.5"),
	}
	icmp := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	payload := pkt.Data()

	// Baseline: the pre-existing entrypoint pins every packet to device 0,
	// so the port1-scoped rule cannot match. The packet passes through
	// unmatched and is dropped by the input entry point's no-transmit
	// policy.
	baseline, err := h.HandleSegmentedPackets([][]byte{payload})
	require.NoError(t, err)
	assert.Empty(t, baseline.Output, "a packet pinned to device 0 must not match the port1-scoped rule")
	require.Len(t, baseline.Drop, 1)

	// With the packet's ingress device set to port1 and the round run on
	// the worker that owns port1, the device-scoped rule matches and
	// redirects the packet out through port1.
	result, err := h.HandleSegmentedPacketsOnDevice(1, 1, [][]byte{payload})
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "a packet injected on port1 must match the device-scoped rule and reach output")
	assert.Empty(t, result.Drop)

	// The round ran on worker 1, so the per-rule counter lands in worker
	// 1's slot rather than worker 0's — RequireModuleCounter always reads
	// worker 0, so the module counters are read directly here instead.
	counters := shm.DPConfig(0).ModuleCounters(
		"port1", "demux", "demux", "demux_chain", "forward", "demux",
		[]string{"port1_rule"},
	)
	require.Len(t, counters, 1)
	require.GreaterOrEqual(t, len(counters[0].Values), 2)
	assert.Equal(t, []uint64{0, 0}, counters[0].Values[0], "worker 0 never ran the round")
	assert.Equal(t, []uint64{1, uint64(len(payload))}, counters[0].Values[1], "worker 1 ran the matching round")
}

// Test_NewHarness_RefusesMisalignedControlPlaneZone verifies that the
// storage bootstrap refuses dataplane memory that would misalign the
// control-plane zone, the placement every reader of the storage assumes.
func Test_NewHarness_RefusesMisalignedControlPlaneZone(t *testing.T) {
	harness, err := NewHarness(Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB*4) + 1,
		WorkerCount: 1,
	})
	if err == nil {
		harness.Free()
	}
	require.Error(t, err)
}

// greFrame returns an Ethernet frame of a TCP segment in IPv4 in GRE in
// IPv4, which a decap module of every IPv4 destination unwraps.
func greFrame(t *testing.T) []byte {
	t.Helper()
	inner := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolTCP, SrcIP: net.IPv4(10, 0, 0, 1), DstIP: net.IPv4(10, 0, 0, 2)}
	tcp := &layers.TCP{SrcPort: 12345, DstPort: 80}
	require.NoError(t, tcp.SetNetworkLayerForChecksum(inner))
	return xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x02},
			DstMAC:       net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01},
			EthernetType: layers.EthernetTypeIPv4,
		},
		&layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolGRE, SrcIP: net.IPv4(198, 51, 100, 1), DstIP: net.IPv4(192, 0, 2, 1)},
		&layers.GRE{Protocol: layers.EthernetTypeIPv4},
		inner,
		tcp,
	).Data()
}

// Test_Harness_RunRounds_RefusesChangedGeometry verifies that a run of
// rounds whose module strips a header, recycled with the payload reset
// alone, fails as invalid once a round finds the packet's geometry
// changed, gives the packet back and leaks no mbuf.
//
// A decap module of the native control plane unwraps the GRE packets the
// device dev0 takes as input.
func Test_Harness_RunRounds_RefusesChangedGeometry(t *testing.T) {
	harness, err := NewHarness(Config{
		CPMemory:      uint64(32 * datasize.MB),
		DPMemory:      uint64(datasize.MB),
		WorkerCount:   1,
		Devices:       []string{"dev0"},
		Modules:       []string{"decap"},
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	instance := harness.NativeInstance(t)
	deliver := cpconfig.WithDelivery(harness.NativeDelivery(t))
	owner, err := agent.Attach(instance, "smoke-geometry-mismatch", uint64(8*datasize.MB))
	require.NoError(t, err)
	unwrap, err := decapshm.NewConfig(owner, "unwrap", []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{unwrap}, deliver))
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "function",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain:  cpconfig.ChainConfig{Name: "chain", Modules: []cpconfig.ChainModuleConfig{{Type: "decap", Name: "unwrap"}}},
		}},
	}}, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "input", Functions: []string{"function"}},
		{Name: "output"},
	}, deliver))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:   "dev0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver))
	outstanding := harness.OutstandingMbufs()

	frames, err := harness.RunRounds(3, [][]byte{greFrame(t)}, WithPayloadReset())

	require.ErrorIs(t, err, syscall.EINVAL)
	require.Len(t, frames, 1, "the run gives the packet back")
	require.Equal(t, outstanding, harness.OutstandingMbufs(), "the run leaks no mbuf")
}
