//go:build linux && (amd64 || arm64)

package pdumpshm_test

import (
	"encoding/binary"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm/pdumptest"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// rejectAll is a program that rejects every packet: it returns zero.
var rejectAll = []uint64{
	0x0000_0000_0000_00b7, // mov r0, 0
	0x0000_0000_0000_0095, // exit
}

// record is a capture record's metadata and captured bytes.
type record struct {
	PacketLen uint32
	Worker    uint32
	Device    uint16
	Queue     byte
	Packet    []byte
}

// capturedRecords returns the records of a worker's ring the reader has
// not read yet, failing the test unless each opens with the pdump magic.
func capturedRecords(t *testing.T, reader *ringshm.Reader) []record {
	t.Helper()
	var records []record
	for _, read := range reader.Read(1 << 20) {
		payload := read.Bytes
		packet := pdumptest.Packet(t, payload)
		records = append(records, record{
			PacketLen: binary.LittleEndian.Uint32(payload[4:]),
			Worker:    binary.LittleEndian.Uint32(payload[16:]),
			Device:    binary.LittleEndian.Uint16(payload[26:]),
			Queue:     payload[28],
			Packet:    packet,
		})
	}
	return records
}

// Test_NewConfig_CapturesThroughDataplane verifies that the dataplane runs
// a built configuration as it is: it records the frames the program
// accepts from the queues the mode names, each cut to the snapshot length
// behind metadata naming its length, worker, device and queue, into the
// ring of the worker that saw it, and nothing of the frames the program
// rejects.
func Test_NewConfig_CapturesThroughDataplane(t *testing.T) {
	cases := []struct {
		name    string
		program []uint64
		mode    uint32
		drop    bool
		queue   byte
	}{
		{name: "input frames the program accepts", program: pdumptest.AcceptAll, mode: uint32(layout.PdumpInput), queue: byte(layout.PdumpInput)},
		{name: "input frames the program rejects", program: rejectAll, mode: uint32(layout.PdumpInput)},
		{name: "dropped frames the program accepts", program: pdumptest.AcceptAll, mode: uint32(layout.PdumpDrops), drop: true, queue: byte(layout.PdumpDrops)},
		{name: "input frames while only drops are captured", program: pdumptest.AcceptAll, mode: uint32(layout.PdumpDrops)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capture := pdumptest.NewCapture(t, nativetest.Config{Workers: 2, Modules: []string{"blackhole"}})
			ring := capture.NewRing("capture-ring", 4096, ringshm.DefaultPublishBatch)
			var before []cpconfig.ChainModuleConfig
			if tc.drop {
				sink, err := cpconfig.NewBlackhole(capture.Owner, "sink")
				require.NoError(t, err)
				require.NoError(t, cpconfig.UpdateModules(capture.Instance(), []*layout.CpModule{sink}, capture.Delivery()))
				t.Cleanup(func() {
					require.NoError(t, cpconfig.DeleteModule(capture.Instance(), "blackhole", "sink", capture.Delivery()))
					require.NoError(t, cpconfig.FreeBlackhole(sink))
				})
				before = append(before, cpconfig.ChainModuleConfig{Type: "blackhole", Name: "sink"})
			}
			capture.Publish(pdumpshm.Config{Program: tc.program, Mode: tc.mode, Snaplen: 64, Ring: "capture-ring"}, before...)
			readers, err := ring.OpenReaders()
			require.NoError(t, err)
			frames := [][]byte{pdumptest.Frame(t, 100, 'a'), pdumptest.Frame(t, 60, 'b')}

			capture.Write(1, frames...)

			require.Empty(t, capturedRecords(t, readers[0]), "the idle worker's ring")
			records := capturedRecords(t, readers[1])
			if tc.queue == 0 {
				require.Empty(t, records)
				return
			}
			require.Equal(t, []record{
				{PacketLen: 100, Worker: 1, Device: 0, Queue: tc.queue, Packet: frames[0][:64]},
				{PacketLen: 60, Worker: 1, Device: 0, Queue: tc.queue, Packet: frames[1]},
			}, records)
		})
	}
}

// Test_NewConfig_NativeCodeFollowsGenerations verifies that the dataplane's
// own acquire and release of a published capture drive the native code of
// its filter: a published capture holds one code, a capture replacing
// another leaves one code behind, not two, and an unlinked capture's code
// is gone.
func Test_NewConfig_NativeCodeFollowsGenerations(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("the dataplane compiles a filter to native code on x86-64 only")
	}
	capture := pdumptest.NewCapture(t, nativetest.Config{})
	capture.NewRing("capture-ring", 4096, ringshm.DefaultPublishBatch)
	publish := func(program []uint64) {
		capture.Publish(pdumpshm.Config{Program: program, Mode: pdumpshm.DefaultMode, Snaplen: 64, Ring: "capture-ring"})
	}

	require.Equal(t, 0, generatedCode(t, capture), "before any capture")

	publish(pdumptest.AcceptAll)

	require.Equal(t, 1, generatedCode(t, capture), "a published capture")

	publish(rejectAll)

	require.Equal(t, 1, generatedCode(t, capture), "a capture replacing another")

	capture.Unlink()

	require.Equal(t, 0, generatedCode(t, capture), "an unlinked capture")
}

// generatedCode returns how much code the capture's dataplane generated at
// run time.
func generatedCode(t *testing.T, capture *pdumptest.Capture) int {
	t.Helper()
	count, err := capture.GeneratedCode()
	require.NoError(t, err)
	return count
}

// Test_NewConfig_RateSkipsPastTheBurst verifies that a capture rate records
// no more frames at one instant than the rate's burst, and counts every
// frame it skips.
func Test_NewConfig_RateSkipsPastTheBurst(t *testing.T) {
	const frames = 40
	capture := pdumptest.NewCapture(t, nativetest.Config{})
	ring := capture.NewRing("capture-ring", 128<<10, ringshm.DefaultPublishBatch)
	require.NoError(t, capture.SetTime(time.Unix(1_700_000_000, 0)))
	capture.Publish(pdumpshm.Config{Program: pdumptest.AcceptAll, Mode: pdumpshm.DefaultMode, RatePPS: 1, Ring: "capture-ring"})
	readers, err := ring.OpenReaders()
	require.NoError(t, err)
	frame := pdumptest.Frame(t, 60, 'r')
	batch := make([][]byte, frames)
	for idx := range batch {
		batch[idx] = frame
	}

	capture.Write(0, batch...)

	captured := len(capturedRecords(t, readers[0]))
	require.Equal(t, 32, captured, "the burst of the slowest rate")
	require.Equal(t, uint64(frames-captured), rateSkipped(t, capture))
}

// rateSkipped returns the count of frames the capture's rate skipped.
func rateSkipped(t *testing.T, capture *pdumptest.Capture) uint64 {
	t.Helper()
	generation, err := capture.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	var skipped uint64
	for position := range generation.ModulePositions(pdumpshm.ModuleType) {
		counters, err := generation.ModuleCounters(position, []string{"pdump_rate_skipped"})
		require.NoError(t, err)
		for _, counter := range counters {
			for _, values := range counter.Values {
				skipped += values[0]
			}
		}
	}
	return skipped
}
