package l3b

import (
	"errors"
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

var errServiceDeleting = errors.New("virtual service has an incomplete deletion")

type agentOps struct {
	Agent         *agent.Agent
	UpdateOptions []cpconfig.UpdateOption
	// A retry resumes with the table; the backend keeps the name until success.
	deleting map[string]bool
}

func (m *agentOps) WorkerCount() uint32 { return uint32(m.Agent.Instance.Dp.WorkerCount) }

func (m *agentOps) CreateSessionTable(name string, workers uint16, size uint32) (SessionTableHandle, error) {
	if m.deleting[name] {
		return nil, fmt.Errorf("session table %q has an incomplete deletion: %w", name, errServiceDeleting)
	}
	return objectshm.NewSessionTable(m.Agent, name, workers, size, 0)
}

func (m *agentOps) CreateVirtualService(name string, config objectshm.VirtualServiceConfig, table SessionTableHandle) (VirtualServiceHandle, error) {
	if m.deleting[name] {
		return nil, fmt.Errorf("virtual service %q has an incomplete deletion: %w", name, errServiceDeleting)
	}
	sharedTable, ok := table.(*objectshm.SessionTable)
	if !ok {
		return nil, fmt.Errorf("invalid session table handle for virtual service %q: %T", name, table)
	}
	object, err := objectshm.NewVirtualService(m.Agent, name, config, sharedTable)
	if err != nil {
		return nil, err
	}
	return &agentService{VirtualService: object, operations: m, table: sharedTable, name: name}, nil
}

// DeleteVirtualService removes the service from the published generation
// before removing the table.
//
// If the table removal fails, the service is already absent from the dataplane.
// A retry removes only the table belonging to the service being deleted.
func (m *agentOps) DeleteVirtualService(name string, table SessionTableHandle) error {
	sharedTable, ok := table.(*objectshm.SessionTable)
	if !ok || sharedTable == nil || sharedTable.Object() == nil {
		return fmt.Errorf("invalid session table handle for virtual service %q: %T", name, table)
	}
	if !m.deleting[name] {
		if err := cpconfig.DeleteObject(m.Agent.Instance, objectshm.VirtualServiceObjectType, name, m.UpdateOptions...); err != nil {
			return err
		}
		m.deleting[name] = true
	}
	err := cpconfig.DeleteObjectIfCurrent(
		m.Agent.Instance, objectshm.SessionTableObjectType, name, sharedTable.Object(), m.UpdateOptions...,
	)
	if err != nil && !errors.Is(err, cpconfig.ErrNotFound) {
		return err
	}
	delete(m.deleting, name)
	return nil
}

func (m *agentOps) NewModuleConfig(name string) (ModuleHandle, error) {
	if err := cpconfig.CheckModuleNames("l3b", name); err != nil {
		return nil, err
	}
	return &agentModule{owner: m.Agent, name: name}, nil
}

func (m *agentOps) UpdateModules(modules []*layout.CpModule) error {
	return cpconfig.UpdateModules(m.Agent.Instance, modules, m.UpdateOptions...)
}

func (m *agentOps) CheckMutable(name string) error {
	if m.deleting[name] {
		return errServiceDeleting
	}
	return nil
}

type agentService struct {
	*objectshm.VirtualService
	operations *agentOps
	table      *objectshm.SessionTable
	name       string
}

func (m *agentService) CheckMutable() error {
	return m.operations.CheckMutable(m.name)
}

func (m *agentService) Publish() error {
	return cpconfig.UpdateObjects(m.operations.Agent.Instance, []*layout.CpObject{m.Object(), m.table.Object()}, m.operations.UpdateOptions...)
}

func (m *agentService) ReadSessions(cursor uint64, limit uint32) ([]objectshm.Session, uint64, uint64, error) {
	return m.VirtualService.ReadSessions(m.operations.Agent.Instance, cursor, limit)
}

// agentModule waits for complete rules before allocating an immutable config.
type agentModule struct {
	owner  *agent.Agent
	name   string
	module *layout.CpModule
}

func (m *agentModule) Module() *layout.CpModule { return m.module }

func (m *agentModule) Update(rules []moduleshm.DestinationFilterRule) error {
	if m.module != nil {
		return fmt.Errorf("module config %q was already built", m.name)
	}
	module, err := moduleshm.NewConfig(m.owner, m.name, rules)
	if err != nil {
		return err
	}
	m.module = module
	return nil
}

func (m *agentModule) Free() error {
	if err := moduleshm.Free(m.module); err != nil {
		return err
	}
	m.module = nil
	return nil
}
