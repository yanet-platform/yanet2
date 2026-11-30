//go:build linux && (amd64 || arm64) && asan

package shmalloc_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Test_PutArena_PoisonsFreeBlocks verifies that in AddressSanitizer
// builds the start of a fresh arena is left unaddressable, so a read of a
// free block is reported.
func Test_PutArena_PoisonsFreeBlocks(t *testing.T) {
	memory, _ := newAllocatorRegion(t)

	require.True(t, nativetest.Unaddressable(memory.arena()))
}

// Test_Free_PoisonsWholeBlockOfTinyRequest verifies that in
// AddressSanitizer builds a freed block whose request is shorter than its
// link word is unaddressable whole, so a read of it is reported.
func Test_Free_PoisonsWholeBlockOfTinyRequest(t *testing.T) {
	_, allocator := newAllocatorRegion(t)
	block := shmalloc.Alloc(allocator, 4)
	require.NotNil(t, block)

	shmalloc.Free(allocator, block, 4)

	require.True(t, nativetest.Unaddressable(block))
}
