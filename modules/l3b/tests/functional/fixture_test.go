package l3b_test

import (
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm"
)

// testAgent pairs the harness attachment with its native publication view.
type testAgent struct {
	*ffi.Agent
	Native   *agent.Agent
	Delivery cpconfig.UpdateOption
}

func (m *testAgent) UpdateModules(modules []*layout.CpModule) error {
	return cpconfig.UpdateModules(m.Native.Instance, modules, m.Delivery)
}

// testModule owns unpublished candidates and publishes only fully built rules.
type testModule struct {
	Owner  *testAgent
	Name   string
	Config *layout.CpModule
}

func newTestModule(owner *testAgent, name string) (*testModule, error) {
	module, err := l3bshm.NewModule(owner.Native, name, nil)
	if err != nil {
		return nil, err
	}
	return &testModule{Owner: owner, Name: name, Config: module}, nil
}
func (m *testModule) Module() *layout.CpModule { return m.Config }
func (m *testModule) Free() error {
	if m.Config == nil {
		return nil
	}
	if err := l3bshm.FreeModule(m.Config); err != nil {
		return err
	}
	m.Config = nil
	return nil
}
func (m *testModule) Update(rules []l3bshm.DestinationFilterRule) error {
	module, err := l3bshm.NewModule(m.Owner.Native, m.Name, rules)
	if err != nil {
		return err
	}
	if err := m.Free(); err != nil {
		_ = l3bshm.FreeModule(module)
		return err
	}
	m.Config = module
	return nil
}

// createSessionTable builds an unpublished table owned by the harness agent.
func createSessionTable(owner *testAgent, name string, workers uint16, size uint32) (*l3bobjectshm.SessionTableObject, error) {
	return l3bobjectshm.NewSessionTable(owner.Native, name, workers, size, 0)
}

// createVirtualService builds a candidate over a caller-owned session table.
func createVirtualService(owner *testAgent, name string, config l3bobjectshm.VirtualServiceConfig, table *l3bobjectshm.SessionTableObject) (*l3bobjectshm.VirtualServiceObject, error) {
	return l3bobjectshm.NewVirtualService(owner.Native, name, table, config)
}
