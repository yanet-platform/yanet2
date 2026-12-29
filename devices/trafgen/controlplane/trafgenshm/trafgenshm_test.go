//go:build linux && (amd64 || arm64)

package trafgenshm_test

import (
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenshm"
)

// ownerMemory is what the memory of a test's agent holds before its
// arena: a dataplane zone header whose device table names the device
// types, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Devices [2]layout.DpDevice
	Agent   layout.Agent
}

// newOwner returns an agent over a 1 MiB arena serving a dataplane of
// that many workers that loads the device types, at most two, all in one
// block of Go memory that the relative pointers stay within.
func newOwner(workers uint64, deviceTypes ...string) *agent.Agent {
	backing := make([]byte, 1<<20)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	for idx, name := range deviceTypes {
		shm.CopyString(memory.Devices[idx].Name[:], name)
	}
	memory.Dp.DeviceCount = uint64(len(deviceTypes))
	memory.Dp.DpDevices.Set(&memory.Devices[0])
	memory.Dp.WorkerCount = workers

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// trafgenOf returns the trafgen device a device header opens.
func trafgenOf(device *layout.CpDevice) *layout.CpDeviceTrafgen {
	return (*layout.CpDeviceTrafgen)(unsafe.Pointer(device))
}

// generator is the device the tests build: input through pipeline in,
// output through out.
var generator = cpconfig.DeviceConfig{
	Name:   "gen0",
	Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}},
	Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
}

// twoFrames are the frames "abc" and "defgh".
var twoFrames = trafgenshm.Frames{Data: []byte("abcdefgh"), Lengths: []uint32{3, 5}}

// Test_NewDevice_RefusesInvalidInput verifies that a name its field cannot
// hold whole, a pipeline weighing past the bound and frames the device
// cannot replay are refused before the agent is touched.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewDevice_RefusesInvalidInput(t *testing.T) {
	cases := []struct {
		name   string
		config cpconfig.DeviceConfig
		frames trafgenshm.Frames
		want   error
	}{
		{
			name:   "name without room for its terminator",
			config: cpconfig.DeviceConfig{Name: strings.Repeat("n", len(layout.CpDevice{}.Name))},
			want:   cpconfig.ErrInvalidName,
		},
		{
			name: "pipeline past the weight bound",
			config: cpconfig.DeviceConfig{
				Name:  "gen0",
				Input: []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 65536}},
			},
			want: cpconfig.ErrInvalidWeight,
		},
		{
			name:   "lengths short of the frame bytes",
			config: generator,
			frames: trafgenshm.Frames{Data: []byte("abcdefgh"), Lengths: []uint32{3, 4}},
			want:   trafgenshm.ErrInvalidDevice,
		},
		{
			name:   "lengths past the frame bytes",
			config: generator,
			frames: trafgenshm.Frames{Data: []byte("abc"), Lengths: []uint32{3, 1}},
			want:   trafgenshm.ErrInvalidDevice,
		},
		{
			name:   "frame past 65535 bytes",
			config: generator,
			frames: trafgenshm.Frames{Data: make([]byte, 65536), Lengths: []uint32{65536}},
			want:   trafgenshm.ErrInvalidDevice,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := trafgenshm.NewDevice(&agent.Agent{}, tc.config, tc.frames, 1000)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewDevice_RefusesFramesPastOffsetRange verifies that frames whose
// lengths sum past what a 32-bit frame offset addresses are refused as
// invalid before anything is allocated, though the lengths match the
// frame bytes and no frame is too long.
//
// The frame bytes are an untouched anonymous mapping: the refusal comes
// before anything reads them.
func Test_NewDevice_RefusesFramesPastOffsetRange(t *testing.T) {
	const size = 1<<32 + 1
	data, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Munmap(data) })
	// 65537 frames of 65535 bytes end exactly at the last offset byte;
	// two more bytes run past it.
	lengths := make([]uint32, 0, 65538)
	for range 65537 {
		lengths = append(lengths, 65535)
	}
	lengths = append(lengths, 2)
	owner := newOwner(2, "trafgen")
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	_, err = trafgenshm.NewDevice(owner, generator, trafgenshm.Frames{Data: data, Lengths: lengths}, 1000)

	require.ErrorIs(t, err, trafgenshm.ErrInvalidDevice)
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
}

// Test_NewDevice_RefusesUnknownDeviceType verifies that a device for a
// dataplane that does not load the trafgen device is refused, giving the
// agent back its block.
func Test_NewDevice_RefusesUnknownDeviceType(t *testing.T) {
	owner := newOwner(2, "plain")
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	_, err := trafgenshm.NewDevice(owner, generator, twoFrames, 1000)

	require.ErrorIs(t, err, cpconfig.ErrUnknownType)
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
}

// Test_NewDevice_WritesFramesRateAndWorkerStates verifies that a trafgen
// device opens with a header naming the trafgen device type and holds the
// rate, the frames with the length and offset of each, and a zeroed
// pacing state per dataplane worker.
func Test_NewDevice_WritesFramesRateAndWorkerStates(t *testing.T) {
	owner := newOwner(2, "plain", "trafgen")

	device, err := trafgenshm.NewDevice(owner, generator, twoFrames, 1000)

	require.NoError(t, err)
	require.Equal(t, "trafgen", shm.String(device.Type[:]))
	require.Equal(t, "gen0", shm.String(device.Name[:]))
	require.Equal(t, uint64(1), device.DpDeviceIdx, "the dataplane's trafgen device")
	require.Equal(t, "in", shm.String(device.InputPipelines.Get().Pipelines(1)[0].Name[:]))
	written := &trafgenOf(device).Replay
	require.Equal(t, uint64(1000), written.RatePps)
	require.Equal(t, uint32(2), written.FrameCount)
	require.Equal(t, uint64(8), written.FramesSize)
	require.Equal(t, []byte("abcdefgh"), unsafe.Slice(written.Frames.Get(), written.FramesSize))
	require.Equal(t, []uint32{3, 5}, unsafe.Slice(written.FrameLengths.Get(), written.FrameCount))
	require.Equal(t, []uint32{0, 3}, unsafe.Slice(written.FrameOffsets.Get(), written.FrameCount))
	require.Equal(t, uint64(2), written.WorkerCount)
	require.Equal(t, make([]layout.TrafgenWorkerState, 2), unsafe.Slice(written.WorkerStates.Get(), written.WorkerCount))
	require.NoError(t, trafgenshm.FreeDevice(device))
}

// Test_NewDevice_LeavesAbsentPartsEmpty verifies that a device of no
// frames or no frame bytes holds no frames, and one for a dataplane of no
// workers holds no pacing states, as C leaves them.
func Test_NewDevice_LeavesAbsentPartsEmpty(t *testing.T) {
	cases := []struct {
		name    string
		workers uint64
		frames  trafgenshm.Frames
		states  uint64
	}{
		{"no frames", 2, trafgenshm.Frames{}, 2},
		{"empty frames", 2, trafgenshm.Frames{Lengths: []uint32{0, 0}}, 2},
		{"no workers", 0, twoFrames, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(tc.workers, "plain", "trafgen")

			device, err := trafgenshm.NewDevice(owner, generator, tc.frames, 1000)

			require.NoError(t, err)
			written := &trafgenOf(device).Replay
			require.Equal(t, tc.states, written.WorkerCount)
			require.Equal(t, tc.states == 0, written.WorkerStates.IsNil(), "the pacing states")
			if len(tc.frames.Data) == 0 {
				require.Zero(t, written.FrameCount)
				require.True(t, written.Frames.IsNil(), "the frame bytes")
				require.True(t, written.FrameLengths.IsNil(), "the frame lengths")
				require.True(t, written.FrameOffsets.IsNil(), "the frame offsets")
			}
			require.NoError(t, trafgenshm.FreeDevice(device))
		})
	}
}

// Test_NewDevice_ExhaustionFreesEverything verifies that a build the
// agent's memory runs out for at any of its allocations fails as
// exhausted, gives the agent back every byte and unlinks the device's
// memory context, and that a built device's free does the same.
//
// The pacing states and the frames are sized past the blocks the header's
// build frees as its counters grow, so each of their four allocations
// fails in turn beyond those of a plain device's header.
func Test_NewDevice_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner(64, "plain", "trafgen")
	allocator := &owner.Agent.BlockAllocator
	frames := trafgenshm.Frames{Data: make([]byte, 4*300), Lengths: make([]uint32, 300)}
	for idx := range frames.Lengths {
		frames.Lengths[idx] = 4
	}

	header := nativetest.FailEachAllocation(t, allocator, func() error {
		device, err := cpconfig.NewPlainDevice(owner, generator)
		if err == nil {
			err = cpconfig.FreePlainDevice(device)
			require.NoError(t, err)
		}
		return err
	})
	failed := nativetest.FailEachAllocation(t, allocator, func() error {
		device, err := trafgenshm.NewDevice(owner, generator, frames, 1000)
		if err == nil {
			err = trafgenshm.FreeDevice(device)
			require.NoError(t, err)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		return err
	})

	require.Equal(t, header+4, failed, "the states, frame bytes, lengths and offsets fail in turn")
}
