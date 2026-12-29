//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/teardown"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// DevicePipelineConfig is a pipeline a device entry runs, with the weight
// its packets are spread by.
type DevicePipelineConfig struct {
	// Only the first binding may run before selection, with zero weight.
	BeforeSelection bool
	Name            string
	Weight          uint64
}

// DeviceConfig is a device: its name and the pipelines its input and
// output entries run.
type DeviceConfig struct {
	Name   string
	Input  []DevicePipelineConfig
	Output []DevicePipelineConfig
}

// NewPlainDevice builds a plain device in the agent's memory: a device
// header and nothing else.
//
// Names its fields cannot hold whole and pipeline weights past the bound
// are refused before the agent is touched.
func NewPlainDevice(owner *agent.Agent, config DeviceConfig) (*layout.CpDevice, error) {
	if err := CheckDevice("plain", config); err != nil {
		return nil, err
	}
	context := &owner.Agent.MemoryContext
	device := shmalloc.AllocNode[layout.CpDevice](context, 0)
	if device == nil {
		return nil, fmt.Errorf("allocate plain device %q: %w", config.Name, errAgentMemory)
	}
	if err := initDevice(device, owner, "plain", config); err != nil {
		shmalloc.FreeNode(context, device, 0)
		return nil, err
	}
	return device, nil
}

// FreePlainDevice frees a plain device no generation holds.
//
// One a generation holds is refused as still referenced, and nothing is
// freed. The release of the agent's hold reclaims the agent when a later
// attach superseded it during the free.
func FreePlainDevice(device *layout.CpDevice) error {
	if err := TryDestroyDevice(device); err != nil {
		return err
	}
	owner := device.Entity.Agent.Get()
	FiniDevice(device)
	shmalloc.FreeNode(&owner.MemoryContext, device, 0)
	DestroyReleased(owner)
	return nil
}

// InitDevice prepares the header every device opens with, as
// cp_device_init does.
//
// The header names the dataplane device type it configures and itself,
// and holds its own memory context under the agent's, its input and
// output entries with their pipelines and the counters each entry has.
// Names its fields cannot hold whole and pipeline weights past the bound
// are refused before the header is touched; a failed header is finalised
// again, its memory context unlinked from the agent's. No generation
// references the device until an update publishes it.
func InitDevice(device *layout.CpDevice, owner *agent.Agent, deviceType string, config DeviceConfig) error {
	if err := CheckDevice(deviceType, config); err != nil {
		return err
	}
	return initDevice(device, owner, deviceType, config)
}

// CheckDevice refuses a device whose names its fields cannot hold whole
// or whose pipeline weighs past the bound, as C's device configuration
// refuses the weight.
//
// A typed build checks the device before it allocates its block, so a
// refused device leaves the agent untouched.
func CheckDevice(deviceType string, config DeviceConfig) error {
	err := checkNames(
		"device",
		nameField{"type", deviceType, len(layout.CpDevice{}.Type)},
		nameField{"name", config.Name, len(layout.CpDevice{}.Name)},
	)
	if err != nil {
		return err
	}
	for _, pipelines := range [][]DevicePipelineConfig{config.Input, config.Output} {
		for idx, pipeline := range pipelines {
			if pipeline.BeforeSelection && (idx != 0 || pipeline.Weight != 0) {
				return fmt.Errorf("%w: device %q: pipeline %q must be first with zero weight to run before selection", ErrInvalidInput, config.Name, pipeline.Name)
			}
			if pipeline.Weight > maxWeightSum {
				return fmt.Errorf(
					"%w: device %q: pipeline %q weighs %d, past %d",
					ErrInvalidWeight, config.Name, pipeline.Name, pipeline.Weight, maxWeightSum,
				)
			}
			err := checkNames("device pipeline", nameField{"name", pipeline.Name, len(layout.CpDevicePipeline{}.Name)})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// initDevice prepares a device header of a configuration already checked.
func initDevice(device *layout.CpDevice, owner *agent.Agent, deviceType string, config DeviceConfig) error {
	*device = layout.CpDevice{}
	index, ok := lookupDataplaneDevice(owner.Instance.Dp, deviceType)
	if !ok {
		return fmt.Errorf("%w: device type %q not found in dataplane config", ErrUnknownType, deviceType)
	}
	device.DpDeviceIdx = index
	shm.CopyString(device.Type[:], deviceType)
	shm.CopyString(device.Name[:], config.Name)

	initEntity(&device.Entity, owner, config.Name)
	context := &device.Entity.MemoryContext

	input, err := newDeviceEntry(context, config.Input)
	if err != nil {
		FiniDevice(device)
		return fmt.Errorf("input pipelines of device %q: %w", config.Name, err)
	}
	device.InputPipelines.Set(input)
	output, err := newDeviceEntry(context, config.Output)
	if err != nil {
		FiniDevice(device)
		return fmt.Errorf("output pipelines of device %q: %w", config.Name, err)
	}
	device.OutputPipelines.Set(output)

	counterRegistryInit(&device.CounterRegistry, context)
	for _, entry := range []struct {
		Direction string
		Entry     *layout.CpDeviceEntry
	}{{"input", input}, {"output", output}} {
		counters := []struct {
			Name string
			ID   *uint64
		}{
			{"rx", &entry.Entry.CounterPacketRx},
			{"entry", &entry.Entry.CounterPacketEntry},
			{"tx", &entry.Entry.CounterPacketTx},
			{"drop", &entry.Entry.CounterPacketDrop},
			{"recirc_drop", &entry.Entry.CounterPacketRecircDrop},
			{"reschedule", &entry.Entry.CounterPacketReschedule},
		}
		for _, counter := range counters {
			name := entry.Direction + "_" + counter.Name
			id, err := RegisterCounter(&device.CounterRegistry, name, 2)
			if err != nil {
				FiniDevice(device)
				return fmt.Errorf("register %q counter for device %q: %w", name, config.Name, err)
			}
			*counter.ID = id
		}
	}
	return nil
}

// newDeviceEntry builds a device entry of weighted pipelines in the
// device's memory, as cp_device_entry_new does.
func newDeviceEntry(context *layout.MemoryContext, pipelines []DevicePipelineConfig) (*layout.CpDeviceEntry, error) {
	count := uint64(len(pipelines))
	entry := newNode[layout.CpDeviceEntry](context, unsafe.Sizeof(layout.CpDevicePipeline{})*uintptr(count))
	if entry == nil {
		return nil, fmt.Errorf("allocate device entry: %w", errAgentMemory)
	}
	entry.PipelineCount = count
	if count > 0 && pipelines[0].BeforeSelection {
		entry.BeforeSelection = 1
	}
	named := entry.Pipelines(int(count))
	for idx, pipeline := range pipelines {
		shm.CopyString(named[idx].Name[:], pipeline.Name)
		named[idx].Weight = pipeline.Weight
	}
	return entry, nil
}

// FiniDevice frees what a device header holds and unlinks its memory
// context from the agent's, as cp_device_fini does.
//
// A typed free or a failed typed build runs it before the device's block
// is returned to the agent.
func FiniDevice(device *layout.CpDevice) {
	context := &device.Entity.MemoryContext
	teardown.FiniCounterRegistry(&device.CounterRegistry)
	for _, entry := range []*shm.Ptr[layout.CpDeviceEntry]{&device.OutputPipelines, &device.InputPipelines} {
		if built := entry.Get(); built != nil {
			shmalloc.FreeNode(context, built, unsafe.Sizeof(layout.CpDevicePipeline{})*uintptr(built.PipelineCount))
		}
		entry.Set(nil)
	}
	finiEntity(&device.Entity)
}

// TryDestroyDevice takes a device no generation holds out of circulation
// for its typed free, as cp_device_try_destroy does.
//
// On success the device's agent is held for the free, and the caller
// returns that hold with DestroyReleased once the device is freed.
func TryDestroyDevice(device *layout.CpDevice) error {
	// The identity is read before the gate, as for a module.
	deviceType, name := shm.String(device.Type[:]), shm.String(device.Name[:])
	if !tryDestroy(&device.Entity) {
		return fmt.Errorf("device %s:%s: %w", deviceType, name, ErrStillReferenced)
	}
	return nil
}

// UpdateDevices publishes a generation in which the devices replace those
// of their types and names, as cp_config_update_devices does.
//
// It returns once every worker runs the generation, with no timeout, as C
// does. A nil device, a device whose agent was superseded and two devices
// of one name are refused, and a device entry running a pipeline the
// generation does not publish fails the contexts' build; nothing is
// published then. Each device continues the counters of the one it
// replaces. The caller passes devices built for the update; one whose
// update failed is freed, not passed again, and only the device currently
// published may be passed again.
func UpdateDevices(instance *zone.Instance, devices []*layout.CpDevice, options ...UpdateOption) error {
	for idx, device := range devices {
		if device == nil {
			return fmt.Errorf("device %d of the update is nil", idx)
		}
	}
	return publish(instance, options, change{
		Kind:  "device",
		Count: len(devices),
		Entity: func(idx int) entityRef {
			device := devices[idx]
			// An update tells its devices apart by name alone, as C
			// compares them.
			return entityRef{Owner: device.Entity.Agent.Get(), Name: shm.String(device.Name[:])}
		},
		Put: func(m *build) error {
			for _, device := range devices {
				if err := m.upsertDevice(device); err != nil {
					return fmt.Errorf("upsert device %q: %w", shm.String(device.Name[:]), err)
				}
			}
			return nil
		},
	})
}

// DeleteDevice publishes a generation without the device of a name, as
// cp_config_delete_device does.
//
// It returns once every worker runs the generation. A name its field
// cannot hold whole is refused before the instance is touched, and a
// topology port's device before the configuration lock is taken. The
// device deleted is the first of that name in registry order, whatever
// its type, as C matches it by name alone. A name the published
// generation does not hold is refused as not found after the copy, which
// is freed; nothing is published then.
func DeleteDevice(instance *zone.Instance, name string, options ...UpdateOption) error {
	err := checkNames("device", nameField{"name", name, len(layout.CpDevice{}.Name)})
	if err != nil {
		return err
	}
	topology := &instance.Dp.DpTopology
	ports := registry.Slice(topology.Devices.Get(), topology.DeviceCount)
	for idx := range ports {
		if registry.FieldKey(shm.String(ports[idx].DeviceName[:]), len(layout.CpDevice{}.Name)) == name {
			return fmt.Errorf("device %q: %w", name, ErrTopologyDevice)
		}
	}
	return publish(instance, options, change{
		Put: func(m *build) error {
			devices := &m.gen.DeviceRegistry.EntityRegistry
			if !registry.DeleteScannedEntity(devices, deviceHash, registry.DeviceNameMatch(name)) {
				return fmt.Errorf("delete device %q: %w", name, ErrNotFound)
			}
			return nil
		},
	})
}

// upsertDevice puts a device into the generation's registry, as
// cp_device_registry_upsert does.
//
// It replaces the device of its type and name, whose counters it
// continues, and refuses a device with an entry whose counters stand
// apart. The caller holds the instance's configuration lock and the
// device's agent current.
func (m *build) upsertDevice(device *layout.CpDevice) error {
	devices := &m.gen.DeviceRegistry.EntityRegistry
	deviceType, name := shm.String(device.Type[:]), shm.String(device.Name[:])
	var oldCounters *layout.CounterRegistry
	if index, found := registry.Lookup(&devices.Registry, registry.DeviceKeyHash(deviceType, name), registry.DeviceMatch(deviceType, name)); found {
		old := registry.Container[layout.CpDevice](registry.Item(&devices.Registry, index), 0)
		oldCounters = &old.CounterRegistry
	}
	if err := linkCounters(&device.CounterRegistry, oldCounters); err != nil {
		return fmt.Errorf("link counter registry: %w", err)
	}
	if err := requireCountersInARow(device); err != nil {
		return err
	}
	if !registry.ReplaceEntity(
		devices, deviceHash, registry.DeviceKeyHash(deviceType, name),
		registry.DeviceMatch(deviceType, name), &device.Entity.ConfigItem,
	) {
		return fmt.Errorf("replace device in registry: %w", errZoneMemory)
	}
	return nil
}

// requireCountersInARow verifies that the six counters of each entry of a
// device stand in a row in the registry.
//
// Each stands one counter behind the one before it in their pool, as the
// execution context of the entry reaches all of them from the first; the
// storage keeps the two rows of a device on one page. A
// name a link carried keeps the slot it had and a new one takes a slot
// of its own, so a counter registered under another name by the device
// this one replaces leaves them apart.
func requireCountersInARow(device *layout.CpDevice) error {
	entries := []struct {
		Direction string
		Entry     *layout.CpDeviceEntry
	}{{"input", device.InputPipelines.Get()}, {"output", device.OutputPipelines.Get()}}
	for _, owned := range entries {
		entry := owned.Entry
		if entry == nil {
			continue
		}
		counters := &device.CounterRegistry
		first := counters.Counter(entry.CounterPacketRx)
		for idx, id := range []uint64{
			entry.CounterPacketEntry,
			entry.CounterPacketTx,
			entry.CounterPacketDrop,
			entry.CounterPacketRecircDrop,
			entry.CounterPacketReschedule,
		} {
			counter := counters.Counter(id)
			if counter.Size != first.Size ||
				counter.Offset != first.Offset+uint64(idx+1)*first.Size*8 {
				return fmt.Errorf(
					"%w: the %s entry of device %q",
					ErrCountersApart,
					owned.Direction,
					shm.String(device.Name[:]),
				)
			}
		}
	}
	return nil
}

// lookupDataplaneDevice returns the index of the dataplane's device type
// of that name.
func lookupDataplaneDevice(dp *layout.DpConfig, name string) (uint64, bool) {
	for idx, device := range registry.Slice(dp.DpDevices.Get(), dp.DeviceCount) {
		if shm.Equal(device.Name[:], name) {
			return uint64(idx), true
		}
	}
	return 0, false
}
