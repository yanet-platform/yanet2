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

	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	blackhole "github.com/yanet-platform/yanet2/modules/blackhole/controlplane"
	blackholefb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholefb/v1"
)

const (
	blackholeCPSize  = 16 * datasize.MB
	blackholeDPSize  = 4 * datasize.MB
	blackholeMemSize = 2 * datasize.MB
)

// newBlackholeHarness returns a one-worker harness of the device loading
// blackhole, with an agent attached and nothing published.
func newBlackholeHarness(t *testing.T, deviceName string) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()

	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(blackholeCPSize),
		DPMemory:    uint64(blackholeDPSize),
		Workers:     1,
		Devices:     []string{deviceName},
		Modules:     []string{"blackhole"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(harness.Instance(), "bh-test", uint64(blackholeMemSize))
	require.NoError(t, err)
	return harness, owner
}

// newBlackholeService returns a blackhole service publishing natively
// through the agent, delivering each generation to the harness's workers.
func newBlackholeService(harness *nativetest.Dataplane, owner *agent.Agent) *blackhole.BlackholeService {
	backend := blackhole.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))
	return blackhole.NewBlackholeService(backend)
}

// wirePipeline wires a chain[blackhole:configName] -> pipeline -> plain device
// topology so packets injected on deviceName pass through the blackhole module.
func wirePipeline(
	t *testing.T,
	harness *nativetest.Dataplane,
	owner *agent.Agent,
	deviceName, configName string,
) *layout.CpDevice {
	t.Helper()

	deliver := cpconfig.WithDelivery(harness.Deliver)
	require.NoError(t, cpconfig.UpdateFunctions(owner.Instance, []cpconfig.FunctionConfig{{
		Name: configName,
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{
				Name: configName + "_chain",
				Modules: []cpconfig.ChainModuleConfig{
					{Type: "blackhole", Name: configName},
				},
			},
		}},
	}}, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(owner.Instance, []cpconfig.PipelineConfig{
		{Name: configName, Functions: []string{configName}},
		{Name: "dummy"},
	}, deliver))
	return updatePlainDevice(t, harness, owner, cpconfig.DeviceConfig{
		Name:   deviceName,
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
}

// updatePlainDevice replaces the pipelines assigned to the ingress port.
func updatePlainDevice(t *testing.T, harness *nativetest.Dataplane, owner *agent.Agent, config cpconfig.DeviceConfig) *layout.CpDevice {
	t.Helper()
	device, err := cpconfig.NewPlainDevice(owner, config)
	require.NoError(t, err)
	err = cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, cpconfig.WithDelivery(harness.Deliver))
	require.NoError(t, err)
	return device
}

// unwirePipeline undoes wirePipeline: it clears the device's pipelines,
// then deletes both pipelines and the function, so no chain runs the
// blackhole module any longer.
func unwirePipeline(
	t *testing.T,
	harness *nativetest.Dataplane,
	owner *agent.Agent,
	deviceName, configName string,
) {
	t.Helper()

	updatePlainDevice(t, harness, owner, cpconfig.DeviceConfig{Name: deviceName})
	deliver := cpconfig.WithDelivery(harness.Deliver)
	require.NoError(t, cpconfig.DeletePipeline(owner.Instance, configName, deliver))
	require.NoError(t, cpconfig.DeletePipeline(owner.Instance, "dummy", deliver))
	require.NoError(t, cpconfig.DeleteFunction(owner.Instance, configName, deliver))
}

// echoRequest returns an ICMP echo request over IPv4.
func echoRequest(t *testing.T, sequence uint16) gopacket.Packet {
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
		Seq:      sequence,
	}

	return xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
}

// requireDrops verifies that the harness drops the packet unchanged and
// emits nothing.
func requireDrops(t *testing.T, h *nativetest.Dataplane, pkt gopacket.Packet) {
	t.Helper()

	result, err := h.Round(0, 0, pkt.Data())
	require.NoError(t, err)
	require.Empty(t, result.Output, "blackhole must not forward any packets")
	require.Len(t, result.Drop, 1, "blackhole must drop the packet")
	require.Equal(t, pkt.Data(), result.Drop[0])
}

// Test_Blackhole_DropsAllPackets verifies that the blackhole module drops every
// injected packet regardless of its content.
func Test_Blackhole_DropsAllPackets(t *testing.T) {
	h, agent := newBlackholeHarness(t, "port0")
	service := newBlackholeService(h, agent)
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(blackholefb.NewUpdateConfigRequest("test")))
	require.NoError(t, err)
	wirePipeline(t, h, agent, "port0", "test")

	frames := [][]byte{echoRequest(t, 1).Data(), echoRequest(t, 2).Data(), echoRequest(t, 3).Data()}
	result, err := h.Round(0, 0, frames...)
	require.NoError(t, err)
	require.Empty(t, result.Output, "blackhole must not forward any packets")
	require.ElementsMatch(t, frames, result.Drop)

	pinned, err := h.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	counters, err := pinned.ModuleCounters(zone.ModulePosition{
		Device: "port0", Pipeline: "test", Function: "test", Chain: "test_chain",
		ModuleType: "blackhole", ModuleName: "test",
	}, []string{"drop"})
	require.NoError(t, err)
	require.Len(t, counters, 1)
	require.Equal(t, [][]uint64{{3, uint64(len(frames[0]) + len(frames[1]) + len(frames[2]))}}, counters[0].Values)
}

// Test_Blackhole_RefusesOverlongName verifies that the service refuses a
// name the module header cannot hold whole as an invalid argument.
//
// The request skips the API's validation, so only the build refuses it,
// and the refused build leaves the agent's memory as it was.
func Test_Blackhole_RefusesOverlongName(t *testing.T) {
	h, agent := newBlackholeHarness(t, "port0")
	service := newBlackholeService(h, agent)
	allocator := &agent.Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)

	name := strings.Repeat("n", len(layout.CpModule{}.Name))
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(blackholefb.NewUpdateConfigRequest(name)))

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
	service := newBlackholeService(h, agent)
	request := fbtest.Receive(blackholefb.NewUpdateConfigRequest("test"))
	_, err := service.UpdateConfig(t.Context(), request)
	require.NoError(t, err)
	wirePipeline(t, h, agent, "port0", "test")
	allocator := &agent.Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)

	published := h.Instance().Cp.CpConfigGen.Get().Gen
	restore := nativetest.LeaveOnly(t, allocator)
	_, err = service.UpdateConfig(t.Context(), request)
	restore()

	require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
	require.Equal(t, published, h.Instance().Cp.CpConfigGen.Get().Gen)
	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes")
	requireDrops(t, h, echoRequest(t, 1))
}

// Test_Blackhole_ReplaceAndDeleteWhileChained verifies that a
// configuration a chain runs is replaced in place and refuses to be
// deleted, and that once no chain runs it, it is replaced and deleted.
//
// A replacement gives back the bytes of the configuration it replaces.
func Test_Blackhole_ReplaceAndDeleteWhileChained(t *testing.T) {
	h, agent := newBlackholeHarness(t, "port0")
	service := newBlackholeService(h, agent)
	allocator := &agent.Agent.BlockAllocator
	update := fbtest.Receive(blackholefb.NewUpdateConfigRequest("test"))
	show := fbtest.Receive(blackholefb.NewShowConfigRequest("test"))
	remove := fbtest.Receive(blackholefb.NewDeleteConfigRequest("test"))
	_, err := service.UpdateConfig(t.Context(), update)
	require.NoError(t, err)
	device := wirePipeline(t, h, agent, "port0", "test")

	free := shmalloc.FreeSize(allocator)
	_, err = service.UpdateConfig(t.Context(), update)
	require.NoError(t, err, "replace while chained")
	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes after the replace")
	requireDrops(t, h, echoRequest(t, 1))

	_, err = service.DeleteConfig(t.Context(), remove)
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	_, err = service.ShowConfig(t.Context(), show)
	require.NoError(t, err, "the refused delete keeps the configuration")
	requireDrops(t, h, echoRequest(t, 2))

	unwirePipeline(t, h, agent, "port0", "test")
	require.NoError(t, cpconfig.FreePlainDevice(device))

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
