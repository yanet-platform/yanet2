//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Test_FreeSlice_ExactLength verifies that the original byte count is
// credited once and that another mapping observes an empty descriptor.
func Test_FreeSlice_ExactLength(t *testing.T) {
	writer, reader := workerArena[[3]uint64](t)
	ctx := &writer.Entity.MemoryContext
	free := shmalloc.FreeSize(&writer.Allocator)
	items, ok := shmalloc.AllocArray[[3]uint64](ctx, 7)
	require.True(t, ok)
	writer.Slice.Ptr.Set(unsafe.SliceData(items))
	writer.Slice.Len = uint64(len(items))
	require.False(t, reader.Slice.Ptr.IsNil())
	sdk.FreeSlice(ctx, &writer.Slice)
	sdk.FreeSlice(ctx, &writer.Slice)
	require.True(t, reader.Slice.Ptr.IsNil())
	require.Zero(t, reader.Slice.Len)
	require.Equal(t, uint64(7*24), ctx.BfreeSize)
	require.Equal(t, uint64(1), ctx.BfreeCount)
	require.Equal(t, free, shmalloc.FreeSize(&writer.Allocator))
}
