package fwstate_test

import (
	"encoding/binary"
	"errors"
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

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	fwstate "github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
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
	syncConfig := &fwstatefb.SyncConfigT{
		Listeners: []*fwstatefb.SyncListenEndpointT{},
		EndpointTargets: []*fwstatefb.SyncTargetT{
			{Mode: fwstatefb.SyncModePIPELINE},
			{Device: "port0", Mode: fwstatefb.SyncModeOUT},
		},
		Endpoints: []*fwstatefb.SyncEndpointT{
			{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: 9999},
			{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: 10000},
		},
		TcpSynAck: new(uint64(11)), TcpSyn: new(uint64(12)),
		TcpFin: new(uint64(13)), Tcp: new(uint64(14)), Udp: new(uint64(15)),
		Default: new(uint64(16)), SyncSuppressTimeout: new(uint64(17)),
		SyncMtu: new(uint32(9000)),
	}
	publishConfig(t, service, updateRequest(name, new(maps.v4Name()), new(maps.v6Name()), syncConfig))
	stored := showConfig(t, service, name)
	require.Equal(t, maps.v4Name(), stored.MapNameV4)
	require.Equal(t, maps.v6Name(), stored.MapNameV6)
	require.Equal(t, syncConfig, stored.SyncConfig)

	publishConfig(t, service, updateRequest(name, nil, new(""), &fwstatefb.SyncConfigT{}))
	stored = showConfig(t, service, name)
	require.Empty(t, stored.MapNameV6)
	require.Equal(t, maps.v4Name(), stored.MapNameV4)
	require.Empty(t, stored.SyncConfig.Endpoints)
	require.Empty(t, stored.SyncConfig.EndpointTargets)
	require.Equal(t, *syncConfig.Tcp, *stored.SyncConfig.Tcp)
}

// Test_FWStateService_UpdateConfig_ConcurrentWritesPreserveBothChanges
// verifies that fields one writer leaves out cannot revert another writer.
func Test_FWStateService_UpdateConfig_ConcurrentWritesPreserveBothChanges(t *testing.T) {
	const name = "update-concurrent"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	service := newTestService(harness, agent)
	publishConfig(t, service, updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{Tcp: new(uint64(60e9)), Udp: new(uint64(30e9))}))

	requests := []*fwstatefb.UpdateConfigRequest{
		updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{Tcp: new(uint64(120e9))}),
		updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{Udp: new(uint64(45e9))}),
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
	stored := showConfig(t, service, name).SyncConfig
	require.EqualValues(t, 120e9, *stored.Tcp)
	require.EqualValues(t, 45e9, *stored.Udp)
}

// Test_FWStateService_UpdateConfig_ZeroValuesOverwriteAndAbsentFieldsKeep
// verifies that explicit zero and empty values survive construction while
// absent fields keep the stored values.
func Test_FWStateService_UpdateConfig_ZeroValuesOverwriteAndAbsentFieldsKeep(t *testing.T) {
	const name = "update-zero"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	maps := newFWStateTestMaps(t, harness, agent, name, 1024)
	service := newTestService(harness, agent)
	publishConfig(t, service, updateRequest(name, new(maps.v4Name()), new(maps.v6Name()), &fwstatefb.SyncConfigT{SyncSuppressTimeout: new(uint64(8e9))}))
	before := showConfig(t, service, name)
	publishConfig(t, service, updateRequest(name, new(""), nil, &fwstatefb.SyncConfigT{
		SyncSuppressTimeout: new(uint64(0)),
		Udp:                 new(uint64(0)),
	}))
	stored := showConfig(t, service, name)
	require.Empty(t, stored.MapNameV4)
	require.Equal(t, before.MapNameV6, stored.MapNameV6)
	require.Zero(t, *stored.SyncConfig.SyncSuppressTimeout)
	require.Zero(t, *stored.SyncConfig.Udp)
	require.Equal(t, *before.SyncConfig.Tcp, *stored.SyncConfig.Tcp)

	publishConfig(t, service, updateRequest(name, nil, nil, nil))
	require.Equal(t, stored, showConfig(t, service, name))
}

// Test_FWStateService_UpdateConfig_EndpointListReplacesWholesale verifies
// that a carried update replaces the endpoint list whole - an empty list
// clearing it - so an update that keeps the list carries it.
func Test_FWStateService_UpdateConfig_EndpointListReplacesWholesale(t *testing.T) {
	const name = "update-endpoints"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	service := newTestService(harness, agent)
	publishConfig(t, service, updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{
		Endpoints: []*fwstatefb.SyncEndpointT{
			{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: 9999},
			{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: 10000},
		},
	}))
	before := showConfig(t, service, name).SyncConfig

	publishConfig(t, service, updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{
		Endpoints: before.Endpoints,
		Udp:       new(uint64(30e9)),
	}))
	stored := showConfig(t, service, name).SyncConfig
	require.Len(t, stored.Endpoints, 2, "an update restating the list keeps it")
	require.EqualValues(t, 30e9, *stored.Udp)

	publishConfig(t, service, updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{
		Endpoints: []*fwstatefb.SyncEndpointT{
			{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: 10001},
		},
	}))
	stored = showConfig(t, service, name).SyncConfig
	require.Len(t, stored.Endpoints, 1)
	require.EqualValues(t, 10001, stored.Endpoints[0].Port)

	publishConfig(t, service, updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{Udp: new(uint64(31e9))}))
	stored = showConfig(t, service, name).SyncConfig
	require.Empty(t, stored.Endpoints, "a carried update without endpoints clears the list")
	require.EqualValues(t, 31e9, *stored.Udp)
}

// Test_FWStateService_UpdateConfig_InvalidMergedConfigDoesNotPublish verifies
// that state-dependent validation runs inside the writer callback and leaves
// the previous generation published.
func Test_FWStateService_UpdateConfig_InvalidMergedConfigDoesNotPublish(t *testing.T) {
	const name = "update-invalid-merged"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	service := newTestService(harness, agent)
	publishConfig(t, service, updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{
		Tcp:                 new(fwstatefb.TTL48Max),
		SyncSuppressTimeout: new(uint64(0)),
	}))
	before := showConfig(t, service, name)

	cases := []struct {
		name       string
		syncConfig *fwstatefb.SyncConfigT
	}{
		{
			name: "port without stored addresses",
			syncConfig: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
				{SrcAddr: &commonfb.IPv6AddressT{}, DstAddr: &commonfb.IPv6AddressT{}, Port: 9999},
			}},
		},
		{
			name: "addresses without a stored port",
			syncConfig: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
				{SrcAddr: syncTestAddr(), DstAddr: syncTestAddr()},
			}},
		},
		{
			name:       "suppression overflows stored timeout",
			syncConfig: &fwstatefb.SyncConfigT{SyncSuppressTimeout: new(uint64(1))},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.UpdateConfig(t.Context(), updateRequest(name, nil, nil, tc.syncConfig))
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.Equal(t, before, showConfig(t, service, name))
		})
	}
}

// updateRequest preserves absent fields and explicitly empty map names.
func updateRequest(name string, mapV4, mapV6 *string, syncConfig *fwstatefb.SyncConfigT) *fwstatefb.UpdateConfigRequest {
	return fbtest.Receive(fwstatefb.NewUpdateConfigRequest(name, mapV4, mapV6, syncConfig))
}

// endpointRequest links both maps and sets one emission destination.
func endpointRequest(name, mapV4, mapV6 string, port uint32) *fwstatefb.UpdateConfigRequest {
	return updateRequest(name, &mapV4, &mapV6, &fwstatefb.SyncConfigT{
		Endpoints: []*fwstatefb.SyncEndpointT{{
			SrcAddr: syncTestAddr(), DstAddr: syncTestAddr(), Port: port,
		}},
	})
}

// syncTestAddr is the address both ends of a test sync destination use;
// only its presence matters to the validation under test.
func syncTestAddr() *commonfb.IPv6AddressT {
	return commonfb.NewIPv6Address([16]byte{
		1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16,
	})
}

const syncTestPort = 9999

// showConfig reads back the stored config, which must exist.
func showConfig(
	testingTB testing.TB,
	service *fwstate.FWStateService,
	name string,
) *fwstatefb.ShowConfigResponseT {
	testingTB.Helper()

	response, err := service.ShowConfig(
		testingTB.Context(), fbtest.Receive(fwstatefb.NewShowConfigRequest(name, false)),
	)
	require.NoError(testingTB, err)

	return fbtest.Receive(response).UnPack()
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

	_, err := service.UpdateConfig(t.Context(), updateRequest(configName, nil, nil, nil))
	require.NoError(t, err)
	require.True(t, isPublished(t, agent, fwstateModuleType, configName))

	stored := showConfig(t, service, configName)
	require.Empty(t, stored.MapNameV4)
	require.Empty(t, stored.MapNameV6)
	require.Empty(t, stored.SyncConfig.Endpoints)

	// The timeouts are not part of the sync destination and always carry
	// the defaults, so an unconfigured config is still a usable one.
	require.NotZero(t, *stored.SyncConfig.Udp)
}

// Test_FWStateService_UpdateConfig_AttachesMapsAndSyncLater verifies
// that a later update supplies what a bare create left out.
func Test_FWStateService_UpdateConfig_AttachesMapsAndSyncLater(t *testing.T) {
	const configName = "fwstate-attach-later"

	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-attach-later")
	maps := newFWStateTestMaps(t, harness, agent, "attach-later", 1024)
	service := newTestService(harness, agent)

	_, err := service.UpdateConfig(t.Context(), updateRequest(configName, nil, nil, nil))
	require.NoError(t, err)

	_, err = service.UpdateConfig(t.Context(), updateRequest(configName, new(maps.v4Name()), new(maps.v6Name()), &fwstatefb.SyncConfigT{
		Endpoints: []*fwstatefb.SyncEndpointT{{
			SrcAddr: syncTestAddr(),
			DstAddr: syncTestAddr(),
			Port:    syncTestPort,
		}},
	}))
	require.NoError(t, err)

	stored := showConfig(t, service, configName)
	require.Equal(t, maps.v4Name(), stored.MapNameV4)
	require.Equal(t, maps.v6Name(), stored.MapNameV6)
	endpoints := stored.SyncConfig.Endpoints
	require.Len(t, endpoints, 1)
	require.EqualValues(t, syncTestPort, endpoints[0].Port)
	require.Equal(t, syncTestAddr(), endpoints[0].DstAddr)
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

	_, err = service.UpdateConfig(t.Context(), updateRequest(configName, nil, nil, &fwstatefb.SyncConfigT{}))
	require.NoError(t, err)

	stored := showConfig(t, service, configName)
	require.Empty(t, stored.SyncConfig.Endpoints)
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
	_, err = service.UpdateConfig(t.Context(), updateRequest(configName, nil, nil, &fwstatefb.SyncConfigT{Udp: new(uint64(udpTimeout))}))
	require.NoError(t, err)

	stored := showConfig(t, service, configName)
	require.Equal(t, maps.v4Name(), stored.MapNameV4)
	require.Equal(t, maps.v6Name(), stored.MapNameV6)
	require.EqualValues(t, udpTimeout, *stored.SyncConfig.Udp)
	require.Empty(t, stored.SyncConfig.Endpoints)

	// An update carrying no sync settings at all keeps them too.
	_, err = service.UpdateConfig(t.Context(), updateRequest(configName, new(maps.v4Name()), new(maps.v6Name()), nil))
	require.NoError(t, err)

	stored = showConfig(t, service, configName)
	require.EqualValues(t, udpTimeout, *stored.SyncConfig.Udp)
	require.Empty(t, stored.SyncConfig.Endpoints)
}

// Test_FWStateService_UpdateConfig_DefaultSyncMTU verifies that a config
// created without a sync MTU reports the default of 1500.
func Test_FWStateService_UpdateConfig_DefaultSyncMTU(t *testing.T) {
	const name = "update-default-mtu"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, name)
	service := newTestService(harness, agent)
	publishConfig(t, service, updateRequest(name, nil, nil, nil))

	require.Equal(t, uint32(1500), *showConfig(t, service, name).SyncConfig.SyncMtu)
}

// Test_FWStateService_ShowConfig_MissingConfig verifies that a missing config
// is NotFound unless the request tolerates it with an empty response.
func Test_FWStateService_ShowConfig_MissingConfig(t *testing.T) {
	service := fwstate.NewFWStateService(nil)

	_, err := service.ShowConfig(t.Context(), fbtest.Receive(fwstatefb.NewShowConfigRequest("missing", false)))
	require.Equal(t, codes.NotFound, status.Code(err))

	response, err := service.ShowConfig(t.Context(), fbtest.Receive(fwstatefb.NewShowConfigRequest("missing", true)))
	require.NoError(t, err)
	require.NotNil(t, response)
	empty := fbtest.Receive(response)
	require.Empty(t, empty.Name())
	require.Nil(t, empty.SyncConfig(nil))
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
	publishConfig(t, service, updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{Udp: new(uint64(45e9))}))
	before := showConfig(t, service, name)

	_, err := service.UpdateConfig(t.Context(), updateRequest(strings.Repeat("f", 80), nil, nil, nil))
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	restore := nativetest.LeaveOnly(t, &agent.Agent.BlockAllocator)
	_, err = service.UpdateConfig(t.Context(), updateRequest(name, nil, nil, &fwstatefb.SyncConfigT{Udp: new(uint64(46e9))}))
	restore()
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Equal(t, before, showConfig(t, service, name))
	require.True(t, isPublished(t, agent, fwstateModuleType, name))
}

// syncListener is the listener the restart test's config claims sync on.
var syncListener = &fwstatefb.SyncListenEndpointT{
	DstAddr: commonfb.NewIPv6Address(netip.MustParseAddr("ff02::1").As16()),
	Port:    9999,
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
	harness, earlier := newDeleteTestHarness(t, []string{"fwstate_receive"}, "fwstate")
	request := fbtest.Receive(fwstatefb.Receiver.NewUpdateConfigRequest("fw0", new("state-v4"), new("state-v6"), &fwstatefb.SyncConfigT{Listeners: []*fwstatefb.SyncListenEndpointT{syncListener}}))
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
			Name: "sync", Modules: []cpconfig.ChainModuleConfig{{Type: "fwstate-receive", Name: "fw0"}},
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
		MapName: string(request.MapNameV4()), IncludeExpired: true,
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

// Test_FWStateService_IndependentModules verifies that deleting a receiver
// leaves the identically named local state writer intact.
func Test_FWStateService_IndependentModules(t *testing.T) {
	harness, owner := newDeleteTestHarness(t, []string{"fwstate", "fwstate_receive"}, "independent")
	service := newTestService(harness, owner)
	settings := &fwstatefb.SyncConfigT{Listeners: []*fwstatefb.SyncListenEndpointT{syncListener}}
	publishConfig(t, service, updateRequest("shared", nil, nil, nil))
	publishConfig(t, service, fbtest.Receive(fwstatefb.Receiver.NewUpdateConfigRequest("shared", nil, nil, settings)))
	_, err := service.UpdateConfig(t.Context(), updateRequest("shared", nil, nil, settings))

	require.Equal(t, codes.InvalidArgument, status.Code(err))
	response, err := service.ShowConfig(t.Context(), fbtest.Receive(fwstatefb.Receiver.NewShowConfigRequest("shared", false)))
	require.NoError(t, err)
	snapshot := fbtest.Receive(response)
	require.True(t, snapshot.Receive())
	require.Equal(t, 1, snapshot.SyncConfig(nil).ListenersLength())
	require.Empty(t, showConfig(t, service, "shared").SyncConfig.Listeners)
	_, err = service.DeleteConfig(t.Context(), fbtest.Receive(fwstatefb.Receiver.NewDeleteConfigRequest("shared")))
	require.NoError(t, err)
	require.False(t, isPublished(t, owner, "fwstate-receive", "shared"))
	require.True(t, isPublished(t, owner, "fwstate", "shared"))
}

// failingMetricsBackend fails every counter read with its error.
type failingMetricsBackend struct {
	fwstate.Backend

	err error
}

func (m *failingMetricsBackend) Receiver() fwstate.Backend {
	return m
}

func (m *failingMetricsBackend) ModuleCounters(names []string) ([]fwstate.CounterView, error) {
	return nil, m.err
}

// Test_FWStateService_Metrics_ReportsFailedRead verifies that the status of
// a failed counter read tells one worth repeating from any other.
func Test_FWStateService_Metrics_ReportsFailedRead(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want codes.Code
	}{
		{name: "pin refused", err: errors.New("pin refused"), want: codes.Internal},
		{name: "overtaken by updates", err: zone.ErrGenerationSuperseded, want: codes.Aborted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fwstate.NewFWStateService(&failingMetricsBackend{err: tc.err}).Metrics()
			require.Equal(t, tc.want, status.Code(err))
		})
	}
}
