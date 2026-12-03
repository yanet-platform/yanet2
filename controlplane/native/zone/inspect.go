//go:build linux && (amd64 || arm64)

package zone

import (
	"fmt"
	"os"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Worker is one dataplane worker of an instance.
type Worker struct {
	Index       uint64 `json:"index"`
	CoreID      uint32 `json:"core_id"`
	RxBurstSize uint32 `json:"rx_burst_size"`
	// Generation is the configuration generation the worker last
	// acknowledged.
	Generation  uint64       `json:"generation"`
	Assignments []Assignment `json:"assignments"`
}

// Assignment is a device queue a worker polls.
type Assignment struct {
	DeviceID uint32 `json:"device_id"`
	QueueID  uint32 `json:"queue_id"`
	Weight   uint32 `json:"weight"`
}

// DataplaneModule is a module type the dataplane loaded.
type DataplaneModule struct {
	Name         string `json:"name"`
	PreparedSize uint64 `json:"prepared_size"`
}

// DataplaneObject is an object type the dataplane loaded.
type DataplaneObject struct {
	Name         string `json:"name"`
	PreparedSize uint64 `json:"prepared_size"`
}

// Module is a module configuration a generation publishes.
type Module struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Agent string `json:"agent"`
	// Generation is the configuration generation the module was
	// published in.
	Generation uint64 `json:"generation"`
}

// Object is an object a generation publishes.
type Object struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Agent string `json:"agent"`
}

// Function is a function a generation publishes, with its chains in
// order.
type Function struct {
	Name   string          `json:"name"`
	Chains []FunctionChain `json:"chains"`
}

// FunctionChain is a chain of a function with the weight its packets are
// spread by and the modules it runs, in order.
type FunctionChain struct {
	Name    string        `json:"name"`
	Weight  uint64        `json:"weight"`
	Modules []ChainModule `json:"modules"`
}

// ChainModule names a module configuration a chain runs.
type ChainModule struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// Pipeline is a published pipeline with its function names in order.
type Pipeline struct {
	Name      string   `json:"name"`
	Functions []string `json:"functions"`
}

// Device is a device a generation publishes, with the pipelines its input
// and output entries run, in order.
type Device struct {
	Type string `json:"type"`
	Name string `json:"name"`
	// Index is the device's slot in the generation's device registry.
	Index  uint64           `json:"index"`
	Input  []DevicePipeline `json:"input"`
	Output []DevicePipeline `json:"output"`
}

// DevicePipeline is a pipeline a device entry runs, with the weight its
// packets are spread by.
type DevicePipeline struct {
	Name   string `json:"name"`
	Weight uint64 `json:"weight"`
}

// Agent is a control-plane agent registered in an instance; its pid,
// limit, generation and loaded entity count are its latest attachment's.
type Agent struct {
	Name              string `json:"name"`
	Pid               int32  `json:"pid"`
	MemoryLimit       uint64 `json:"memory_limit"`
	Generation        uint64 `json:"generation"`
	LoadedEntityCount uint64 `json:"loaded_entity_count"`
	// Superseded counts the earlier agents of the same name still
	// holding memory.
	Superseded int `json:"superseded"`
	// Instances lists every attachment of the name still holding memory,
	// the latest first, as cp_agent_info lists them.
	Instances []AgentInstance `json:"instances"`
}

// AgentInstance is one attachment of an agent, as cp_agent_instance_info
// reports it.
type AgentInstance struct {
	Pid         int32  `json:"pid"`
	MemoryLimit uint64 `json:"memory_limit"`
	Generation  uint64 `json:"generation"`
	// FreeBytes is what the attachment's allocator still holds, so
	// MemoryLimit less FreeBytes is what it uses.
	FreeBytes uint64 `json:"free_bytes"`
}

// Workers returns the instance's workers (attach: trust).
func (m *Instance) Workers() ([]Worker, error) {
	first := m.Dp.Workers.Get()
	count := m.Dp.WorkerCount
	if count == 0 {
		return nil, nil
	}
	if first == nil {
		return nil, fmt.Errorf("instance %d: %d workers but no worker table", m.Index, count)
	}
	pointers := unsafe.Slice(first, count)
	workers := make([]Worker, 0, count)
	for idx := range pointers {
		worker := pointers[idx].Get()
		if worker == nil {
			return nil, fmt.Errorf("instance %d: worker %d missing", m.Index, idx)
		}
		entry := Worker{
			Index:       worker.Idx,
			CoreID:      worker.CoreId,
			RxBurstSize: worker.RxBurstSize,
			Generation:  atomic.LoadUint64(&worker.Gen),
		}
		if assignments := worker.Assignments.Get(); assignments != nil {
			for _, assignment := range unsafe.Slice(assignments, worker.AssignmentCount) {
				entry.Assignments = append(entry.Assignments, Assignment{
					DeviceID: assignment.DeviceId,
					QueueID:  assignment.QueueId,
					Weight:   assignment.Weight,
				})
			}
		}
		workers = append(workers, entry)
	}
	return workers, nil
}

// DataplaneModules returns the module types the dataplane loaded, under
// the dataplane zone's lock as C reads them (attach: trust).
func (m *Instance) DataplaneModules() []DataplaneModule {
	lock := shm.LockPid(&m.Dp.ConfigLock, int32(os.Getpid()))
	defer lock.Unlock()

	first := m.Dp.DpModules.Get()
	if first == nil {
		return nil
	}
	modules := make([]DataplaneModule, 0, m.Dp.ModuleCount)
	for _, module := range unsafe.Slice(first, m.Dp.ModuleCount) {
		modules = append(modules, DataplaneModule{
			Name:         shm.String(module.Name[:]),
			PreparedSize: module.PreparedSize,
		})
	}
	return modules
}

// DataplaneObjects returns the object types the dataplane loaded, in
// load order, under the dataplane zone's lock as module types are read
// (attach: trust).
//
// They are the types dp_config_lookup_object searches.
func (m *Instance) DataplaneObjects() []DataplaneObject {
	lock := shm.LockPid(&m.Dp.ConfigLock, int32(os.Getpid()))
	defer lock.Unlock()

	var objects []DataplaneObject
	for _, object := range registry.Slice(m.Dp.DpObjects.Get(), m.Dp.ObjectCount) {
		objects = append(objects, DataplaneObject{
			Name:         shm.String(object.Name[:]),
			PreparedSize: object.PreparedSize,
		})
	}
	return objects
}

// Modules returns the module configurations the generation publishes, in
// registry order (attach: trust).
func (m *Generation) Modules() []Module {
	if m.Gen == nil {
		return nil
	}
	var modules []Module
	for _, item := range registry.Items(&m.Gen.ModuleRegistry.EntityRegistry.Registry) {
		module := registry.Container[layout.CpModule](item, 0)
		modules = append(modules, Module{
			Type:       shm.String(module.Type[:]),
			Name:       shm.String(module.Name[:]),
			Agent:      ownerName(item),
			Generation: module.Gen,
		})
	}
	return modules
}

// Objects returns the objects the generation publishes, in registry
// order, as cp_config_gen_get_object reads them slot by slot (attach:
// trust).
func (m *Generation) Objects() []Object {
	if m.Gen == nil {
		return nil
	}
	var objects []Object
	for _, item := range registry.Items(&m.Gen.ObjectRegistry.EntityRegistry.Registry) {
		object := registry.Container[layout.CpObject](item, 0)
		objects = append(objects, Object{
			Type:  shm.String(object.Type[:]),
			Name:  shm.String(object.Name[:]),
			Agent: ownerName(item),
		})
	}
	return objects
}

// Functions returns the functions the generation publishes, in registry
// order, as cp_config_gen_get_function reads them slot by slot (attach:
// trust).
//
// A function no pipeline or device runs is reported too.
func (m *Generation) Functions() []Function {
	if m.Gen == nil {
		return nil
	}
	var functions []Function
	for _, item := range registry.Items(&m.Gen.FunctionRegistry.Registry) {
		function := registry.Function(item)
		chains := function.Chains(int(function.ChainCount))
		entry := Function{
			Name:   shm.String(function.Name[:]),
			Chains: make([]FunctionChain, 0, len(chains)),
		}
		for idx := range chains {
			chain := chains[idx].CpChain.Get()
			modules := chain.Modules(int(chain.Length))
			weighted := FunctionChain{
				Name:    shm.String(chain.Name[:]),
				Weight:  chains[idx].Weight,
				Modules: make([]ChainModule, 0, len(modules)),
			}
			for moduleIdx := range modules {
				weighted.Modules = append(weighted.Modules, ChainModule{
					Type: shm.String(modules[moduleIdx].Type[:]),
					Name: shm.String(modules[moduleIdx].Name[:]),
				})
			}
			entry.Chains = append(entry.Chains, weighted)
		}
		functions = append(functions, entry)
	}
	return functions
}

// Pipelines returns the pipelines the generation publishes, in registry
// order, as cp_config_gen_get_pipeline reads them slot by slot (attach:
// trust).
//
// A pipeline no device runs is reported too, and each one keeps the order
// of its functions.
func (m *Generation) Pipelines() []Pipeline {
	if m.Gen == nil {
		return nil
	}
	var pipelines []Pipeline
	for _, item := range registry.Items(&m.Gen.PipelineRegistry.Registry) {
		pipeline := registry.Pipeline(item)
		functions := pipeline.Functions(int(pipeline.Length))
		entry := Pipeline{
			Name:      shm.String(pipeline.Name[:]),
			Functions: make([]string, 0, len(functions)),
		}
		for idx := range functions {
			entry.Functions = append(entry.Functions, shm.String(functions[idx].Name[:]))
		}
		pipelines = append(pipelines, entry)
	}
	return pipelines
}

// Devices returns the devices the generation publishes, in registry
// order, as yanet_get_cp_device_list_info reads them slot by slot
// (attach: trust).
func (m *Generation) Devices() []Device {
	if m.Gen == nil {
		return nil
	}
	var devices []Device
	for idx, item := range registry.Items(&m.Gen.DeviceRegistry.EntityRegistry.Registry) {
		device := registry.Container[layout.CpDevice](item, 0)
		devices = append(devices, Device{
			Type:   shm.String(device.Type[:]),
			Name:   shm.String(device.Name[:]),
			Index:  idx,
			Input:  devicePipelines(device.InputPipelines.Get()),
			Output: devicePipelines(device.OutputPipelines.Get()),
		})
	}
	return devices
}

// devicePipelines returns the pipelines a device entry runs, in order.
func devicePipelines(entry *layout.CpDeviceEntry) []DevicePipeline {
	pipelines := entry.Pipelines(int(entry.PipelineCount))
	weighted := make([]DevicePipeline, 0, len(pipelines))
	for idx := range pipelines {
		weighted = append(weighted, DevicePipeline{
			Name:   shm.String(pipelines[idx].Name[:]),
			Weight: pipelines[idx].Weight,
		})
	}
	return weighted
}

// ownerName returns the name of the agent an entity belongs to, or an
// empty one for an entity of none.
func ownerName(item *layout.RegistryItem) string {
	if owner := registry.Owner(item); owner != nil {
		return shm.String(owner.Name[:])
	}
	return ""
}

// Agents returns the agents registered in the instance with the memory
// of each attachment, under the agent registry lock, as
// yanet_get_cp_agent_list_info reads them (attach: trust).
func (m *Instance) Agents() []Agent {
	shm.LockSpin(&m.Cp.AgentLock.Locked)
	defer shm.UnlockSpin(&m.Cp.AgentLock.Locked)

	registry := m.Cp.AgentRegistry.Get()
	if registry == nil {
		return nil
	}
	pointers := registry.Agents(int(registry.Count))
	agents := make([]Agent, 0, len(pointers))
	for idx := range pointers {
		agent := pointers[idx].Get()
		if agent == nil {
			continue
		}
		entry := Agent{
			Name:              shm.String(agent.Name[:]),
			Pid:               agent.Pid,
			MemoryLimit:       agent.MemoryLimit,
			Generation:        agent.Gen,
			LoadedEntityCount: atomic.LoadUint64(&agent.LoadedEntityCount),
		}
		for attachment := agent; attachment != nil; attachment = attachment.Prev.Get() {
			entry.Instances = append(entry.Instances, AgentInstance{
				Pid:         attachment.Pid,
				MemoryLimit: attachment.MemoryLimit,
				Generation:  attachment.Gen,
				FreeBytes:   uint64(shmalloc.FreeSize(&attachment.BlockAllocator)),
			})
		}
		entry.Superseded = len(entry.Instances) - 1
		agents = append(agents, entry)
	}
	return agents
}
