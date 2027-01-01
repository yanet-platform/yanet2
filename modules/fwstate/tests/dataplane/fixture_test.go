package fwstate_test

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xerror"
	nativeagent "github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm/fwstatemaptest"
)

const (
	frameSize        = fwstatemapshm.SyncFrameSize
	syncRecordSize   = fwstatemapshm.StashRecordSize
	stashDefaultSize = fwstatemapshm.DefaultStashSize
	recordApplied    = fwstatemapshm.StashRecordApplied
	recordSuppressed = fwstatemapshm.StashRecordSuppressed

	// syncInternalPacketFlag marks a local emission for downstream
	// pass-through.
	syncInternalPacketFlag = uint16(1 << layout.PacketFlagFwstateSyncInternal)
)

type fwstateFixture struct {
	Testing   *testing.T
	Harness   *nativetest.Dataplane
	Agent     *nativeagent.Agent
	Maps      [2]*fwstatemapshm.Map
	Configs   []*testConfig
	Published bool
}

type testConfig struct {
	Fixture      *fwstateFixture
	Name         string
	Sync         fwstateshm.SyncConfig
	ReceiverOnly bool
	Devices      []uint16
}

type workerRef struct {
	Fixture *fwstateFixture
	Index   int
}
type localEvent struct{ frame []byte }

// newHarnessAgent returns a real two-worker harness and its attached agent.
func newHarnessAgent(t *testing.T) (*nativetest.Dataplane, *nativeagent.Agent) {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		DPMemory:    uint64(4 * datasize.MB),
		Workers:     2,
		Devices:     []string{"port0", "port1", "port2"},
		Modules:     []string{"fwstate", "fwstate_receive"},
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6"},
	},
	)
	agent := harness.AttachAgent(t, "fwstate-test", uint64(64*datasize.MB))
	return harness, agent
}

// newFWStateFixture owns published family maps and lazily installs final
// configs.
func newFWStateFixture(t *testing.T, stashSize uint64) *testConfig {
	t.Helper()
	harness, agent := newHarnessAgent(t)
	fixture := &fwstateFixture{Testing: t, Harness: harness, Agent: agent}
	require.NoError(t, harness.SetTime(time.Unix(1, 0)))
	for idx, kind := range []fwstatemapshm.Kind{fwstatemapshm.KindV4, fwstatemapshm.KindV6} {
		object, err := fwstatemapshm.NewMap(agent, "fw-"+kind.String(), kind, fwstatemapshm.Config{
			IndexSize: 1024, ExtraBucketCount: 64,
			WorkerCount: 2, StashSize: stashSize,
		})
		require.NoError(t, err)
		require.NoError(t, cpconfig.UpdateObjects(agent.Instance, []*layout.CpObject{object.Object()}, fixture.deliver()))
		fixture.Maps[idx] = object
	}
	config := &testConfig{Fixture: fixture, Name: "test", Devices: []uint16{0, 1}, Sync: fwstateshm.SyncConfig{
		Endpoints: []fwstateshm.SyncEndpoint{{
			SrcAddr: netip.MustParseAddr("fd00::1").As16(),
			DstAddr: netip.MustParseAddr("ff02::1").As16(),
			Port:    9999,
		}},
		Listeners: []fwstateshm.SyncListenEndpoint{{
			DstAddr: netip.MustParseAddr("ff02::1").As16(),
			Port:    9999,
		}},
		TcpSynAck: 120e9, TcpSyn: 120e9, TcpFin: 120e9, Tcp: 120e9, Udp: 30e9, Default: 16e9,
	}}
	fixture.Configs = append(fixture.Configs, config)
	return config
}

// deliver returns the option that hands a publication to the harness's
// workers.
func (m *fwstateFixture) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Harness.Deliver)
}

// Publish installs each placement as an output entry using production builders.
func (m *fwstateFixture) Publish() {
	if m.Published {
		return
	}
	m.Published = true
	require.NoError(m.Testing, m.Harness.UpdatePipeline(cpconfig.PipelineConfig{Name: "empty"}))
	require.NoError(m.Testing, m.Harness.UpdatePipeline(cpconfig.PipelineConfig{Name: "empty-out"}))
	devices := make([]cpconfig.DeviceConfig, 3)
	for idx := range devices {
		devices[idx] = cpconfig.DeviceConfig{Name: fmt.Sprintf("port%d", idx), Input: []cpconfig.DevicePipelineConfig{{Name: "empty", Weight: 1}}}
	}
	for _, config := range m.Configs {
		local, remote := config.Sync, config.Sync
		local.Listeners = nil
		remote.Endpoints = nil
		receiver, err := fwstateshm.NewReceiver(m.Agent, config.Name, &remote, m.Maps[0].Name(), m.Maps[1].Name())
		require.NoError(m.Testing, err)
		module, err := fwstateshm.NewModule(m.Agent, config.Name, &local, m.Maps[0].Name(), m.Maps[1].Name())
		require.NoError(m.Testing, err)
		require.NoError(m.Testing, cpconfig.UpdateModules(m.Agent.Instance, []*layout.CpModule{receiver, module}, m.deliver()))
		chain := []cpconfig.ChainModuleConfig{{Type: "fwstate-receive", Name: config.Name}, {Type: "fwstate", Name: config.Name}}
		if config.ReceiverOnly {
			chain = chain[:1]
		}
		require.NoError(m.Testing, m.Harness.UpdateFunction(cpconfig.FunctionConfig{
			Name: config.Name,
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name:    config.Name,
					Modules: chain,
				},
			}},
		},
		),
		)
		require.NoError(m.Testing, m.Harness.UpdatePipeline(cpconfig.PipelineConfig{Name: config.Name, Functions: []string{config.Name}}))
		for _, device := range config.Devices {
			devices[device].Output = []cpconfig.DevicePipelineConfig{{Name: config.Name, Weight: 1}}
		}
	}
	for idx := range devices {
		if len(devices[idx].Output) == 0 {
			devices[idx].Output = []cpconfig.DevicePipelineConfig{{Name: "empty-out", Weight: 1}}
		}
	}
	m.Harness.UpdatePlainDevices(m.Testing, m.Agent, devices...)
}

// Worker identifies an actual worker owned by this fixture.
func (m *testConfig) Worker(index int) workerRef { return workerRef{m.Fixture, index} }

func (m *fwstateFixture) now() uint64 {
	m.Testing.Helper()
	now, ok := m.Harness.Instance().CurrentTime()
	require.True(m.Testing, ok, "workers must have published their time")
	return now
}

func (m *fwstateFixture) advanceTime(elapsed time.Duration) {
	m.Testing.Helper()
	require.NoError(m.Testing, m.Harness.SetTime(time.Unix(0, int64(m.now())).Add(elapsed)))
}

// nextRound advances deterministic time and opens a real worker iteration.
func nextRound(worker workerRef) {
	worker.Fixture.Publish()
	worker.Fixture.advanceTime(time.Nanosecond)
	require.NoError(worker.Fixture.Testing, worker.Fixture.Harness.BeginRound(worker.Index))
}

// stashEvents appends local records to the real published family maps.
func stashEvents(config *testConfig, worker workerRef, events ...localEvent) int {
	workers, err := config.Fixture.Harness.Instance().WorkerCounters()
	require.NoError(config.Fixture.Testing, err)
	iteration := workers[worker.Index].Iterations
	for _, event := range events {
		idx := 0
		if event.frame[unsafe.Offsetof(layout.FwStateSyncFrame{}.AddrType)] == byte(layout.FwStateAddrTypeIp6) {
			idx = 1
		}
		require.NoError(config.Fixture.Testing, fwstatemaptest.AppendLocalEvents(config.Fixture.Maps[idx], uint16(worker.Index), iteration, event.frame))
	}
	return len(events)
}

// runConfig executes the config's first published output placement.
func runConfig(config *testConfig, worker workerRef, flagged bool, packets ...gopacket.Packet) *nativetest.RoundResult {
	return runConfigPlacement(config, worker, 0, flagged, packets...)
}

// runConfigPlacement chooses a real device placement within the current round.
func runConfigPlacement(config *testConfig, worker workerRef, context uint16, flagged bool, packets ...gopacket.Packet) *nativetest.RoundResult {
	data := make([][]byte, len(packets))
	for idx := range packets {
		data[idx] = packets[idx].Data()
	}
	flags := uint16(0)
	if flagged {
		flags = syncInternalPacketFlag
	}
	result, err := config.Fixture.Harness.RunOpenStage(nativetest.Stage{
		Worker: worker.Index, Device: config.Devices[context],
		Output: true, PacketFlags: flags,
	}, data...,
	)
	require.NoError(config.Fixture.Testing, err)
	require.Zero(config.Fixture.Testing, result.OutstandingMbufs)
	return result
}

// fwstateHandleLocalEvents applies local records in a fresh worker round.
func fwstateHandleLocalEvents(config *testConfig, packets ...gopacket.Packet) (*nativetest.RoundResult, error) {
	worker := config.Worker(0)
	nextRound(worker)
	for _, packet := range packets {
		stashEvents(config, worker, localEvent{syncFrameOf(packet)})
	}
	return runConfig(config, worker, false), nil
}

// fwstateHandleWirePackets delivers ordinary packets in a fresh round.
func fwstateHandleWirePackets(config *testConfig, packets ...gopacket.Packet) (*nativetest.RoundResult, error) {
	worker := config.Worker(0)
	nextRound(worker)
	return runConfig(config, worker, false, packets...), nil
}

// fwstateHandleFlaggedPackets delivers emissions already marked as local.
func fwstateHandleFlaggedPackets(config *testConfig, packets ...gopacket.Packet) (*nativetest.RoundResult, error) {
	worker := config.Worker(0)
	nextRound(worker)
	return runConfig(config, worker, true, packets...), nil
}

// SetSyncSuppressTimeout selects the suppression window before publication.
func SetSyncSuppressTimeout(config *testConfig, timeout uint64) {
	config.Sync.SyncSuppressTimeout = timeout
}

// ClearSyncDestination disables every endpoint and listener before
// publication.
func ClearSyncDestination(config *testConfig) {
	config.Sync.Endpoints = nil
	config.Sync.Listeners = nil
}

// SetSyncUnicastListener replaces the listeners with one unicast
// destination before publication.
func SetSyncUnicastListener(config *testConfig) {
	config.Sync.Listeners = []fwstateshm.SyncListenEndpoint{{
		DstAddr: netip.MustParseAddr("2001:db8::5").As16(),
		Port:    9998,
	}}
}

// SetSyncManyEndpoints replaces the endpoints with count unicast ones
// before publication, for exercising lists beyond any former bound.
func SetSyncManyEndpoints(config *testConfig, count int) {
	endpoints := make([]fwstateshm.SyncEndpoint, 0, count+1)
	endpoints = append(endpoints, fwstateshm.SyncEndpoint{
		SrcAddr: netip.MustParseAddr("fd00::1").As16(),
		DstAddr: netip.MustParseAddr("ff02::1").As16(),
		Port:    9999,
	})
	for idx := range count {
		endpoints = append(endpoints, fwstateshm.SyncEndpoint{
			SrcAddr: netip.MustParseAddr("fd00::1").As16(),
			DstAddr: netip.MustParseAddr("2001:db8::1").As16(),
			Port:    uint16(10000 + idx),
		})
	}
	config.Sync.Endpoints = endpoints
}

// SetSyncUnicastDestination enables the unicast endpoint in addition to the
// configured ones before publication.
func SetSyncUnicastDestination(config *testConfig) {
	config.Sync.Endpoints = append(config.Sync.Endpoints, fwstateshm.SyncEndpoint{
		SrcAddr: netip.MustParseAddr("fd00::1").As16(),
		DstAddr: netip.MustParseAddr("2001:db8::3").As16(),
		Port:    10000,
	})
}

// SetSyncTCPTimeouts makes established and closing deadlines distinguishable.
func SetSyncTCPTimeouts(config *testConfig, established, closing uint64) {
	config.Sync.Tcp = established
	config.Sync.TcpFin = closing
}

// SetSyncMTU selects the packet batching limit before publication.
func SetSyncMTU(config *testConfig, mtu uint16) { config.Sync.SyncMTU = mtu }

// fwstateSiblingModuleConfig adds an independently configured real placement.
func fwstateSiblingModuleConfig(first *testConfig, name string) *testConfig {
	second := &testConfig{Fixture: first.Fixture, Name: name, Sync: first.Sync, Devices: []uint16{2}}
	ClearSyncDestination(second)
	SetSyncUnicastDestination(second)
	first.Fixture.Configs = append(first.Fixture.Configs, second)
	return second
}

// emitterPosition locates the config's emitting module on its first device.
func emitterPosition(config *testConfig) zone.ModulePosition {
	return zone.ModulePosition{
		Device:     fmt.Sprintf("port%d", config.Devices[0]),
		Pipeline:   config.Name,
		Function:   config.Name,
		Chain:      config.Name,
		ModuleType: "fwstate",
		ModuleName: config.Name,
	}
}

// moduleCounter sums the config's real placement and worker counter storages.
func moduleCounter(config *testConfig, name string) uint64 {
	var total uint64
	kinds := []string{"fwstate-receive", "fwstate"}
	if name == "fwstate_passthrough" {
		kinds = kinds[:1]
	}
	for _, kind := range kinds {
		for _, device := range config.Devices {
			counters := config.Fixture.Harness.ModuleCounters(
				config.Fixture.Testing,
				zone.ModulePosition{
					Device:     fmt.Sprintf("port%d", device),
					Pipeline:   config.Name,
					Function:   config.Name,
					Chain:      config.Name,
					ModuleType: kind,
					ModuleName: config.Name,
				},
				[]string{name},
			)
			require.Len(config.Fixture.Testing, counters, 1)
			for _, values := range counters[0].Values {
				total += values[0]
			}
		}
	}
	return total
}

// familyMap selects the actual object owning the requested address family.
func familyMap(config *testConfig, isIPv6 bool) *fwstatemapshm.Map {
	if isIPv6 {
		return config.Fixture.Maps[1]
	}
	return config.Fixture.Maps[0]
}

// GetStateValue reads the current entry and actual deadline from its owner.
func GetStateValue(config *testConfig, protocol layers.IPProtocol, sourcePort, destinationPort uint16, source, destination string) fwstatemaptest.StateLookup {
	sourceAddress := netip.MustParseAddr(source)
	key := fwstatemapshm.StateKey{
		Proto: uint32(protocol), SrcPort: uint32(sourcePort), DstPort: uint32(destinationPort),
		SrcAddr: sourceAddress.AsSlice(), DstAddr: netip.MustParseAddr(destination).AsSlice(),
	}
	return xerror.Unwrap(fwstatemaptest.LookupState(familyMap(config, sourceAddress.Is6()), key))
}

// CheckStateExists keeps expired entries visible until their layer is
// reclaimed.
func CheckStateExists(config *testConfig, protocol layers.IPProtocol, sourcePort, destinationPort uint16, source, destination string) bool {
	return GetStateValue(config, protocol, sourcePort, destinationPort, source, destination).Found
}

// GetStateDeadline reads the actual table deadline across all current layers.
func GetStateDeadline(config *testConfig, protocol layers.IPProtocol, sourcePort, destinationPort uint16, source, destination string) uint64 {
	return GetStateValue(config, protocol, sourcePort, destinationPort, source, destination).Deadline
}

// InsertNewLayer rotates both real maps without replacing their stashes.
func InsertNewLayer(config *testConfig) {
	for _, object := range config.Fixture.Maps {
		require.NoError(config.Fixture.Testing, object.InsertLayer(1024, 64, 2))
	}
}

// GetLayerCount counts current layers on both real maps.
func GetLayerCount(config *testConfig) (uint32, uint32) {
	return config.Fixture.Maps[0].Stats().LayerCount, config.Fixture.Maps[1].Stats().LayerCount
}

// TrimStaleLayers retires expired tails while the fixture has no active
// readers.
func TrimStaleLayers(config *testConfig, now uint64) {
	for _, object := range config.Fixture.Maps {
		object.UnlinkStaleLayers(now)
		object.FreeStaleLayers()
	}
}

// stashSlotCount reads the real worker slot's current record count.
func stashSlotCount(config *testConfig, isIPv6 bool, worker uint16) int {
	return len(xerror.Unwrap(familyMap(config, isIPv6).StashRecords(worker)))
}

// stashRecordStatus reads a copied record of the object.
func stashRecordStatus(config *testConfig, isIPv6 bool, worker uint16, index int) uint8 {
	return xerror.Unwrap(familyMap(config, isIPv6).StashRecords(worker))[index].Status
}

// stashSlotAddr observes allocation alignment without permitting mutation.
func stashSlotAddr(config *testConfig, isIPv6 bool, worker uint16) uintptr {
	return xerror.Unwrap(familyMap(config, isIPv6).StashLayout(worker)).SlotAddress
}

// stashRecordsAddr observes the actual independent worker record allocation.
func stashRecordsAddr(config *testConfig, isIPv6 bool, worker uint16) uintptr {
	return xerror.Unwrap(familyMap(config, isIPv6).StashLayout(worker)).RecordsAddress
}

// limitPool bounds the number of simultaneous allocations from the pool.
func limitPool(worker workerRef, extra uint32) {
	require.NoError(worker.Fixture.Testing, worker.Fixture.Harness.SetAllocationBudget(int(extra)))
}

// unlimitPool restores ordinary pool capacity.
func unlimitPool(worker workerRef) {
	require.NoError(worker.Fixture.Testing, worker.Fixture.Harness.SetAllocationBudget(-1))
}

type SyncFrameOption func([]byte)

// WithFrameFlags specifies both direction nibbles in their wire byte.
func WithFrameFlags(flags uint8) SyncFrameOption { return func(frame []byte) { frame[14] = flags } }

// WithFrameFib selects the state event's packet counter direction.
func WithFrameFib(direction uint8) SyncFrameOption {
	return func(frame []byte) { frame[12] = direction }
}

// createSyncFrame returns the fixed wire layout consumed by local stash
// records.
func createSyncFrame(protocol layers.IPProtocol, family uint8, sourcePort, destinationPort uint16, destination, source []byte, options ...SyncFrameOption) []byte {
	frame := make([]byte, frameSize)
	binary.NativeEndian.PutUint16(frame[8:10], destinationPort)
	binary.NativeEndian.PutUint16(frame[10:12], sourcePort)
	frame[13] = uint8(protocol)
	frame[15] = family
	copy(frame[16:32], destination)
	copy(frame[32:48], source)
	for _, option := range options {
		option(frame)
	}
	return frame
}

// syncFrameOf copies the local event carried by a serialized packet fixture.
func syncFrameOf(packet gopacket.Packet) []byte {
	return append([]byte(nil), packet.Layer(layers.LayerTypeUDP).(*layers.UDP).Payload[:frameSize]...)
}

// v6Event distinguishes IPv6 TCP state records by their source port.
func v6Event(sourcePort uint16) localEvent {
	return localEvent{createSyncFrame(layers.IPProtocolTCP, 6, sourcePort, 80, net.ParseIP("2001:db8::2"), net.ParseIP("2001:db8::1"))}
}

// v4Event distinguishes IPv4 UDP state records by their source port.
func v4Event(sourcePort uint16) localEvent {
	return localEvent{createSyncFrame(layers.IPProtocolUDP, 4, sourcePort, 53, nil, nil)}
}

// syncPayload copies endpoint and frame bytes from an emitted packet.
func syncPayload(raw []byte) (net.IP, uint16, []byte) {
	packet := gopacket.NewPacket(raw, layers.LayerTypeEthernet, gopacket.Default)
	network := packet.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
	transport := packet.Layer(layers.LayerTypeUDP).(*layers.UDP)
	return network.DstIP, uint16(transport.DstPort), append([]byte(nil), transport.Payload...)
}
