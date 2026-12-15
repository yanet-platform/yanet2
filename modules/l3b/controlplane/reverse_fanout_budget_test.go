//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"net/netip"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

// Test_L3B_ReverseFanoutBudget separates admission failures from funded attempts.
func Test_L3B_ReverseFanoutBudget(t *testing.T) {
	local4 := netip.MustParseAddr("203.0.113.2")
	local6 := netip.MustParseAddr("2001:db8:f::2")
	peer4 := netip.MustParseAddr("203.0.113.1")
	peer6 := netip.MustParseAddr("2001:db8:e::1")
	vip := netip.MustParseAddr("192.0.2.20")
	_, message := reverseICMPFrames(t, netip.MustParseAddr("198.51.100.7"), vip, netip.MustParseAddr("203.0.113.9"), layers.IPProtocolUDP, 53001, 443)
	want4 := reverseICMPClone(t, message, local4, peer4)
	want6 := reverseICMPClone(t, message, local6, peer6)
	const start = 1000
	const longInterval = uint64(1) << 32
	const capacity = uint64(math.MaxUint32) * 1000
	for _, tc := range []struct{ name, reason string }{
		{"wide elapsed", ""},
		{"maximum rate and burst", ""},
		{"overflowing product", ""},
		{"failed copies", "unrdup_clone_failed"},
		{"credit above capacity", "unrdup_budget_unavailable"},
		{"inactive", "unrdup_budget_unavailable"},
		{"busy", "unrdup_budget_unavailable"},
		{"clock failed", "unrdup_budget_unavailable"},
		{"clock reversed", "unrdup_budget_unavailable"},
		{"missing IPv4 source", "unrdup_peer_no_source"},
		{"missing IPv6 source", "unrdup_peer_no_source"},
		{"empty peers and locals", ""},
		{"only local peers", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configure := func(service *unrdupshm.Service) {
				service.Ingress = "port0"
				service.Peers = []netip.Addr{peer4, peer6}
				service.Locals = []netip.Addr{local4, local6}
				service.FanoutRate, service.FanoutBurst = 1, 2
				switch tc.name {
				case "wide elapsed":
					service.FanoutBurst = math.MaxUint32
				case "maximum rate and burst", "overflowing product":
					service.FanoutRate, service.FanoutBurst = math.MaxUint32, math.MaxUint32
				case "empty peers and locals":
					service.Peers, service.Locals = []netip.Addr{}, []netip.Addr{}
				case "only local peers":
					service.Peers = []netip.Addr{local6, local4, local4}
				}
			}
			dataplane, _, table := reverseDeliveryPipeline(t, sessionConfig(), vip, layers.IPProtocolUDP, configure)
			generation, err := dataplane.Instance().Pin()
			require.NoError(t, err)
			defer generation.Release()
			positions, known := cpconfig.ModulePositions(generation, "unrdup", "reverse")
			require.True(t, known)
			require.Len(t, positions, 1)
			module := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse")))
			require.NotNil(t, module)
			require.EqualValues(t, 1, module.ServiceCount)
			bucket := module.Services.Get()
			require.NotNil(t, bucket)
			require.EqualValues(t, 1, bucket.Active)
			require.Zero(t, bucket.Locked)
			require.Equal(t, uint64(bucket.FanoutBurst)*1000, bucket.Credit)
			// Mutate only scalars and source values between synchronous rounds.
			credit, last := bucket.Credit, bucket.LastMs
			source4, source6 := module.Source4, module.Source6
			defer func() {
				bucket.Credit, bucket.LastMs = credit, last
				bucket.Active, bucket.Locked = 1, 0
				module.Source4, module.Source6 = source4, source6
			}()
			bucket.LastMs = start
			var samples []uint64
			var outputs [][]byte
			wantCredit, wantLast := bucket.Credit, uint64(start)
			switch tc.name {
			case "wide elapsed", "maximum rate and burst", "overflowing product":
				bucket.Credit = 0
				switch tc.name {
				case "wide elapsed":
					wantLast, wantCredit = start+longInterval, longInterval-2000
				case "maximum rate and burst":
					wantLast, wantCredit = start+999, uint64(math.MaxUint32)*999-2000
				case "overflowing product":
					wantLast, wantCredit = start+longInterval+2, capacity-2000
				}
				samples = []uint64{wantLast, wantLast}
				outputs = [][]byte{want4, want6}
			case "failed copies":
				require.NoError(t, dataplane.SetAllocationBudget(0))
				defer func() { require.NoError(t, dataplane.SetAllocationBudget(-1)) }()
				samples = []uint64{start, start}
				wantCredit = 0
			case "credit above capacity":
				bucket.Credit = math.MaxUint64
				wantCredit = math.MaxUint64
			case "inactive":
				bucket.Active = 0
			case "busy":
				bucket.Locked = 1
			case "clock failed":
				samples = []uint64{start, math.MaxUint64}
			case "clock reversed":
				samples = []uint64{start - 1, start - 1}
			case "missing IPv4 source":
				module.Source4 = layout.Net{}
				samples = []uint64{start}
			case "missing IPv6 source":
				module.Source6 = layout.Net{}
				samples = []uint64{start}
			case "empty peers and locals", "only local peers":
				require.Zero(t, bucket.PeerCount)
				samples = []uint64{start}
			}
			active, locked := bucket.Active, bucket.Locked
			var result *nativetest.RoundResult
			if samples == nil {
				result, err = dataplane.Round(0, 0, message)
			} else {
				result, err = dataplane.TimedSegmentedRound(0, 0, samples, nil, [][]byte{message})
			}
			require.NoError(t, err)
			require.Equal(t, wantCredit, bucket.Credit)
			require.Equal(t, wantLast, bucket.LastMs)
			require.Equal(t, active, bucket.Active)
			require.Equal(t, locked, bucket.Locked)
			require.ElementsMatch(t, outputs, result.Output)
			require.Zero(t, result.OutstandingMbufs)
			require.Equal(t, [][]byte{message}, result.Drop)
			require.Len(t, result.DropDescriptors, 1)
			original := result.DropDescriptors[0]
			require.EqualValues(t, 14, original.NetworkOffset)
			require.EqualValues(t, 34, original.TransportOffset)
			require.EqualValues(t, layers.IPProtocolICMPv4, original.TransportType)
			require.Len(t, result.OutputDescriptors, len(outputs))
			require.Len(t, result.OutputFlags, len(outputs))
			var sentBytes uint64
			for idx, frame := range result.Output {
				sentBytes += uint64(len(frame))
				descriptor := result.OutputDescriptors[idx]
				require.EqualValues(t, 14, descriptor.NetworkOffset)
				require.EqualValues(t, len(frame)-len(message)+14, descriptor.TransportOffset)
				require.EqualValues(t, layers.IPProtocolIPv4, descriptor.TransportType)
				require.Zero(t, result.OutputFlags[idx])
			}
			dataplane.RequireModuleCounter(t, positions[0], "unrdup_clones_sent", uint64(len(outputs)), sentBytes)
			want := map[string]uint64{
				"unrdup_not_owned": 1, "unrdup_exhausted": 0, "unrdup_clone_failed": 0,
				"unrdup_budget_unavailable": 0, "unrdup_peer_no_source": 0, "unrdup_not_ready": 0,
			}
			if tc.name == "failed copies" {
				want[tc.reason] = 2
			} else if tc.reason != "" {
				want[tc.reason] = 1
			}
			counts, err := generation.ModuleCounters(positions[0], nil)
			require.NoError(t, err)
			for _, counter := range counts {
				if value, ok := want[counter.Name]; ok {
					require.Equal(t, [][]uint64{{value}}, counter.Values, counter.Name)
					delete(want, counter.Name)
				}
			}
			require.Empty(t, want)
			if tc.name == "failed copies" {
				require.NoError(t, dataplane.SetAllocationBudget(-1))
				retry, err := dataplane.TimedSegmentedRound(0, 0, samples, nil, [][]byte{message})
				require.NoError(t, err)
				require.Empty(t, retry.Output)
				require.Equal(t, [][]byte{message}, retry.Drop)
				require.Zero(t, bucket.Credit)
				counts, err := generation.ModuleCounters(positions[0], []string{"unrdup_exhausted"})
				require.NoError(t, err)
				require.Len(t, counts, 1)
				require.Equal(t, [][]uint64{{1}}, counts[0].Values)
			} else if tc.reason == "" {
				dataplane.RequireModuleCounter(t, positions[0], "drop", 0, 0)
			} else {
				dataplane.RequireModuleCounter(t, positions[0], "drop", 1, uint64(len(message)))
			}
			require.Zero(t, table.Table.Head.Load().KeyCursor)
			require.Zero(t, atomic.LoadUint64(table.WorkerCursors.Get()))
		})
	}
}
