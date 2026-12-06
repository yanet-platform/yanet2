//go:build linux && (amd64 || arm64)

package nativetest

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// NewModuleAgent provides a builder arena for one module type. The headers
// and free blocks share one allocation so relative pointers stay valid.
// There are no published generations or workers.
func NewModuleAgent(module string, arenaBytes int) *agent.Agent {
	type header struct {
		Dp     layout.DpConfig
		Module layout.DpModule
		Agent  layout.Agent
	}
	backing := make([]byte, int(unsafe.Sizeof(header{}))+shmalloc.MaxAlign-1+arenaBytes)
	memory := (*header)(unsafe.Pointer(&backing[0]))
	afterHeader := uintptr(unsafe.Pointer(memory)) + unsafe.Sizeof(header{})
	start := unsafe.Sizeof(header{}) + (-afterHeader & (shmalloc.MaxAlign - 1))
	shm.CopyString(memory.Module.Name[:], module)
	memory.Dp.ModuleCount = 1
	memory.Dp.DpModules.Set(&memory.Module)
	memory.Agent.DpConfig.Set(&memory.Dp)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(unsafe.SliceData(backing[start:])), uintptr(arenaBytes))
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}
