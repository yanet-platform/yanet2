//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// initEntity prepares the zeroed base a module, an object or a device opens
// with, as cp_entity_init does: the agent it belongs to, its memory context
// under the agent's, and the list that context and its children link their
// multi-extent slices onto.
func initEntity(entity *layout.CpEntity, owner *agent.Agent, name string) {
	entity.Agent.Set(owner.Agent)
	shmalloc.ContextInitFrom(&entity.MemoryContext, &owner.Agent.MemoryContext, name)
	entity.Vmaps.PageSize = owner.Instance.Dp.VmapPageSize
	entity.MemoryContext.Vmaps.Set(&entity.Vmaps)
}

// finiEntity clears a base and unlinks its memory context from the agent's,
// as cp_entity_fini does.
func finiEntity(entity *layout.CpEntity) {
	shmalloc.ContextFini(resetEntity(entity))
}

// resetEntity clears a base but for its memory context, which it returns for
// the caller to finalise, alone or with those of other entities.
func resetEntity(entity *layout.CpEntity) *layout.MemoryContext {
	entity.Vmaps = layout.ShmVmapList{}
	entity.DpRefcnt = 0
	entity.AbsVmap = 0
	entity.Agent.Set(nil)
	return &entity.MemoryContext
}
