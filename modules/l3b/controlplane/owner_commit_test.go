//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"net/netip"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3B_OwnerCommit verifies that attaching an agent does not revoke
// the published service while a packet commits.
func Test_L3B_OwnerCommit(t *testing.T) {
	for _, protocol := range []layers.IPProtocol{layers.IPProtocolTCP, layers.IPProtocolUDP} {
		for _, operation := range []string{"insert", "refresh", "rebind", "reverse"} {
			if protocol == layers.IPProtocolTCP && operation == "rebind" {
				continue
			}
			for _, attachment := range []string{"unrelated", "l3b"} {
				t.Run(protocol.String()+"/"+operation+"/"+attachment, func(t *testing.T) {
					checkOwnerCommit(t, protocol, operation, attachment)
				})
			}
		}
	}
}

// Test_L3B_OwnerCommit_Pause verifies that a deadline cannot resume a
// pending insert before takeover and a panic leaves the helper usable.
func Test_L3B_OwnerCommit_Pause(t *testing.T) {
	for _, name := range []string{"timeout", "panic"} {
		t.Run(name, func(t *testing.T) {
			dataplane := nativeDataplaneWorkers(t, 2)
			instance := dataplane.Instance()
			owner, err := agent.Attach(instance, "l3b", 32<<20)
			require.NoError(t, err)
			client := netip.MustParseAddr("198.51.100.7")
			vip := netip.MustParseAddr("192.0.2.20")
			router := netip.MustParseAddr("203.0.113.9")
			request, _ := reverseICMPFrames(t, client, vip, router, layers.IPProtocolTCP, 53001, 443)
			service := ownerCommitPipeline(t, dataplane, owner, sessionConfig(), vip, layers.IPProtocolTCP)
			require.NoError(t, service.UpdateRing([]uint32{1}))
			frames := [2][]byte{request, request}
			samples := [2][]uint64{}
			if name == "panic" {
				require.PanicsWithValue(t, "paused", func() {
					dataplane.PausedRoundPair(0, frames, samples, nativetest.RoundCheckpoint, func() { panic("paused") })
				})
				// Shutdown also checks the client packet zone balance.
				count, err := dataplane.PoolCount()
				require.NoError(t, err)
				require.Zero(t, count)
				return
			}

			generation, err := instance.Pin()
			require.NoError(t, err)
			defer generation.Release()
			results, err := dataplane.PausedRoundPair(0, frames, samples, nativetest.RoundCheckpoint, func() {
				time.Sleep(2300 * time.Millisecond)
				_, err := agent.Attach(instance, "l3b", 16<<20)
				require.NoError(t, err)
			})
			require.ErrorIs(t, err, syscall.ETIMEDOUT)
			require.Zero(t, results)
			require.Zero(t, nativeServiceAmounts(t, instance, "pins", "revalidation"))
		})
	}
}

func checkOwnerCommit(t *testing.T, protocol layers.IPProtocol, operation, attachment string) {
	t.Helper()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	owner, err := agent.Attach(instance, "l3b", 32<<20)
	require.NoError(t, err)
	config := sessionConfig()
	config.SessionTimeouts.Other = 12345
	if attachment == "unrelated" {
		config.RealServers[0].EligibleUntilMs = 61000
	}
	client := netip.MustParseAddr("198.51.100.7")
	vip := netip.MustParseAddr("192.0.2.20")
	router := netip.MustParseAddr("203.0.113.9")
	request, message := reverseICMPFrames(t, client, vip, router, protocol, 53001, 443)
	service := ownerCommitPipeline(t, dataplane, owner, config, vip, protocol)
	forward := func(result *nativetest.RoundResult, frame []byte, destination byte) {
		t.Helper()
		require.NotNil(t, result)
		require.Zero(t, result.OutstandingMbufs)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		require.Len(t, result.Output[0], len(frame)+20)
		require.Equal(t, []byte{192, 0, 2, destination}, result.Output[0][30:34])
		require.Equal(t, frame[14:], result.Output[0][34:])
	}
	if operation != "insert" {
		setWorkerMillis(t, dataplane, 1000)
		seed, err := dataplane.TimedSegmentedRound(0, 0, []uint64{}, nil, [][]byte{request})
		require.NoError(t, err)
		forward(seed, request, 1)
	}
	require.NoError(t, service.UpdateRing([]uint32{1}))
	if operation == "rebind" {
		require.NoError(t, service.SetRealServerState(0, false))
	}
	setWorkerMillis(t, dataplane, 1003)
	frame := request
	deadline := uint64(61003)
	if operation == "reverse" {
		frame = message
		deadline = 1003 + 12345
	}
	selected := byte(1)
	if operation == "rebind" || operation == "insert" {
		selected = 2
	}
	var successor *agent.Agent
	func() {
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		virtual := generation.LookupObject(objectshm.VirtualServiceObjectType, "pins")
		require.Same(t, service.Object(), virtual)
		publisher := virtual.Entity.Agent.Get()
		require.Same(t, owner.Agent, publisher)
		table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(objectshm.SessionTableObjectType, "pins")))
		require.NotNil(t, table)
		front := table.Table.Head.Load()
		require.NotNil(t, front)
		keys := front.KeyCursor
		_, before, err := objectshm.ReadSlot(front, 0)
		require.NoError(t, err)
		if operation == "insert" {
			require.Zero(t, keys)
			require.Zero(t, before.Sequence)
		} else {
			require.EqualValues(t, 1, keys)
			require.EqualValues(t, 2, before.Sequence)
			require.EqualValues(t, 61000, before.ExpiresAt)
			require.Equal(t, config.RealServers[0].Incarnation, before.Incarnation)
		}

		// Worker one contends for the same key while worker zero holds the bucket.
		// The helper signals only after that round finishes with worker zero paused.
		results, pairErr := dataplane.PausedRoundPair(
			0, [2][]byte{frame, request}, [2][]uint64{}, nativetest.RoundCheckpoint, func() {
				// Worker one has accounted for its drop while worker zero is still in the packet path.
				require.Equal(t, [2]uint64{1, uint64(len(request))}, nativeServiceAmounts(t, instance, "pins", "session_read"))
				require.Zero(t, nativeServiceAmounts(t, instance, "pins", "revalidation"))
				if attachment == "unrelated" {
					// The other worker reaches both expiry boundaries while
					// worker zero is paused between encapsulation and commit.
					workers := unsafe.Slice(instance.Dp.Workers.Get(), 2)
					atomic.StoreUint64(&workers[1].Get().CurrentTime, 61000*1_000_000)
				}
				successor, err = agent.Attach(instance, attachment, 16<<20)
				require.NoError(t, err)
				require.Equal(t, publisher.Pid, successor.Agent.Pid)
				require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
			},
		)
		require.NoError(t, pairErr)
		require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
		require.NotNil(t, results[1])
		require.Zero(t, results[1].OutstandingMbufs)
		require.Empty(t, results[1].Output)
		require.Equal(t, [][]byte{request}, results[1].Drop)
		require.Equal(t, [2]uint64{1, uint64(len(request))}, nativeServiceAmounts(t, instance, "pins", "session_read"))
		_, after, err := objectshm.ReadSlot(front, 0)
		require.NoError(t, err)
		revalidation := nativeServiceAmounts(t, instance, "pins", "revalidation")
		forward(results[0], frame, selected)
		require.Zero(t, revalidation)
		require.EqualValues(t, 1, front.KeyCursor)
		require.Equal(t, before.Sequence+2, after.Sequence)
		require.Equal(t, deadline, after.ExpiresAt)
		require.Equal(t, config.RealServers[selected-1].Incarnation, after.Incarnation)
		if attachment != "l3b" {
			return
		}
		// A second attachment can immediately reclaim the unpublished middle owner.
		if operation == "reverse" {
			successor, err = agent.Attach(instance, "l3b", 16<<20)
			require.NoError(t, err)
			retained := -1
			for _, entry := range instance.Agents() {
				if entry.Name == "l3b" {
					retained = entry.Superseded
				}
			}
			require.Equal(t, 1, retained)
		}
		for idx := range config.RealServers {
			config.RealServers[idx].EligibleUntilMs = 5000
		}
		replacement, err := objectshm.NewReplacement(successor, generation, "pins", config)
		require.NoError(t, err)
		allowNativePackets(t, successor, replacement)
		next := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(replacement.Object()))
		next.Incarnation = (*layout.L3bVirtualServiceObject)(unsafe.Pointer(virtual)).Incarnation
		require.Same(t, table, next.VirtualService.SessionTable.Get())
		require.NoError(t, replacement.SetRealServerState(0, operation != "rebind"))
		require.NoError(t, replacement.SetRealServerState(1, true))
		require.NoError(t, replacement.UpdateRing([]uint32{1}))
		require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{replacement.Object()}, cpconfig.WithDelivery(dataplane.Deliver)))
	}()
	if attachment != "l3b" {
		return
	}
	// Resolve everything anew after releasing the old generation.
	current, err := instance.Pin()
	require.NoError(t, err)
	defer current.Release()
	virtual := current.LookupObject(objectshm.VirtualServiceObjectType, "pins")
	shared := current.LookupObject(objectshm.SessionTableObjectType, "pins")
	require.NotNil(t, virtual)
	require.NotNil(t, shared)
	require.Same(t, successor.Agent, virtual.Entity.Agent.Get())
	require.NotNil(t, shared.Entity.Agent.Get())
	table := (*layout.L3bSessionTableObject)(unsafe.Pointer(shared))
	require.Same(t, table, (*layout.L3bVirtualServiceObject)(unsafe.Pointer(virtual)).VirtualService.SessionTable.Get())
	setWorkerMillis(t, dataplane, 1013)
	resumed, err := dataplane.TimedSegmentedRound(1, 0, []uint64{}, nil, [][]byte{frame})
	require.NoError(t, err)
	forward(resumed, frame, selected)
	// The new descriptor must include both workers' events exactly once across takeover.
	require.Equal(t, [2]uint64{1, uint64(len(request))}, nativeServiceAmounts(t, instance, "pins", "session_read"))
	require.Zero(t, nativeServiceAmounts(t, instance, "pins", "revalidation"))
	packets, size := uint64(3), uint64(len(request)+2*len(frame))
	if operation != "insert" {
		packets++
		size += uint64(len(request))
	}
	require.Equal(t, [2]uint64{packets, size}, nativeServiceAmounts(t, instance, "pins", "incoming"))
	front := table.Table.Head.Load()
	require.EqualValues(t, 1, front.KeyCursor)
	_, record, err := objectshm.ReadSlot(front, 0)
	require.NoError(t, err)
	require.Equal(t, config.RealServers[selected-1].Incarnation, record.Incarnation)
	require.Equal(t, deadline+10, record.ExpiresAt)
}

// The reverse delivery fixture needs two worker cursors for paired rounds.
func ownerCommitPipeline(t *testing.T, dataplane *nativetest.Dataplane, owner *agent.Agent, config objectshm.VirtualServiceConfig, vip netip.Addr, protocol layers.IPProtocol) *objectshm.VirtualService {
	t.Helper()
	table, err := objectshm.NewSessionTable(owner, "pins", 2, 64, 16)
	require.NoError(t, err)
	service, err := objectshm.NewVirtualService(owner, "pins", config, table)
	require.NoError(t, err)
	allowNativePackets(t, owner, service)
	virtual := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object()))
	virtual.Incarnation = [32]byte{5}
	for idx := range uint32(2) {
		require.NoError(t, service.SetRealServerState(idx, true))
	}
	require.NoError(t, service.UpdateRing([]uint32{0}))
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{service.Object(), table.Object()}, delivery))
	network, err := xnetip.ContiguousFromCIDR4(vip, 32)
	require.NoError(t, err)
	base := uint16(protocol) << 8
	module, err := moduleshm.NewConfig(owner, "test", []moduleshm.DestinationFilterRule{{
		VirtualService: "pins",
		VIP:            vip,
		Port:           new(uint32(443)),
		Protocol:       uint8(protocol),
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{network},
		ProtoRanges:    filter.ProtoRanges{{From: base, To: base | 255}},
	}})
	require.NoError(t, err)
	balancer := (*layout.ModuleConfig)(unsafe.Pointer(module))
	balancer.Incarnation = [32]byte{4}
	projected := unrdupconfig.Service{
		VIP:               vip,
		Incarnation:       [32]byte{3},
		ModuleIncarnation: balancer.Incarnation,
		Peers:             []netip.Addr{},
		Locals:            []netip.Addr{netip.MustParseAddr("203.0.113.2"), netip.MustParseAddr("2001:db8:f::2")},
		Ingress:           "port0",
		FanoutRate:        10,
		FanoutBurst:       10,
		Endpoints:         []unrdupconfig.Endpoint{{Port: 443, Proto: uint8(protocol), VSIncarnation: virtual.Incarnation}},
	}
	distributor, err := unrdupshm.NewConfig(owner, "reverse", unrdupconfig.Config{SourceV4: xnetip.MustParseNetwork4("203.0.113.2/32"), SourceV6: xnetip.MustParseNetwork6("2001:db8:f::2/128"), Services: []unrdupconfig.Service{projected}})
	require.NoError(t, err)
	for _, candidate := range []*layout.CpModule{module, distributor} {
		generation, err := owner.Instance.Pin()
		require.NoError(t, err)
		err = objectshm.PublishLinked(t.Context(), owner, generation, candidate, delivery)
		generation.Release()
		require.NoError(t, err)
	}
	nativePipeline(t, dataplane, cpconfig.ChainModuleConfig{Type: "unrdup", Name: "reverse"})
	return service
}
