package ctrafgen_test

import (
	"bytes"
	"math"
	"syscall"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/devices/trafgen/bindings/go/ctrafgen"
)

// newTestAgent returns a control-plane agent attached to a harness that
// loaded the trafgen device, so devices built through the binding own real
// shared memory.
//
// The plain device is loaded too: the harness publishes its topology ports
// as plain devices before the test runs.
func newTestAgent(t *testing.T) *ffi.Agent {
	t.Helper()

	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(datasize.MB * 32),
		DPMemory:      uint64(datasize.MB * 4),
		WorkerCount:   1,
		Devices:       []string{"d0"},
		DevicesToLoad: []string{"plain", "trafgen"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	agent, err := harness.SharedMemory().AgentAttach("trafgen", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	return agent
}

// newFramesPastOffsetRange returns a frames buffer longer than a frame offset
// can address; nothing reads it, so it is an untouched mapping.
//
// The device config setter refuses the frame set this buffer is built for
// before it reads the buffer, so its contents never matter. The sanitizer
// runtime fills in shadow memory for a heap object of this size, half a
// gigabyte of it, and nothing for a mapping.
func newFramesPastOffsetRange(t *testing.T) []byte {
	t.Helper()

	const size = 1<<32 + 1
	frames, err := syscall.Mmap(
		-1, 0, size, syscall.PROT_READ, syscall.MAP_PRIVATE|syscall.MAP_ANON,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Munmap(frames) })

	return frames
}

// Test_NewDeviceConfig_RejectsInconsistentFrames verifies that a frame set
// whose lengths run past the frames buffer, or past the range a frame offset
// can address, is refused as an invalid argument instead of silently reaching
// the dataplane.
func Test_NewDeviceConfig_RejectsInconsistentFrames(t *testing.T) {
	agent := newTestAgent(t)

	cases := []struct {
		name    string
		device  string
		frames  []byte
		lengths []uint32
	}{
		{
			name:    "frame lengths run past the frames buffer",
			device:  "bad-overrun",
			frames:  bytes.Repeat([]byte{0xaa}, 64),
			lengths: []uint32{60, 10},
		},
		{
			name:    "frame lengths run past an empty frames buffer",
			device:  "bad-no-frames",
			lengths: []uint32{1},
		},
		{
			name:    "frame lengths run past the range a frame offset can address",
			device:  "bad-offset-range",
			frames:  newFramesPastOffsetRange(t),
			lengths: []uint32{math.MaxUint32, 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ctrafgen.NewDeviceConfig(
				agent, tc.device, nil, nil, tc.frames, tc.lengths, 0,
			)
			require.ErrorIs(t, err, cerrors.InvalidArgument)
		})
	}
}

// Test_NewDeviceConfig_AcceptsFittingFrames verifies that a frame set whose
// lengths add up to the frames buffer size exactly is accepted, so refusing
// the inconsistent sets leaves the consistent ones untouched.
func Test_NewDeviceConfig_AcceptsFittingFrames(t *testing.T) {
	agent := newTestAgent(t)

	device, err := ctrafgen.NewDeviceConfig(
		agent,
		"ok",
		nil,
		nil,
		bytes.Repeat([]byte{0xaa}, 64),
		[]uint32{60, 4},
		0,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = device.Free() })
}
