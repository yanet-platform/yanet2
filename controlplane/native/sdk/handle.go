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

type allocation[R, B any] interface {
	*R
	ConfigBody() *B
	ReleaseBody()
}

// A copy would give two owners the right to free the same block.
type noCopy struct{}

func (*noCopy) Lock()   {}
func (*noCopy) Unlock() {}

type handle[R, B any, P allocation[R, B]] struct {
	_    noCopy
	root P
}

// Body borrows the configuration in place, or returns nil after Free.
//
// A successful build freezes the configuration, even before publication.
// Only use synchronized operations on fields designed for live updates.
// Never copy relative pointers or keep a loan past a successful Free.
func (m *handle[R, B, P]) Body() *B {
	if m.root == nil {
		return nil
	}
	return m.root.ConfigBody()
}

func (m *handle[R, B, P]) build[H any](
	owner *agent.Agent, name string, fill func(P) error,
	project func(P) (*H, string), initHeader func(*H, *agent.Agent, string, string) error, fini func(*H),
) error {
	if size := unsafe.Sizeof(*new(R)); size > shmalloc.MaxSize {
		return fmt.Errorf("%w: %w: root %q needs %d bytes in one block, limit is %d",
			cpconfig.ErrInvalidInput, ErrInvalidArgument, name, size, shmalloc.MaxSize,
		)
	}
	context := &owner.Agent.MemoryContext
	root := P(shmalloc.AllocNode[R](context, 0))
	if root == nil {
		return fmt.Errorf("allocate root %q: %w", name, shmalloc.ErrNoMemory)
	}
	*root = *new(R)
	header, kind := project(root)
	if err := initHeader(header, owner, kind, name); err != nil {
		shmalloc.FreeNode[R](context, root, 0)
		return err
	}
	m.root = root
	if err := fill(root); err != nil {
		m.destroy(owner.Agent, header, fini)
		return fmt.Errorf("build %s %q: %w", kind, name, err)
	}
	return nil
}

func (m *handle[R, B, P]) destroy[H any](owner *layout.Agent, header *H, fini func(*H)) {
	m.root.ReleaseBody()
	fini(header)
	shmalloc.FreeNode[R](&owner.MemoryContext, m.root, 0)
	m.root = nil
}

// Only retirement acquires an agent hold. Release it after the last use
// of the originating memory context, not on unpublished build rollback.
func (m *handle[R, B, P]) retire[H any](header *H, claim func(*H) (*layout.Agent, error), fini func(*H)) error {
	if m.root == nil {
		return nil
	}
	owner, err := claim(header)
	if err != nil {
		return err
	}
	m.destroy(owner, header, fini)
	cpconfig.DestroyReleased(owner)
	return nil
}
