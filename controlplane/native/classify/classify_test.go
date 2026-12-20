//go:build linux && (amd64 || arm64)

package classify_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// testMemory is an allocator, an entity without an agent whose memory
// context is the root one and the attributes a compile commits, laid out
// at the start of a block of memory whose rest is the allocator's arena,
// so every relative pointer stays inside it. The entity owns the slices a
// commit builds and keeps each in one block, unless SplitAt gives it an
// agent.
type testMemory struct {
	Allocator layout.BlockAllocator
	Entity    layout.CpEntity
	Line      layout.ClassifyAttrLine
	Net4      layout.ClassifyAttrNet4
	// OtherLine and OtherNet4 hold a second attribute of each kind, for
	// several compiles committed under the one root context.
	OtherLine layout.ClassifyAttrLine
	OtherNet4 layout.ClassifyAttrNet4
	// Agent, Dataplane and Controlplane are what SplitAt links the entity
	// to.
	Agent        layout.Agent
	Dataplane    layout.DpConfig
	Controlplane layout.CpConfig
}

// SplitAt gives the memory's entity an agent whose dataplane maps slices
// at pageSize, so a commit splits a slice past one page into extents of
// whole pages, as it does for a module's entity.
func (m *testMemory) SplitAt(pageSize uint64) {
	m.Dataplane.VmapPageSize = pageSize
	m.Agent.DpConfig.Set(&m.Dataplane)
	m.Agent.CpConfig.Set(&m.Controlplane)
	m.Entity.Agent.Set(&m.Agent)
}

// layOut lays out a memory at the start of the block, its root context
// named root, and returns it.
func layOut(block []byte) *testMemory {
	memory := (*testMemory)(unsafe.Pointer(&block[0]))
	*memory = testMemory{}
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Allocator)
	shmalloc.PutArena(&memory.Allocator, unsafe.Pointer(&block[arena]), uintptr(len(block))-arena)
	shmalloc.ContextInit(&memory.Entity.MemoryContext, "root", &memory.Allocator)
	return memory
}

// mapMemory lays out a memory at the start of an anonymous mapping of
// size bytes, unmapped when the test ends.
//
// The mapping stays outside the Go heap, so a large memory neither
// raises the collector's goal nor hides the heap a compile uses.
func mapMemory(t testing.TB, size int) *testMemory {
	t.Helper()
	block, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Munmap(block)) })
	return layOut(block)
}

// alloc carves a zeroed T out of the memory's arena, so the relative
// pointers a commit writes into it stay inside the block.
func alloc[T any](memory *testMemory) *T {
	size := unsafe.Sizeof(*new(T))
	block := shmalloc.ContextAlloc(&memory.Entity.MemoryContext, size)
	clear(unsafe.Slice((*byte)(block), size))
	return (*T)(block)
}
