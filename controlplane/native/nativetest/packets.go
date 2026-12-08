//go:build linux && (amd64 || arm64)

package nativetest

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// Result contains the decoded Ethernet frames from a packet round.
type Result struct {
	Output []*framework.PacketInfo
	Drop   []*framework.PacketInfo
}

// DecodePackets decodes both lists after their bytes have left the worker.
func DecodePackets(output, drop [][]byte) (*Result, error) {
	parse := func(frames [][]byte) ([]*framework.PacketInfo, error) {
		packets := make([]*framework.PacketInfo, len(frames))
		for idx, frame := range frames {
			packet, err := framework.NewPacketParser().ParsePacket(frame)
			if err != nil {
				return nil, fmt.Errorf("packet %d: %w", idx, err)
			}
			packets[idx] = packet
		}
		return packets, nil
	}
	parsedOutput, err := parse(output)
	if err != nil {
		return nil, fmt.Errorf("failed to parse output packets: %w", err)
	}
	parsedDrop, err := parse(drop)
	if err != nil {
		return nil, fmt.Errorf("failed to parse dropped packets: %w", err)
	}
	return &Result{Output: parsedOutput, Drop: parsedDrop}, nil
}

// HandlePackets runs one round of contiguous test packets on worker zero.
func (m *Dataplane) HandlePackets(packets ...gopacket.Packet) (*Result, error) {
	return m.HandlePacketsOnWorker(0, packets...)
}

// HandlePacketsOnWorker uses the selected worker and ingress device zero.
func (m *Dataplane) HandlePacketsOnWorker(worker int, packets ...gopacket.Packet) (*Result, error) {
	return m.packetRound(worker, nil, packets)
}

// HandlePacketsWithHashes overrides the hashes of the leading packets in order.
func (m *Dataplane) HandlePacketsWithHashes(hashes []uint32, packets ...gopacket.Packet) (*Result, error) {
	if len(hashes) > len(packets) {
		return nil, fmt.Errorf("hashes length %d exceeds packets length %d", len(hashes), len(packets))
	}
	return m.packetRound(0, hashes, packets)
}

func (m *Dataplane) packetRound(worker int, hashes []uint32, packets []gopacket.Packet) (*Result, error) {
	frames := xpacket.PacketsGoPayload(packets...)
	result, err := m.runRound("packet round", helperproto.PacketRound, func(writer *helperproto.Message, input *helperproto.Packets) {
		input.Worker = int64(worker)
		helperproto.Put(writer, &input.Hashes, hashes)
		writer.Frames(&input.Input, frames)
	})
	if err != nil {
		return nil, err
	}
	return DecodePackets(result.Output, result.Drop)
}

// BenchConfig selects ingress devices and whether to restore frame bytes
// and first-segment geometry between iterations.
type BenchConfig = helperproto.BenchConfig

var warnUnoptimizedOnce sync.Once

// WarnUnoptimized labels unrepresentative benchmark numbers once per process.
func WarnUnoptimized(b *testing.B, optimized bool) {
	if !optimized {
		warnUnoptimizedOnce.Do(func() {
			b.Log("WARNING: dataplane built without optimizations (or with sanitizers); benchmark numbers are NOT representative — rebuild meson with buildtype=debugoptimized or release and b_sanitize=none.")
		})
	}
}

// MeasureRounds returns the time spent recycling the frames in the C worker.
func (m *Dataplane) MeasureRounds(rounds uint64, frames [][]byte, config BenchConfig) (time.Duration, error) {
	return m.measureRounds(rounds, frames, config, m.timeout)
}

func (m *Dataplane) measureRounds(rounds uint64, frames [][]byte, config BenchConfig, timeout time.Duration) (time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var elapsed time.Duration
	request := helperproto.Bench.Bind(func(writer *helperproto.Message, bench *helperproto.Benchmark) {
		writeBenchConfig(writer, bench, config)
		bench.Rounds = rounds
		writer.Frames(&bench.Input, frames)
	}, helperproto.Receive(&elapsed))
	err := m.callLocked("benchmark", request, timeout)
	return elapsed, err
}

func writeBenchConfig(writer *helperproto.Message, bench *helperproto.Benchmark, config BenchConfig) {
	bench.ResetPayload, bench.ResetGeometry = config.ResetPayload, config.ResetGeometry
	helperproto.Put(writer, &bench.DeviceIds, config.DeviceIDs)
}

// benchmarkReplyTimeout allows calibration to overshoot the requested time.
// Fixed iteration counts have no time target and get a ten-minute bound.
func benchmarkReplyTimeout() time.Duration {
	if setting := flag.Lookup("test.benchtime"); setting != nil {
		if duration, err := time.ParseDuration(setting.Value.String()); err == nil && duration > 0 {
			allowance := min(duration, (math.MaxInt64-defaultReplyTimeout)/2)
			return defaultReplyTimeout + 2*allowance
		}
	}
	return 10 * time.Minute
}

// Bench times the worker loop in the helper, excluding request and reply I/O.
func (m *Dataplane) Bench(b *testing.B, packets []gopacket.Packet, config BenchConfig) {
	b.Helper()
	frames := xpacket.PacketsGoPayload(packets...)
	b.ResetTimer()
	b.StartTimer()
	elapsed, err := m.measureRounds(uint64(b.N), frames, config, m.benchTimeout)
	b.StopTimer()
	if err != nil {
		b.Fatal(err)
	}
	WarnUnoptimized(b, m.buildOptimized)
	// The timed worker loop is entirely C. Go allocations during the
	// exchange belong to IPC; only its wall time is used for calibration.
	b.ReportMetric(0, "B/op")
	b.ReportMetric(0, "allocs/op")
	reportBenchMetrics(b, frames, elapsed)
}

// BenchRewriting returns timed callback work plus the helper's worker round,
// including C recycling and reset copies, excluding setup and synchronization.
//
// Before each round on worker zero the callback receives its zero-based index
// and the recycled frames in input order. Edit only bytes: lengths, header
// positions and the hash parsed from the seed stay fixed. A payload reset
// restores that round's edits; a geometry reset allows the worker to move
// headers. Modules must return every original descriptor without freeing or
// retaining it or changing its segment chain.
//
// The callback has exclusive access to the borrowed frames only until it
// returns. It may make synchronous dataplane calls with them; it must not
// retain the slices or leave another goroutine accessing them.
//
// The callback may pause the timer, even until it returns, but must not call
// ResetTimer. The Go calibration timer includes transport and stops on return.
// Go -benchmem results include client-side transport allocations.
func (m *Dataplane) BenchRewriting(
	b *testing.B,
	packets []gopacket.Packet,
	rewrite func(round int, frames [][]byte),
	config BenchConfig,
) time.Duration {
	b.Helper()
	if !m.benchMu.TryLock() {
		b.Fatal("a benchmark batch is already prepared")
	}
	defer m.benchMu.Unlock()
	mapping, err := m.prepareRewritten(packets, config)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if err := m.releaseRooms(mapping); err != nil {
			b.Errorf("release benchmark batch: %v", err)
		}
	}()
	frames := slices.Clone(mapping.Frames)
	var elapsed time.Duration
	b.ResetTimer()
	b.StartTimer()
	defer b.StopTimer()
	for round := range b.N {
		start := b.Elapsed()
		rewrite(round, frames)
		elapsed += b.Elapsed() - start
		b.StartTimer()
		for idx, frame := range frames {
			if len(frame) != len(mapping.Frames[idx]) || unsafe.SliceData(frame) != unsafe.SliceData(mapping.Frames[idx]) {
				b.Fatalf("round %d: callback replaced benchmark frame %d", round, idx)
			}
		}

		workerTime, err := m.rewrittenRound(mapping)
		if err != nil {
			b.Fatalf("round %d: %v", round, err)
		}
		elapsed += workerTime
	}
	b.StopTimer()
	WarnUnoptimized(b, m.buildOptimized)
	reportBenchMetrics(b, frames, elapsed)
	return elapsed
}

func (m *Dataplane) prepareRewritten(packets []gopacket.Packet, config BenchConfig) (*helperproto.FrameMapping, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.requestError(); err != nil {
		return nil, err
	}
	seeds := xpacket.PacketsGoPayload(packets...)
	lengths := make([]uint16, len(seeds))
	var markCapacity uint64
	for idx, seed := range seeds {
		if len(seed) == 0 || len(seed) > math.MaxUint16 {
			return nil, fmt.Errorf("packet %d: invalid benchmark frame length %d", idx, len(seed))
		}
		lengths[idx] = uint16(len(seed))
	}
	if sanitized {
		// At most one run starts per shadow granule. The sparse tail costs
		// physical pages only for the ranges the scanner actually writes.
		markCapacity = (uint64(len(m.allocationMemory())) - m.cpStart + shadowGranule - 1) / shadowGranule
	}
	var layout *helperproto.FrameLayout
	request := helperproto.BenchReserve.Bind(func(writer *helperproto.Message, bench *helperproto.Benchmark) {
		writeBenchConfig(writer, bench, config)
		bench.MarkCapacity = markCapacity
		helperproto.Put(writer, &bench.Lengths, lengths)
	}, func(reply *helperproto.Message, plan *helperproto.FrameLocations) {
		offsets := helperproto.Get(reply, &plan.Offsets)
		if reply.Err == nil {
			layout, reply.Err = helperproto.NewFrameLayout(offsets, lengths, plan.MarkOffset, markCapacity)
		}
	})
	if err := m.callLocked("reserve benchmark", request, m.timeout); err != nil {
		return nil, err
	}
	mapping, err := layout.Map(m.frameFile)
	if err == nil {
		guardSeeds(mapping)
		for idx, seed := range seeds {
			copy(mapping.Frames[idx], seed)
		}
		err = m.callLocked("prepare benchmark", helperproto.BenchPrepare.Bind(nil, nil), m.timeout)
		if err == nil {
			return mapping, nil
		}
	}
	return nil, errors.Join(err, m.releaseRooms(mapping))
}

// releaseRooms acknowledges that the helper may shrink the file only after
// the local view is gone. The caller holds the request lock.
func (m *Dataplane) releaseRooms(mapping *helperproto.FrameMapping) error {
	if mapping != nil {
		Unpoison(mapping.PacketSlots)
		if err := mapping.Close(); err != nil {
			m.pendingRooms = mapping
			return m.record(m.describe(fmt.Errorf("unmap benchmark rooms: %w", err)))
		}
	}
	if m.failure.Load() != nil {
		return nil
	}
	if m.hasExited() {
		return m.record(m.helperError(io.EOF))
	}
	err := m.callLocked("release benchmark", helperproto.BenchRelease.Bind(nil, nil), m.timeout)
	if errors.Is(err, ErrRefused) {
		// A refused acknowledgement leaves ownership of the extent unknown.
		return m.record(m.describe(err))
	}
	return err
}

func (m *Dataplane) rewrittenRound(mapping *helperproto.FrameMapping) (time.Duration, error) {
	const operation = "rewritten benchmark round"
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.requestError(); err != nil {
		return 0, err
	}
	if sanitized {
		*mapping.MarkCount = uint64(scanRuns(m.allocationMemory(), m.cpStart, mapping.Marks))
	}
	elapsed, err := m.mailbox.RewrittenRound(m.timeout)
	return elapsed, m.exchangeResult(operation, err)
}

func reportBenchMetrics(b *testing.B, frames [][]byte, elapsed time.Duration) {
	b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), "ns/op")
	if elapsed > 0 {
		var bytes int64
		for _, frame := range frames {
			bytes += int64(len(frame))
		}
		seconds := elapsed.Seconds()
		b.ReportMetric(float64(b.N)*float64(bytes)*8/seconds/1e9, "Gbit/s")
		b.ReportMetric(float64(b.N)*float64(len(frames))/seconds/1e6, "Mpps")
	}
}
