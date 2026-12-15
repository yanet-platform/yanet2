//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

// Test_L3B_ReverseICMPFanout checks that a reservation funds both peer families or neither and retains fractional credit.
func Test_L3B_ReverseICMPFanout(t *testing.T) {
	local4 := netip.MustParseAddr("203.0.113.2")
	local6 := netip.MustParseAddr("2001:db8:f::2")
	peer4 := netip.MustParseAddr("203.0.113.1")
	peer6 := netip.MustParseAddr("2001:db8:e::1")
	configure := func(service *unrdupshm.Service) {
		service.Peers = []netip.Addr{peer4, peer6}
		service.Locals = []netip.Addr{local4, local6}
		service.FanoutRate = 3
		service.FanoutBurst = 3
	}
	for _, tc := range []struct {
		family, client, vip, router string
		protocol                    layers.IPProtocol
	}{
		{"IPv4", "198.51.100.7", "192.0.2.20", "203.0.113.9", layers.IPProtocolUDP},
		{"IPv6", "2001:db8:c::7", "2001:db8:a::20", "2001:db8:d::1", layers.IPProtocolTCP},
	} {
		t.Run(tc.family, func(t *testing.T) {
			client := netip.MustParseAddr(tc.client)
			vip := netip.MustParseAddr(tc.vip)
			router := netip.MustParseAddr(tc.router)
			_, message := reverseICMPFrames(t, client, vip, router, tc.protocol, 53001, 443)
			_, competing := reverseICMPFrames(t, client.Next(), vip, router, tc.protocol, 53001, 443)
			want := [][]byte{
				reverseICMPClone(t, message, local4, peer4),
				reverseICMPClone(t, message, local6, peer6),
			}
			dataplane, _, table := reverseDeliveryPipeline(t, sessionConfig(), vip, tc.protocol, configure)
			generation, err := dataplane.Instance().Pin()
			require.NoError(t, err)
			defer generation.Release()
			positions, known := cpconfig.ModulePositions(generation, "unrdup", "reverse")
			require.True(t, known)
			require.Len(t, positions, 1)
			var received, sent, exhausted, droppedBytes uint64
			for _, step := range []struct {
				now    uint64
				funded bool
				batch  bool
			}{
				{1000, true, false},  // Three credits leave one after the first pair.
				{1000, false, false}, // One credit cannot fund a partial fanout.
				{1333, false, false}, // 1.999 credits.
				{1334, true, true},   // 2.002 credits fund just the first of two errors.
				{1999, false, false}, // 1.997 credits.
				{2000, true, false},  // Exactly two, including the 0.002 carried at 1334.
			} {
				frames := [][][]byte{{message}}
				samples := []uint64{step.now, step.now}
				if step.batch {
					frames = append(frames, [][]byte{competing})
					samples = append(samples, step.now, step.now)
				}
				result, err := dataplane.TimedSegmentedRound(0, 0, samples, nil, frames...)
				require.NoError(t, err, "time %d", step.now)
				received += uint64(len(frames))
				if step.funded {
					require.ElementsMatch(t, want, result.Output, "time %d", step.now)
					sent += 2
				} else {
					require.Empty(t, result.Output, "time %d", step.now)
					exhausted++
					droppedBytes += uint64(len(message))
				}
				if step.batch {
					exhausted++
					droppedBytes += uint64(len(competing))
				}
				// Consumption of a funded original is not a terminal drop.
				dataplane.RequireModuleCounter(t, positions[0], "drop", exhausted, droppedBytes)
				dataplane.RequireModuleCounter(t, positions[0], "unrdup_clones_sent", sent, sent/2*uint64(len(want[0])+len(want[1])))
				counts, err := generation.ModuleCounters(positions[0], []string{"unrdup_not_owned", "unrdup_exhausted"})
				require.NoError(t, err)
				got := map[string][][]uint64{}
				for _, counter := range counts {
					got[counter.Name] = counter.Values
				}
				require.Equal(t, map[string][][]uint64{
					"unrdup_not_owned": {{received}},
					"unrdup_exhausted": {{exhausted}},
				}, got, "time %d", step.now)
				require.Zero(t, table.Table.Head.Load().KeyCursor)
				require.Zero(t, atomic.LoadUint64(table.WorkerCursors.Get()))
			}
		})
	}
}
