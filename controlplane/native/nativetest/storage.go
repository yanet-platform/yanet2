//go:build linux && (amd64 || arm64)

package nativetest

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// AgentStorage holds file-backed instances for agent attachment. Each has
// an empty generation and an agent registry, but no workers.
type AgentStorage struct {
	Path      string
	instances []*layout.DpConfig
}

// NewAgentStorage creates one instance per readiness flag and checks at
// cleanup that the test process released its mappings of the file.
func NewAgentStorage(t testing.TB, ready ...bool) *AgentStorage {
	t.Helper()
	require.NotEmpty(t, ready)
	const instanceBytes = 64 << 20
	path := filepath.Join(t.TempDir(), "yanet")
	file, err := os.Create(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	var stat unix.Stat_t
	require.NoError(t, unix.Fstat(int(file.Fd()), &stat))
	size := instanceBytes * len(ready)
	require.NoError(t, file.Truncate(int64(size)))
	memory, err := unix.Mmap(int(file.Fd()), 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	require.NoError(t, err)
	t.Cleanup(func() {
		Unpoison(memory)
		require.NoError(t, unix.Munmap(memory))
		mappings, err := os.ReadFile("/proc/self/maps")
		require.NoError(t, err)
		device := fmt.Sprintf("%02x:%02x", unix.Major(stat.Dev), unix.Minor(stat.Dev))
		inode := strconv.FormatUint(stat.Ino, 10)
		for mapping := range strings.SplitSeq(string(mappings), "\n") {
			fields := strings.Fields(mapping)
			if len(fields) >= 5 && fields[3] == device && fields[4] == inode {
				t.Fatalf("consumer leaked shared memory: %s", mapping)
			}
		}
	})

	instances := make([]*layout.DpConfig, len(ready))
	storage := &AgentStorage{Path: path, instances: instances}
	type header struct {
		Dataplane    layout.DpConfig
		Controlplane layout.CpConfig
		Generation   layout.CpConfigGen
	}
	for idx, initiallyReady := range ready {
		instance := memory[idx*instanceBytes : (idx+1)*instanceBytes]
		zones := (*header)(unsafe.Pointer(&instance[0]))
		dataplane, controlplane := &zones.Dataplane, &zones.Controlplane
		dataplane.InstanceIdx = uint32(idx)
		dataplane.InstanceCount = uint32(len(ready))
		dataplane.StorageSize = instanceBytes
		dataplane.CpConfig.Set(controlplane)
		controlplane.DpConfig.Set(dataplane)
		zones.Generation.Refcnt = 1
		controlplane.CpConfigGen.Set(&zones.Generation)

		arena := instance[unsafe.Sizeof(*zones):]
		shmalloc.Init(&controlplane.BlockAllocator)
		shmalloc.PutArena(&controlplane.BlockAllocator, unsafe.Pointer(&arena[0]), uintptr(len(arena)))
		shmalloc.ContextInit(&controlplane.MemoryContext, "cp", &controlplane.BlockAllocator)
		registry := shmalloc.AllocNode[layout.CpAgentRegistry](&controlplane.MemoryContext, 0)
		require.NotNil(t, registry)
		registry.Count = 0
		controlplane.AgentRegistry.Set(registry)

		instances[idx] = dataplane
		if initiallyReady {
			storage.MarkReady(idx)
		}
	}
	return storage
}

// MarkReady publishes the initialized instance to processes mapping the file.
func (m *AgentStorage) MarkReady(idx int) {
	atomic.StoreUint64(&m.instances[idx].ReadyMagic, layout.DpConfigReadyMagic)
}
