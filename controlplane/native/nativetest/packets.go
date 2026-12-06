//go:build linux && (amd64 || arm64)

package nativetest

import (
	"flag"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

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
	result, err := m.runRound("packet round", &helperproto.Request{
		Op: helperproto.OpPacketRound, Worker: worker, Hashes: hashes, Frames: xpacket.PacketsGoPayload(packets...),
	})
	if err != nil {
		return nil, err
	}
	return DecodePackets(result.Output, result.Drop)
}

// BenchConfig controls which devices receive packets and whether rewritten
// bytes are restored before the next iteration.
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
	reply, err := m.exchangeLocked("benchmark", &helperproto.Request{
		Op:     helperproto.OpBench,
		Bench:  helperproto.BenchRequest{Rounds: rounds, Config: config},
		Frames: frames,
		Marks:  m.Marks(),
	}, timeout)
	if err != nil {
		return 0, err
	}
	return reply.Elapsed, nil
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
	var bytes int64
	for _, frame := range frames {
		bytes += int64(len(frame))
	}
	b.ResetTimer()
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
	b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), "ns/op")
	if elapsed > 0 {
		seconds := elapsed.Seconds()
		b.ReportMetric(float64(b.N)*float64(bytes)*8/seconds/1e9, "Gbit/s")
		b.ReportMetric(float64(b.N)*float64(len(frames))/seconds/1e6, "Mpps")
	}
}
