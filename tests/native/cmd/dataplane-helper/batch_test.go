//go:build cgo && linux && (amd64 || arm64)

package main

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Test_PreparedBatch_ReturnsSlots verifies that a failed or released batch
// leaves the entire region writable, including native sanitizer guards.
func Test_PreparedBatch_ReturnsSlots(t *testing.T) {
	harness, err := NewHarness(Config{CPMemory: 32 << 20, DPMemory: 4 << 20, WorkerCount: 1})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	seed := udpFrame()
	length := uint16(len(seed))
	slots, err := harness.NewBenchSlots([]uint16{length, length}, benchConfig{ResetPayload: true})
	require.NoError(t, err)
	offsets, size := slots.Locations()
	region, err := unix.Mmap(-1, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Munmap(region)) })
	for _, invalid := range []bool{true, false} {
		for _, offset := range offsets {
			copy(region[offset:], seed)
		}
		if invalid {
			region[offsets[1]+14] = 0x44
		}
		batch, err := slots.Prepare(region)
		if invalid {
			require.ErrorIs(t, err, syscall.EINVAL)
			require.Nil(t, batch)
		} else {
			require.NoError(t, err)
			batch.Free()
			batch.Free()
			_, err = batch.RunRewritten()
			require.ErrorIs(t, err, syscall.EINVAL)
		}
		for idx := range region {
			region[idx] = byte(idx)
		}
	}
}
