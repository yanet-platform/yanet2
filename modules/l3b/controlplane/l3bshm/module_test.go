//go:build linux && (amd64 || arm64)

package l3bshm_test

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm/l3bobjecttest"
	"golang.org/x/sync/errgroup"
)

// newDataplane starts a separate dataplane process with one l3b input device.
func newDataplane(t *testing.T) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Modules:     []string{"l3b", "forward"},
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{l3bobjectshm.VirtualServiceObjectType, l3bobjectshm.SessionTableObjectType},
	})
	owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
	require.NoError(t, err)
	return dataplane, owner
}

// destinationRules returns both destination families and a duplicate link.
func destinationRules() []l3bshm.DestinationFilterRule {
	return []l3bshm.DestinationFilterRule{
		{
			VirtualService: "svc",
			Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s:          []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			ProtoRanges: filter.ProtoRanges{
				{From: 0, To: 65535},
			},
		},
		{VirtualService: "svc"},
	}
}

// Test_Module_AllocationFailures verifies failed links and classifiers unwind.
func Test_Module_AllocationFailures(t *testing.T) {
	_, owner := newDataplane(t)
	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		module, err := l3bshm.NewModule(owner, "test", destinationRules())
		if err != nil {
			require.Nil(t, module)
			return err
		}
		return l3bshm.FreeModule(module)
	})
}

// Test_Module_LinksAndRefusals verifies absent counters, deduplicated links and
// name validation before any allocation.
func Test_Module_LinksAndRefusals(t *testing.T) {
	_, owner := newDataplane(t)
	before := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	module, err := l3bshm.NewModule(owner, "test", destinationRules())
	require.NoError(t, err)
	view := (*layout.L3bModuleConfig)(unsafe.Pointer(module))
	require.EqualValues(t, 1, module.ObjectCount)
	require.Equal(t, []uint64{0, 0}, unsafe.Slice(view.RuleObjectLinks.Get(), 2))
	require.Equal(t, []uint64{uint64(layout.CounterInvalid), uint64(layout.CounterInvalid)}, unsafe.Slice(view.RuleLinkCounterIds.Get(), 2))
	require.NoError(t, l3bshm.FreeModule(module))
	require.Equal(t, before, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
	module, err = l3bshm.NewModule(owner, "test", []l3bshm.DestinationFilterRule{{VirtualService: ""}})
	require.Nil(t, module)
	require.ErrorIs(t, err, l3bshm.ErrInvalidConfig)
	require.Equal(t, before, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
}

// packet builds an IPv4 TCP or UDP client flow with valid checksums.
func packet(t *testing.T, protocol layers.IPProtocol, port uint16) []byte {
	t.Helper()
	ethernet := layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
		EthernetType: layers.EthernetTypeIPv4,
	}
	ipv4 := layers.IPv4{Version: 4, TTL: 64, Protocol: protocol, SrcIP: net.IPv4(10, 0, 0, 1), DstIP: net.IPv4(192, 168, 1, 1)}
	if protocol == layers.IPProtocolTCP {
		tcp := layers.TCP{SrcPort: layers.TCPPort(port), DstPort: 80, Seq: 1, Window: 1024}
		require.NoError(t, tcp.SetNetworkLayerForChecksum(&ipv4))
		return xpacket.LayersToPacket(t, &ethernet, &ipv4, &tcp).Data()
	}
	udp := layers.UDP{SrcPort: layers.UDPPort(port), DstPort: 80}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ipv4))
	return xpacket.LayersToPacket(t, &ethernet, &ipv4, &udp).Data()
}

// publishPipeline wires the native module into a plain device input.
func publishPipeline(t *testing.T, dataplane *nativetest.Dataplane, owner *agent.Agent, module *layout.CpModule) {
	t.Helper()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	sink, err := forwardshm.NewConfig(
		owner, "sink", []forwardshm.ForwardRule{
			{
				Target:  "port0",
				Mode:    forwardshm.ModeOut,
				Counter: "out",
				Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			},
		},
	)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module, sink}, delivery))
	functions := []cpconfig.FunctionConfig{
		{
			Name: "test",
			Chains: []cpconfig.FunctionChainConfig{
				{
					Weight: 1,
					Chain: cpconfig.ChainConfig{
						Name: "test",
						Modules: []cpconfig.ChainModuleConfig{
							{Type: "l3b", Name: "test"},
							{Type: "forward", Name: "sink"},
						},
					},
				},
			},
		},
	}
	require.NoError(t, cpconfig.UpdateFunctions(owner.Instance, functions, delivery))
	pipelines := []cpconfig.PipelineConfig{
		{
			Name:      "input",
			Functions: []string{"test"},
		},
		{Name: "output"},
	}
	require.NoError(t, cpconfig.UpdatePipelines(owner.Instance, pipelines, delivery))
	device, err := cpconfig.NewPlainDevice(
		owner, cpconfig.DeviceConfig{
			Name: "port0",
			Input: []cpconfig.DevicePipelineConfig{
				{Name: "input", Weight: 1},
			},
			Output: []cpconfig.DevicePipelineConfig{
				{Name: "output", Weight: 1},
			},
		},
	)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, delivery))
}

// Test_Module_SecondMappingAndSessionContinuity verifies the helper resolves
// per-real counters and keeps counting pinned traffic after the ring empties.
//
// A replacement over the same table retains pins, cursor tokens and deadlines.
func Test_Module_SecondMappingAndSessionContinuity(t *testing.T) {
	dataplane, owner := newDataplane(t)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	table, err := l3bobjectshm.NewSessionTable(owner, "svc", 1, 64, 16)
	require.NoError(t, err)
	config := l3bobjectshm.VirtualServiceConfig{
		SourceFilterRules: []l3bobjectshm.SourceFilterRule{
			{
				Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			},
		},
		RealServers: []l3bobjectshm.RealServer{
			{
				Type:               l3bobjectshm.IPv4,
				DestinationAddress: netip.MustParseAddr("172.16.0.10"),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.1/32"),
			},
		},
		RingCapacity: 1,
	}
	service, err := l3bobjectshm.NewVirtualService(owner, "svc", table, config)
	require.NoError(t, err)
	require.NoError(t, service.SetRealServerState(0, true))
	require.NoError(t, service.UpdateRing([]uint32{0}))
	require.NoError(t, service.Publish(owner, delivery))
	module, err := l3bshm.NewModule(owner, "test", destinationRules())
	require.NoError(t, err)
	publishPipeline(t, dataplane, owner, module)
	require.NoError(t, dataplane.SetTime(time.Unix(1000, 0)))
	packets, bytes, err := l3bobjecttest.ReadServiceCounter(owner.Instance, "svc", "real/0")
	require.NoError(t, err)
	require.Zero(t, packets)
	require.Zero(t, bytes)
	tcp, udp := packet(t, layers.IPProtocolTCP, 12345), packet(t, layers.IPProtocolUDP, 12346)
	for _, frame := range [][]byte{tcp, udp} {
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		parsed := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
		outer := parsed.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
		require.Equal(t, net.IPv4(172, 16, 0, 10).To4(), outer.DstIP)
		require.Equal(t, layers.IPProtocolIPv4, outer.Protocol)
	}
	sessions, next, now, err := service.ReadSessions(owner, 0, 1)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	require.NotZero(t, next)
	second, done, _, err := service.ReadSessions(owner, next, 1000)
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Zero(t, done)
	require.EqualValues(t, now+60_000_000_000, sessions[0].ExpiresAt)
	checkSessionSnapshots(t, table.View(), now)
	require.NoError(t, service.UpdateRing(nil))
	result, err := dataplane.Round(0, 0, tcp)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	packets, bytes, err = l3bobjecttest.ReadServiceCounter(owner.Instance, "svc", "real/0")
	require.NoError(t, err)
	require.EqualValues(t, 3, packets)
	require.EqualValues(t, 2*len(tcp)+len(udp), bytes)
	replacement, err := l3bobjectshm.NewVirtualService(owner, "svc", table, config)
	require.NoError(t, err)
	require.NoError(t, replacement.SetRealServerState(0, true))
	require.NoError(t, replacement.Publish(owner, delivery))
	require.NoError(t, service.Free())
	result, err = dataplane.Round(0, 0, tcp)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	pins, _, _, err := replacement.ReadSessions(owner, 0, 1000)
	require.NoError(t, err)
	require.Len(t, pins, 2)
	require.NoError(t, dataplane.SetTime(time.Unix(1061, 0)))
	pins, _, _, err = replacement.ReadSessions(owner, 0, 1000)
	require.NoError(t, err)
	require.Empty(t, pins)
}

// Test_Module_RestartKeepsOldTrafficUntilReplacement verifies that a successor
// starts with a fresh table and reclaims the old agent only after its last link.
func Test_Module_RestartKeepsOldTrafficUntilReplacement(t *testing.T) {
	dataplane, owner := newDataplane(t)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	table, err := l3bobjectshm.NewSessionTable(owner, "svc", 1, 64, 16)
	require.NoError(t, err)
	config := l3bobjectshm.VirtualServiceConfig{
		SourceFilterRules: []l3bobjectshm.SourceFilterRule{{Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}}},
		RealServers: []l3bobjectshm.RealServer{{Type: l3bobjectshm.IPv4,
			DestinationAddress: netip.MustParseAddr("172.16.0.10"), SourceNet: xnetip.MustParseNetwork("192.0.2.1/32")}},
		RingCapacity: 1,
	}
	service, err := l3bobjectshm.NewVirtualService(owner, "svc", table, config)
	require.NoError(t, err)
	require.NoError(t, service.SetRealServerState(0, true))
	require.NoError(t, service.UpdateRing([]uint32{0}))
	require.NoError(t, service.Publish(owner, delivery))
	module, err := l3bshm.NewModule(owner, "test", destinationRules())
	require.NoError(t, err)
	publishPipeline(t, dataplane, owner, module)
	frame := packet(t, layers.IPProtocolTCP, 12345)
	result, err := dataplane.Round(0, 0, frame)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	require.NoError(t, service.UpdateRing(nil))
	successor, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
	require.NoError(t, err)
	result, err = dataplane.Round(0, 0, frame)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	replacementTable, err := l3bobjectshm.NewSessionTable(successor, "svc", 1, 64, 16)
	require.NoError(t, err)
	replacement, err := l3bobjectshm.NewVirtualService(successor, "svc", replacementTable, config)
	require.NoError(t, err)
	require.NoError(t, replacement.SetRealServerState(0, true))
	require.NoError(t, replacement.Publish(successor, delivery))
	pins, _, _, err := replacement.ReadSessions(successor, 0, 100)
	require.NoError(t, err)
	require.Empty(t, pins)
	module, err = l3bshm.NewModule(successor, "test", destinationRules())
	require.NoError(t, err)
	publishPipeline(t, dataplane, successor, module)
	for _, entry := range dataplane.Instance().Agents() {
		if entry.Name == "l3b" {
			require.Zero(t, entry.Superseded)
		}
	}
	result, err = dataplane.Round(0, 0, frame)
	require.NoError(t, err)
	require.Len(t, result.Drop, 1)
	require.NoError(t, replacement.UpdateRing([]uint32{0}))
	result, err = dataplane.Round(0, 0, frame)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	pins, _, _, err = replacement.ReadSessions(successor, 0, 100)
	require.NoError(t, err)
	require.Len(t, pins, 1)
}

// checkSessionSnapshots exercises partial and expired records in slots created
// by real packets, without reimplementing session insertion.
func checkSessionSnapshots(t *testing.T, table *layout.L3bSessionTableObject, now uint64) {
	t.Helper()
	layer := table.Table.Head.Get()
	var key *layout.L3sKey
	var value *layout.L3sValue
	for slot := range layer.KeyCursor {
		candidate := (*layout.L3sKey)(statemap.Key(layer, slot))
		if candidate != nil && candidate.SrcPort == 12345 {
			key = candidate
			value = (*layout.L3sValue)(statemap.Value(layer, slot))
			break
		}
	}
	require.NotNil(t, key)
	require.NotNil(t, value)
	originalKey, originalValue := *key, *value
	for _, tc := range []struct {
		name        string
		keyFamily   uint8
		valueFamily uint8
		expiration  uint64
		present     bool
	}{
		{"live", 4, 4, originalValue.ExpiresAt, true},
		{"partial key", 0, 4, originalValue.ExpiresAt, false},
		{"partial value", 4, 0, originalValue.ExpiresAt, false},
		{"expired", 4, 4, now, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key.Family, value.Family, value.ExpiresAt = tc.keyFamily, tc.valueFamily, tc.expiration
			sessions, _ := l3bobjectshm.ReadSessions(table, now, 0, 100)
			found := false
			for _, session := range sessions {
				if session.SourcePort == 12345 {
					found = true
					require.True(t, session.SourceAddress.Is4())
					require.Greater(t, session.ExpiresAt, now)
				}
			}
			require.Equal(t, tc.present, found)
		})
	}
	*key, *value = originalKey, originalValue
	t.Run("expiry changes during read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var group errgroup.Group
		t.Cleanup(func() {
			cancel()
			require.NoError(t, group.Wait())
			*value = originalValue
		})
		group.Go(func() error {
			for ctx.Err() == nil {
				atomic.StoreUint64(&value.ExpiresAt, now)
				atomic.StoreUint64(&value.ExpiresAt, originalValue.ExpiresAt)
			}
			return nil
		})
		for range 10000 {
			sessions, _ := l3bobjectshm.ReadSessions(table, now, 0, 100)
			for _, session := range sessions {
				require.Greater(t, session.ExpiresAt, now)
			}
		}
	})
}
