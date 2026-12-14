//go:build linux && (amd64 || arm64)

package sdk

import (
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

type moduleRoot[R, B any] interface {
	allocation[R, B]
	ModuleHeader() (*layout.CpModule, string)
}

// Module owns one native configuration, not the objects it links.
// Publication does not transfer ownership.
//
// Do not copy the handle or access it concurrently. Keep the agent and its
// mapping valid until Free succeeds and invalidates both loans. The handle
// does not pin the agent against another attachment under the same name.
type Module[R, B any, P moduleRoot[R, B]] struct {
	handle[R, B, P]
}

// BuildModule lends the builder an initialized header and an empty body
// in the final allocation. A successful build freezes the configuration.
//
// Do not retain the root. Attach every resource before the next fallible
// step so ReleaseBody can release the body's children on rollback as well
// as retirement.
func BuildModule[R, B any, P moduleRoot[R, B]](owner *agent.Agent, name string, fill func(P) error) (*Module[R, B, P], error) {
	if err := cpconfig.CheckModuleName(name); err != nil {
		return nil, err
	}
	m := new(Module[R, B, P])
	if err := m.build(owner, name, fill, P.ModuleHeader, cpconfig.InitModule, cpconfig.FiniModule); err != nil {
		return nil, err
	}
	return m, nil
}

// Header borrows the module header for publication, or returns nil after Free.
func (m *Module[R, B, P]) Header() *layout.CpModule {
	if m.root == nil {
		return nil
	}
	header, _ := m.root.ModuleHeader()
	return header
}

// Free retires the module once no generation holds it. A refusal leaves
// the handle intact for retry. Repeated calls after success do nothing.
func (m *Module[R, B, P]) Free() error {
	return m.retire(m.Header(), claimModule, cpconfig.FiniModule)
}

func claimModule(header *layout.CpModule) (*layout.Agent, error) {
	if err := cpconfig.TryDestroyModule(header); err != nil {
		return nil, err
	}
	return header.Entity.Agent.Get(), nil
}
