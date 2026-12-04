//go:build linux && (amd64 || arm64) && asan

package zone_test

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_Storage_CloseClearsOwnedShadow verifies that closing a borrowed mapping
// preserves allocator poisoning, while unmapping its owner clears stale marks.
func Test_Storage_CloseClearsOwnedShadow(t *testing.T) {
	const arenaSize = 4096
	data, _ := craftedStorage(arenaSize)
	path := filepath.Join(t.TempDir(), "storage")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	storage, err := zone.Attach(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	memory := unsafe.Slice((*byte)(unsafe.Pointer(storage.Instances[0].Dp)), len(data))
	borrowed, err := zone.FromMemory(memory)
	require.NoError(t, err)
	arena := unsafe.Pointer(&memory[len(data)-arenaSize])
	var allocator layout.BlockAllocator
	shmalloc.Init(&allocator)
	shmalloc.PutArena(&allocator, arena, arenaSize)
	require.True(t, nativetest.Unaddressable(arena))
	require.NoError(t, borrowed.Close())
	require.True(t, nativetest.Unaddressable(arena))
	require.NoError(t, storage.Close())
	require.False(t, nativetest.Unaddressable(arena))
}
