//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"fmt"
	"math"
	"net/netip"
	"sync/atomic"
	"syscall"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3B_SessionWriteFailure verifies that a failed read, selection or
// commit preserves the original pin and prevents handoff.
func Test_L3B_SessionWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		fault, reason string
		protocol      layers.IPProtocol
		selected      int
	}{
		{"session_refresh", "session_refresh", layers.IPProtocolUDP, 0},
		{"session_copy", "session_copy", layers.IPProtocolUDP, 0},
		{"session_rebind", "session_rebind", layers.IPProtocolUDP, 1},
		{"session_insert", "session_insert", layers.IPProtocolUDP, 1},
		{"initial_syn", "session_insert", layers.IPProtocolTCP, 1},
		{"session_read", "session_read", layers.IPProtocolTCP, -1},
		{"invalid_pin_stale_incarnation", "invalid_pin", layers.IPProtocolTCP, -1},
		{"invalid_pin_disabled", "invalid_pin", layers.IPProtocolTCP, 0},
		{"real_disabled", "real_disabled", layers.IPProtocolTCP, 1},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			checkSessionWriteFailure(t, tc.fault, tc.reason, tc.protocol, tc.selected)
		})
	}
}

// sessionConfig gives two eligible servers independent identities.
func sessionConfig() objectshm.VirtualServiceConfig {
	config := objectshm.VirtualServiceConfig{
		RingCapacity:    1,
		SchedulerFlags:  objectshm.SchedulerCounter,
		SessionTimeouts: objectshm.SessionTimeouts{TCP: 60000, UDP: 60000},
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 0, To: 65535}},
		}},
	}
	for idx, address := range []string{"192.0.2.1", "192.0.2.2"} {
		config.RealServers = append(config.RealServers, objectshm.RealServer{
			Type:               objectshm.IPv4,
			DestinationAddress: netip.MustParseAddr(address),
			SourceNet:          xnetip.MustParseNetwork("198.51.100.1/32"),
			EligibleUntilMs:    math.MaxUint64,
			Incarnation:        [32]byte{byte(idx + 1)},
		})
	}
	return config
}

// sessionPipeline publishes the two servers with only A in the WRR ring.
func sessionPipeline(t *testing.T, config objectshm.VirtualServiceConfig, protocol layers.IPProtocol) (*nativetest.Dataplane, *objectshm.VirtualService, *layout.L3bSessionTableObject) {
	t.Helper()
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	owner, err := agent.Attach(instance, "l3b", 32<<20)
	require.NoError(t, err)
	table, err := objectshm.NewSessionTable(owner, "pins", 1, 64, 16)
	require.NoError(t, err)
	service, err := objectshm.NewVirtualService(owner, "pins", config, table)
	require.NoError(t, err)
	allowNativePackets(t, owner, service)
	for idx := range uint32(2) {
		require.NoError(t, service.SetRealServerState(idx, true))
	}
	require.NoError(t, service.UpdateRing([]uint32{0}))
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{service.Object(), table.Object()}, delivery))
	base := uint16(protocol) << 8
	module, err := moduleshm.NewConfig(owner, "test", []moduleshm.DestinationFilterRule{{
		VirtualService: "pins",
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		ProtoRanges:    filter.ProtoRanges{{From: base, To: base | 255}},
	}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, delivery))
	nativePipeline(t, dataplane)
	return dataplane, service, (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
}

// checkSessionWriteFailure pins one flow to A, then offers only B for new flows.
func checkSessionWriteFailure(t *testing.T, fault, reason string, protocol layers.IPProtocol, selected int) {
	t.Helper()
	config := sessionConfig()
	dataplane, service, object := sessionPipeline(t, config, protocol)
	instance := dataplane.Instance()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	positions := generation.NamedModulePositions("l3b", "test")
	require.Len(t, positions, 1)
	type pair = [2]uint64
	read := func() map[string]pair {
		t.Helper()
		counts := map[string]pair{}
		collect := func(prefix string, counters []zone.Counter) {
			for _, counter := range counters {
				for _, words := range counter.Values {
					if len(words) == 2 {
						counts[prefix+counter.Name] = pair{words[0], words[1]}
					}
				}
			}
		}
		metrics, err := generation.ModuleCounters(positions[0], nil)
		require.NoError(t, err)
		collect("module/", metrics)
		groups, err := generation.Counters([]zone.CounterTag{{Key: "object_name", Value: "pins"}, {Key: "kind", Value: "object"}})
		require.NoError(t, err)
		for _, group := range groups {
			collect("vs/", group.Counters)
		}
		return counts
	}
	frame := nativeFrame(t, false, protocol, "10.0.0.1", "192.0.2.20", 12345, 80)
	forward := func() {
		t.Helper()
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		require.Len(t, result.Output[0], len(frame)+20)
		require.Equal(t, []byte{192, 0, 2, 1}, result.Output[0][30:34])
	}
	forward()
	position := object.WorkerCursors.Get()
	require.NotNil(t, position)
	require.EqualValues(t, 1, atomic.LoadUint64(position))
	original := object.Table.Head.Load()
	require.EqualValues(t, 1, original.KeyCursor)
	key := (*layout.L3sKey)(statemap.Key(original, 0))
	value := (*layout.L3sValue)(statemap.Value(original, 0))
	keyBefore, pinBefore := *key, *value
	require.Equal(t, config.RealServers[0].Incarnation, pinBefore.Incarnation)
	require.Zero(t, pinBefore.Suppressed)
	// A fresh choice now goes to B. Only the original pin can still reach A.
	require.NoError(t, service.UpdateRing([]uint32{1}))
	attempt := frame
	switch fault {
	case "initial_syn":
		attempt = append([]byte(nil), frame...)
		attempt[14+20+13] = 0x02
	case "session_insert", "real_disabled":
		attempt = nativeFrame(t, false, protocol, "10.0.0.2", "192.0.2.20", 12346, 80)
	case "session_copy":
		require.NoError(t, statemap.InsertLayer(&object.Table, &object.CpObject.Entity.MemoryContext, statemap.Config{
			KeySize:              original.KeySize,
			ValueSize:            original.ValueSize,
			WorkerCount:          1,
			IndexSize:            128,
			ExtraBucketCount:     16,
			HashFunction:         layout.FwmapHashFnv1a,
			KeyEqualFunction:     layout.FwmapKeyEqualDefault,
			RandFunction:         layout.FwmapRandSecure,
			CopyKeyFunction:      layout.FwmapCopyKeyDefault,
			UpdateValueFunction:  layout.FwmapUpdateValueDefault,
			PromoteValueFunction: layout.FwmapPromoteValueKeepOld,
		}))
		require.Same(t, original, object.Table.Head.Load().Next.Load())
	}
	if protocol == layers.IPProtocolTCP {
		require.Len(t, attempt, 64)
		require.Equal(t, fault == "initial_syn", attempt[14+20+13]&0x02 != 0)
	} else {
		require.Len(t, attempt, 60)
	}
	want := read()
	var droppedBytes uint64
	for _, server := range config.RealServers {
		name := fmt.Sprintf("vs/real/%x", server.Incarnation)
		require.Contains(t, want, name)
		if reason != "session_read" {
			require.Contains(t, want, name+"/"+reason)
		}
	}
	front := object.Table.Head.Load()
	func() {
		if fault == "session_rebind" || fault == "invalid_pin_disabled" {
			require.NoError(t, service.SetRealServerState(0, false))
			defer func() { require.NoError(t, service.SetRealServerState(0, true)) }()
		}
		switch fault {
		case "session_read":
			// The only live slot identifies the bucket without duplicating the hash.
			require.Zero(t, front.IndexMask>>front.BucketsChunkShift)
			buckets := unsafe.Slice(front.Buckets.Get().Get(), front.IndexMask+1)
			var lock *int32
			for idx := range buckets {
				for slot, deadline := range buckets[idx].Deadline {
					if deadline != 0 {
						require.Nil(t, lock)
						require.Zero(t, buckets[idx].Idx[slot])
						require.Equal(t, pinBefore.ExpiresAt, deadline)
						lock = &buckets[idx].Lock.Cnt
					}
				}
			}
			require.NotNil(t, lock)
			const writer int32 = 2 // Exclusive owner in common/rwlock.h.
			require.True(t, atomic.CompareAndSwapInt32(lock, 0, writer))
			defer func() { require.Equal(t, writer, atomic.SwapInt32(lock, 0)) }()
		case "invalid_pin_stale_incarnation":
			// Only the incarnation differs from A. Neither server owns the failure.
			defer func() { value.Incarnation = pinBefore.Incarnation }()
			value.Incarnation[31] ^= 1
		case "real_disabled":
			require.NoError(t, service.SetRealServerState(1, false))
			defer func() { require.NoError(t, service.SetRealServerState(1, true)) }()
		case "session_refresh", "session_rebind", "initial_syn":
			defer atomic.StoreUint64(&value.Sequence, pinBefore.Sequence)
			atomic.StoreUint64(&value.Sequence, math.MaxUint64-1)
		case "session_copy", "session_insert":
			defer atomic.StoreUint32(&front.KeyCursor, front.KeyCursor)
			atomic.StoreUint32(&front.KeyCursor, front.IndexSize)
		}
		before, cursor, deadline := *value, front.KeyCursor, statemap.MaxDeadline(front)
		result, err := dataplane.Round(0, 0, attempt)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Len(t, result.Drop, 1)
		droppedBytes = uint64(len(result.Drop[0]))
		if fault == "initial_syn" {
			require.Equal(t, config.RealServers[1].DestinationAddress.AsSlice(), result.Drop[0][30:34])
		} else if protocol == layers.IPProtocolTCP {
			require.Equal(t, attempt, result.Drop[0])
		}
		require.Equal(t, keyBefore, *key)
		require.Equal(t, before, *value)
		require.Equal(t, cursor, front.KeyCursor)
		require.Equal(t, deadline, statemap.MaxDeadline(front))
	}()
	require.Equal(t, pinBefore, *value)
	wantPosition := uint64(1)
	if selected == 1 {
		wantPosition++
	}
	require.Equal(t, wantPosition, atomic.LoadUint64(position))
	got := read()
	forward()
	require.Equal(t, wantPosition, atomic.LoadUint64(position))
	if reason == "session_copy" {
		require.EqualValues(t, 1, value.Suppressed)
		require.EqualValues(t, 1, front.KeyCursor)
	}
	changed := []string{"module/rx", "module/drop", "module/" + reason, "vs/incoming", "vs/drop", "vs/" + reason}
	if selected >= 0 {
		prefix := fmt.Sprintf("vs/real/%x/", config.RealServers[selected].Incarnation)
		changed = append(changed, prefix+reason, prefix+"incoming", prefix+"drop")
	}
	for _, metric := range changed {
		require.Contains(t, want, metric)
		previous := want[metric]
		bytes := uint64(len(attempt))
		if metric == "module/drop" {
			bytes = droppedBytes
		}
		want[metric] = pair{previous[0] + 1, previous[1] + bytes}
	}
	require.Equal(t, want, got)
}

// Test_L3B_ClockMismatch verifies that a script error preserves round effects and releases the clock.
func Test_L3B_ClockMismatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		samples []uint64
		writes  uint32
	}{
		{"missing commit time", []uint64{990}, 0},
		{"unused sample after commit", []uint64{990, 1000, 1010}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane, _, object := sessionPipeline(t, sessionConfig(), layers.IPProtocolUDP)
			frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
			front := object.Table.Head.Load()
			result, err := dataplane.TimedSegmentedRound(0, 0, tc.samples, nil, [][]byte{frame})
			require.Nil(t, result)
			require.ErrorIs(t, err, syscall.EPROTO)
			require.NotErrorIs(t, err, nativetest.ErrRefused)
			require.Equal(t, tc.writes, front.KeyCursor)
			require.EqualValues(t, 1, *object.WorkerCursors.Get())
			if tc.writes == 1 {
				require.EqualValues(t, 61000, (*layout.L3sValue)(statemap.Value(front, 0)).ExpiresAt)
			}
			result, err = dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
			require.EqualValues(t, 1, front.KeyCursor)
		})
	}
}

// Test_L3B_SessionExpiry verifies that only the newly prepared target can
// receive a packet whose original pin expired before commit.
func Test_L3B_SessionExpiry(t *testing.T) {
	const expiry = 61000
	const maxPayload = math.MaxUint16 - int(helperproto.MbufHeadroom) - 18 - 20 - 8
	for _, tc := range []struct {
		name, reason string
		firstIPv6    bool
		room         uint16
		payload      int
		samples      []uint64
	}{
		{"IPv4 to IPv6", "", false, 44, 100, []uint64{60999, expiry, 61007}},
		{"IPv6 to IPv4", "", true, 44, 100, []uint64{60999, expiry, 61007}},
		{"short second buffer", "encap_buffer", false, 43, 100, []uint64{60999, expiry}},
		{"largest tagged frame to IPv4", "", true, 44, maxPayload, []uint64{60999, expiry, 61007}},
		{"second server expires", "revalidation", false, 44, 100, []uint64{60999, expiry, 61007}},
		{"second clock fails", "deadline", false, 44, 100, []uint64{60999, expiry, math.MaxUint64}},
		{"second deadline overflows", "deadline", false, 44, 100, []uint64{60999, expiry, math.MaxUint64 - 5000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := sessionConfig()
			config.Flags = objectshm.GRE
			index := 1
			if tc.firstIPv6 {
				index = 0
			}
			server := &config.RealServers[index]
			server.Type = objectshm.IPv6
			server.SourceNet = xnetip.MustParseNetwork("2001:db8::1/128")
			server.SourceOffset = 16
			server.DestinationAddress = netip.MustParseAddr("2001:db8::2")
			if tc.reason == "revalidation" {
				config.RealServers[1].EligibleUntilMs = 61007
			}
			dataplane, service, object := sessionPipeline(t, config, layers.IPProtocolUDP)
			frame := greSourceFrame(t, "10.0.0.1", netip.MustParseAddr("192.0.2.20"), 80, layers.IPv4DontFragment, 12345, make([]byte, tc.payload))
			tag := func(data []byte) []byte {
				return append(append(append([]byte{}, data[:12]...), 0x81, 0x00, 0xa0, 0x13), data[12:]...)
			}
			input := tag(frame)
			segments := [][]byte{input}
			want := func(idx int) []byte {
				real := config.RealServers[idx]
				return tag(expectedTunnelFrame(frame, pb.Encapsulation_ENCAPSULATION_GRE, real.SourceNet.Addr(), real.DestinationAddress))
			}
			first, err := dataplane.TimedSegmentedRound(0, 0, []uint64{990, 1000}, nil, segments)
			require.NoError(t, err)
			require.Empty(t, first.Drop)
			require.Equal(t, [][]byte{want(0)}, first.Output)
			front := object.Table.Head.Load()
			require.EqualValues(t, 1, front.KeyCursor)
			pin := (*layout.L3sValue)(statemap.Value(front, 0))
			before := *pin
			require.EqualValues(t, expiry, before.ExpiresAt)
			require.EqualValues(t, 1, *object.WorkerCursors.Get())
			require.NoError(t, service.UpdateRing([]uint32{1}))
			result, err := dataplane.TimedSegmentedRound(0, 0, tc.samples, []uint16{tc.room}, segments)
			require.NoError(t, err)
			require.EqualValues(t, 2, *object.WorkerCursors.Get())
			require.EqualValues(t, 1, front.KeyCursor)
			generation, err := dataplane.Instance().Pin()
			require.NoError(t, err)
			defer generation.Release()
			positions := generation.NamedModulePositions("l3b", "test")
			require.Len(t, positions, 1)
			amount := func(name string) [2]uint64 { return nativeServiceAmounts(t, dataplane.Instance(), "pins", name) }
			name := func(idx int) string { return fmt.Sprintf("real/%x", config.RealServers[idx].Incarnation) }
			require.Equal(t, [2]uint64{1, uint64(len(want(0)))}, amount(name(0)))
			received := 2 * uint64(len(input))
			dataplane.RequireModuleCounter(t, positions[0], "rx", 2, received)
			require.Equal(t, [2]uint64{2, received}, amount("incoming"))
			if tc.reason != "" {
				dataplane.RequireModuleCounter(t, positions[0], "tx", 1, uint64(len(want(0))))
				require.Empty(t, result.Output)
				require.Len(t, result.Drop, 1)
				require.Equal(t, before, *pin)
				require.EqualValues(t, expiry, statemap.MaxDeadline(front))
				bytes := uint64(len(input))
				dataplane.RequireModuleCounter(t, positions[0], tc.reason, 1, bytes)
				dataplane.RequireModuleCounter(t, positions[0], "drop", 1, uint64(len(result.Drop[0])))
				dataplane.RequireModuleCounter(t, positions[0], "repreparation", 0, 0)
				require.Equal(t, [2]uint64{1, bytes}, amount(tc.reason))
				require.Equal(t, [2]uint64{1, bytes}, amount(name(1)+"/"+tc.reason))
				require.Zero(t, amount(name(0)+"/"+tc.reason))
				require.Zero(t, amount(name(1)))
				return
			}
			require.Empty(t, result.Drop)
			require.Equal(t, [][]byte{want(1)}, result.Output)
			dataplane.RequireModuleCounter(t, positions[0], "tx", 2, uint64(len(want(0))+len(want(1))))
			dataplane.RequireModuleCounter(t, positions[0], "drop", 0, 0)
			require.Equal(t, config.RealServers[1].Incarnation, pin.Incarnation)
			require.EqualValues(t, 121007, pin.ExpiresAt)
			require.Equal(t, pin.ExpiresAt, statemap.MaxDeadline(front))
			require.Equal(t, [2]uint64{1, uint64(len(want(1)))}, amount(name(1)))
			descriptor := result.OutputDescriptors[0]
			require.EqualValues(t, 18, descriptor.NetworkOffset)
			require.EqualValues(t, 47, descriptor.TransportType)
			overhead := len(want(1)) - len(input)
			require.EqualValues(t, 18+overhead-4, descriptor.TransportOffset)
			require.EqualValues(t, 44-overhead, descriptor.Headroom)
		})
	}
}
