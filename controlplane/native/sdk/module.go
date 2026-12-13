//go:build linux && (amd64 || arm64)

package sdk

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// moduleRoot couples the generated registration to the consumer's cleanup.
type moduleRoot[R any] interface {
	*R
	ModuleHeader() (*layout.CpModule, string)
	ReleaseBody()
}

// Module owns one native configuration. Do not copy it or access it
// concurrently. Publication does not transfer ownership.
type Module struct {
	header  *layout.CpModule
	destroy func()
}

// Header returns the borrowed header for publication, or nil after Free.
func (m *Module) Header() *layout.CpModule {
	return m.header
}

// Free retires the module once no generation holds it. A refusal leaves
// the handle intact for retry. Repeated calls after success do nothing.
func (m *Module) Free() error {
	if m.header == nil {
		return nil
	}
	if err := cpconfig.TryDestroyModule(m.header); err != nil {
		return err
	}
	owner := m.header.Entity.Agent.Get()
	m.destroy()
	m.header, m.destroy = nil, nil
	cpconfig.DestroyReleased(owner)
	return nil
}

// BuildModule initializes a generated module allocation in its final location.
// The complete allocation, including header and padding, must fit one block.
//
// The caller receives a live header and an empty body. Attach each resource
// before the next fallible step. The same cleanup releases those resources
// on partial builds and retirement, but never the header or root itself.
// Publish only after a successful build.
func BuildModule[R any, P moduleRoot[R]](owner *agent.Agent, name string, fill func(*R) error) (*Module, error) {
	if err := cpconfig.CheckModuleName(name); err != nil {
		return nil, err
	}
	if size := unsafe.Sizeof(*new(R)); size > shmalloc.MaxSize {
		return nil, fmt.Errorf("%w: %w: module %q needs %d bytes in one block, limit is %d",
			cpconfig.ErrInvalidInput, ErrInvalidArgument, name, size, shmalloc.MaxSize,
		)
	}
	context := &owner.Agent.MemoryContext
	root := shmalloc.AllocNode[R](context, 0)
	if root == nil {
		return nil, fmt.Errorf("allocate module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*root = *new(R)
	header, moduleType := P(root).ModuleHeader()
	if err := cpconfig.InitModule(header, owner, moduleType, name); err != nil {
		shmalloc.FreeNode(context, root, 0)
		return nil, err
	}
	destroy := func() {
		P(root).ReleaseBody()
		cpconfig.FiniModule(header)
		shmalloc.FreeNode(context, root, 0)
	}
	if err := fill(root); err != nil {
		destroy()
		return nil, fmt.Errorf("build %s module %q: %w", moduleType, name, err)
	}
	return &Module{header: header, destroy: destroy}, nil
}
