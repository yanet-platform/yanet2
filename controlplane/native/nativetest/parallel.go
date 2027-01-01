//go:build linux && (amd64 || arm64)

package nativetest

import (
	"errors"
	"fmt"
	"math"
	"syscall"
	"time"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
)

// WorkerBench assigns one worker to one logical CPU in the helper's
// inherited affinity mask. Use distinct workers and CPUs across the run.
type WorkerBench struct {
	Worker int
	CPU    int
	// Empty input polls due work once per pass. Missing device IDs mean zero.
	Frames    [][]byte
	DeviceIDs []uint16
	// PacketsPerSecond sets a burst's deadline from the number of packets
	// preceding it since the common start.
	//
	// Late bursts still run. Zero disables pacing and is required for
	// empty input.
	PacketsPerSecond uint64
}

// ParallelBenchConfig controls recycling and timing for all workers.
// Reset and burst size follow BenchConfig, applied to each stream separately.
type ParallelBenchConfig struct {
	ResetPayload  bool
	ResetGeometry bool
	BurstSize     int
	// BurstTimeStep advances simulated time independently before each
	// worker call. The furthest time persists. This does not pace replay.
	BurstTimeStep time.Duration
	// Histogram adds per-burst clock reads. Leave it off for throughput.
	Histogram bool
}

// WorkerMeasurement describes one stream, including its initial start delay.
// Start and Finish are relative to the group start, not absolute timestamps.
type WorkerMeasurement struct {
	Worker  int
	CPU     int
	Start   time.Duration
	Finish  time.Duration
	Packets uint64
	Bursts  uint64
	// MaxLag is the largest delay in starting a paced burst, zero if unpaced.
	MaxLag time.Duration
	// MaxBurst and Histogram measure service time including recycling but
	// not pacing waits.
	//
	// Both are zero when disabled. Bin zero counts zero nanoseconds.
	// Bin k > 0 counts [2^(k-1), 2^k) nanoseconds.
	MaxBurst  time.Duration
	Histogram [65]uint64
}

// ParallelMeasurement covers the common start through the last completion.
// Workers are in request order and may finish at different times.
type ParallelMeasurement struct {
	Elapsed time.Duration
	Workers []WorkerMeasurement
}

// MeasureParallelRounds runs a fixed number of passes per stream on one
// generation, without a barrier between bursts or passes.
//
// Preparation, parsing, snapshots, thread creation and IPC are not timed.
// Without pacing or histograms, benchmark timing adds no per-burst clock reads.
// As with MeasureRounds, modules must return the original descriptors. A
// setup error dispatches nothing. A later error stops peers between bursts
// without rolling back effects. Zero passes validate input without dispatch.
//
//	result, err := dataplane.MeasureParallelRounds(100, []nativetest.WorkerBench{
//		{Worker: 0, CPU: 2, Frames: requests},
//		{Worker: 1, CPU: 3, Frames: replies, PacketsPerSecond: 2_000_000},
//	}, nativetest.ParallelBenchConfig{BurstSize: 32, ResetPayload: true})
func (m *Dataplane) MeasureParallelRounds(
	rounds uint64,
	workers []WorkerBench,
	config ParallelBenchConfig,
) (ParallelMeasurement, error) {
	if !m.benchMu.TryLock() {
		return ParallelMeasurement{}, errors.New("a benchmark batch is already prepared")
	}
	defer m.benchMu.Unlock()
	if len(workers) == 0 || len(workers) > m.workers {
		return ParallelMeasurement{}, refused(syscall.EINVAL, "expected 1 to %d workers", m.workers)
	}
	count := 0
	for idx, worker := range workers {
		if worker.Worker < 0 || worker.Worker >= m.workers || worker.CPU < 0 {
			return ParallelMeasurement{}, refused(syscall.EINVAL, "invalid worker or CPU for stream %d", idx)
		}
		for _, previous := range workers[:idx] {
			if previous.Worker == worker.Worker || previous.CPU == worker.CPU {
				return ParallelMeasurement{}, refused(syscall.EINVAL, "duplicate worker or CPU for stream %d", idx)
			}
		}
		if len(worker.DeviceIDs) > len(worker.Frames) || (worker.PacketsPerSecond != 0 && len(worker.Frames) == 0) {
			return ParallelMeasurement{}, refused(syscall.EINVAL, "missing frames for stream %d", idx)
		}
		if len(worker.Frames) > math.MaxUint32-count {
			return ParallelMeasurement{}, refused(syscall.EOVERFLOW, "too many benchmark packets")
		}
		count += len(worker.Frames)
	}
	_, err := m.prepareStreams(workers, count, BenchConfig{
		ResetPayload:  config.ResetPayload,
		ResetGeometry: config.ResetGeometry,
		BurstSize:     config.BurstSize,
		BurstTimeStep: config.BurstTimeStep,
	})
	if err != nil {
		return ParallelMeasurement{}, err
	}
	result, err := m.runParallel(rounds, workers, config.Histogram)
	return result, errors.Join(err, m.releaseBench())
}

func (m *Dataplane) runParallel(rounds uint64, workers []WorkerBench, histogram bool) (ParallelMeasurement, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	scratch := m.newArena()
	streams := scratchArray[helperproto.DataplaneUtStream](&scratch, len(workers))
	if scratch.Err != nil {
		return ParallelMeasurement{}, scratch.Err
	}
	for idx, worker := range workers {
		streams[idx].Worker = uint64(worker.Worker)
		streams[idx].Cpu = uint64(worker.CPU)
		streams[idx].Frames = uint64(len(worker.Frames))
		streams[idx].Rate = worker.PacketsPerSecond
	}
	request := helperproto.Request{
		Op:    uint64(helperproto.OpBenchParallel),
		Value: rounds,
		Count: uint64(len(streams)),
	}
	if histogram {
		request.Flags = 1
	}
	if _, err := m.exchangeLocked("parallel benchmark", request); err != nil {
		if errors.Is(err, ErrRefused) {
			for idx := range streams {
				failed := streams[idx].FailedAt
				if failed < 0 {
					return ParallelMeasurement{}, fmt.Errorf("worker %d setup: %w", workers[idx].Worker, err)
				}
				if failed > 0 {
					return ParallelMeasurement{}, fmt.Errorf("worker %d burst %d: %w", workers[idx].Worker, failed, err)
				}
			}
		}
		return ParallelMeasurement{}, err
	}
	result := ParallelMeasurement{Workers: make([]WorkerMeasurement, len(workers))}
	for idx := range streams {
		stream := &streams[idx]
		result.Workers[idx] = WorkerMeasurement{
			Worker:    workers[idx].Worker,
			CPU:       workers[idx].CPU,
			Start:     time.Duration(stream.StartNs),
			Finish:    time.Duration(stream.FinishNs),
			Packets:   stream.Packets,
			Bursts:    stream.Bursts,
			MaxLag:    time.Duration(stream.MaxLagNs),
			MaxBurst:  time.Duration(stream.MaxBurstNs),
			Histogram: stream.Histogram,
		}
		result.Elapsed = max(result.Elapsed, result.Workers[idx].Finish)
	}
	return result, nil
}
