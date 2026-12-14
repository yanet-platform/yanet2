//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"fmt"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
)

// Test_L3B_ReverseICMPBatch checks that more than 512 owned errors cross the
// adjacent L3B position exactly once without displacing ordinary traffic.
func Test_L3B_ReverseICMPBatch(t *testing.T) {
	const errors = 513
	const ordinary = (errors + 1) / 2
	for _, tc := range []struct {
		name, client, vip, router string
		protocol                  layers.IPProtocol
	}{
		{"IPv4/UDP", "198.51.100.7", "192.0.2.20", "10.1.0.1", layers.IPProtocolUDP},
		{"IPv6/TCP", "2001:db8:c::7", "2001:db8:a::20", "2001:db8:d::1", layers.IPProtocolTCP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := netip.MustParseAddr(tc.client)
			vip := netip.MustParseAddr(tc.vip)
			router := netip.MustParseAddr(tc.router)
			config := sessionConfig()
			config.SessionTimeouts.Other = 60000
			config.SourceFilterRules[0].Net6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
			dataplane, service, table := reverseDeliveryPipeline(t, config, vip, tc.protocol)
			instance := dataplane.Instance()
			generation, err := instance.Pin()
			require.NoError(t, err)
			defer generation.Release()
			positions, known := cpconfig.ModulePositions(generation, "l3b", "test")
			require.True(t, known)
			require.Len(t, positions, 1)
			position := table.WorkerCursors.Get()
			require.NotNil(t, position)

			// Pin the quoted flow to A before the batch. Only B can receive a new flow.
			request := nativeFrame(t, vip.Is6(), tc.protocol, tc.client, tc.vip, 53001, 443)
			first, err := dataplane.Round(0, 0, request)
			require.NoError(t, err)
			require.Empty(t, first.Drop)
			require.Len(t, first.Output, 1)
			require.Len(t, first.Output[0], len(request)+20)
			require.Equal(t, config.RealServers[0].DestinationAddress.AsSlice(), first.Output[0][30:34])
			require.EqualValues(t, 1, atomic.LoadUint64(position))
			require.NoError(t, service.UpdateRing([]uint32{1}))

			newFlow := nativeFrame(t, vip.Is6(), tc.protocol, tc.client, tc.vip, 53002, 443)
			frames := make([][]byte, 0, errors+ordinary)
			var errorBytes uint64
			for idx := range errors {
				if idx%2 == 0 {
					frames = append(frames, newFlow)
				}
				// Distinct routers make lost, repeated and reordered errors observable.
				_, message := reverseICMPFrames(t, client, vip, router, tc.protocol, 53001, 443)
				frames = append(frames, message)
				errorBytes += uint64(len(message))
				router = router.Next()
			}
			require.Len(t, frames, errors+ordinary)
			result, err := dataplane.Round(0, 0, frames...)
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, len(frames))
			for idx, frame := range result.Output {
				server := 0
				if idx%3 == 0 {
					server = 1
				}
				require.Len(t, frame, len(frames[idx])+20, "packet %d", idx)
				require.Equal(t, config.RealServers[server].DestinationAddress.AsSlice(), frame[30:34], "packet %d", idx)
				require.Equal(t, frames[idx][14:], frame[34:], "packet %d", idx)
			}
			require.EqualValues(t, 2, atomic.LoadUint64(position))
			require.EqualValues(t, 2, table.Table.Head.Load().KeyCursor)
			distributors, known := cpconfig.ModulePositions(generation, "unrdup", "reverse")
			require.True(t, known)
			require.Len(t, distributors, 1)
			counts, err := generation.ModuleCounters(distributors[0], []string{"unrdup_owned"})
			require.NoError(t, err)
			require.Len(t, counts, 1)
			require.Equal(t, [][]uint64{{errors}}, counts[0].Values)

			// The initial request contributes once to A and both input totals.
			const packets = 1 + errors + ordinary
			inputA := uint64(len(request)) + errorBytes
			inputB := ordinary * uint64(len(newFlow))
			dataplane.RequireModuleCounter(t, positions[0], "rx", packets, inputA+inputB)
			dataplane.RequireModuleCounter(t, positions[0], "tx", packets, inputA+inputB+20*packets)
			dataplane.RequireModuleCounter(t, positions[0], "drop", 0, 0)
			require.Equal(t, [2]uint64{packets, inputA + inputB}, nativeServiceAmounts(t, instance, "pins", "incoming"))
			for idx, want := range [][2]uint64{
				{1 + errors, inputA + 20*(1+errors)},
				{ordinary, inputB + 20*ordinary},
			} {
				name := fmt.Sprintf("real/%x", config.RealServers[idx].Incarnation)
				require.Equal(t, want, nativeServiceAmounts(t, instance, "pins", name), name)
			}
		})
	}
}
