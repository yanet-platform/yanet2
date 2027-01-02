//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"fmt"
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
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3B_TwoWorkerSessions checks the serial control separately from the
// two schedules that need the shared harness to witness overlapping rounds.
func Test_L3B_TwoWorkerSessions(t *testing.T) {
	for _, schedule := range []string{"serial hit", "contended key", "distinct keys", "refused pair", "plain ports", "WLC during refresh", "WLC collision", "zero TTL"} {
		t.Run(schedule, func(t *testing.T) {
			cfg := nativeWorkerConfig(2)
			if schedule == "plain ports" {
				cfg.Devices = []string{"port0", "port1"}
			}
			dataplane := nativetest.NewDataplane(t, cfg)
			setWorkerMillis(t, dataplane, 1001)
			instance := dataplane.Instance()
			owner, err := agent.Attach(instance, "l3b", 32<<20)
			require.NoError(t, err)
			config := sessionConfig()
			if schedule == "WLC collision" {
				config.RealServers[0].EligibleUntilMs = 1002
			} else if schedule == "zero TTL" {
				config.SessionTimeouts.Resolved = true
				config.SessionTimeouts.UDP = 0
			}
			table, err := objectshm.NewSessionTable(owner, "pins", 2, 64, 16)
			require.NoError(t, err)
			service, err := objectshm.NewVirtualService(owner, "pins", config, table)
			require.NoError(t, err)
			allowNativePackets(t, owner, service)
			if schedule == "WLC collision" || schedule == "zero TTL" {
				require.NoError(t, service.ReserveSamples(64))
			} else if schedule == "WLC during refresh" {
				require.NoError(t, service.ReserveSamples(128))
			}
			for idx := range uint32(2) {
				require.NoError(t, service.SetRealServerState(idx, true))
			}
			require.NoError(t, service.UpdateRing([]uint32{0}))
			delivery := cpconfig.WithDelivery(dataplane.Deliver)
			require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{service.Object(), table.Object()}, delivery))
			module, err := moduleshm.NewConfig(owner, "test", []moduleshm.DestinationFilterRule{{
				VirtualService: "pins",
				Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				ProtoRanges:    filter.ProtoRanges{{From: 17 << 8, To: 17<<8 | 255}},
			}})
			require.NoError(t, err)
			require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, delivery))
			nativePipeline(t, dataplane)
			if schedule == "plain ports" {
				port := cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "test", Weight: 1}}, Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}}
				other := port
				other.Name = "port1"
				dataplane.UpdatePlainDevices(t, owner, port, other)
			}
			reader, err := instance.Pin()
			require.NoError(t, err)
			defer reader.Release()
			object := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object()))
			front := object.Table.Head.Load()
			require.NotNil(t, front)
			require.EqualValues(t, 2, object.WorkerCount)
			cursors := unsafe.Slice(object.WorkerCursors.Get(), 2)
			first := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
			second := first
			distinct := schedule == "distinct keys"
			contended := schedule == "contended key"
			if distinct {
				second = nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.2", "192.0.2.20", 12345, 80)
			}
			forward := func(result *nativetest.RoundResult, frame []byte) {
				t.Helper()
				require.NotNil(t, result)
				require.Zero(t, result.OutstandingMbufs)
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, 1)
				require.Len(t, result.Output[0], len(frame)+20)
				require.Equal(t, []byte{192, 0, 2, 1}, result.Output[0][30:34])
				require.Equal(t, frame[14:], result.Output[0][34:])
			}
			requestSample := func(idx int) *layout.L3bSample {
				t.Helper()
				slots := unsafe.Slice((*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).Samples.Get(), 2)
				roots := unsafe.Slice(reader.Gen.ConfigGenEctxs.Get(), 2)
				root := roots[idx].Get()
				objects := unsafe.Slice(root.Objects.Get(), root.ObjectCount)
				for pos := range objects {
					entry := &objects[pos]
					if entry.Get() != nil && entry.Get().CpObject.Get() == service.Object() {
						root.PendingObject = uint64(pos + 1)
					}
				}
				require.Positive(t, root.PendingObject)
				slots[idx].Generation, slots[idx].Ticket = reader.Gen.Gen, 4
				return &slots[idx]
			}
			if schedule == "zero TTL" {
				result, err := dataplane.TimedSegmentedRound(1, 0, []uint64{}, nil, [][]byte{first})
				require.NoError(t, err)
				forward(result, first)
				_, pin, err := objectshm.ReadSlot(front, 0)
				require.NoError(t, err)
				require.EqualValues(t, 1001, pin.ExpiresAt)
				require.EqualValues(t, 1001, statemap.MaxDeadline(front))
				require.NoError(t, service.UpdateRing([]uint32{1}))
				slot := requestSample(0)
				setWorkerMillis(t, dataplane, 1000)
				workers := unsafe.Slice(instance.Dp.Workers.Get(), 2)
				atomic.StoreUint64(&workers[1].Get().CurrentTime, 1001*1_000_000)
				result, err = dataplane.TimedSegmentedRound(0, 0, []uint64{900000, 900002}, nil, [][]byte{first})
				require.NoError(t, err)
				require.EqualValues(t, 6, slot.Ticket)
				require.EqualValues(t, 1, slot.Valid)
				require.Zero(t, *slot.Counts.Get())
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, 1)
				require.Equal(t, config.RealServers[1].DestinationAddress.AsSlice(), result.Output[0][30:34])
				require.Equal(t, []uint64{1, 1}, cursors)
				require.EqualValues(t, 1, front.KeyCursor)
				_, replacement, err := objectshm.ReadSlot(front, 0)
				require.NoError(t, err)
				require.EqualValues(t, 1000, replacement.ExpiresAt)
				require.EqualValues(t, 1001, statemap.MaxDeadline(front))
				return
			}
			if schedule == "WLC collision" {
				// These keys share a seeded bucket and signature, and the same
				// unseeded WLC position. Both full keys must survive.
				front.HashSeed = 1
				first = nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 1922, 80)
				second = nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 4942, 80)
				var slots [2]*layout.L3bSample
				for idx, frame := range [][]byte{first, second} {
					result, err := dataplane.TimedSegmentedRound(idx, 0, []uint64{}, nil, [][]byte{frame})
					require.NoError(t, err)
					forward(result, frame)
					slots[idx] = requestSample(idx)
				}
				require.EqualValues(t, 2, front.KeyCursor)
				bucket := &unsafe.Slice(front.Buckets.Get().Get(), front.IndexMask+1)[10]
				require.NotZero(t, bucket.Sig[0])
				require.Equal(t, bucket.Sig[0], bucket.Sig[1])
				// TCP drives both samplers without contending for the UDP sessions' bucket.
				probe := nativeFrame(t, false, layers.IPProtocolTCP, "10.0.0.1", "192.0.2.20", 12345, 80)
				_, err := dataplane.TimedRoundPair(0, [2][]byte{probe, probe}, [2][]uint64{
					{900000, 900002}, {900001, 900004},
				}, [2]uint32{nativetest.RoundCheckpoint, nativetest.RoundCheckpoint})
				require.NoError(t, err)
				for idx := range slots {
					require.EqualValues(t, 6, slots[idx].Ticket)
					require.EqualValues(t, 1, slots[idx].Valid)
					require.EqualValues(t, 1, *slots[idx].Counts.Get())
					require.EqualValues(t, 900000+idx, slots[idx].StartedMs)
					require.EqualValues(t, 900002+2*idx, slots[idx].CompletedMs)
					clear(unsafe.Slice(slots[idx].Positions.Get(), 2*slots[idx].Capacity))
					requestSample(idx)
				}
				setWorkerMillis(t, dataplane, 1002)
				for idx, slot := range slots {
					_, err := dataplane.TimedSegmentedRound(idx, 0, []uint64{900010, 900011}, nil, [][]byte{probe})
					require.NoError(t, err)
					require.EqualValues(t, 6, slot.Ticket)
					require.EqualValues(t, 1, slot.Valid)
					require.Zero(t, *slot.Counts.Get())
				}
				// Only the session expires at 61001. Keep the other worker on
				// the opposite side of the boundary during each scan.
				record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object()))
				record.VirtualService.RealServers.Get().EligibleUntilMs = 61002
				workers := unsafe.Slice(instance.Dp.Workers.Get(), 2)
				for idx, slot := range slots {
					clear(unsafe.Slice(slot.Positions.Get(), 2*slot.Capacity))
					requestSample(idx)
					setWorkerMillis(t, dataplane, uint64(61000+idx))
					atomic.StoreUint64(&workers[1-idx].Get().CurrentTime, uint64(61001-idx)*1_000_000)
					_, err := dataplane.TimedSegmentedRound(idx, 0, []uint64{900020, 900021}, nil, [][]byte{probe})
					require.NoError(t, err)
					require.EqualValues(t, 6, slot.Ticket)
					require.EqualValues(t, 1, slot.Valid)
					require.EqualValues(t, 1-idx, *slot.Counts.Get())
				}
				return
			}
			if schedule == "WLC during refresh" {
				// The second flow belongs to sampler zero but arrives on worker one.
				second = nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "198.51.100.10", 12346, 53)
				initial, err := dataplane.TimedSegmentedRound(1, 0, []uint64{}, nil, [][]byte{second})
				require.NoError(t, err)
				forward(initial, second)
				slot := requestSample(0)
				// Complete the refresh while the sampler is paused between key and value.
				results, err := dataplane.TimedRoundPair(0, [2][]byte{first, second}, [2][]uint64{
					{900000, 900008}, nil,
				}, [2]uint32{nativetest.RoundCheckpoint, 0})
				require.NoError(t, err)
				positions := reader.NamedModulePositions("l3b", "test")
				dataplane.RequireModuleCounter(t, positions[0], "session_read", 0, 0)
				require.EqualValues(t, 6, slot.Ticket)
				require.EqualValues(t, 1, slot.Valid)
				require.EqualValues(t, 1, *slot.Counts.Get())
				forward(results[0], first)
				forward(results[1], second)
				return
			}
			if schedule == "plain ports" {
				frames := [2][]byte{first, nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.2", "192.0.2.20", 12345, 80)}
				for device := range uint16(3) {
					setWorkerMillis(t, dataplane, uint64(1000+device*10))
					results, err := dataplane.TimedRoundPair(device, frames, [2][]uint64{}, [2]uint32{nativetest.RoundCheckpoint, nativetest.RoundCheckpoint})
					if device == 2 {
						require.ErrorIs(t, err, syscall.EINVAL)
						return
					}
					require.NoError(t, err, "port %d", device)
					for idx, frame := range frames {
						forward(results[idx], frame)
					}
				}
			}
			if schedule == "refused pair" {
				frames := [2][]byte{first, first}
				samples := [2][]uint64{{1000, 1001}, nil}
				_, err := dataplane.TimedRoundPair(0, frames, samples, [2]uint32{3, 0})
				require.ErrorIs(t, err, syscall.EINVAL)
				_, err = dataplane.TimedRoundPair(0, [2][]byte{first, {1}}, samples, [2]uint32{2, 0})
				require.ErrorIs(t, err, nativetest.ErrRefused)
				require.Zero(t, front.KeyCursor)
				// The first round finishes without a boot clock read. The second
				// input must be released without ever starting worker one.
				samples[0] = append(samples[0], 1002)
				_, err = dataplane.PausedRoundPair(0, frames, samples, 3, func() {
					t.Fatal("control pause before worker one ran")
				})
				require.ErrorIs(t, err, syscall.EPROTO)
				require.ErrorContains(t, err, "worker 0 used 0 of 3")
				require.ErrorContains(t, err, "worker 1 used 0 of 0")
				require.NotErrorIs(t, err, nativetest.ErrRefused)
				require.Equal(t, []uint64{1, 0}, cursors)
				count, err := dataplane.PoolCount()
				require.NoError(t, err)
				require.Zero(t, count)
				result, err := dataplane.TimedSegmentedRound(1, 0, []uint64{}, nil, [][]byte{first})
				require.NoError(t, err)
				forward(result, first)
				return
			}
			refreshTime := uint64(1007)
			if schedule == "serial hit" {
				// A later writer may have sampled its round earlier.
				refreshTime = 1000
				result, err := dataplane.TimedSegmentedRound(0, 0, []uint64{}, nil, [][]byte{first})
				require.NoError(t, err)
				forward(result, first)
			} else {
				// Gate zero on the second lane means completion, not a clock read.
				samples := [2][]uint64{}
				gate := [2]uint32{nativetest.RoundCheckpoint, nativetest.RoundCheckpoint}
				if contended {
					gate[1] = 0
				}
				results, err := dataplane.TimedRoundPair(0, [2][]byte{first, second}, samples, gate)
				require.NoError(t, err)
				forward(results[0], first)
				if distinct {
					forward(results[1], second)
				} else {
					require.NotNil(t, results[1])
					require.Zero(t, results[1].OutstandingMbufs)
					require.Empty(t, results[1].Output)
					require.Equal(t, [][]byte{first}, results[1].Drop)
				}
			}
			if !distinct {
				require.EqualValues(t, 1, front.KeyCursor)
				_, pin, err := objectshm.ReadSlot(front, 0)
				require.NoError(t, err)
				require.EqualValues(t, 2, pin.Sequence)
				require.EqualValues(t, 61001, pin.ExpiresAt)
				require.Equal(t, config.RealServers[0].Incarnation, pin.Incarnation)
				// A miss on worker one would now pick B instead of the committed A.
				require.NoError(t, service.UpdateRing([]uint32{1}))
				setWorkerMillis(t, dataplane, refreshTime)
				result, err := dataplane.TimedSegmentedRound(1, 0, []uint64{}, nil, [][]byte{second})
				require.NoError(t, err)
				forward(result, second)
				require.Equal(t, []uint64{1, 0}, cursors)
			} else {
				require.Equal(t, []uint64{1, 1}, cursors)
			}
			deadlines := map[byte]uint64{1: refreshTime + 60000}
			sequence := uint64(4)
			if distinct {
				deadlines[1], deadlines[2], sequence = 61001, 61001, 2
			}
			maxDeadline := max(uint64(61001), deadlines[1])
			require.EqualValues(t, len(deadlines), front.KeyCursor)
			for slot := range uint32(len(deadlines)) {
				key, pin, err := objectshm.ReadSlot(front, slot)
				require.NoError(t, err)
				client := key.SrcAddr[3]
				require.Contains(t, deadlines, client)
				require.Equal(t, deadlines[client], pin.ExpiresAt)
				delete(deadlines, client)
				require.Equal(t, sequence, pin.Sequence)
				require.Zero(t, pin.Suppressed)
				require.Equal(t, config.RealServers[0].Incarnation, pin.Incarnation)
			}
			require.Empty(t, deadlines)
			require.Equal(t, maxDeadline, statemap.MaxDeadline(front))
			positions := reader.NamedModulePositions("l3b", "test")
			require.Len(t, positions, 1)
			counts, err := reader.ModuleCounters(positions[0], nil)
			require.NoError(t, err)
			groups, err := reader.Counters([]zone.CounterTag{{Key: "object_name", Value: "pins"}, {Key: "kind", Value: "object"}})
			require.NoError(t, err)
			var counters []zone.Counter
			for _, group := range groups {
				counters = append(counters, group.Counters...)
			}
			check := func(cells []zone.Counter, name string, packets [2]uint64, size int) {
				t.Helper()
				matches := 0
				for _, cell := range cells {
					if cell.Name == name {
						matches++
						require.Len(t, cell.Values, 2, name)
						for worker, count := range packets {
							require.Equal(t, []uint64{count, count * uint64(size)}, cell.Values[worker], "%s worker %d", name, worker)
						}
					}
				}
				require.Equal(t, 1, matches, name)
			}
			var dropped [2]uint64
			if contended {
				dropped[1] = 1
			}
			incoming := [2]uint64{1, 1 + dropped[1]}
			check(counts, "rx", incoming, len(first))
			check(counts, "tx", [2]uint64{1, 1}, len(first)+20)
			check(counts, "drop", dropped, len(first))
			check(counts, "session_read", dropped, len(first))
			check(counters, "incoming", incoming, len(first))
			check(counters, "session_read", dropped, len(first))
			check(counters, fmt.Sprintf("real/%x", config.RealServers[0].Incarnation), [2]uint64{1, 1}, len(first)+20)
			check(counters, fmt.Sprintf("real/%x", config.RealServers[1].Incarnation), [2]uint64{}, len(first)+20)
		})
	}
}
