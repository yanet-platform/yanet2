//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// replayCPUs picks only logical CPUs available to the test process.
func replayCPUs(t *testing.T, count int) []int {
	t.Helper()
	for words := 16; ; words *= 2 {
		mask := make([]uint64, words)
		_, _, errno := unix.Syscall(
			unix.SYS_SCHED_GETAFFINITY, 0, uintptr(words*8),
			uintptr(unsafe.Pointer(&mask[0])),
		)
		if errno == unix.EINVAL {
			continue
		}
		require.Zero(t, errno)
		var cpus []int
		for idx, word := range mask {
			for ; word != 0; word &= word - 1 {
				cpus = append(cpus, idx*64+bits.TrailingZeros64(word))
				if len(cpus) == count {
					return cpus
				}
			}
		}
		t.Skipf("need %d logical CPUs", count)
	}
}

// Test_Dataplane_ParallelStreams verifies that asymmetric streams keep their
// own short tails, simulated clocks and counters on the same pipeline.
func Test_Dataplane_ParallelStreams(t *testing.T) {
	cpus := replayCPUs(t, 2)
	dataplane, path := blackholeDataplane(t)
	require.NoError(t, dataplane.SetTime(time.Unix(0, 100)))
	seed := udpFrame(t)
	longer := append(slices.Clone(seed), 1, 2, 3)
	workers := []nativetest.WorkerBench{
		{Worker: 1, CPU: cpus[0], Frames: [][]byte{seed, seed, longer}},
		{Worker: 0, CPU: cpus[1], Frames: [][]byte{longer}},
	}
	config := nativetest.ParallelBenchConfig{BurstSize: 2, BurstTimeStep: 10, ResetPayload: true}

	result, err := dataplane.MeasureParallelRounds(3, workers, config)

	require.NoError(t, err)
	require.Len(t, result.Workers, 2)
	first, second := result.Workers[0], result.Workers[1]
	require.Equal(t, uint64(9), first.Packets)
	require.Equal(t, uint64(6), first.Bursts)
	require.Equal(t, uint64(3), second.Packets)
	require.Equal(t, uint64(3), second.Bursts)
	require.Equal(t, max(first.Finish, second.Finish), result.Elapsed)
	for _, stream := range result.Workers {
		require.LessOrEqual(t, stream.Start, stream.Finish)
		require.Zero(t, stream.MaxLag)
		require.Zero(t, stream.MaxBurst)
		require.Zero(t, stream.Histogram)
	}
	counters, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(3), counters[0].Iterations)
	require.Equal(t, uint64(6), counters[1].Iterations)
	received := dataplane.ModuleCounters(t, path, []string{"rx"})
	require.Len(t, received, 1)
	require.Equal(t, [][]uint64{
		{3, uint64(3 * len(longer))},
		{9, uint64(3 * (2*len(seed) + len(longer)))},
	}, received[0].Values)
	_, err = dataplane.MeasureRounds(1, [][]byte{seed}, nativetest.BenchConfig{BurstTimeStep: 1})
	require.NoError(t, err)
	now, ok := dataplane.Instance().CurrentTime()
	require.True(t, ok)
	require.Equal(t, uint64(161), now)
}

// Test_Dataplane_ParallelPacing verifies that the final burst starts after
// five prior packets, while an overdue stream still submits every packet.
func Test_Dataplane_ParallelPacing(t *testing.T) {
	cpus := replayCPUs(t, 2)
	dataplane, path := blackholeDataplane(t)
	seed := udpFrame(t)
	frames := slices.Repeat([][]byte{seed}, 3)
	workers := []nativetest.WorkerBench{
		{Worker: 0, CPU: cpus[0], Frames: frames, PacketsPerSecond: 1000},
		{Worker: 1, CPU: cpus[1], Frames: frames, PacketsPerSecond: math.MaxUint64},
	}

	result, err := dataplane.MeasureParallelRounds(2, workers, nativetest.ParallelBenchConfig{
		BurstSize: 2,
		Histogram: true,
	})

	require.NoError(t, err)
	paced := result.Workers[0]
	const lastDue = 5 * time.Millisecond
	require.GreaterOrEqual(t, paced.Finish, lastDue)
	require.LessOrEqual(t, paced.Finish, lastDue+paced.MaxLag+paced.MaxBurst)
	require.Positive(t, result.Workers[1].MaxLag)
	for _, stream := range result.Workers {
		var samples uint64
		for idx, count := range stream.Histogram {
			if count != 0 {
				require.LessOrEqual(t, idx, bits.Len64(uint64(stream.MaxBurst)))
			}
			samples += count
		}
		require.Positive(t, stream.Histogram[bits.Len64(uint64(stream.MaxBurst))])
		require.Equal(t, uint64(4), samples)
		require.Equal(t, uint64(6), stream.Packets)
	}
	received := dataplane.ModuleCounters(t, path, []string{"rx"})
	require.Equal(t, uint64(6), received[0].Values[1][0])
}

// Test_Dataplane_ParallelDeviceOrder verifies that device assignments do
// not spill into another stream, even with missing IDs and short tails.
func Test_Dataplane_ParallelDeviceOrder(t *testing.T) {
	cpus := replayCPUs(t, 2)
	dataplane := twoPortSink(t, 2)
	seed := udpFrame(t)
	longer := append(slices.Clone(seed), 1)
	workers := []nativetest.WorkerBench{
		{Worker: 0, CPU: cpus[0], Frames: [][]byte{seed, longer}, DeviceIDs: []uint16{0, 1}},
		{Worker: 1, CPU: cpus[1], Frames: [][]byte{seed, longer, seed}, DeviceIDs: []uint16{1}},
	}

	_, err := dataplane.MeasureParallelRounds(1, workers, nativetest.ParallelBenchConfig{BurstSize: 2})

	require.NoError(t, err)
	path := zone.ModulePosition{
		Device: "port0", Pipeline: "input", Function: "drop", Chain: "drop",
		ModuleType: "blackhole", ModuleName: "sink",
	}
	port0 := dataplane.ModuleCounters(t, path, []string{"rx"})
	path.Device = "port1"
	port1 := dataplane.ModuleCounters(t, path, []string{"rx"})
	size := uint64(len(seed))
	require.Equal(t, [][]uint64{{1, size}, {2, 2*size + 1}}, port0[0].Values)
	require.Equal(t, [][]uint64{{1, size + 1}, {1, size}}, port1[0].Values)
}

// Test_Dataplane_ParallelBurstTime verifies that each pipeline sees its
// own simulated clock including short tails across passes.
func Test_Dataplane_ParallelBurstTime(t *testing.T) {
	cpus := replayCPUs(t, 2)
	capture := pdumptest.NewCapture(t, nativetest.Config{Workers: 2})
	ring := capture.NewRing("parallel", 4096, ringshm.DefaultPublishBatch)
	capture.Link("parallel", 64)
	readers, err := ring.OpenReaders()
	require.NoError(t, err)
	require.NoError(t, capture.SetTime(time.Unix(0, 100)))
	seed := udpFrame(t)
	workers := []nativetest.WorkerBench{
		{Worker: 0, CPU: cpus[0], Frames: [][]byte{seed}},
		{Worker: 1, CPU: cpus[1], Frames: [][]byte{seed, seed, seed}},
	}

	_, err = capture.MeasureParallelRounds(2, workers, nativetest.ParallelBenchConfig{
		BurstSize:     2,
		BurstTimeStep: 10,
	})

	require.NoError(t, err)
	for idx, expected := range [][]uint64{{110, 120}, {110, 110, 120, 130, 130, 140}} {
		var timestamps []uint64
		for _, record := range readers[idx].Read(4096) {
			var header layout.PdumpRecordHdr
			_, err := binary.Decode(record.Bytes, binary.LittleEndian, &header)
			require.NoError(t, err)
			timestamps = append(timestamps, header.Timestamp)
		}
		require.Equal(t, expected, timestamps)
	}
}

// Test_Dataplane_ParallelIdle verifies that an empty stream polls a worker
// once per pass even without an RX reservation, but never for zero passes.
func Test_Dataplane_ParallelIdle(t *testing.T) {
	cpu := replayCPUs(t, 1)[0]
	dataplane, _ := blackholeDataplane(t)
	idle := []nativetest.WorkerBench{{Worker: 1, CPU: cpu}}
	config := nativetest.ParallelBenchConfig{BurstTimeStep: 1}

	zero, err := dataplane.MeasureParallelRounds(0, idle, config)
	require.NoError(t, err)
	require.Zero(t, zero.Elapsed)
	require.Zero(t, zero.Workers[0].Bursts)
	result, err := dataplane.MeasureParallelRounds(3, idle, config)

	require.NoError(t, err)
	require.Zero(t, result.Workers[0].Packets)
	require.Equal(t, uint64(3), result.Workers[0].Bursts)
	counters, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	require.Zero(t, counters[0].Iterations)
	require.Equal(t, uint64(3), counters[1].Iterations)
}

// Test_Dataplane_ParallelSetupRetry verifies that a bad stream does not
// dispatch its peers, consume their clock steps or retain the reservation.
func Test_Dataplane_ParallelSetupRetry(t *testing.T) {
	cpu := replayCPUs(t, 1)[0]
	dataplane, path := blackholeDataplane(t)
	require.NoError(t, dataplane.SetTime(time.Unix(0, 42)))
	frames := [][]byte{udpFrame(t)}
	valid := nativetest.WorkerBench{CPU: cpu, Frames: frames}
	for _, tc := range []struct {
		name    string
		workers []nativetest.WorkerBench
		config  nativetest.ParallelBenchConfig
		rounds  uint64
		want    syscall.Errno
	}{
		{name: "missing worker", want: syscall.EINVAL},
		{name: "unknown worker", workers: []nativetest.WorkerBench{{Worker: 2, CPU: cpu}}, want: syscall.EINVAL},
		{name: "duplicate worker", workers: []nativetest.WorkerBench{valid, {CPU: cpu + 1}}, want: syscall.EINVAL},
		{name: "duplicate CPU", workers: []nativetest.WorkerBench{valid, {Worker: 1, CPU: cpu}}, want: syscall.EINVAL},
		{name: "unavailable CPU", workers: []nativetest.WorkerBench{valid, {Worker: 1, CPU: math.MaxInt}}, want: syscall.EINVAL},
		{name: "idle packet rate", workers: []nativetest.WorkerBench{{CPU: cpu, PacketsPerSecond: 1}}, want: syscall.EINVAL},
		{name: "device outside topology", workers: []nativetest.WorkerBench{{CPU: cpu, Frames: frames, DeviceIDs: []uint16{1}}}, want: syscall.EINVAL},
		{name: "unparseable input", workers: []nativetest.WorkerBench{valid, {Worker: 1, CPU: cpu + 1, Frames: [][]byte{{1}}}}, want: syscall.EINVAL},
		{name: "oversize frame", workers: []nativetest.WorkerBench{{CPU: cpu, Frames: [][]byte{make([]byte, 65536)}}}, want: syscall.EINVAL},
		{name: "oversize burst", workers: []nativetest.WorkerBench{valid}, config: nativetest.ParallelBenchConfig{BurstSize: 33}, want: syscall.EINVAL},
		{name: "negative step", workers: []nativetest.WorkerBench{valid}, config: nativetest.ParallelBenchConfig{BurstTimeStep: -1}, want: syscall.EINVAL},
		{name: "time overflow", workers: []nativetest.WorkerBench{valid}, config: nativetest.ParallelBenchConfig{BurstTimeStep: math.MaxInt64}, want: syscall.EOVERFLOW},
		{name: "rate overflow", workers: []nativetest.WorkerBench{{CPU: cpu, Frames: frames, PacketsPerSecond: 1}}, rounds: 10_000_000_000, want: syscall.EOVERFLOW},
		{name: "packet overflow", workers: []nativetest.WorkerBench{{CPU: cpu, Frames: slices.Repeat(frames, 3)}}, rounds: math.MaxInt64, want: syscall.EOVERFLOW},
		{name: "burst overflow", workers: []nativetest.WorkerBench{valid}, rounds: math.MaxInt64 + 1, want: syscall.EOVERFLOW},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := dataplane.MeasureParallelRounds(max(tc.rounds, 2), tc.workers, tc.config)
			require.ErrorIs(t, err, tc.want)
		})
	}
	counters, err := dataplane.Instance().WorkerCounters()
	require.NoError(t, err)
	for _, worker := range counters {
		require.Zero(t, worker.Iterations)
	}
	_, err = dataplane.MeasureParallelRounds(1, []nativetest.WorkerBench{valid}, nativetest.ParallelBenchConfig{})
	require.NoError(t, err)
	dataplane.RequireModuleCounter(t, path, "rx", 1, uint64(len(frames[0])))
	now, ok := dataplane.Instance().CurrentTime()
	require.True(t, ok)
	require.Equal(t, uint64(42), now)
}

// Test_Dataplane_ParallelGeometryRetry verifies that a tunnel changing
// geometry stops its peer and a corrected run can reuse both workers.
func Test_Dataplane_ParallelGeometryRetry(t *testing.T) {
	cpus := replayCPUs(t, 2)
	dataplane, path := decapDataplane(t, 2)
	plain := udpFrame(t)
	tunnel := ipv6Frame(t, layers.IPProtocolIPv4, gopacket.Payload(plain[14:]))
	workers := []nativetest.WorkerBench{
		{Worker: 0, CPU: cpus[0], Frames: [][]byte{tunnel}},
		{Worker: 1, CPU: cpus[1], Frames: [][]byte{plain}, PacketsPerSecond: 1},
	}
	config := nativetest.ParallelBenchConfig{ResetPayload: true}

	_, err := dataplane.MeasureParallelRounds(3, workers, config)
	require.ErrorIs(t, err, syscall.EINVAL)
	dataplane.RequireModuleCounter(t, path, "rx", 1, uint64(len(tunnel)))
	before := dataplane.ModuleCounters(t, path, []string{"rx"})[0].Values[1][0]
	require.Less(t, before, uint64(3))
	config.ResetGeometry = true
	workers[1].PacketsPerSecond = 0
	_, err = dataplane.MeasureParallelRounds(3, workers, config)

	require.NoError(t, err)
	dataplane.RequireModuleCounter(t, path, "tx", 4, uint64(4*len(plain)))
	after := dataplane.ModuleCounters(t, path, []string{"rx"})[0].Values[1][0]
	require.Equal(t, before+3, after)
	outstanding, err := dataplane.PoolCount()
	require.NoError(t, err)
	require.Zero(t, outstanding)
}
