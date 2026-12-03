package blackhole_test

import (
	"net"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	blackhole "github.com/yanet-platform/yanet2/modules/blackhole/controlplane"
	blackholepb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholepb/v1"
)

const (
	blackholeCPSize  = 16 * datasize.MB
	blackholeDPSize  = 4 * datasize.MB
	blackholeMemSize = 2 * datasize.MB
)

// newBlackholeHarness returns a one-worker harness of the device loading
// blackhole, with an agent attached and nothing published.
func newBlackholeHarness(t *testing.T, deviceName string) (*dataplaneut.Harness, *ffi.Agent) {
	t.Helper()

	cfg := dataplaneut.Config{
		CPMemory:      uint64(blackholeCPSize),
		DPMemory:      uint64(blackholeDPSize),
		WorkerCount:   1,
		Devices:       []string{deviceName},
		Modules:       []string{"blackhole"},
		DevicesToLoad: []string{"plain"},
	}
	h, err := dataplaneut.NewHarness(cfg)
	require.NoError(t, err)
	t.Cleanup(h.Free)

	shm := h.SharedMemory()
	agent, err := shm.AgentAttach("bh-test", 0, blackholeMemSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	return h, agent
}

// setupBlackholeHarness builds the harness, attaches a control-plane agent,
// and publishes a blackhole module config into shared memory.
//
// Returns the harness and the agent. Cleanup is wired via t.Cleanup in
// LIFO order. Pipeline wiring must follow after calling this function.
func setupBlackholeHarness(
	t *testing.T,
	deviceName string,
	configName string,
) (*dataplaneut.Harness, *ffi.Agent) {
	t.Helper()

	h, agent := newBlackholeHarness(t, deviceName)

	owner := h.NativeAgent(t, agent)
	module, err := cpconfig.NewBlackhole(owner, configName)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cpconfig.FreeBlackhole(module) })

	require.NoError(t, cpconfig.UpdateModules(
		owner.Instance,
		[]*layout.CpModule{module},
		cpconfig.WithDelivery(h.NativeDelivery(t)),
	))

	return h, agent
}

// newBlackholeService returns a blackhole service publishing natively
// through the agent, delivering each generation to the harness's workers.
func newBlackholeService(t *testing.T, h *dataplaneut.Harness, agent *ffi.Agent) *blackhole.BlackholeService {
	t.Helper()
	backend := blackhole.NewBackend(h.NativeAgent(t, agent), cpconfig.WithDelivery(h.NativeDelivery(t)))
	return blackhole.NewBlackholeService(backend)
}

// wirePipeline wires a chain[blackhole:configName] -> pipeline -> plain device
// topology so packets injected on deviceName pass through the blackhole module.
func wirePipeline(
	t *testing.T,
	harness *dataplaneut.Harness,
	agent *ffi.Agent,
	deviceName, configName string,
) {
	t.Helper()

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: configName,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name: configName + "_chain",
				Modules: []ffi.ChainModuleConfig{
					{Type: "blackhole", Name: configName},
				},
			},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      configName,
		Functions: []string{configName},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name: "dummy",
	}))
	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   deviceName,
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
}

// unwirePipeline undoes wirePipeline: it clears the device's pipelines,
// then deletes both pipelines and the function, so no chain runs the
// blackhole module any longer.
func unwirePipeline(
	t *testing.T,
	harness *dataplaneut.Harness,
	agent *ffi.Agent,
	deviceName, configName string,
) {
	t.Helper()

	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{Name: deviceName})
	require.NoError(t, agent.DeletePipeline(configName))
	require.NoError(t, agent.DeletePipeline("dummy"))
	require.NoError(t, agent.DeleteFunction(configName))
}

// echoRequest returns an ICMP echo request over IPv4.
func echoRequest(t *testing.T) gopacket.Packet {
	t.Helper()

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("10.0.0.1"),
		DstIP:    net.ParseIP("192.168.1.1"),
	}
	icmp := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}

	return xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
}

// requireDrops verifies that the harness drops the packet unchanged and
// emits nothing.
func requireDrops(t *testing.T, h *dataplaneut.Harness, pkt gopacket.Packet) {
	t.Helper()

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "blackhole must not forward any packets")
	require.Len(t, result.Drop, 1, "blackhole must drop the packet")
	require.Equal(t, pkt.Data(), result.Drop[0].RawData)
}

// Test_Blackhole_DropsAllPackets verifies that the blackhole module drops every
// injected packet regardless of its content.
func Test_Blackhole_DropsAllPackets(t *testing.T) {
	h, agent := setupBlackholeHarness(t, "port0", "test")
	wirePipeline(t, h, agent, "port0", "test")

	packetCount := 3
	pkt := echoRequest(t)
	packets := make([]gopacket.Packet, 0, packetCount)
	for range packetCount {
		packets = append(packets, pkt)
	}

	result, err := h.HandlePackets(packets...)
	require.NoError(t, err)
	require.Empty(t, result.Output, "blackhole must not forward any packets")
	require.Len(t, result.Drop, packetCount, "blackhole must drop all injected packets")
	for idx := range packetCount {
		require.Equal(t, pkt.Data(), result.Drop[idx].RawData,
			"dropped packet %d must be identical to the injected packet", idx)
	}
}

// Test_Blackhole_RefusesOverlongName verifies that the service refuses a
// name the module header cannot hold whole as an invalid argument.
//
// The request skips the API's validation, so only the build refuses it,
// and the refused build leaves the agent's memory as it was.
func Test_Blackhole_RefusesOverlongName(t *testing.T) {
	h, agent := newBlackholeHarness(t, "port0")
	service := newBlackholeService(t, h, agent)
	allocator := &h.NativeAgent(t, agent).Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)

	_, err := service.UpdateConfig(t.Context(), &blackholepb.UpdateConfigRequest{
		Name: strings.Repeat("n", len(layout.CpModule{}.Name)),
	})

	require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes")
}

// Test_Blackhole_FailedUpdateKeepsThePublishedConfig verifies that an
// update the agent's memory cannot hold fails as exhausted and changes
// nothing.
//
// The update gives back every byte it took, and the published
// configuration keeps dropping.
func Test_Blackhole_FailedUpdateKeepsThePublishedConfig(t *testing.T) {
	h, agent := newBlackholeHarness(t, "port0")
	service := newBlackholeService(t, h, agent)
	request := &blackholepb.UpdateConfigRequest{Name: "test"}
	_, err := service.UpdateConfig(t.Context(), request)
	require.NoError(t, err)
	wirePipeline(t, h, agent, "port0", "test")
	allocator := &h.NativeAgent(t, agent).Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)

	restore := nativetest.LeaveOnly(t, allocator)
	_, err = service.UpdateConfig(t.Context(), request)
	restore()

	require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes")
	requireDrops(t, h, echoRequest(t))
}

// Test_Blackhole_ReplaceAndDeleteWhileChained verifies that a
// configuration a chain runs is replaced in place and refuses to be
// deleted, and that once no chain runs it, it is replaced and deleted.
//
// A replacement gives back the bytes of the configuration it replaces.
func Test_Blackhole_ReplaceAndDeleteWhileChained(t *testing.T) {
	h, agent := newBlackholeHarness(t, "port0")
	service := newBlackholeService(t, h, agent)
	allocator := &h.NativeAgent(t, agent).Agent.BlockAllocator
	update := &blackholepb.UpdateConfigRequest{Name: "test"}
	show := &blackholepb.ShowConfigRequest{Name: "test"}
	remove := &blackholepb.DeleteConfigRequest{Name: "test"}
	_, err := service.UpdateConfig(t.Context(), update)
	require.NoError(t, err)
	wirePipeline(t, h, agent, "port0", "test")

	free := shmalloc.FreeSize(allocator)
	_, err = service.UpdateConfig(t.Context(), update)
	require.NoError(t, err, "replace while chained")
	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes after the replace")
	requireDrops(t, h, echoRequest(t))

	_, err = service.DeleteConfig(t.Context(), remove)
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	_, err = service.ShowConfig(t.Context(), show)
	require.NoError(t, err, "the refused delete keeps the configuration")
	requireDrops(t, h, echoRequest(t))

	unwirePipeline(t, h, agent, "port0", "test")

	free = shmalloc.FreeSize(allocator)
	_, err = service.UpdateConfig(t.Context(), update)
	require.NoError(t, err, "replace once unchained")
	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes after the replace")

	_, err = service.DeleteConfig(t.Context(), remove)
	require.NoError(t, err, "delete once unchained")
	_, err = service.ShowConfig(t.Context(), show)
	require.Equal(t, codes.NotFound, status.Code(err), "%v", err)
	_, err = service.DeleteConfig(t.Context(), remove)
	require.Equal(t, codes.NotFound, status.Code(err), "%v", err)
}
