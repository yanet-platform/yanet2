//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3B_ReverseIngress verifies that an untrusted error is dropped intact
// before any ownership query, session refresh or peer reservation.
func Test_L3B_ReverseIngress(t *testing.T) {
	peer4 := netip.MustParseAddr("203.0.113.1")
	local4 := netip.MustParseAddr("203.0.113.2")
	peer6 := netip.MustParseAddr("2001:db8:e::1")
	local6 := netip.MustParseAddr("2001:db8:f::2")
	for _, inner := range []struct {
		family, client, vip, router string
		protocol                    layers.IPProtocol
		header                      int
	}{
		{"IPv4", "198.51.100.7", "192.0.2.20", "203.0.113.9", layers.IPProtocolUDP, 20},
		{"IPv6", "2001:db8:c::7", "2001:db8:a::20", "2001:db8:d::1", layers.IPProtocolTCP, 40},
	} {
		client := netip.MustParseAddr(inner.client)
		vip := netip.MustParseAddr(inner.vip)
		router := netip.MustParseAddr(inner.router)
		request, message := reverseICMPFrames(t, client, vip, router, inner.protocol, 53001, 443)
		_, other := reverseICMPVariant(t, client, vip, router, inner.protocol, 53001, 443, "other client")
		for _, tc := range []struct {
			name, ingress string
			peer, local   netip.Addr
			stale         bool
		}{
			{"original on unserved input", "port1", netip.Addr{}, netip.Addr{}, false},
			{"IPv4 clone on unserved input", "port1", peer4, local4, false},
			{"IPv6 clone on unserved input", "port1", peer6, local6, false},
			{"unknown IPv4 peer", "port0", netip.MustParseAddr("203.0.113.99"), local4, false},
			{"unknown IPv6 peer", "port0", peer6.Next(), local6, false},
			{"wrong IPv4 destination", "port0", peer4, local4.Next(), false},
			{"wrong IPv6 destination", "port0", peer6, local6.Next(), false},
			{"unserved input before stale module", "port1", netip.Addr{}, netip.Addr{}, true},
		} {
			t.Run(inner.family+"/"+tc.name, func(t *testing.T) {
				config := sessionConfig()
				config.SessionTimeouts.Other = 12345
				config.SourceFilterRules[0].Net6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
				configure := func(service *unrdupshm.Service) {
					service.Ingress = tc.ingress
					service.Peers = []netip.Addr{peer4, peer6}
					if tc.stale {
						service.ModuleIncarnation[31] ^= 1
					}
				}
				dataplane, _, table := reverseDeliveryPipeline(t, config, vip, inner.protocol, configure)
				first, err := dataplane.Round(0, 0, request)
				require.NoError(t, err)
				require.Empty(t, first.Drop)
				require.Len(t, first.Output, 1)

				generation, err := dataplane.Instance().Pin()
				require.NoError(t, err)
				defer generation.Release()
				distributor, known := cpconfig.ModulePositions(generation, "unrdup", "reverse")
				require.True(t, known)
				require.Len(t, distributor, 1)
				balancer, known := cpconfig.ModulePositions(generation, "l3b", "test")
				require.True(t, known)
				require.Len(t, balancer, 1)
				before, err := generation.ModuleCounters(balancer[0], nil)
				require.NoError(t, err)
				require.NotEmpty(t, before)
				module := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse")))
				require.NotNil(t, module)
				require.EqualValues(t, 1, module.ServiceCount)
				bucket := module.Services.Get()
				require.NotNil(t, bucket)
				require.EqualValues(t, 2, bucket.PeerCount)
				credit, last := bucket.Credit, bucket.LastMs
				require.GreaterOrEqual(t, credit, uint64(2000))
				require.EqualValues(t, 1, bucket.Active)
				require.Zero(t, bucket.Locked)
				front := table.Table.Head.Load()
				key, pin, err := objectshm.ReadSlot(front, 0)
				require.NoError(t, err)
				require.Equal(t, config.RealServers[0].Incarnation, pin.Incarnation)
				maximum := statemap.MaxDeadline(front)
				cursor := table.WorkerCursors.Get()
				require.NotNil(t, cursor)
				require.EqualValues(t, 1, atomic.LoadUint64(cursor))
				require.EqualValues(t, 1, front.KeyCursor)

				var dropped, dropBytes uint64
				for _, attempt := range []struct {
					name  string
					frame []byte
				}{
					{"pinned", message},
					{"other client", other},
				} {
					frame := attempt.frame
					if tc.peer.IsValid() {
						frame = reverseICMPClone(t, frame, tc.peer, tc.local)
					}
					// Split the second quoted port across two buffers.
					cut := len(frame) - len(attempt.frame) + 14 + inner.header + 8 + inner.header + 3
					for _, shape := range []struct {
						name     string
						segments [][]byte
					}{
						{"whole", [][]byte{frame}},
						{"segmented", [][]byte{frame[:cut], frame[cut:]}},
					} {
						t.Run(attempt.name+"/"+shape.name, func(t *testing.T) {
							result, err := dataplane.WholeSegmentedRound(0, 0, shape.segments)
							if len(shape.segments) > 1 {
								require.ErrorIs(t, err, nativetest.ErrRefused)
								require.ErrorIs(t, err, syscall.EINVAL)
								require.Nil(t, result)
							} else {
								require.NoError(t, err)
								dropped++
								dropBytes += uint64(len(frame))
								require.Empty(t, result.Output)
								require.Equal(t, [][]byte{frame}, result.Drop)
								require.Zero(t, result.OutstandingMbufs)
							}
							currentKey, current, err := objectshm.ReadSlot(front, 0)
							require.NoError(t, err)
							require.Equal(t, key, currentKey)
							require.Equal(t, pin, current)
							require.Equal(t, maximum, statemap.MaxDeadline(front))
							require.EqualValues(t, 1, front.KeyCursor)
							require.EqualValues(t, 1, atomic.LoadUint64(cursor))
							require.Equal(t, credit, bucket.Credit)
							require.Equal(t, last, bucket.LastMs)
							require.EqualValues(t, 1, bucket.Active)
							require.Zero(t, bucket.Locked)
							after, err := generation.ModuleCounters(balancer[0], nil)
							require.NoError(t, err)
							require.Equal(t, before, after)

							counts, err := generation.ModuleCounters(distributor[0], nil)
							require.NoError(t, err)
							want := map[string][]uint64{
								"rx":                       {1 + dropped, uint64(len(request)) + dropBytes},
								"tx":                       {1, uint64(len(request))},
								"drop":                     {dropped, dropBytes},
								"unrdup_untrusted":         {dropped},
								"unrdup_tunneled_received": {0, 0},
								"unrdup_redistributed":     {0, 0},
								"unrdup_clones_sent":       {0, 0},
							}
							for _, counter := range counts {
								if values, ok := want[counter.Name]; ok {
									assert.Equal(t, [][]uint64{values}, counter.Values, counter.Name)
									delete(want, counter.Name)
								} else if strings.HasPrefix(counter.Name, "unrdup_") {
									require.Len(t, counter.Values, 1)
									require.NotEmpty(t, counter.Values[0])
									for _, value := range counter.Values[0] {
										require.Zero(t, value, counter.Name)
									}
								}
							}
							require.Empty(t, want)
						})
					}
				}
			})
		}
	}
}
