//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"context"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

const OwnershipType = "l3b_ownership"
const OwnershipName = "reverse"

// ReserveOwnership keeps instance allocation outside permit installation.
func ReserveOwnership(owner *agent.Agent) error {
	custodian, err := agent.AttachHeldContext(context.Background(), owner.Instance, OwnershipType, 4096)
	if err != nil {
		return err
	}
	cpconfig.DestroyReleasedIn(owner.Instance, custodian.Agent)
	return nil
}

// PublishLinked appends the common link after any service links. The caller
// holds the writer pin and checks that generation is still current at install.
func PublishLinked(ctx context.Context, owner *agent.Agent, generation *zone.Generation, module *layout.CpModule, options ...cpconfig.UpdateOption) error {
	if _, err := cpconfig.LinkObject(module, OwnershipType, OwnershipName); err != nil {
		return err
	}
	if generation.LookupObject(OwnershipType, OwnershipName) != nil {
		return cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module}, options...)
	}
	// The instance object must not retain the first publisher's entire arena.
	custodian, err := agent.AttachHeldContext(ctx, owner.Instance, OwnershipType, 4096)
	if err != nil {
		return err
	}
	defer cpconfig.DestroyReleasedContext(ctx, owner.Instance, custodian.Agent)
	memory := &custodian.Agent.MemoryContext
	size := unsafe.Sizeof(layout.CpObject{})
	object := (*layout.CpObject)(shmalloc.ContextAlloc(memory, size))
	if object == nil {
		return shmalloc.ErrNoMemory
	}
	*object = layout.CpObject{}
	if err := cpconfig.InitObject(object, custodian, OwnershipType, OwnershipName); err != nil {
		shmalloc.ContextFree(memory, unsafe.Pointer(object), size)
		return err
	}
	if err := cpconfig.CreateObjectWithModule(owner.Instance, object, module, options...); err != nil {
		cpconfig.FiniObject(object)
		shmalloc.ContextFree(memory, unsafe.Pointer(object), size)
		return err
	}
	return nil
}
