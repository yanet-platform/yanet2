package fwstate_test

import (
	"encoding/binary"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	fwstate "github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatepb/v1"
	fwstatemap "github.com/yanet-platform/yanet2/objects/fwstate/controlplane"
	fwstatemapfb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapfb/v1"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// Test_FWStateService_UpdateConfig_SetsAllFieldsAndClearsSync verifies
// that every carried field installs its value and an empty endpoint list
// clears it.
func Test_FWStateService_UpdateConfig_SetsAllFieldsAndClearsSync(t *testing.T) {
	const name = "update-all"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	maps := newFWStateTestMaps(t, harness, agent, name, 1024)
	service := newTestService(harness, agent)
	syncConfig := &fwstatepb.SyncConfig{
		Endpoints: []*fwstatepb.SyncEndpoint{
			{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: proto.Uint32(9999)},
			{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: proto.Uint32(10000)},
		},
		TcpSynAck: proto.Uint64(11), TcpSyn: proto.Uint64(12),
		TcpFin: proto.Uint64(13), Tcp: proto.Uint64(14), Udp: proto.Uint64(15),
		Default: proto.Uint64(16), SyncSuppressTimeout: proto.Uint64(17),
		SyncMtu: proto.Uint32(9000),
	}
	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name:       name,
		MapNameV4:  new(maps.v4Name()),
		MapNameV6:  new(maps.v6Name()),
		SyncConfig: syncConfig,
	})
	stored := showConfig(t, service, name)
	require.Equal(t, maps.v4Name(), stored.GetMapNameV4())
	require.Equal(t, maps.v6Name(), stored.GetMapNameV6())
	require.True(t, proto.Equal(syncConfig, stored.GetSyncConfig()), "got %v", stored.GetSyncConfig())

	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name:      name,
		MapNameV6: new(""),
		SyncConfig: &fwstatepb.SyncConfig{
			Listeners: syncConfig.GetListeners(),
		},
	})
	stored = showConfig(t, service, name)
	require.Empty(t, stored.GetMapNameV6())
	require.Equal(t, maps.v4Name(), stored.GetMapNameV4())
	require.Empty(t, stored.GetSyncConfig().GetEndpoints())
	require.Equal(t, syncConfig.GetTcp(), stored.GetSyncConfig().GetTcp())
}

// Test_FWStateService_UpdateConfig_ConcurrentWritesPreserveBothChanges
// verifies that fields one writer leaves out cannot revert another writer.
func Test_FWStateService_UpdateConfig_ConcurrentWritesPreserveBothChanges(t *testing.T) {
	const name = "update-concurrent"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	service := newTestService(harness, agent)
	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name:       name,
		SyncConfig: &fwstatepb.SyncConfig{Tcp: proto.Uint64(60e9), Udp: proto.Uint64(30e9)},
	})

	requests := []*fwstatepb.UpdateConfigRequest{
		{Name: name, SyncConfig: &fwstatepb.SyncConfig{Tcp: proto.Uint64(120e9)}},
		{Name: name, SyncConfig: &fwstatepb.SyncConfig{Udp: proto.Uint64(45e9)}},
	}
	start := make(chan struct{})
	var writers errgroup.Group
	for _, request := range requests {
		writers.Go(func() error {
			<-start
			_, err := service.UpdateConfig(t.Context(), request)
			return err
		})
	}
	close(start)
	require.NoError(t, writers.Wait())
	stored := showConfig(t, service, name).GetSyncConfig()
	require.EqualValues(t, 120e9, stored.GetTcp())
	require.EqualValues(t, 45e9, stored.GetUdp())
}

// Test_FWStateService_UpdateConfig_ZeroValuesOverwriteAndAbsentFieldsKeep
// verifies that explicit zero and empty values survive construction while
// absent fields keep the stored values.
func Test_FWStateService_UpdateConfig_ZeroValuesOverwriteAndAbsentFieldsKeep(t *testing.T) {
	const name = "update-zero"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	maps := newFWStateTestMaps(t, harness, agent, name, 1024)
	service := newTestService(harness, agent)
	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name:       name,
		MapNameV4:  new(maps.v4Name()),
		MapNameV6:  new(maps.v6Name()),
		SyncConfig: &fwstatepb.SyncConfig{SyncSuppressTimeout: proto.Uint64(8e9)},
	})
	before := showConfig(t, service, name)
	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name:      name,
		MapNameV4: new(""),
		SyncConfig: &fwstatepb.SyncConfig{
			SyncSuppressTimeout: proto.Uint64(0),
			Udp:                 proto.Uint64(0),
		},
	})
	stored := showConfig(t, service, name)
	require.Empty(t, stored.GetMapNameV4())
	require.Equal(t, before.GetMapNameV6(), stored.GetMapNameV6())
	require.Zero(t, stored.GetSyncConfig().GetSyncSuppressTimeout())
	require.Zero(t, stored.GetSyncConfig().GetUdp())
	require.Equal(t, before.GetSyncConfig().GetTcp(), stored.GetSyncConfig().GetTcp())

	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{Name: name})
	require.True(t, proto.Equal(stored, showConfig(t, service, name)))
}

// Test_FWStateService_UpdateConfig_EndpointListReplacesWholesale verifies
// that a carried update replaces the endpoint list whole - an empty list
// clearing it - so an update that keeps the list carries it.
func Test_FWStateService_UpdateConfig_EndpointListReplacesWholesale(t *testing.T) {
	const name = "update-endpoints"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	service := newTestService(harness, agent)
	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name: name,
		SyncConfig: &fwstatepb.SyncConfig{
			Endpoints: []*fwstatepb.SyncEndpoint{
				{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: proto.Uint32(9999)},
				{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: proto.Uint32(10000)},
			},
		},
	})
	before := showConfig(t, service, name).GetSyncConfig()

	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name: name,
		SyncConfig: &fwstatepb.SyncConfig{
			Endpoints: before.GetEndpoints(),
			Udp:       proto.Uint64(30e9),
		},
	})
	stored := showConfig(t, service, name).GetSyncConfig()
	require.Len(t, stored.GetEndpoints(), 2, "an update restating the list keeps it")
	require.EqualValues(t, 30e9, stored.GetUdp())

	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name: name,
		SyncConfig: &fwstatepb.SyncConfig{
			Endpoints: []*fwstatepb.SyncEndpoint{
				{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: proto.Uint32(10001)},
			},
		},
	})
	stored = showConfig(t, service, name).GetSyncConfig()
	require.Len(t, stored.GetEndpoints(), 1)
	require.EqualValues(t, 10001, stored.GetEndpoints()[0].GetPort())

	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name:       name,
		SyncConfig: &fwstatepb.SyncConfig{Udp: proto.Uint64(31e9)},
	})
	stored = showConfig(t, service, name).GetSyncConfig()
	require.Empty(t, stored.GetEndpoints(), "a carried update without endpoints clears the list")
	require.EqualValues(t, 31e9, stored.GetUdp())
}

// Test_FWStateService_UpdateConfig_InvalidMergedConfigDoesNotPublish verifies
// that state-dependent validation runs inside the writer callback and leaves
// the previous generation published.
func Test_FWStateService_UpdateConfig_InvalidMergedConfigDoesNotPublish(t *testing.T) {
	const name = "update-invalid-merged"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	service := newTestService(harness, agent)
	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name: name,
		SyncConfig: &fwstatepb.SyncConfig{
			Tcp:                 new(fwstatepb.TTL48Max),
			SyncSuppressTimeout: proto.Uint64(0),
		},
	})
	before := showConfig(t, service, name)

	cases := []struct {
		name       string
		syncConfig *fwstatepb.SyncConfig
	}{
		{
			name: "port without stored addresses",
			syncConfig: &fwstatepb.SyncConfig{Endpoints: []*fwstatepb.SyncEndpoint{
				{Port: proto.Uint32(9999)},
			}},
		},
		{
			name: "addresses without a stored port",
			syncConfig: &fwstatepb.SyncConfig{Endpoints: []*fwstatepb.SyncEndpoint{
				{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr()},
			}},
		},
		{
			name:       "suppression overflows stored timeout",
			syncConfig: &fwstatepb.SyncConfig{SyncSuppressTimeout: proto.Uint64(1)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.UpdateConfig(t.Context(), &fwstatepb.UpdateConfigRequest{
				Name:       name,
				SyncConfig: tc.syncConfig,
			})
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.True(t, proto.Equal(before, showConfig(t, service, name)))
		})
	}
}

// syncTestAddr is the address both ends of a test sync destination use;
// only its presence matters to the validation under test.
func syncTestAddr() *commonpb.IPv6Address {
	return commonpb.NewIPv6Address([16]byte{
		1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16,
	})
}

const syncTestPort = 9999

// showConfig reads back the stored config, which must exist.
func showConfig(
	testingTB testing.TB,
	service *fwstate.FWStateService,
	name string,
) *fwstatepb.ShowConfigResponse {
	testingTB.Helper()

	response, err := service.ShowConfig(
		testingTB.Context(), &fwstatepb.ShowConfigRequest{Name: name},
	)
	require.NoError(testingTB, err)

	return response
}

// Test_FWStateService_UpdateConfig_CreatesConfigWithoutSyncOrMaps
// verifies that a create naming only the config succeeds.
//
// The installed module links no map and leaves external synchronization
// disabled, while trusted internal events are consumed until a later update.
func Test_FWStateService_UpdateConfig_CreatesConfigWithoutSyncOrMaps(t *testing.T) {
	const configName = "fwstate-bare"

	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-bare")
	service := newTestService(harness, agent)

	_, err := service.UpdateConfig(t.Context(), &fwstatepb.UpdateConfigRequest{
		Name: configName,
	})
	require.NoError(t, err)
	require.True(t, isPublished(t, agent, fwstateModuleType, configName))

	stored := showConfig(t, service, configName)
	require.Empty(t, stored.GetMapNameV4())
	require.Empty(t, stored.GetMapNameV6())
	require.Empty(t, stored.GetSyncConfig().GetEndpoints())

	// The timeouts are not part of the sync destination and always carry
	// the defaults, so an unconfigured config is still a usable one.
	require.NotZero(t, stored.GetSyncConfig().GetUdp())
}

// Test_FWStateService_UpdateConfig_AttachesMapsAndSyncLater verifies
// that a later update supplies what a bare create left out.
func Test_FWStateService_UpdateConfig_AttachesMapsAndSyncLater(t *testing.T) {
	const configName = "fwstate-attach-later"

	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-attach-later")
	maps := newFWStateTestMaps(t, harness, agent, "attach-later", 1024)
	service := newTestService(harness, agent)

	_, err := service.UpdateConfig(t.Context(), &fwstatepb.UpdateConfigRequest{
		Name: configName,
	})
	require.NoError(t, err)

	_, err = service.UpdateConfig(t.Context(), &fwstatepb.UpdateConfigRequest{
		Name:      configName,
		MapNameV4: new(maps.v4Name()),
		MapNameV6: new(maps.v6Name()),
		SyncConfig: &fwstatepb.SyncConfig{
			Endpoints: []*fwstatepb.SyncEndpoint{{
				SrcAddr: syncTestAddr(),
				DstAddr: syncTestAddr(),
				Port:    proto.Uint32(syncTestPort),
			}},
		},
	})
	require.NoError(t, err)

	stored := showConfig(t, service, configName)
	require.Equal(t, maps.v4Name(), stored.GetMapNameV4())
	require.Equal(t, maps.v6Name(), stored.GetMapNameV6())
	endpoints := stored.GetSyncConfig().GetEndpoints()
	require.Len(t, endpoints, 1)
	require.EqualValues(t, syncTestPort, endpoints[0].GetPort())
	require.Equal(t, syncTestAddr().ToAddr().As16(), endpoints[0].GetDstAddr().ToAddr().As16())
}

// Test_FWStateService_UpdateConfig_ClearsLastSyncEndpoint verifies that
// an update carrying an empty endpoint list removes them in the installed
// config.
func Test_FWStateService_UpdateConfig_ClearsLastSyncEndpoint(t *testing.T) {
	const configName = "fwstate-clear-last-endpoint"

	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-clear-last-endpoint")
	maps := newFWStateTestMaps(t, harness, agent, "clear-last-endpoint", 1024)
	service := newTestService(harness, agent)

	_, err := service.UpdateConfig(t.Context(), validDeleteTestUpdateRequest(
		configName, maps.v4Name(), maps.v6Name(),
	))
	require.NoError(t, err)

	_, err = service.UpdateConfig(t.Context(), &fwstatepb.UpdateConfigRequest{
		Name:       configName,
		SyncConfig: &fwstatepb.SyncConfig{},
	})
	require.NoError(t, err)

	stored := showConfig(t, service, configName)
	require.Empty(t, stored.GetSyncConfig().GetEndpoints())
}

// Test_FWStateService_UpdateConfig_KeepsUnnamedLinksAndUntouchedSync
// verifies that unnamed links and untouched sync stay as they were.
//
// An update naming neither a map nor a sync destination must not
// silently unlink the maps or stop synchronization.
func Test_FWStateService_UpdateConfig_KeepsUnnamedLinksAndUntouchedSync(t *testing.T) {
	const (
		configName = "fwstate-partial-update"
		udpTimeout = 45e9
	)

	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-partial-update")
	maps := newFWStateTestMaps(t, harness, agent, "partial-update", 1024)
	service := newTestService(harness, agent)

	_, err := service.UpdateConfig(t.Context(), validDeleteTestUpdateRequest(
		configName, maps.v4Name(), maps.v6Name(),
	))
	require.NoError(t, err)

	// A timeout-only update: no map name, and a sync config naming no
	// destination. The carried config replaces the lists whole, so naming
	// none clears them.
	_, err = service.UpdateConfig(t.Context(), &fwstatepb.UpdateConfigRequest{
		Name:       configName,
		SyncConfig: &fwstatepb.SyncConfig{Udp: proto.Uint64(udpTimeout)},
	})
	require.NoError(t, err)

	stored := showConfig(t, service, configName)
	require.Equal(t, maps.v4Name(), stored.GetMapNameV4())
	require.Equal(t, maps.v6Name(), stored.GetMapNameV6())
	require.EqualValues(t, udpTimeout, stored.GetSyncConfig().GetUdp())
	require.Empty(t, stored.GetSyncConfig().GetEndpoints())

	// An update carrying no sync settings at all keeps them too.
	_, err = service.UpdateConfig(t.Context(), &fwstatepb.UpdateConfigRequest{
		Name:      configName,
		MapNameV4: new(maps.v4Name()),
		MapNameV6: new(maps.v6Name()),
	})
	require.NoError(t, err)

	stored = showConfig(t, service, configName)
	require.EqualValues(t, udpTimeout, stored.GetSyncConfig().GetUdp())
	require.Empty(t, stored.GetSyncConfig().GetEndpoints())
}

// Test_FWStateService_UpdateConfig_DefaultSyncMTU verifies that a config
// created without a sync MTU reports the default of 1500.
func Test_FWStateService_UpdateConfig_DefaultSyncMTU(t *testing.T) {
	const name = "update-default-mtu"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	service := newTestService(harness, agent)
	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{Name: name})

	require.Equal(t, uint32(1500), showConfig(t, service, name).GetSyncConfig().GetSyncMtu())
}

// Test_FWStateService_ShowConfig_MissingConfig verifies that a missing config
// is NotFound unless the request tolerates it with an empty response.
func Test_FWStateService_ShowConfig_MissingConfig(t *testing.T) {
	service := fwstate.NewFWStateService(nil)

	_, err := service.ShowConfig(t.Context(), &fwstatepb.ShowConfigRequest{Name: "missing"})
	require.Equal(t, codes.NotFound, status.Code(err))

	response, err := service.ShowConfig(t.Context(), &fwstatepb.ShowConfigRequest{
		Name:         "missing",
		OkIfNotFound: true,
	})
	require.NoError(t, err)
	require.NotNil(t, response)
	require.Empty(t, response.GetName())
}

// Test_FWStateService_UpdateConfig_ReportsRefusalStatuses verifies that an
// update the real backend refuses reports the status of the refusal's
// kind and leaves the published config as it was: a config name its field
// cannot hold as an invalid argument and an exhausted agent as exhausted
// resources.
func Test_FWStateService_UpdateConfig_ReportsRefusalStatuses(t *testing.T) {
	const name = "update-refused"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	service := newTestService(harness, agent)
	publishConfig(t, service, &fwstatepb.UpdateConfigRequest{
		Name:       name,
		SyncConfig: &fwstatepb.SyncConfig{Udp: proto.Uint64(45e9)},
	})
	before := showConfig(t, service, name)

	_, err := service.UpdateConfig(t.Context(), &fwstatepb.UpdateConfigRequest{Name: strings.Repeat("f", 80)})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	restore := nativetest.LeaveOnly(t, &agent.Agent.BlockAllocator)
	_, err = service.UpdateConfig(t.Context(), &fwstatepb.UpdateConfigRequest{
		Name:       name,
		SyncConfig: &fwstatepb.SyncConfig{Udp: proto.Uint64(46e9)},
	})
	restore()
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.True(t, proto.Equal(before, showConfig(t, service, name)))
	require.True(t, isPublished(t, agent, fwstateModuleType, name))
}

// syncListener is the listener the restart test's config claims sync on.
var syncListener = &fwstatepb.SyncListenEndpoint{
	DstAddr: commonpb.NewIPv6Address(netip.MustParseAddr("ff02::1").As16()),
	Port:    proto.Uint32(9999),
}

// syncFrame returns an external sync packet to the restart test's listener
// carrying the IPv4 UDP state from 192.0.2.1 to 192.0.2.2:53 of the
// source port.
func syncFrame(t *testing.T, sourcePort uint16) []byte {
	t.Helper()
	frame := make([]byte, fwstatemapshm.SyncFrameSize)
	copy(frame[0:4], net.ParseIP("192.0.2.2").To4())
	copy(frame[4:8], net.ParseIP("192.0.2.1").To4())
	binary.NativeEndian.PutUint16(frame[8:10], 53)
	binary.NativeEndian.PutUint16(frame[10:12], sourcePort)
	frame[13] = uint8(layers.IPProtocolUDP)
	frame[15] = 4
	ip := &layers.IPv6{
		Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolUDP,
		SrcIP: net.ParseIP("fd00::99"), DstIP: net.ParseIP("ff02::1"),
	}
	udp := &layers.UDP{SrcPort: 9999, DstPort: 9999}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		&layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 9}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeDot1Q},
		&layers.Dot1Q{VLANIdentifier: 1, Type: layers.EthernetTypeIPv6},
		ip, udp, gopacket.Payload(frame),
	))
	return buffer.Bytes()
}

// insertedStates returns how many IPv4 states the config fw0 inserted from
// received sync, over every position and worker.
func insertedStates(t *testing.T, owner *agent.Agent) uint64 {
	t.Helper()
	views, err := fwstate.NewBackend(owner).ModuleCounters([]string{"fwstate_sync_v4_inserted"})
	require.NoError(t, err)
	total := uint64(0)
	for _, view := range views {
		for _, values := range view.Counter.Values {
			total += values[0]
		}
	}
	return total
}

// supersededCount returns how many earlier agents of the name still hold
// memory.
func supersededCount(owner *agent.Agent, name string) int {
	for _, entry := range owner.Instance.Agents() {
		if entry.Name == name {
			return entry.Superseded
		}
	}
	return 0
}

// Test_FWStateService_UpdateConfig_AfterRestart verifies that the maps and
// config an earlier process published keep serving after a new process
// attaches the agent of the same name, that the new process's services
// publish over them, and that the earlier agent is reclaimed once nothing
// published holds what it built.
func Test_FWStateService_UpdateConfig_AfterRestart(t *testing.T) {
	harness, earlier := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate")
	request := &fwstatepb.UpdateConfigRequest{
		Name:       "fw0",
		MapNameV4:  new("state-v4"),
		MapNameV6:  new("state-v6"),
		SyncConfig: &fwstatepb.SyncConfig{Listeners: []*fwstatepb.SyncListenEndpoint{syncListener}},
	}
	createMaps := func(owner *agent.Agent) *fwstatemap.FWStateMapService {
		maps := fwstatemap.NewFWStateMapService(owner, fwstatemap.WithUpdateOptions(harness.deliver()))
		for _, kind := range []fwstatemapfb.Kind{fwstatemapfb.KindV4, fwstatemapfb.KindV6} {
			create := fwstatemapfb.NewCreateMapRequest(&fwstatemapfb.CreateMapRequestT{
				Name: "state-" + strings.ToLower(kind.String()), Kind: kind, IndexSize: 1024, ExtraBucketCount: 64,
			})
			_, err := maps.CreateMap(t.Context(), fbtest.Receive(create))
			require.NoError(t, err)
		}
		return maps
	}
	createMaps(earlier)
	publishConfig(t, newTestService(harness, earlier), request)
	topology, err := agent.Attach(earlier.Instance, "topology", uint64(deleteTestAgentMem))
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateFunctions(topology.Instance, []cpconfig.FunctionConfig{{
		Name: "sync",
		Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: cpconfig.ChainConfig{
			Name: "sync", Modules: []cpconfig.ChainModuleConfig{{Type: fwstateModuleType, Name: "fw0"}},
		}}},
	}}, harness.deliver()))
	require.NoError(t, cpconfig.UpdatePipelines(topology.Instance, []cpconfig.PipelineConfig{{Name: "sync", Functions: []string{"sync"}}}, harness.deliver()))
	device, err := cpconfig.NewPlainDevice(topology, cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "sync", Weight: 1}}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(topology.Instance, []*layout.CpDevice{device}, harness.deliver()))
	receive := func(sourcePort uint16) {
		_, err := harness.Round(0, 0, syncFrame(t, sourcePort))
		require.NoError(t, err)
	}
	receive(1000)
	require.Equal(t, uint64(1), insertedStates(t, earlier))

	restarted, err := agent.Attach(earlier.Instance, "fwstate", uint64(deleteTestAgentMem))
	require.NoError(t, err)
	require.Equal(t, 1, supersededCount(restarted, "fwstate"))
	receive(1001)
	require.Equal(t, uint64(2), insertedStates(t, restarted), "the earlier maps and config keep serving")

	publishConfig(t, newTestService(harness, restarted), request)
	receive(1002)
	require.Equal(t, uint64(3), insertedStates(t, restarted), "the update links the earlier maps and continues the counters")
	require.Equal(t, 1, supersededCount(restarted, "fwstate"), "the earlier maps hold their agent")

	maps := createMaps(restarted)
	require.Zero(t, supersededCount(restarted, "fwstate"), "the earlier agent is reclaimed once its maps are replaced")
	receive(1003)
	require.Equal(t, uint64(4), insertedStates(t, restarted))

	// Only the last packet reached the replacement map.
	list := fwstatemapfb.NewListEntriesRequest(&fwstatemapfb.ListEntriesRequestT{
		MapName: request.GetMapNameV4(), IncludeExpired: true,
	})
	response, err := maps.ListEntries(t.Context(), fbtest.Receive(list))
	require.NoError(t, err)
	page := fbtest.Receive(response)
	require.Equal(t, 1, page.EntriesLength())
	require.False(t, page.HasMore())
	var entry fwstatemapfb.FwStateEntry
	require.True(t, page.Entries(&entry, 0))
	key := entry.Key(nil)
	require.Equal(t, []byte{192, 0, 2, 1}, key.SrcAddr(nil).AddrBytes())
	require.Equal(t, []byte{192, 0, 2, 2}, key.DstAddr(nil).AddrBytes())
	require.Equal(t, uint32(1003), key.SrcPort())
	require.Equal(t, uint32(53), key.DstPort())
	require.Equal(t, uint32(layers.IPProtocolUDP), key.Proto())
	require.True(t, entry.Value(nil).External())
}
