package dataplaneut

import (
	"math"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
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
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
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

// Test_Harness_HandlePackets_ResultSurvivesNextRound verifies that the parsed
// bytes belong to the caller after the native result lists are reclaimed.
func Test_Harness_HandlePackets_ResultSurvivesNextRound(t *testing.T) {
	harness := newExecutionContextHarness(t)
	require.NoError(t, harness.InstallEmptyPipeline("drop"))
	first := xpacket.ParseEtherPacket(udpFrame())
	second := slices.Clone(first.Data())
	second[0] = 0x04

	firstResult, err := harness.HandlePackets(first)
	require.NoError(t, err)
	secondResult, err := harness.HandlePackets(xpacket.ParseEtherPacket(second))
	require.NoError(t, err)

	require.Len(t, firstResult.Drop, 1)
	require.Len(t, secondResult.Drop, 1)
	require.Equal(t, second, secondResult.Drop[0].RawData)
	require.Equal(t, first.Data(), firstResult.Drop[0].RawData)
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
	workerCounters, err := h.NativeInstance(t).WorkerCounters()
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
	h.UpdatePlainDevices(t, agent,
		cpconfig.DeviceConfig{
			Name:  "port0",
			Input: []cpconfig.DevicePipelineConfig{{Name: "demux", Weight: 1}},
		},
		cpconfig.DeviceConfig{
			Name:   "port1",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "demux", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "dummy_out", Weight: 1}},
		},
	)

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
	counters := h.ModuleCounters(
		t,
		CounterPath{
			Device:     "port1",
			Pipeline:   "demux",
			Function:   "demux",
			Chain:      "demux_chain",
			ModuleType: "forward",
			ModuleName: "demux",
		},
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
// an IPv4 header of the flags given.
//
// A decap module of every IPv4 destination unwraps it unless the header
// is fragmented.
func greFrame(t *testing.T, flags layers.IPv4Flag) []byte {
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
		&layers.IPv4{Version: 4, TTL: 64, Flags: flags, Protocol: layers.IPProtocolGRE, SrcIP: net.IPv4(198, 51, 100, 1), DstIP: net.IPv4(192, 0, 2, 1)},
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

	frames, err := harness.RunRounds(3, [][]byte{greFrame(t, 0)}, WithPayloadReset())

	require.ErrorIs(t, err, syscall.EINVAL)
	require.Len(t, frames, 1, "the run gives the packet back")
	require.Equal(t, outstanding, harness.OutstandingMbufs(), "the run leaks no mbuf")
}

// Test_Harness_RunRounds_KeepsALargePacketSet verifies that repeated rounds
// preserve packet bytes and order without leaking mbufs.
func Test_Harness_RunRounds_KeepsALargePacketSet(t *testing.T) {
	environment := newRunModuleHarness(t)
	environment.publishChains(t, nil, nil)
	frames := make([][]byte, 300)
	for idx := range frames {
		frame := udpFrame()
		// The source port tells the packets apart.
		frame[34], frame[35] = byte(idx>>8), byte(idx)
		frames[idx] = frame
	}
	outstanding := environment.harness.OutstandingMbufs()

	returned, err := environment.harness.RunRounds(4, frames)

	require.NoError(t, err)
	require.Equal(t, frames, returned, "the run gives every packet back as it was")
	require.Equal(t, outstanding, environment.harness.OutstandingMbufs(), "the run leaks no mbuf")
}

// Test_Harness_RunRounds_ReclaimsGeneratedPackets verifies that copies on
// either result list are freed while the original packets survive every round.
func Test_Harness_RunRounds_ReclaimsGeneratedPackets(t *testing.T) {
	for _, tc := range []struct {
		name         string
		dropCopies   bool
		outputCopies int
	}{
		{name: "copies on output", outputCopies: 1},
		{name: "copies on drop", dropCopies: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			environment := newMirroringRunHarness(t, tc.dropCopies)
			frames := [][]byte{udpFrame(), udpFrame()}
			frames[1][34], frames[1][35] = 0x12, 0x34
			outstanding := environment.harness.OutstandingMbufs()

			probe, err := environment.harness.HandleFramesOnDevice(0, 0, frames...)
			require.NoError(t, err)
			require.Len(t, probe.Output, tc.outputCopies*len(frames))
			require.Equal(t, 2*len(frames), len(probe.Output)+len(probe.Drop), "each packet produces a copy")

			returned, err := environment.harness.RunRounds(4, frames)

			require.NoError(t, err)
			require.Equal(t, frames, returned)
			require.Equal(t, outstanding, environment.harness.OutstandingMbufs())
		})
	}
}

// Test_Harness_Bench_ReclaimsGeneratedPackets verifies that recycling
// unpooled input packets still frees the pooled copies produced each round.
func Test_Harness_Bench_ReclaimsGeneratedPackets(t *testing.T) {
	environment := newMirroringRunHarness(t, false)
	packets := []gopacket.Packet{gopacket.NewPacket(udpFrame(), layers.LayerTypeEthernet, gopacket.Default)}
	outstanding := environment.harness.OutstandingMbufs()

	result := testing.Benchmark(func(benchmark *testing.B) {
		environment.harness.Bench(benchmark, packets)
	})

	require.NotZero(t, result.N)
	require.Equal(t, outstanding, environment.harness.OutstandingMbufs())
}

// newMirroringRunHarness returns a pipeline that copies every input packet
// to output or drop, leaving the original on drop.
func newMirroringRunHarness(t *testing.T, dropCopies bool) *runModuleHarness {
	t.Helper()
	environment := newRunModuleHarness(t)
	module, err := mirrorshm.NewConfig(environment.owner, "mirror", []mirrorshm.MirrorRule{{
		Target: "dev0", Mode: mirrorshm.ModeOut, Counter: "copies",
	}})
	require.NoError(t, err)
	modules := []*layout.CpModule{module}
	var output *cpconfig.ChainModuleConfig
	if dropCopies {
		module, err := cpconfig.NewBlackhole(environment.owner, "drop")
		require.NoError(t, err)
		modules = append(modules, module)
		output = &cpconfig.ChainModuleConfig{Type: "blackhole", Name: "drop"}
	}
	environment.publishModules(t, modules...)
	environment.publishChains(t, &cpconfig.ChainModuleConfig{Type: "mirror", Name: "mirror"}, output)
	return environment
}

// runModuleHarness is a one-worker harness with an agent attached and
// nothing published.
//
// A scenario builds its modules with the agent, then publishes the chains
// of its devices' two entries.
type runModuleHarness struct {
	harness *Harness
	owner   *agent.Agent
	option  cpconfig.UpdateOption
	devices []string
}

// newRunModuleHarness returns a one-worker harness of dev0 loading the
// module types of the module-running scenarios.
func newRunModuleHarness(t *testing.T) *runModuleHarness {
	t.Helper()
	return newRunModuleHarnessOn(t, []string{"dev0"})
}

// newRunModuleHarnessOn returns a one-worker harness of the named devices
// loading the module types of the module-running scenarios.
func newRunModuleHarnessOn(t *testing.T, devices []string) *runModuleHarness {
	t.Helper()
	harness, err := NewHarness(Config{
		CPMemory:      uint64(64 * datasize.MB),
		DPMemory:      uint64(datasize.MB),
		WorkerCount:   1,
		Devices:       devices,
		Modules:       []string{"decap", "forward", "blackhole", "mirror"},
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	owner, err := agent.Attach(harness.NativeInstance(t), "run-module", uint64(16*datasize.MB))
	require.NoError(t, err)
	return &runModuleHarness{harness: harness, owner: owner, option: cpconfig.WithDelivery(harness.NativeDelivery(t)), devices: devices}
}

// buildDecap returns a decap module of every IPv4 destination that no
// generation holds yet.
func (m *runModuleHarness) buildDecap(t *testing.T, name string) *layout.CpModule {
	t.Helper()
	config, err := decapshm.NewConfig(m.owner, name, []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")})
	require.NoError(t, err)
	return config
}

// publishModules publishes the modules at once.
func (m *runModuleHarness) publishModules(t *testing.T, modules ...*layout.CpModule) {
	t.Helper()
	require.NoError(t, cpconfig.UpdateModules(m.owner.Instance, modules, m.option))
}

// publishChains wires every device with the module of each entry's chain,
// an entry given none behind an empty pipeline.
func (m *runModuleHarness) publishChains(t *testing.T, input, output *cpconfig.ChainModuleConfig) {
	t.Helper()
	pipelines := []cpconfig.PipelineConfig{{Name: "input"}, {Name: "output"}}
	var functions []cpconfig.FunctionConfig
	for idx, module := range []*cpconfig.ChainModuleConfig{input, output} {
		if module == nil {
			continue
		}
		name := pipelines[idx].Name
		functions = append(functions, cpconfig.FunctionConfig{
			Name: name,
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain:  cpconfig.ChainConfig{Name: name, Modules: []cpconfig.ChainModuleConfig{*module}},
			}},
		})
		pipelines[idx].Functions = []string{name}
	}
	if len(functions) != 0 {
		require.NoError(t, cpconfig.UpdateFunctions(m.owner.Instance, functions, m.option))
	}
	require.NoError(t, cpconfig.UpdatePipelines(m.owner.Instance, pipelines, m.option))
	var devices []*layout.CpDevice
	for _, name := range m.devices {
		device, err := cpconfig.NewPlainDevice(m.owner, cpconfig.DeviceConfig{
			Name:   name,
			Input:  []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
		})
		require.NoError(t, err)
		devices = append(devices, device)
	}
	require.NoError(t, cpconfig.UpdateDevices(m.owner.Instance, devices, m.option))
}

// blackholeProbe publishes a blackhole module named probe, run by the
// probe handler that logs each call and passes the packets on.
func (m *runModuleHarness) blackholeProbe(t *testing.T) *layout.CpModule {
	t.Helper()
	require.NoError(t, m.harness.ProbeHandler("blackhole"))
	probe, err := cpconfig.NewBlackhole(m.owner, "probe")
	require.NoError(t, err)
	m.publishModules(t, probe)
	return probe
}

// stalledBlackholeProbe publishes a blackhole module named probe, run by
// the probe handler that logs each call and holds the packets back.
func (m *runModuleHarness) stalledBlackholeProbe(t *testing.T) *layout.CpModule {
	t.Helper()
	require.NoError(t, m.harness.ProbeStalledHandler("blackhole"))
	probe, err := cpconfig.NewBlackhole(m.owner, "probe")
	require.NoError(t, err)
	m.publishModules(t, probe)
	return probe
}

// carryingFunction returns a function of one chain carrying the module,
// both named as given.
func carryingFunction(name string, module cpconfig.ChainModuleConfig) cpconfig.FunctionConfig {
	return cpconfig.FunctionConfig{
		Name: name,
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain:  cpconfig.ChainConfig{Name: name, Modules: []cpconfig.ChainModuleConfig{module}},
		}},
	}
}

// publishedUnwrap returns a harness whose dev0 unwraps its input through
// a decap module, with the module's configuration.
func publishedUnwrap(t *testing.T) (*runModuleHarness, *layout.CpModule) {
	t.Helper()
	env := newRunModuleHarness(t)
	unwrap := env.buildDecap(t, "unwrap")
	env.publishModules(t, unwrap)
	env.publishChains(t, &cpconfig.ChainModuleConfig{Type: "decap", Name: "unwrap"}, nil)
	return env, unwrap
}

// routedToOutput returns a settled harness whose dev0 routes its input to
// its output entry, where a probed module runs.
//
// It comes with the routing module, the path of the probe and the number
// of calls the probe logged so far.
func routedToOutput(t *testing.T) (env *runModuleHarness, routes *layout.CpModule, probe CounterPath, logged int) {
	t.Helper()
	env = newRunModuleHarness(t)
	require.NoError(t, env.harness.ProbeHandler("blackhole"))
	sink, err := cpconfig.NewBlackhole(env.owner, "probe")
	require.NoError(t, err)
	routes, err = forwardshm.NewConfig(env.owner, "to-dev0", []forwardshm.ForwardRule{
		{Target: "dev0", Mode: forwardshm.ModeOut, Counter: "routed"},
	})
	require.NoError(t, err)
	env.publishModules(t, routes, sink)
	env.publishChains(
		t,
		&cpconfig.ChainModuleConfig{Type: "forward", Name: "to-dev0"},
		&cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"},
	)
	probe = CounterPath{
		Device: "dev0", Pipeline: "output", Function: "output", Chain: "output",
		ModuleType: "blackhole", ModuleName: "probe",
	}
	// A new generation fires every entry once at once; let it.
	env.harness.SetCurrentTime(time.Unix(0, int64(time.Second)))
	_, err = env.harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)
	calls, err := env.harness.HandlerCalls()
	require.NoError(t, err)
	return env, routes, probe, len(calls)
}

// requireLoggedCalls asserts how many calls the probed handlers of the
// harness logged so far.
func requireLoggedCalls(t *testing.T, harness *Harness, want int, message string) {
	t.Helper()
	calls, err := harness.HandlerCalls()
	require.NoError(t, err)
	require.Len(t, calls, want, message)
}

// publishedContext returns the context of the published generation the
// first worker runs.
func publishedContext(t *testing.T, harness *Harness) *layout.ConfigGenEctx {
	t.Helper()
	running, err := harness.WorkerExecutionContext(0)
	require.NoError(t, err)
	published := harness.NativeInstance(t).Cp.CpConfigGen.Get()
	context := unsafe.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)[0].Get()
	require.Equal(t, uintptr(unsafe.Pointer(context)), running, "the worker runs the published generation")
	return context
}

// publishedDevices returns the devices a context holds, in their order.
//
// The slots are read in place: a relative pointer copied out of the
// mapping points somewhere else.
func publishedDevices(context *layout.ConfigGenEctx) []*layout.DeviceEctx {
	slots := unsafe.Slice(context.DevicePtrs.Get(), context.DeviceCount)
	var devices []*layout.DeviceEctx
	for idx := range slots {
		if built := slots[idx].Get(); built != nil {
			devices = append(devices, built)
		}
	}
	return devices
}

// dev0Entries returns the input and output entries of the first device in
// the context.
func dev0Entries(context *layout.ConfigGenEctx) (input, output *layout.DeviceEntryEctx) {
	return deviceEntries(publishedDevices(context)[0])
}

// deviceEntries returns the input and output entries of a device.
func deviceEntries(device *layout.DeviceEctx) (input, output *layout.DeviceEntryEctx) {
	return device.InputPipelines.Get(), device.OutputPipelines.Get()
}

// moduleContexts returns the contexts of every module of an entry, in
// the order a lookup walks them: pipelines, functions, chains, modules.
//
// The slots are read in place: a relative pointer copied out of the
// mapping points somewhere else.
func moduleContexts(entry *layout.DeviceEntryEctx) []*layout.ModuleEctx {
	var modules []*layout.ModuleEctx
	pipelines := unsafe.Slice(entry.PipelinePtrs.Get(), entry.PipelineCount)
	for pipelineIdx := range pipelines {
		pipeline := pipelines[pipelineIdx].Get()
		functions := unsafe.Slice(pipeline.FunctionPtrs.Get(), pipeline.Length)
		for functionIdx := range functions {
			function := functions[functionIdx].Get()
			chains := unsafe.Slice(function.ChainPtrs.Get(), function.ChainCount)
			for chainIdx := range chains {
				chain := chains[chainIdx].Get()
				slots := unsafe.Slice(chain.ModulePtrs.Get(), chain.Length)
				for slotIdx := range slots {
					modules = append(modules, slots[slotIdx].Get())
				}
			}
		}
	}
	return modules
}

// contextsOf returns the contexts of an entry that run the module, in
// the order a lookup finds them.
func contextsOf(entry *layout.DeviceEntryEctx, module *layout.CpModule) []*layout.ModuleEctx {
	var contexts []*layout.ModuleEctx
	for _, context := range moduleContexts(entry) {
		if context.CpModule.Get() == module {
			contexts = append(contexts, context)
		}
	}
	return contexts
}

// requireCarriedOnce asserts that an entry carries the module once and
// returns the context running it.
func requireCarriedOnce(t *testing.T, entry *layout.DeviceEntryEctx, module *layout.CpModule) *layout.ModuleEctx {
	t.Helper()
	carriers := contextsOf(entry, module)
	require.Len(t, carriers, 1, "the entry carries the module once")
	return carriers[0]
}

// requireCarriedTwice asserts that an entry carries the module in two
// contexts of its own and returns the first a lookup finds.
func requireCarriedTwice(t *testing.T, entry *layout.DeviceEntryEctx, module *layout.CpModule) *layout.ModuleEctx {
	t.Helper()
	carriers := contextsOf(entry, module)
	require.Len(t, carriers, 2, "the entry carries the module twice")
	require.NotSame(t, carriers[0], carriers[1], "each carrier has a context of its own")
	return carriers[0]
}

// Sizes of the Ethernet header and of the tunnel a decap module strips:
// an IPv4 header and the GRE header following it.
const (
	ethernetHeader = 14
	ipv4GreTunnel  = 20 + 4
)

// Test_Harness_RunModule_PassesThrough_FromEitherEntry verifies that a
// module of either entry of a device gives a tunneled packet back unwrapped.
//
// A decap module unwraps the packet, and the unwrapped one is the output
// alone, with nothing dropped and nothing left allocated.
func Test_Harness_RunModule_PassesThrough_FromEitherEntry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output bool
	}{
		{name: "input entry", output: false},
		{name: "output entry", output: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRunModuleHarness(t)
			unwrap := env.buildDecap(t, "unwrap")
			env.publishModules(t, unwrap)
			chain := cpconfig.ChainModuleConfig{Type: "decap", Name: "unwrap"}
			var input, output *cpconfig.ChainModuleConfig
			if tc.output {
				output = &chain
			} else {
				input = &chain
			}
			env.publishChains(t, input, output)
			tunneled := greFrame(t, 0)
			// Unwrapping keeps the Ethernet header and what the tunnel carried.
			unwrapped := slices.Concat(tunneled[:ethernetHeader], tunneled[ethernetHeader+ipv4GreTunnel:])

			result, err := env.harness.RunModule(0, unsafe.Pointer(unwrap), tunneled)

			require.NoError(t, err)
			require.Equal(t, [][]byte{unwrapped}, result.Output)
			require.Empty(t, result.Drop)
			require.Zero(t, env.harness.OutstandingMbufs())
		})
	}
}

// Test_Harness_RunModule_DroppedPacket_IsReturnedAmongDrops verifies that
// a packet the handler refuses comes back among the drops.
//
// A decap module refuses a fragmented tunnel; the output stays empty and
// nothing is left allocated.
func Test_Harness_RunModule_DroppedPacket_IsReturnedAmongDrops(t *testing.T) {
	env, unwrap := publishedUnwrap(t)
	fragment := greFrame(t, layers.IPv4MoreFragments)

	result, err := env.harness.RunModule(0, unsafe.Pointer(unwrap), fragment)

	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{fragment}, result.Drop)
	require.Zero(t, env.harness.OutstandingMbufs())
}

// Test_Harness_RunModule_RoutedPacket_IsOutput verifies that a packet the
// handler routes into a device entry comes back as the output.
//
// The entry then holds nothing: a round before an armed deadline does
// not run it, and at the deadline it runs once over nothing.
func Test_Harness_RunModule_RoutedPacket_IsOutput(t *testing.T) {
	env, routes, probe, logged := routedToOutput(t)
	require.NoError(t, env.harness.ArmEntry(Stage{Output: true}, uint64(2*time.Second)))

	result, err := env.harness.RunModule(0, unsafe.Pointer(routes), udpFrame())

	require.NoError(t, err)
	require.Equal(t, [][]byte{udpFrame()}, result.Output)
	require.Empty(t, result.Drop)
	require.Zero(t, env.harness.OutstandingMbufs())

	// A round before the deadline finds the output entry with nothing to run.
	idle, err := env.harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)
	require.Empty(t, idle.Output, "no device entry keeps the routed packet")
	requireLoggedCalls(t, env.harness, logged, "the entry the routing queued does not run over nothing")
	RequireModuleCounter(t, env.harness, probe, "rx", 0, 0)

	// At the deadline the entry runs for its own sake, over nothing.
	env.harness.SetCurrentTime(time.Unix(0, int64(3*time.Second)))
	_, err = env.harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)
	requireLoggedCalls(t, env.harness, logged+1, "the armed deadline survives the module run")
	RequireModuleCounter(t, env.harness, probe, "rx", 0, 0)
}

// Test_Harness_RunModule_RoutedPacket_KeepsADueEntryQueued verifies that
// taking a routed packet leaves an entry a due sweep queued still queued.
//
// The next round runs it, over nothing.
func Test_Harness_RunModule_RoutedPacket_KeepsADueEntryQueued(t *testing.T) {
	env, routes, probe, logged := routedToOutput(t)
	require.NoError(t, env.harness.ArmEntry(Stage{Output: true}, uint64(time.Second)))
	require.NoError(t, env.harness.ArmDue(0))

	result, err := env.harness.RunModule(0, unsafe.Pointer(routes), udpFrame())

	require.NoError(t, err)
	require.Equal(t, [][]byte{udpFrame()}, result.Output)
	_, err = env.harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)
	requireLoggedCalls(t, env.harness, logged+1, "the sweep's queued invocation outlives the module run")
	RequireModuleCounter(t, env.harness, probe, "rx", 0, 0)
}

// routedToEntry returns a settled harness whose dev0 routes its input into
// its entry of the mode given, with the routing module.
func routedToEntry(t *testing.T, mode forwardshm.ForwardMode) (*runModuleHarness, *layout.CpModule) {
	t.Helper()
	env := newRunModuleHarness(t)
	routes, err := forwardshm.NewConfig(env.owner, "to-dev0", []forwardshm.ForwardRule{
		{Target: "dev0", Mode: mode, Counter: "routed"},
	})
	require.NoError(t, err)
	env.publishModules(t, routes)
	env.publishChains(t, &cpconfig.ChainModuleConfig{Type: "forward", Name: "to-dev0"}, nil)
	// A new generation fires every entry once at once; let it.
	env.harness.SetCurrentTime(time.Unix(0, int64(time.Second)))
	_, err = env.harness.HandleFramesOnDevice(0, 0)
	require.NoError(t, err)
	return env, routes
}

// Test_Harness_RunModule_RoutedPacket_IsChargedToNoChainAccounting verifies
// that a routed packet charges none of the accounting a chain's call fills.
//
// A chain's call charges a routed packet to the pending input or output
// of the module; the run leaves the receive, transmit, drop and both
// pending counters of the routing module at zero, for a route into an
// input entry and into an output one alike. The rule counter the module
// keeps for itself is the handler's own and does advance.
func Test_Harness_RunModule_RoutedPacket_IsChargedToNoChainAccounting(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode forwardshm.ForwardMode
	}{
		{name: "input entry", mode: forwardshm.ModeIn},
		{name: "output entry", mode: forwardshm.ModeOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, routes := routedToEntry(t, tc.mode)

			result, err := env.harness.RunModule(0, unsafe.Pointer(routes), udpFrame())

			require.NoError(t, err)
			require.Equal(t, [][]byte{udpFrame()}, result.Output)
			path := CounterPath{
				Device: "dev0", Pipeline: "input", Function: "input", Chain: "input",
				ModuleType: "forward", ModuleName: "to-dev0",
			}
			// The rule counter is the control: the route was taken.
			RequireModuleCounter(t, env.harness, path, "routed", 1, uint64(len(udpFrame())))
			for _, counter := range []string{"rx", "tx", "drop", "pending_input", "pending_output"} {
				RequireModuleCounter(t, env.harness, path, counter, 0, 0)
			}
		})
	}
}

// Test_Harness_RunModule_UnconsumedInput_IsDropped verifies that packets
// a handler leaves on its input come back among the drops.
//
// The handler runs over them once and is not called again over what it left.
func Test_Harness_RunModule_UnconsumedInput_IsDropped(t *testing.T) {
	env := newRunModuleHarness(t)
	probe := env.stalledBlackholeProbe(t)
	env.publishChains(t, &cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"}, nil)
	frames := [][]byte{udpFrame(), udpFrame()}

	result, err := env.harness.RunModule(0, unsafe.Pointer(probe), frames...)

	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, frames, result.Drop)
	require.Zero(t, env.harness.OutstandingMbufs())
	requireLoggedCalls(t, env.harness, 1, "the handler runs once, not again over what it left")
}

// Test_Harness_RunModule_CarryingEntry_IsObservableFromTheHandler verifies
// that the handler sees the entry carrying it and names none afterwards.
//
// The entry is the one a chain's call would let the handler see.
func Test_Harness_RunModule_CarryingEntry_IsObservableFromTheHandler(t *testing.T) {
	env := newRunModuleHarness(t)
	probe := env.blackholeProbe(t)
	env.publishChains(t, nil, &cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"})
	context := publishedContext(t, env.harness)
	_, output := dev0Entries(context)

	_, err := env.harness.RunModule(0, unsafe.Pointer(probe), udpFrame())

	require.NoError(t, err)
	calls, err := env.harness.HandlerCalls()
	require.NoError(t, err)
	require.Len(t, calls, 1, "the handler runs once")
	require.Equal(t, env.harness.Offset(unsafe.Pointer(output)), calls[0].Entry)
	require.Zero(t, context.CurrentEntry, "the context names no entry once the handler returns")
}

// Test_Harness_RunModule_CarriedByBothEntries_RunsUnderTheInputOne verifies
// that a module both entries of a device carry runs under the input one.
//
// The input entry is the first of the lookup order.
func Test_Harness_RunModule_CarriedByBothEntries_RunsUnderTheInputOne(t *testing.T) {
	env := newRunModuleHarness(t)
	probe := env.blackholeProbe(t)
	chain := cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"}
	env.publishChains(t, &chain, &chain)
	input, output := dev0Entries(publishedContext(t, env.harness))
	first := requireCarriedOnce(t, input, probe)
	second := requireCarriedOnce(t, output, probe)
	require.NotSame(t, first, second, "each entry carries the module in a context of its own")

	_, err := env.harness.RunModule(0, unsafe.Pointer(probe), udpFrame())

	require.NoError(t, err)
	calls, err := env.harness.HandlerCalls()
	require.NoError(t, err)
	require.Len(t, calls, 1, "the handler runs once")
	require.Equal(t, env.harness.Offset(unsafe.Pointer(input)), calls[0].Entry)
}

// Test_Harness_RunModule_CarriedByTwoChains_RunsInTheFirstOne verifies that
// a module two chains of a function carry runs in the first chain's context.
func Test_Harness_RunModule_CarriedByTwoChains_RunsInTheFirstOne(t *testing.T) {
	env := newRunModuleHarness(t)
	probe := env.blackholeProbe(t)
	env.publishChains(t, &cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"}, nil)
	// The input function is published again with a second chain carrying it.
	carries := cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"}
	require.NoError(t, cpconfig.UpdateFunctions(env.owner.Instance, []cpconfig.FunctionConfig{{
		Name: "input",
		Chains: []cpconfig.FunctionChainConfig{
			{Weight: 1, Chain: cpconfig.ChainConfig{Name: "first", Modules: []cpconfig.ChainModuleConfig{carries}}},
			{Weight: 1, Chain: cpconfig.ChainConfig{Name: "second", Modules: []cpconfig.ChainModuleConfig{carries}}},
		},
	}}, env.option))
	input, _ := dev0Entries(publishedContext(t, env.harness))
	first := requireCarriedTwice(t, input, probe)

	_, err := env.harness.RunModule(0, unsafe.Pointer(probe), udpFrame())

	require.NoError(t, err)
	calls, err := env.harness.HandlerCalls()
	require.NoError(t, err)
	require.Len(t, calls, 1, "the handler runs once")
	require.Equal(t, env.harness.Offset(unsafe.Pointer(first)), calls[0].ModuleEctx, "the first chain's context runs")
}

// Test_Harness_RunModule_CarriedByTwoPipelines_RunsInTheFirstOne verifies
// that a module two pipelines of an entry carry runs in the first one.
func Test_Harness_RunModule_CarriedByTwoPipelines_RunsInTheFirstOne(t *testing.T) {
	env := newRunModuleHarness(t)
	probe := env.blackholeProbe(t)
	carries := cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"}
	env.publishChains(t, &carries, nil)
	// A second pipeline joins the input of dev0, through a function carrying it.
	require.NoError(t, cpconfig.UpdateFunctions(env.owner.Instance, []cpconfig.FunctionConfig{carryingFunction("second", carries)}, env.option))
	require.NoError(t, cpconfig.UpdatePipelines(env.owner.Instance, []cpconfig.PipelineConfig{{Name: "second", Functions: []string{"second"}}}, env.option))
	device, err := cpconfig.NewPlainDevice(env.owner, cpconfig.DeviceConfig{
		Name:   "dev0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}, {Name: "second", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(env.owner.Instance, []*layout.CpDevice{device}, env.option))
	input, _ := dev0Entries(publishedContext(t, env.harness))
	first := requireCarriedTwice(t, input, probe)

	_, err = env.harness.RunModule(0, unsafe.Pointer(probe), udpFrame())

	require.NoError(t, err)
	calls, err := env.harness.HandlerCalls()
	require.NoError(t, err)
	require.Len(t, calls, 1, "the handler runs once")
	require.Equal(t, env.harness.Offset(unsafe.Pointer(first)), calls[0].ModuleEctx, "the first pipeline's context runs")
}

// Test_Harness_RunModule_CarriedByTwoFunctions_RunsInTheFirstOne verifies
// that a module two functions of a pipeline carry runs in the first one.
func Test_Harness_RunModule_CarriedByTwoFunctions_RunsInTheFirstOne(t *testing.T) {
	env := newRunModuleHarness(t)
	probe := env.blackholeProbe(t)
	carries := cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"}
	env.publishChains(t, &carries, nil)
	// The input pipeline is published again with a second function carrying it.
	require.NoError(t, cpconfig.UpdateFunctions(env.owner.Instance, []cpconfig.FunctionConfig{carryingFunction("second", carries)}, env.option))
	require.NoError(t, cpconfig.UpdatePipelines(env.owner.Instance, []cpconfig.PipelineConfig{{Name: "input", Functions: []string{"input", "second"}}}, env.option))
	input, _ := dev0Entries(publishedContext(t, env.harness))
	first := requireCarriedTwice(t, input, probe)

	_, err := env.harness.RunModule(0, unsafe.Pointer(probe), udpFrame())

	require.NoError(t, err)
	calls, err := env.harness.HandlerCalls()
	require.NoError(t, err)
	require.Len(t, calls, 1, "the handler runs once")
	require.Equal(t, env.harness.Offset(unsafe.Pointer(first)), calls[0].ModuleEctx, "the first function's context runs")
}

// Test_Harness_RunModule_CarriedByTwoDevices_RunsUnderTheFirstOne verifies
// that a module two devices carry runs under the first one's entry.
func Test_Harness_RunModule_CarriedByTwoDevices_RunsUnderTheFirstOne(t *testing.T) {
	env := newRunModuleHarnessOn(t, []string{"dev0", "dev1"})
	probe := env.blackholeProbe(t)
	env.publishChains(t, &cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"}, nil)
	devices := publishedDevices(publishedContext(t, env.harness))
	require.Len(t, devices, 2, "both devices are published")
	input, _ := deviceEntries(devices[0])
	latter, _ := deviceEntries(devices[1])
	first := requireCarriedOnce(t, input, probe)
	second := requireCarriedOnce(t, latter, probe)
	require.NotSame(t, first, second, "each device carries the module in a context of its own")

	_, err := env.harness.RunModule(0, unsafe.Pointer(probe), udpFrame())

	require.NoError(t, err)
	calls, err := env.harness.HandlerCalls()
	require.NoError(t, err)
	require.Len(t, calls, 1, "the handler runs once")
	require.Equal(t, env.harness.Offset(unsafe.Pointer(input)), calls[0].Entry, "the first device's entry carries the run")
}

// Test_Harness_RunModule_DeviceOrder_OutranksEntryOrder verifies that the
// first device's output carries the run over the second device's input.
//
// A module is carried by the output entry of the first device and by the
// input entry of the second, so the device order and the entry order name
// different carriers.
func Test_Harness_RunModule_DeviceOrder_OutranksEntryOrder(t *testing.T) {
	env := newRunModuleHarnessOn(t, []string{"dev0", "dev1"})
	probe := env.blackholeProbe(t)
	carries := cpconfig.ChainModuleConfig{Type: "blackhole", Name: "probe"}
	env.publishChains(t, nil, &carries)
	// Both devices are published again, each with the module on one entry.
	require.NoError(t, cpconfig.UpdateFunctions(env.owner.Instance, []cpconfig.FunctionConfig{carryingFunction("input", carries)}, env.option))
	require.NoError(t, cpconfig.UpdatePipelines(env.owner.Instance, []cpconfig.PipelineConfig{{Name: "input", Functions: []string{"input"}}, {Name: "none"}}, env.option))
	dev0, err := cpconfig.NewPlainDevice(env.owner, cpconfig.DeviceConfig{
		Name:   "dev0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "none", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	require.NoError(t, err)
	dev1, err := cpconfig.NewPlainDevice(env.owner, cpconfig.DeviceConfig{
		Name:   "dev1",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "input", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "none", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(env.owner.Instance, []*layout.CpDevice{dev0, dev1}, env.option))
	devices := publishedDevices(publishedContext(t, env.harness))
	require.Len(t, devices, 2, "both devices are published")
	firstInput, firstOutput := deviceEntries(devices[0])
	secondInput, secondOutput := deviceEntries(devices[1])
	require.Empty(t, contextsOf(firstInput, probe), "the first device carries the module in its output alone")
	require.Len(t, contextsOf(firstOutput, probe), 1)
	require.Len(t, contextsOf(secondInput, probe), 1, "the second device carries the module in its input alone")
	require.Empty(t, contextsOf(secondOutput, probe))

	_, err = env.harness.RunModule(0, unsafe.Pointer(probe), udpFrame())

	require.NoError(t, err)
	calls, err := env.harness.HandlerCalls()
	require.NoError(t, err)
	require.Len(t, calls, 1, "the handler runs once")
	require.Equal(t, env.harness.Offset(unsafe.Pointer(firstOutput)), calls[0].Entry, "the first device's output carries the run")
}

// Test_Harness_RunModule_WaitsForTheRoundLock verifies that the call
// takes the harness round lock.
//
// A lock held by the caller holds the call off until it is released.
func Test_Harness_RunModule_WaitsForTheRoundLock(t *testing.T) {
	env, unwrap := publishedUnwrap(t)
	tunneled := greFrame(t, 0)
	env.harness.holdRoundLock()

	type outcome struct {
		result *FrameResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := env.harness.RunModule(0, unsafe.Pointer(unwrap), tunneled)
		done <- outcome{result: result, err: err}
	}()

	select {
	case got := <-done:
		t.Fatalf("the call completed while the harness round lock is held: %v", got.err)
	case <-time.After(50 * time.Millisecond):
	}
	env.harness.releaseRoundLock()

	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Len(t, got.result.Output, 1, "the call completes once the lock is released")
	case <-time.After(10 * time.Second):
		t.Fatal("the call did not complete once the harness round lock was released")
	}
}

// Test_Harness_RunModule_EndsAnOpenStageSequence verifies that a call
// whose frames were built ends an open stage sequence, as a round does.
//
// A refusal ends it too, while a frame that cannot be built fails the call
// before it runs and leaves the sequence open.
func Test_Harness_RunModule_EndsAnOpenStageSequence(t *testing.T) {
	env, unwrap := publishedUnwrap(t)

	require.NoError(t, env.harness.BeginRound(0))
	_, err := env.harness.RunModule(0, unsafe.Pointer(unwrap), udpFrame())
	require.NoError(t, err)
	_, err = env.harness.RunStage(Stage{Output: true}, udpFrame())
	require.Error(t, err, "the call prepared a round, which ends the open sequence")

	require.NoError(t, env.harness.BeginRound(0))
	_, err = env.harness.RunModule(0, unsafe.Pointer(unwrap), []byte{1})
	require.Error(t, err, "a frame that does not parse fails the call before it runs")
	result, err := env.harness.RunStage(Stage{Output: true}, udpFrame())
	require.NoError(t, err, "the open sequence survives a call that failed before it ran")
	require.Len(t, result.Output, 1)

	require.NoError(t, env.harness.BeginRound(0))
	_, err = env.harness.RunModule(0, nil, udpFrame())
	require.ErrorIs(t, err, syscall.ENOENT)
	_, err = env.harness.RunStage(Stage{Output: true}, udpFrame())
	require.Error(t, err, "a refusal prepared a round too, ending the open sequence")
}

// Test_Harness_RunModule_DoesNotAdvanceChainAccounting verifies that the
// packets and bytes a pipeline round charged a module stay as they were.
//
// A packet the handler passes and one it refuses, through the module run,
// are charged to none of its receive, transmit and drop accounting.
func Test_Harness_RunModule_DoesNotAdvanceChainAccounting(t *testing.T) {
	env, unwrap := publishedUnwrap(t)
	tunneled := greFrame(t, 0)
	_, err := env.harness.HandleFramesOnDevice(0, 0, tunneled)
	require.NoError(t, err)
	for _, frame := range [][]byte{tunneled, greFrame(t, layers.IPv4MoreFragments)} {
		_, err = env.harness.RunModule(0, unsafe.Pointer(unwrap), frame)
		require.NoError(t, err)
	}
	path := CounterPath{
		Device: "dev0", Pipeline: "input", Function: "input", Chain: "input",
		ModuleType: "decap", ModuleName: "unwrap",
	}

	for _, tc := range []struct {
		name    string
		counter string
		packets uint64
		bytes   uint64
	}{
		{name: "receive", counter: "rx", packets: 1, bytes: uint64(len(tunneled))},
		{name: "transmit", counter: "tx", packets: 1, bytes: uint64(len(tunneled) - ipv4GreTunnel)},
		{name: "drops", counter: "drop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			RequireModuleCounter(t, env.harness, path, tc.counter, tc.packets, tc.bytes)
		})
	}
}

// Test_Harness_RunModule_UncarriedModule_IsRefused verifies that a module
// no active chain carries is refused with ENOENT and its frames freed.
//
// So for a nil address, a built module no generation holds, a published
// module no chain names and, on a harness with no generation, a built
// module alike; a refusal leaves the harness free for a round.
func Test_Harness_RunModule_UncarriedModule_IsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		module func(t *testing.T) (*Harness, unsafe.Pointer)
	}{
		{
			name: "nil address on a published generation",
			module: func(t *testing.T) (*Harness, unsafe.Pointer) {
				env, _ := publishedUnwrap(t)
				return env.harness, nil
			},
		},
		{
			name: "built module no generation holds",
			module: func(t *testing.T) (*Harness, unsafe.Pointer) {
				env, _ := publishedUnwrap(t)
				return env.harness, unsafe.Pointer(env.buildDecap(t, "idle"))
			},
		},
		{
			name: "published module no chain names",
			module: func(t *testing.T) (*Harness, unsafe.Pointer) {
				env, _ := publishedUnwrap(t)
				idle := env.buildDecap(t, "idle")
				env.publishModules(t, idle)
				return env.harness, unsafe.Pointer(idle)
			},
		},
		{
			name: "built module on a harness with no generation",
			module: func(t *testing.T) (*Harness, unsafe.Pointer) {
				env := newRunModuleHarness(t)
				return env.harness, unsafe.Pointer(env.buildDecap(t, "idle"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, module := tc.module(t)

			result, err := harness.RunModule(0, module, udpFrame())

			require.ErrorIs(t, err, syscall.ENOENT)
			require.Nil(t, result)
			require.Zero(t, harness.OutstandingMbufs(), "the refused frames are freed")
			// A refusal leaves the harness free for a round.
			roundDone := make(chan error, 1)
			go func() {
				_, roundErr := harness.HandleFramesOnDevice(0, 0)
				roundDone <- roundErr
			}()
			select {
			case roundErr := <-roundDone:
				require.NoError(t, roundErr)
			case <-time.After(10 * time.Second):
				t.Fatal("a refused call left the harness round lock held")
			}
		})
	}
}

// Test_Harness_RunModule_OutOfRangeWorker_IsRefused verifies that a
// worker the topology lacks is refused before any frame is built.
func Test_Harness_RunModule_OutOfRangeWorker_IsRefused(t *testing.T) {
	env, unwrap := publishedUnwrap(t)

	_, err := env.harness.RunModule(1, unsafe.Pointer(unwrap), udpFrame())

	require.ErrorIs(t, err, ErrInvalidArgument)
	require.Zero(t, env.harness.OutstandingMbufs())
}
