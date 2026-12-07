//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"bytes"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpshm"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
)

// Test_Dataplane_HandlePackets_ResultSurvivesNextRound verifies that frames
// decoded from a reply remain owned by the caller when the mailbox is reused.
func Test_Dataplane_HandlePackets_ResultSurvivesNextRound(t *testing.T) {
	dataplane, _ := newDataplane(t)
	require.NoError(t, dataplane.UpdatePipeline(cpconfig.PipelineConfig{Name: "drop"}))
	first := udpFrame(t)
	second := bytes.Clone(first)
	second[0] = 0x04
	firstResult, err := dataplane.HandlePackets(xpacket.ParseEtherPacket(first))
	require.NoError(t, err)
	secondResult, err := dataplane.HandlePackets(xpacket.ParseEtherPacket(second))
	require.NoError(t, err)
	require.Len(t, firstResult.Drop, 1)
	require.Len(t, secondResult.Drop, 1)
	require.Equal(t, second, secondResult.Drop[0].RawData)
	require.Equal(t, first, firstResult.Drop[0].RawData)
}

// Test_Dataplane_HandlePacketsOnWorker_RefusesInvalidWorker verifies that a
// refused contiguous round leaves the helper able to process the same frame.
func Test_Dataplane_HandlePacketsOnWorker_RefusesInvalidWorker(t *testing.T) {
	dataplane, owner := newDataplane(t)
	publishPipeline(t, dataplane, nil, owner)
	packet := xpacket.ParseEtherPacket(udpFrame(t))
	result, err := dataplane.HandlePacketsOnWorker(2, packet)
	require.ErrorIs(t, err, nativetest.ErrRefused)
	require.Nil(t, result)

	result, err = dataplane.HandlePacketsOnWorker(1, packet)
	require.NoError(t, err)
	require.Len(t, result.Drop, 1)
	require.Equal(t, packet.Data(), result.Drop[0].RawData)
}

// threeRounds exercises the first round and two handoffs without calibration.
func threeRounds(t *testing.T) {
	t.Helper()
	setting := flag.Lookup("test.benchtime").Value
	previous := setting.String()
	require.NoError(t, setting.Set("3x"))
	t.Cleanup(func() { require.NoError(t, setting.Set(previous)) })
}

// mirroringDataplane copies each port0 input to port1 and drops the original.
func mirroringDataplane(t *testing.T) *nativetest.Dataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices: []string{"port0", "port1"}, Modules: []string{"mirror"}, DeviceTypes: []string{"plain"},
	})
	owner := dataplane.AttachAgent(t, "mirror", uint64(16*datasize.MB))
	module, err := mirrorshm.NewConfig(owner, "copy", []mirrorshm.MirrorRule{{Target: "port1", Mode: mirrorshm.ModeOut, Counter: "copies"}})
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name: "copy", Modules: []cpconfig.ChainModuleConfig{{Type: "mirror", Name: "copy"}},
	})
	dataplane.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name: "port1", Output: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}},
	})
	return dataplane
}

// Test_Dataplane_MeasureRounds_ReleasesMirrorCopies verifies that ordinary
// batch recycling returns every generated output to its pool.
func Test_Dataplane_MeasureRounds_ReleasesMirrorCopies(t *testing.T) {
	dataplane := mirroringDataplane(t)
	baseline, err := dataplane.PoolCount()
	require.NoError(t, err)
	frame := udpFrame(t)
	frames := [][]byte{frame, frame}
	const rounds = 3
	_, err = dataplane.MeasureRounds(rounds, frames, nativetest.BenchConfig{})
	require.NoError(t, err)
	count, err := dataplane.PoolCount()
	require.NoError(t, err)
	require.Equal(t, baseline, count)
	tags := []zone.CounterTag{{Key: "device", Value: "port1"}, {Key: "kind", Value: "device"}}
	counters := dataplane.Counters(t, tags, []string{"output_rx"})
	require.Equal(t, uint64(rounds*len(frames)), nativetest.SingleValueCounters(counters)["output_rx"])
}

// Test_Dataplane_MeasureRounds_InvalidSuffixReleasesBatch verifies that
// a failed frame build releases its valid prefix and permits a fresh batch.
func Test_Dataplane_MeasureRounds_InvalidSuffixReleasesBatch(t *testing.T) {
	dataplane, owner := newDataplane(t)
	publishPipeline(t, dataplane, nil, owner)
	frame := udpFrame(t)
	_, err := dataplane.MeasureRounds(2, [][]byte{frame, nil}, nativetest.BenchConfig{})
	require.ErrorIs(t, err, nativetest.ErrRefused)
	_, err = dataplane.MeasureRounds(2, [][]byte{frame}, nativetest.BenchConfig{})
	require.NoError(t, err)
}

// Test_Dataplane_BenchRewriting_ReleasesMirrorCopies verifies that every
// original survives recycling while its separately emitted copy reaches the
// target port and returns to the pool before the next callback.
func Test_Dataplane_BenchRewriting_ReleasesMirrorCopies(t *testing.T) {
	threeRounds(t)
	dataplane := mirroringDataplane(t)
	baseline, err := dataplane.PoolCount()
	require.NoError(t, err)
	seed := xpacket.ParseEtherPacket(udpFrame(t))
	packets := []gopacket.Packet{seed, seed}
	var copies uint64
	result := testing.Benchmark(func(b *testing.B) {
		dataplane.BenchRewriting(b, packets, func(round int, frames [][]byte) {
			count, err := dataplane.PoolCount()
			require.NoError(b, err)
			require.Equal(b, baseline, count)
			for idx, frame := range frames {
				if round > 0 {
					require.Equal(b, byte(round+idx), frame[0])
				}
				frame[0] = byte(round + idx + 1)
			}
		}, nativetest.BenchConfig{})
		copies += uint64(b.N * len(packets))
	})
	require.Equal(t, 3, result.N)
	count, err := dataplane.PoolCount()
	require.NoError(t, err)
	require.Equal(t, baseline, count)
	tags := []zone.CounterTag{{Key: "device", Value: "port1"}, {Key: "kind", Value: "device"}}
	counters := dataplane.Counters(t, tags, []string{"output_rx"})
	require.Equal(t, copies, nativetest.SingleValueCounters(counters)["output_rx"])
}

// Test_Dataplane_BenchRewriting_RecyclesOnSelectedDevice verifies that every
// round selects a chain by the seed hash but marks by the rewritten address.
// A payload reset puts back the callback's bytes for each copy of the seed.
func Test_Dataplane_BenchRewriting_RecyclesOnSelectedDevice(t *testing.T) {
	threeRounds(t)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices: []string{"port0", "port1"}, Modules: []string{"dscp"}, DeviceTypes: []string{"plain"},
	})
	owner := dataplane.AttachAgent(t, "rewrite", uint64(8*datasize.MB))
	const mark, trafficClass, destinationLastByte = 42, 14 + 1, 14 + 19
	module, err := dscpshm.NewConfig(owner, "mark", dscpshm.Config{
		DestinationPrefixes4: []netip.Prefix{netip.MustParsePrefix("198.51.100.4/32")},
		Flag:                 uint8(layout.DscpMarkAlways),
		Mark:                 mark,
	})
	require.NoError(t, err)
	chain := cpconfig.ChainConfig{
		Name: "mark", Modules: []cpconfig.ChainModuleConfig{{Type: "dscp", Name: "mark"}},
	}
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, chain)
	require.NoError(t, dataplane.UpdateFunction(cpconfig.FunctionConfig{
		Name: "mark", Chains: []cpconfig.FunctionChainConfig{
			{Chain: chain, Weight: 1}, {Chain: cpconfig.ChainConfig{Name: "bypass"}, Weight: 1},
		},
	}))
	seed := xpacket.ParseEtherPacket(udpFrame(t))
	original := bytes.Clone(seed.Data())
	alternate := bytes.Clone(original)
	alternate[destinationLastByte] = 4
	path := zone.ModulePosition{Device: "port0", Pipeline: "input", Function: "mark", Chain: "mark", ModuleType: "dscp", ModuleName: "mark"}
	// With ordinary parsing the seed reaches the module and the rewrite
	// bypasses it. Both inputs to the benchmark must keep the seed hash.
	_, err = dataplane.Round(0, 0, original)
	require.NoError(t, err)
	dataplane.RequireModuleCounter(t, path, "rx", 1, uint64(len(original)))
	_, err = dataplane.Round(0, 0, alternate)
	require.NoError(t, err)
	dataplane.RequireModuleCounter(t, path, "rx", 1, uint64(len(original)))
	markedChainPackets := uint64(1)
	packets := []gopacket.Packet{seed, seed}
	for _, tc := range []struct {
		name  string
		reset bool
	}{
		{"keep worker edits", false},
		{"restore callback edits", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := nativetest.BenchConfig{DeviceIDs: []uint16{1}, ResetPayload: tc.reset}
			result := testing.Benchmark(func(b *testing.B) {
				calls := 0
				expectedClass := [2]byte{}
				expectedDestination := byte(1)
				dataplane.BenchRewriting(b, packets, func(round int, frames [][]byte) {
					require.Equal(b, calls, round)
					calls++
					require.Len(b, frames, 2)
					destination := byte(4 + round%2)
					for idx, frame := range frames {
						require.Len(b, frame, len(original))
						require.Equal(b, expectedClass[idx], frame[trafficClass])
						require.Equal(b, expectedDestination, frame[destinationLastByte])
						frame[trafficClass] = byte(idx + 1)
						frame[destinationLastByte] = destination
						expectedClass[idx] = frame[trafficClass]
					}
					// The nested round borrows one edited frame while the batch is live.
					_, err := dataplane.Round(0, 1, frames[0])
					require.NoError(b, err)
					expectedDestination = destination
					if !tc.reset && destination == 4 {
						// Only the second packet defaults to device zero.
						expectedClass[1] |= mark << 2
					}
				}, config)
				require.Equal(b, b.N, calls)
				markedChainPackets += uint64(b.N)
			})
			require.Equal(t, 3, result.N)
			dataplane.RequireModuleCounter(t, path, "rx", markedChainPackets, markedChainPackets*uint64(len(original)))
			require.Equal(t, original, seed.Data())
		})
	}
}

// Test_Dataplane_BenchRewriting_RefusedSeedReleasesBatch verifies that a
// parse failure after a valid packet still permits a fresh prepared batch.
func Test_Dataplane_BenchRewriting_RefusedSeedReleasesBatch(t *testing.T) {
	threeRounds(t)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	seed := xpacket.ParseEtherPacket(udpFrame(t))
	invalid := bytes.Clone(seed.Data())
	invalid[14] = 0x44
	var called bool
	before := anonymousStorage(t, "yanet-helper-frames")
	failed := testing.Benchmark(func(b *testing.B) {
		dataplane.BenchRewriting(b, []gopacket.Packet{seed, xpacket.ParseEtherPacket(invalid)},
			func(int, [][]byte) { called = true }, nativetest.BenchConfig{ResetPayload: true},
		)
	})
	require.Zero(t, failed.N)
	require.False(t, called)
	require.Equal(t, before, anonymousStorage(t, "yanet-helper-frames"))
	result := testing.Benchmark(func(b *testing.B) {
		dataplane.BenchRewriting(b, []gopacket.Packet{seed}, func(int, [][]byte) {}, nativetest.BenchConfig{})
	})
	require.Equal(t, 3, result.N)
	require.Equal(t, before, anonymousStorage(t, "yanet-helper-frames"))
}

// trackHelper records the actual worker PID across exec.
func trackHelper(t *testing.T) func() int {
	t.Helper()
	directory := t.TempDir()
	pidFile := filepath.Join(directory, "pid")
	wrapper := filepath.Join(directory, "helper")
	t.Setenv("HELPER_PID_FILE", pidFile)
	t.Setenv("HELPER_BINARY", builtHelper(t))
	require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\necho $$ > \"$HELPER_PID_FILE\"\nexec \"$HELPER_BINARY\"\n"), 0700))
	t.Setenv(nativetest.HelperEnv, wrapper)
	return func() int {
		text, err := os.ReadFile(pidFile)
		require.NoError(t, err)
		pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
		require.NoError(t, err)
		return pid
	}
}

// Test_Dataplane_BenchRewriting_PeerExit verifies that borrowed frames survive
// the helper's death and cleanup preserves the first failed exchange.
func Test_Dataplane_BenchRewriting_PeerExit(t *testing.T) {
	helperPID := trackHelper(t)
	seed := xpacket.ParseEtherPacket(udpFrame(t))
	test := record(t, func(owner testing.TB) {
		dataplane := nativetest.NewDataplane(owner, nativetest.Config{})
		pid := helperPID()
		var killErr, firstErr error
		var observed []byte
		before := anonymousStorage(t, "yanet-helper-frames")
		result := testing.Benchmark(func(b *testing.B) {
			dataplane.BenchRewriting(b, []gopacket.Packet{seed}, func(_ int, frames [][]byte) {
				killErr = syscall.Kill(pid, syscall.SIGKILL)
				_, firstErr = dataplane.PoolCount()
				observed = bytes.Clone(frames[0])
			}, nativetest.BenchConfig{})
		})
		require.Zero(t, result.N)
		require.NoError(t, killErr)
		require.Error(t, firstErr)
		require.Equal(t, seed.Data(), observed)
		_, err := dataplane.PoolCount()
		require.Same(t, firstErr, err)
		require.Equal(t, before, anonymousStorage(t, "yanet-helper-frames"))
	})
	require.Equal(t, syscall.SIGKILL, signalOf(test.HelperFailure(t).State))
}

// Test_Dataplane_BenchRewriting_RefusedRelease verifies that a helper that
// cannot shrink a sealed frame file never accepts another batch on this client.
func Test_Dataplane_BenchRewriting_RefusedRelease(t *testing.T) {
	helperPID := trackHelper(t)
	seed := xpacket.ParseEtherPacket(udpFrame(t))
	test := record(t, func(owner testing.TB) {
		dataplane := nativetest.NewDataplane(owner, nativetest.Config{})
		file, err := os.OpenFile(fmt.Sprintf("/proc/%d/fd/%d", helperPID(), helperproto.FramesFD), os.O_RDWR, 0)
		require.NoError(t, err)
		defer file.Close()
		var sealed bool
		var sealErr error
		result := testing.Benchmark(func(b *testing.B) {
			dataplane.BenchRewriting(b, []gopacket.Packet{seed}, func(int, [][]byte) {
				_, sealErr = unix.FcntlInt(file.Fd(), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK)
				sealed = true
			}, nativetest.BenchConfig{})
		})
		require.True(t, sealed)
		require.NoError(t, sealErr)
		require.Zero(t, result.N)
		info, err := file.Stat()
		require.NoError(t, err)
		require.Positive(t, info.Size())
		_, err = dataplane.PoolCount()
		require.ErrorIs(t, err, syscall.EPERM)
		require.ErrorIs(t, err, nativetest.ErrRefused)
		require.Same(t, err, dataplane.Reassign())
	})
	require.True(t, test.FailedWith(syscall.EPERM))
}

// Test_Dataplane_BenchRewriting_RestoresTunnelGeometry verifies that a
// stripped header needs a geometry reset and its overwritten bytes need a
// separate payload reset. A refused round releases the batch for the retry.
func Test_Dataplane_BenchRewriting_RestoresTunnelGeometry(t *testing.T) {
	threeRounds(t)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices: []string{"port0"}, Modules: []string{"decap"}, DeviceTypes: []string{"plain"},
	})
	owner := dataplane.AttachAgent(t, "rewrite", uint64(8*datasize.MB))
	endpoint := netip.MustParsePrefix("192.0.2.1/32")
	module, err := decapshm.NewConfig(owner, "strip", []netip.Prefix{endpoint})
	require.NoError(t, err)
	publishPipeline(t, dataplane, []*layout.CpModule{module}, owner, cpconfig.ChainConfig{
		Name: "strip", Modules: []cpconfig.ChainModuleConfig{{Type: "decap", Name: "strip"}},
	})
	const ethernetLength, outerLength = 14, 20
	inner := udpFrame(t)
	tunnel := xpacket.LayersToPacket(t,
		&layers.Ethernet{DstMAC: inner[:6], SrcMAC: inner[6:12], EthernetType: layers.EthernetTypeIPv4},
		&layers.IPv4{
			Version: 4, TTL: 64, Protocol: layers.IPProtocolIPv4,
			SrcIP: net.IPv4(192, 0, 2, 2), DstIP: endpoint.Addr().AsSlice(),
		},
		gopacket.Payload(inner[ethernetLength:]),
	)
	packets := []gopacket.Packet{tunnel}
	config := nativetest.BenchConfig{ResetPayload: true}
	_, err = dataplane.MeasureRounds(2, [][]byte{tunnel.Data()}, config)
	require.ErrorIs(t, err, nativetest.ErrRefused)
	require.ErrorIs(t, err, syscall.EINVAL)
	failedRound := -1
	failed := testing.Benchmark(func(b *testing.B) {
		dataplane.BenchRewriting(b, packets, func(round int, _ [][]byte) { failedRound = round }, config)
	})
	require.Zero(t, failed.N)
	require.Zero(t, failedRound)

	config.ResetGeometry = true
	_, err = dataplane.MeasureRounds(2, [][]byte{tunnel.Data()}, config)
	require.NoError(t, err)
	for _, resetPayload := range []bool{false, true} {
		config.ResetPayload = resetPayload
		result := testing.Benchmark(func(b *testing.B) {
			expected := bytes.Clone(tunnel.Data())
			dataplane.BenchRewriting(b, packets, func(round int, frames [][]byte) {
				require.Equal(b, expected, frames[0])
				copy(frames[0], tunnel.Data())
				frames[0][0] = byte(round + 1)
				copy(expected, frames[0])
				if !resetPayload {
					// Decap moved the Ethernet header over the outer IPv4 header.
					copy(expected[outerLength:], frames[0][:ethernetLength])
				}
			}, config)
		})
		require.Equal(t, 3, result.N, "reset payload: %v", resetPayload)
	}
}

// Test_Dataplane_BenchRewriting_InterruptedCallback verifies that unwinding
// from user code and refusing a resized frame both permit a fresh benchmark.
func Test_Dataplane_BenchRewriting_InterruptedCallback(t *testing.T) {
	threeRounds(t)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	packets := []gopacket.Packet{xpacket.ParseEtherPacket(udpFrame(t))}
	config := nativetest.BenchConfig{}
	failedRound := -1
	failed := testing.Benchmark(func(b *testing.B) {
		dataplane.BenchRewriting(b, packets, func(round int, frames [][]byte) {
			failedRound = round
			frames[0] = frames[0][:0]
		}, config)
	})
	require.Zero(t, failed.N)
	require.Zero(t, failedRound)
	result := testing.Benchmark(func(b *testing.B) {
		require.PanicsWithValue(b, "interrupted", func() {
			dataplane.BenchRewriting(b, packets, func(int, [][]byte) { panic("interrupted") }, config)
		})
		dataplane.BenchRewriting(b, packets, func(int, [][]byte) {}, config)
	})
	require.Equal(t, 3, result.N)
}

// Test_Dataplane_BenchRewriting_RefusesOverlap verifies that a competing
// benchmark cannot replace the live batch or release it on refusal.
func Test_Dataplane_BenchRewriting_RefusesOverlap(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	packets := []gopacket.Packet{xpacket.ParseEtherPacket(udpFrame(t))}
	config := nativetest.BenchConfig{}
	var refused, entered bool
	var elapsed time.Duration
	testing.Benchmark(func(b *testing.B) {
		elapsed = dataplane.BenchRewriting(b, packets, func(int, [][]byte) {
			refused = !b.Run("overlap", func(other *testing.B) {
				dataplane.BenchRewriting(other, packets, func(int, [][]byte) { entered = true }, config)
			})
		}, config)
	})
	require.True(t, refused)
	require.False(t, entered)
	require.Positive(t, elapsed, "the owner finished its round after the refusal")
}

// Test_Dataplane_BenchRewriting_Timing verifies that the worker and timed
// callback determine the reported metrics. Only the callback advances the
// virtual client clock; the helper measures its worker round in real time.
func Test_Dataplane_BenchRewriting_Timing(t *testing.T) {
	threeRounds(t)
	dataplane, owner := newDataplane(t)
	publishPipeline(t, dataplane, nil, owner)
	packets := []gopacket.Packet{
		xpacket.ParseEtherPacket(udpFrame(t)),
		xpacket.ParseEtherPacket(append(udpFrame(t), 1, 2, 3)),
	}
	const timed, paused = 500 * time.Microsecond, time.Hour
	var result testing.BenchmarkResult
	var elapsed, wall time.Duration
	realStart := time.Now()
	synctest.Test(t, func(t *testing.T) {
		result = testing.Benchmark(func(b *testing.B) {
			b.StopTimer()
			start := time.Now()
			elapsed = dataplane.BenchRewriting(b, packets, func(_ int, frames [][]byte) {
				time.Sleep(timed)
				b.StopTimer()
				separate, err := dataplane.Round(0, 0, frames[0])
				require.NoError(b, err)
				require.Len(b, separate.Drop, 1)
				time.Sleep(paused)
			}, nativetest.BenchConfig{})
			wall = time.Since(start)
			stopped := b.Elapsed()
			time.Sleep(timed)
			require.Equal(b, stopped, b.Elapsed(), "timer stopped on return")
		})
	})
	realWall := time.Since(realStart)
	require.Equal(t, 3, result.N)
	require.Equal(t, time.Duration(result.N)*(timed+paused), wall)
	require.Equal(t, time.Duration(result.N)*timed, result.T)
	require.Greater(t, elapsed, result.T, "worker time is added to timed callback work")
	require.LessOrEqual(t, elapsed-result.T, realWall, "only the helper contributes real time")
	require.Equal(t, float64(elapsed.Nanoseconds())/float64(result.N), result.Extra["ns/op"])
	require.Equal(t, float64(result.N*len(packets))/elapsed.Seconds()/1e6, result.Extra["Mpps"])
	batchBytes := len(packets[0].Data()) + len(packets[1].Data())
	require.Equal(t, float64(result.N*batchBytes*8)/elapsed.Seconds()/1e9, result.Extra["Gbit/s"])
	require.NotContains(t, result.Extra, "allocs/op")
	require.NotContains(t, result.Extra, "B/op")
}
