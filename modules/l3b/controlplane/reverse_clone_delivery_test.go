//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3B_ReverseICMPCloneDelivery checks the inner destination before ownership and never redistributes a received clone.
func Test_L3B_ReverseICMPCloneDelivery(t *testing.T) {
	for _, inner := range []struct {
		family, client, vip, router string
		protocol                    layers.IPProtocol
	}{
		{"IPv4", "198.51.100.7", "192.0.2.20", "203.0.113.9", layers.IPProtocolUDP},
		{"IPv6", "2001:db8:c::7", "2001:db8:a::20", "2001:db8:d::1", layers.IPProtocolTCP},
	} {
		client := netip.MustParseAddr(inner.client)
		vip := netip.MustParseAddr(inner.vip)
		router := netip.MustParseAddr(inner.router)
		for _, outer := range []struct{ family, peer, local string }{
			{"IPv4", "203.0.113.1", "203.0.113.2"},
			{"IPv6", "2001:db8:e::1", "2001:db8:f::2"},
		} {
			t.Run(inner.family+"_in_"+outer.family, func(t *testing.T) {
				peer := netip.MustParseAddr(outer.peer)
				local := netip.MustParseAddr(outer.local)
				config := sessionConfig()
				config.SessionTimeouts.Other = 60000
				config.SourceFilterRules[0].Net6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
				dataplane, service, table := reverseDeliveryPipeline(t, config, vip, inner.protocol, func(projected *unrdupshm.Service) {
					projected.Peers = []netip.Addr{peer}
				})
				generation, err := dataplane.Instance().Pin()
				require.NoError(t, err)
				defer generation.Release()
				distributor, known := cpconfig.ModulePositions(generation, "unrdup", "reverse")
				require.True(t, known)
				require.Len(t, distributor, 1)
				balancer, known := cpconfig.ModulePositions(generation, "l3b", "test")
				require.True(t, known)
				require.Len(t, balancer, 1)

				request, message := reverseICMPFrames(t, client, vip, router, inner.protocol, 53001, 443)
				first, err := dataplane.Round(0, 0, request)
				require.NoError(t, err)
				require.Empty(t, first.Drop)
				require.Len(t, first.Output, 1)
				require.NoError(t, service.UpdateRing([]uint32{1}))
				clone := reverseICMPClone(t, message, peer, local)
				result, err := dataplane.Round(0, 0, clone)
				require.NoError(t, err)
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, 1)
				frame := result.Output[0]
				require.Len(t, frame, len(message)+20)
				require.Equal(t, []byte{0x08, 0x00, 0x45}, frame[12:15])
				requireReverseChecksum(t, frame[14:34])
				require.Equal(t, []byte{198, 51, 100, 1}, frame[26:30])
				require.Equal(t, config.RealServers[0].DestinationAddress.AsSlice(), frame[30:34])
				require.Equal(t, message[14:], frame[34:])
				front := table.Table.Head.Load()
				key, pin, err := objectshm.ReadSlot(front, 0)
				require.NoError(t, err)
				require.Equal(t, config.RealServers[0].Incarnation, pin.Incarnation)

				var dropped, dropBytes uint64
				check := func(missed, mismatch uint64) {
					t.Helper()
					want := map[string][]uint64{
						"unrdup_tunneled_received": {1 + dropped, uint64(len(clone)) + dropBytes},
						"unrdup_owned":             {1},
						"unrdup_not_owned":         {missed},
						"unrdup_clone_miss":        {missed},
						"unrdup_misaddressed":      {mismatch},
						"unrdup_indeterminate":     {0},
						"unrdup_not_ready":         {0},
						"unrdup_redistributed":     {0, 0},
						"unrdup_clones_sent":       {0, 0},
					}
					counts, err := generation.ModuleCounters(distributor[0], nil)
					require.NoError(t, err)
					for _, counter := range counts {
						if values, ok := want[counter.Name]; ok {
							require.Equal(t, [][]uint64{values}, counter.Values, counter.Name)
							delete(want, counter.Name)
						}
					}
					require.Empty(t, want, "missing distributor counters")
					require.EqualValues(t, 1, atomic.LoadUint64(table.WorkerCursors.Get()))
					require.EqualValues(t, 1, front.KeyCursor)
					currentKey, currentPin, err := objectshm.ReadSlot(front, 0)
					require.NoError(t, err)
					require.Equal(t, key, currentKey)
					require.Equal(t, pin, currentPin)
					dataplane.RequireModuleCounter(t, balancer[0], "rx", 2, uint64(len(request)+len(message)))
					dataplane.RequireModuleCounter(t, balancer[0], "tx", 2, uint64(len(first.Output[0])+len(frame)))
					dataplane.RequireModuleCounter(t, balancer[0], "drop", 0, 0)
					dataplane.RequireModuleCounter(t, distributor[0], "drop", dropped, dropBytes)
				}
				check(0, 0)
				reject := func(variant string) {
					t.Helper()
					_, changed := reverseICMPVariant(t, client, vip, router, inner.protocol, 53001, 443, variant)
					incoming := reverseICMPClone(t, changed, peer, local)
					rejected, err := dataplane.Round(0, 0, incoming)
					require.NoError(t, err)
					require.Empty(t, rejected.Output, variant)
					require.Len(t, rejected.Drop, 1, variant)
					dropped++
					dropBytes += uint64(len(incoming))
				}
				reject("other client")
				check(1, 0)
				reject("other VIP")
				check(1, 1)
			})
		}
	}
}
