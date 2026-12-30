//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// updateDevices publishes the devices, delivering the contexts to the
// workers.
func updateDevices(t testing.TB, memory *publishedFixture, devices ...*layout.CpDevice) error {
	t.Helper()
	return cpconfig.UpdateDevices(memory.Instance(), devices, memory.deliver())
}

// newPlainDevice returns a plain device of the agent whose input runs the
// pipeline drop at that weight and whose output runs dummy.
func newPlainDevice(t testing.TB, owner *agent.Agent, name string, weight uint64) *layout.CpDevice {
	t.Helper()
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:   name,
		Input:  []cpconfig.DevicePipelineConfig{{Name: "drop", Weight: weight}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
	require.NoError(t, err)
	return device
}

// destroyDevice finalises a device and returns its block to its agent,
// as the typed free does past its destroy gate.
func destroyDevice(device *layout.CpDevice) {
	owner := device.Entity.Agent.Get()
	cpconfig.FiniDevice(device)
	shmalloc.FreeNode(&owner.MemoryContext, device, 0)
}

// deviceContext returns the context of the device of a name in the first
// worker's tree of the published generation.
func deviceContext(t *testing.T, memory *publishedFixture, name string) *layout.DeviceEctx {
	t.Helper()
	root := firstWorkerRoot(memory)
	for device := range registry.Pointees(registry.Slice(root.DevicePtrs.Get(), root.DeviceCount)) {
		if shm.String(device.CpDevice.Get().Name[:]) == name {
			return device
		}
	}
	t.Fatalf("the published generation runs no device %q", name)
	return nil
}

// Test_UpdateDevices_DataplaneRunsGoDevice verifies that the dataplane
// runs packets through a plain device Go published in place of a
// published one.
//
// The device's entries hold their weighted pipelines, the input entry's
// context gives its only pipeline one map entry for its forty weights, and
// the device's counters continue from the replaced device's.
func Test_UpdateDevices_DataplaneRunsGoDevice(t *testing.T) {
	memory := newPublishedFixture(t)
	handlePackets(t, memory, icmpPackets(t, 3))
	deviceTags := []zone.CounterTag{{Key: "device", Value: "port0"}, {Key: "kind", Value: "device"}}
	before := counterTotal(t, memory, "input_rx", deviceTags...)
	require.Equal(t, uint64(3), before)
	device := newPlainDevice(t, memory.owner, "port0", 40)

	require.NoError(t, updateDevices(t, memory, device))

	input := device.InputPipelines.Get()
	require.Equal(t, uint64(1), input.PipelineCount)
	pipelines := input.Pipelines(1)
	require.Equal(t, "drop", shm.String(pipelines[0].Name[:]))
	require.Equal(t, uint64(40), pipelines[0].Weight)
	require.Equal(t, uint64(1), device.OutputPipelines.Get().PipelineCount)
	require.Same(t, device, deviceContext(t, memory, "port0").CpDevice.Get())
	require.Equal(t, uint64(1), deviceContext(t, memory, "port0").InputPipelines.Get().PipelineMapSize)

	require.Len(t, handlePackets(t, memory, icmpPackets(t, 5)), 5, "the device's input pipeline drops every packet")
	require.Equal(t, before+5, counterTotal(t, memory, "input_rx", deviceTags...), "device counters continue")
}

// Test_UpdateDevices_ReplacementCarriesCounters verifies that a device
// replacing one of its name continues the counter the replaced device
// registered and it lacks, with the values counted before.
func Test_UpdateDevices_ReplacementCarriesCounters(t *testing.T) {
	memory := newPublishedFixture(t)
	first := newPlainDevice(t, memory.owner, "port0", 1)
	_, err := cpconfig.RegisterCounter(&first.CounterRegistry, "probe", 2)
	require.NoError(t, err)
	require.NoError(t, updateDevices(t, memory, first))
	countAll(memory)

	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, memory.owner, "port0", 1)))

	deviceTags := []zone.CounterTag{{Key: "device", Value: "port0"}, {Key: "kind", Value: "device"}}
	require.Equal(t, uint64(2), counterTotal(t, memory, "probe", deviceTags...), "both workers' values carry over")
}

// Test_UpdateDevices_RefusesCountersApart verifies that a device replacing
// one whose entry counters stand apart in the registry it continues is
// refused, publishing nothing and taking nothing.
//
// The replaced device registered the transmit counter of its input entry
// under another name, so its slot stays with that name and the
// replacement's transmit counter takes a slot of its own.
func Test_UpdateDevices_RefusesCountersApart(t *testing.T) {
	memory := newPublishedFixture(t)
	replaced := deviceContext(t, memory, "port0").CpDevice.Get()
	renamed := false
	for idx := range replaced.CounterRegistry.Count {
		counter := replaced.CounterRegistry.Counter(idx)
		if shm.String(counter.Name[:]) == "input_tx" {
			shm.CopyString(counter.Name[:], "input_tx_old")
			renamed = true
		}
	}
	require.True(t, renamed, "the device registers the input transmit counter")
	before := sharedState(memory)
	device := newPlainDevice(t, memory.owner, "port0", 1)

	err := updateDevices(t, memory, device)

	require.ErrorIs(t, err, cpconfig.ErrCountersApart)
	requireLeftAsFound(t, before, memory, device)
}

// parkPage keeps counter pages of the zone taken until one of the given
// number among sixty-four comes, then gives that page back with two
// smaller blocks in front of it, so that the next page the zone hands
// out is it and a request smaller than a page splits a block instead.
//
// It fails the test when the zone runs out of memory first.
func parkPage(t *testing.T, memory *publishedFixture, number uint64) *layout.CounterStoragePage {
	t.Helper()
	context := &memory.Instance().Cp.CounterStorageMemoryContext
	alloc := func(size uintptr) unsafe.Pointer {
		block := shmalloc.ContextAlloc(context, size)
		require.NotNil(t, block, "the zone ran out of memory")
		return block
	}
	const guards = 2
	const guardSize = 2048
	var parked unsafe.Pointer
	for parked == nil {
		page := alloc(uintptr(storagePageSize))
		if uint64(uintptr(page)/uintptr(storagePageSize))%64 == number {
			parked = page
		}
	}
	var ahead [guards]unsafe.Pointer
	for idx := range ahead {
		ahead[idx] = alloc(guardSize)
	}
	shmalloc.ContextFree(context, parked, uintptr(storagePageSize))
	for _, block := range ahead {
		shmalloc.ContextFree(context, block, guardSize)
	}
	return (*layout.CounterStoragePage)(parked)
}

// Test_UpdateDevices_KeepsTheCountersOfAnEntryOnOnePage verifies that the
// six counters of each entry of a device lie in a row on one page of the
// device's storage, on the two pages where the row would run past the
// page's end did its pool start at the page's own line.
//
// The worker reaches five of them behind the first by a fixed stride,
// and the pages of a pool are separate blocks: a row that ran from one
// page into the next would have the worker count into whatever follows
// the first. The second to last and the last page among sixty-four are
// parked in front of the zone, and the device published after takes the
// page for its counters.
func Test_UpdateDevices_KeepsTheCountersOfAnEntryOnOnePage(t *testing.T) {
	for _, page := range []uint64{62, 63} {
		t.Run(fmt.Sprintf("page %d of 64", page), func(t *testing.T) {
			memory := newFixture(t, nativetest.Config{
				Devices: []string{"port0"},
			})
			device, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{Name: "port0"})
			require.NoError(t, err)
			parked := parkPage(t, memory, page)

			require.NoError(t, updateDevices(t, memory, device))

			storage := deviceContext(t, memory, "port0").CounterStorage.Get()
			counters := storage.Registry.Get()
			// The pool of the counters of two values.
			blocks := registry.Slice(storage.Pools[1].Blocks.Get(), storage.Pools[1].BlockCount)
			require.Same(t, parked, blocks[0].Get().Pages.Get(), "the counters of the device start on the parked page")
			handles := registry.Slice(storage.CounterValueHandles.Get(), counters.Count)
			for _, entry := range []*layout.CpDeviceEntry{device.InputPipelines.Get(), device.OutputPipelines.Get()} {
				first := uintptr(unsafe.Pointer(handles[entry.CounterPacketRx].Get()))
				for idx, id := range []uint64{
					entry.CounterPacketEntry,
					entry.CounterPacketTx,
					entry.CounterPacketDrop,
					entry.CounterPacketRecircDrop,
					entry.CounterPacketReschedule,
				} {
					require.Equal(
						t,
						first+16*uintptr(idx+1),
						uintptr(unsafe.Pointer(handles[id].Get())),
						"counter %d of an entry is not where its row puts it",
						idx+1,
					)
				}
			}
		})
	}
}

// Test_NewPlainDevice_AcceptsWeightBound verifies that a pipeline of the
// largest weight a device entry may sum to is accepted.
func Test_NewPlainDevice_AcceptsWeightBound(t *testing.T) {
	memory := newPublishedFixture(t)

	device := newPlainDevice(t, memory.owner, "port0", 65535)

	require.Equal(t, uint64(65535), device.InputPipelines.Get().Pipelines(1)[0].Weight)
}

// Test_UpdateDevices_RefusesMissingPipeline verifies that a device whose
// entry runs an unpublished pipeline is refused by the contexts' build,
// publishing nothing and taking nothing.
func Test_UpdateDevices_RefusesMissingPipeline(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	device, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "absent", Weight: 1}},
	})
	require.NoError(t, err)

	err = updateDevices(t, memory, device)

	require.ErrorIs(t, err, cpconfig.ErrMissingPipeline)
	requireLeftAsFound(t, before, memory, device)
}

// Test_UpdateDevices_RefusesSupersededOwner verifies that a device of a
// superseded agent is refused as a failed precondition, publishing
// nothing and taking nothing, while the successor's device of the same
// name publishes.
func Test_UpdateDevices_RefusesSupersededOwner(t *testing.T) {
	memory := newPublishedFixture(t)
	successor := supersedeOwner(t, memory)
	before := sharedState(memory)
	device := newPlainDevice(t, memory.owner, "port0", 1)

	err := updateDevices(t, memory, device)

	require.ErrorIs(t, err, cpconfig.ErrSupersededOwner)
	requireLeftAsFound(t, before, memory, device)
	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, successor, "port0", 1)))
}

// Test_UpdateDevices_RefusesRepeatedDevice verifies that an update naming
// one device twice, of any types, is refused, publishing nothing and
// taking nothing.
func Test_UpdateDevices_RefusesRepeatedDevice(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	first := newPlainDevice(t, memory.owner, "twice", 1)
	second := newPlainDevice(t, memory.owner, "twice", 1)
	shm.CopyString(second.Type[:], "vlan")

	err := updateDevices(t, memory, first, second)

	require.ErrorIs(t, err, cpconfig.ErrRepeated)
	requireLeftAsFound(t, before, memory, first, second)
}

// Test_UpdateDevices_ExhaustedZoneFreesUpdate verifies that an update of a
// device the zone runs out of memory for part-way frees every block it
// took from the zone and drops every reference it took.
//
// The budgets together must run out in the copy and in both workers.
func Test_UpdateDevices_ExhaustedZoneFreesUpdate(t *testing.T) {
	failures := map[string]bool{}
	for _, budget := range exhaustionBudgets {
		t.Run(budget.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			nativetest.LeaveOnly(t, &memory.Instance().Cp.BlockAllocator, budget.blocks...)
			before := sharedState(memory)
			device := newPlainDevice(t, memory.owner, "port0", 40)

			err := updateDevices(t, memory, device)

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			requireLeftAsFound(t, before, memory, device)
			failures[failurePlace(t, err)] = true
		})
	}
	require.Equal(t, map[string]bool{"copy": true, "worker 0": true, "worker 1": true}, failures)
}

// Test_UpdateDevices_UpsertFailureFreesCopy verifies that an upsert unable
// to grow a full device registry fails the update and frees the copy.
//
// The published registry holds eight devices, its capacity, so a new one
// needs a larger slot array and index; the zone keeps the copy's blocks,
// then also those of the grown slots.
func Test_UpdateDevices_UpsertFailureFreesCopy(t *testing.T) {
	cases := []struct {
		name string
		// extra is the requests the zone keeps beyond the copy's blocks.
		extra []uintptr
	}{
		{"grown slots unavailable", nil},
		{"grown index unavailable", []uintptr{16 * shm.PtrSize}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			var idle []*layout.CpDevice
			for idx := range 7 {
				idle = append(idle, newPlainDevice(t, memory.owner, fmt.Sprintf("idle%d", idx), 1))
			}
			require.NoError(t, updateDevices(t, memory, idle...))
			published := memory.Instance().Cp.CpConfigGen.Get()
			requireFull(t, &published.DeviceRegistry.EntityRegistry.Registry)
			nativetest.LeaveOnly(t, &memory.Instance().Cp.BlockAllocator, append(copyRequests(published), tc.extra...)...)
			before := sharedState(memory)
			device := newPlainDevice(t, memory.owner, "ninth", 1)

			err := updateDevices(t, memory, device)

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			require.ErrorContains(t, err, `upsert device "ninth"`)
			requireLeftAsFound(t, before, memory, device)
		})
	}
}

// Test_InitDevice_RefusesUnknownDeviceType verifies that a device of a type
// the dataplane does not load is refused, leaving the agent's memory as
// it was.
func Test_InitDevice_RefusesUnknownDeviceType(t *testing.T) {
	memory := newPublishedFixture(t)
	free := shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator)
	var device layout.CpDevice

	err := cpconfig.InitDevice(&device, memory.owner, "vlan", cpconfig.DeviceConfig{Name: "port0"})

	require.ErrorIs(t, err, cpconfig.ErrUnknownType)
	require.Equal(t, free, shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator), "the agent's free bytes")
}

// plainDeviceStep matches the step of a plain device's build that failed.
var plainDeviceStep = regexp.MustCompile(`allocate plain device|input pipelines|output pipelines|register`)

// Test_NewPlainDevice_ExhaustedAgentFreesEverything verifies that a plain
// device its agent runs out of memory for at any step gives the agent
// back every byte and leaves no memory context.
//
// The agent keeps each prefix of what the build asks for: the device,
// its two entries, then its counter names and their index as fourteen
// counters grow them; the index's last growth takes the block the grown
// names freed.
func Test_NewPlainDevice_ExhaustedAgentFreesEverything(t *testing.T) {
	entry := unsafe.Sizeof(layout.CpDeviceEntry{}) + unsafe.Sizeof(layout.CpDevicePipeline{})
	counter := unsafe.Sizeof(layout.Counter{})
	requests := []uintptr{unsafe.Sizeof(layout.CpDevice{}), entry, entry, 8 * counter, 32, 64, 128, 16 * counter}
	steps := map[string]bool{}
	for end := range len(requests) {
		t.Run(fmt.Sprintf("first %d of %d requests", end, len(requests)), func(t *testing.T) {
			memory := newPublishedFixture(t)
			owner := memory.owner
			nativetest.LeaveOnly(t, &owner.Agent.BlockAllocator, requests[:end]...)
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			children := owner.Agent.MemoryContext.FirstChild.Get()

			_, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
				Name:  "port0",
				Input: []cpconfig.DevicePipelineConfig{{Name: "drop", Weight: 1}},
			})

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
			require.Same(t, children, owner.Agent.MemoryContext.FirstChild.Get(), "no memory context is left")
			steps[plainDeviceStep.FindString(err.Error())] = true
		})
	}
	require.Equal(t, map[string]bool{
		"allocate plain device": true, "input pipelines": true, "output pipelines": true, "register": true,
	}, steps)
}

// Test_FreePlainDevice_GivesAgentBackEveryByte verifies that freeing an
// unpublished plain device returns every byte its build took from the
// agent and leaves the agent's loaded count as it was.
func Test_FreePlainDevice_GivesAgentBackEveryByte(t *testing.T) {
	memory := newPublishedFixture(t)
	owner := memory.owner.Agent
	free := shmalloc.FreeSize(&owner.BlockAllocator)
	loaded := atomic.LoadUint64(&owner.LoadedEntityCount)
	device := newPlainDevice(t, memory.owner, "port0", 40)

	require.NoError(t, cpconfig.FreePlainDevice(device))

	require.Equal(t, free, shmalloc.FreeSize(&owner.BlockAllocator), "the agent's free bytes")
	require.Equal(t, loaded, atomic.LoadUint64(&owner.LoadedEntityCount), "the agent's loaded count")
}

// Test_FreePlainDevice_RefusesHeldDevice verifies that a device a pinned
// retired generation holds is refused as still referenced, untouched,
// and freed once the pin is released.
func Test_FreePlainDevice_RefusesHeldDevice(t *testing.T) {
	memory := newPublishedFixture(t)
	instance := memory.Instance()
	restarting := attachRestarting(t, memory)
	free := shmalloc.FreeSize(&restarting.Agent.BlockAllocator)
	device := newPlainDevice(t, restarting, "port0", 1)
	require.NoError(t, updateDevices(t, memory, device))
	pinned, err := instance.Pin()
	require.NoError(t, err)
	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, memory.owner, "port0", 1)))
	held := shmalloc.FreeSize(&restarting.Agent.BlockAllocator)
	references := atomic.LoadUint64(&device.Entity.ConfigItem.Refcnt)

	require.ErrorIs(t, cpconfig.FreePlainDevice(device), cpconfig.ErrStillReferenced)
	require.Equal(t, held, shmalloc.FreeSize(&restarting.Agent.BlockAllocator), "the agent's free bytes")
	require.Equal(t, references, atomic.LoadUint64(&device.Entity.ConfigItem.Refcnt), "the device's references")

	pinned.Release()
	require.NoError(t, cpconfig.FreePlainDevice(device))
	require.Equal(t, free, shmalloc.FreeSize(&restarting.Agent.BlockAllocator), "the agent's free bytes")
}

// Test_TryDestroyDevice_FreeReclaimsSupersededAgent verifies that a
// device's typed free whose agent an attach superseded during the free
// reclaims the agent when it returns its hold.
func Test_TryDestroyDevice_FreeReclaimsSupersededAgent(t *testing.T) {
	memory := newPublishedFixture(t)
	owner := attachRestarting(t, memory)
	device := newPlainDevice(t, owner, "port0", 1)
	require.NoError(t, cpconfig.TryDestroyDevice(device))

	attachRestarting(t, memory)
	destroyDevice(device)
	cpconfig.DestroyReleased(owner.Agent)

	require.Zero(t, supersededCount(memory, "restarting"))
}

// Test_UpdateDevices_DataplaneRunsGoTopology verifies that a topology Go
// published alone carries packets through the dataplane.
//
// The device's input pipeline runs a function whose chain runs a
// blackhole with a runtime registry; the blackhole drops every packet,
// and the module's and the device's counters count them by their tags.
func Test_UpdateDevices_DataplaneRunsGoTopology(t *testing.T) {
	memory := newFixture(t, nativetest.Config{
		Workers: 2,
		Devices: []string{"port0"},
		Modules: []string{"blackhole"},
	})
	module := newBlackhole(t, memory, "sink")
	registerRuntimeCounter(t, module)
	require.NoError(t, updateModules(t, memory, module))
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "drop",
		Chains: []cpconfig.FunctionChainConfig{chainOf("sink_chain", 1, "sink")},
	}))
	require.NoError(t, updatePipelines(t, memory,
		cpconfig.PipelineConfig{Name: "drop", Functions: []string{"drop"}},
		cpconfig.PipelineConfig{Name: "dummy"},
	))
	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, memory.owner, "port0", 40)))

	dropped := handlePackets(t, memory, icmpPackets(t, 4))

	require.Len(t, dropped, 4, "the Go module drops every packet")
	moduleTags := []zone.CounterTag{{Key: "module_name", Value: "sink"}, {Key: "kind", Value: "module"}}
	require.Equal(t, uint64(4), counterTotal(t, memory, "drop", moduleTags...))
	deviceTags := []zone.CounterTag{{Key: "device", Value: "port0"}, {Key: "kind", Value: "device"}}
	require.Equal(t, uint64(4), counterTotal(t, memory, "input_rx", deviceTags...))
	runtimeTags := []zone.CounterTag{{Key: "module_name", Value: "sink"}, {Key: "kind", Value: "runtime"}, {Key: "config", Value: "rules"}}
	require.Zero(t, counterTotal(t, memory, "hits", runtimeTags...), "the runtime registry has a storage")
}

// deleteDevice deletes the device of a name, delivering the contexts to
// the workers.
func deleteDevice(t testing.TB, memory *publishedFixture, name string) error {
	t.Helper()
	return cpconfig.DeleteDevice(memory.Instance(), name, memory.deliver())
}

// publishedDevices returns the devices the published generation lists.
func publishedDevices(t *testing.T, memory *publishedFixture) []zone.Device {
	t.Helper()
	pinned, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	return pinned.Devices()
}

// deviceNames returns the type and name of each device, in order.
func deviceNames(devices []zone.Device) []string {
	var names []string
	for _, device := range devices {
		names = append(names, device.Type+":"+device.Name)
	}
	return names
}

// Test_DeleteDevice_RemovesDevice verifies that deleting a published
// device empties its registry slot, drops its owner's loaded count and
// releases it for its free, and that the workers run the generation
// published without it.
func Test_DeleteDevice_RemovesDevice(t *testing.T) {
	memory := newPublishedFixture(t)
	device := newPlainDevice(t, memory.owner, "virt", 1)
	require.NoError(t, updateDevices(t, memory, device))
	loaded := atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount)

	require.NoError(t, deleteDevice(t, memory, "virt"))

	require.Equal(t, []string{"plain:port0"}, deviceNames(publishedDevices(t, memory)))
	require.Equal(t, loaded-1, atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount))
	require.NoError(t, cpconfig.FreePlainDevice(device), "no generation holds the device")
	requireWorkersRunPublished(t, memory)
}

// Test_DeleteDevice_RemovesDeviceOfAnyType verifies that a delete matches
// a device by its name alone, as C does, and removes a device published
// under another type than plain.
func Test_DeleteDevice_RemovesDeviceOfAnyType(t *testing.T) {
	memory := newPublishedFixture(t)
	device := newPlainDevice(t, memory.owner, "tagged", 1)
	shm.CopyString(device.Type[:], "vlan")
	require.NoError(t, updateDevices(t, memory, device))
	require.Equal(t, []string{"plain:port0", "vlan:tagged"}, deviceNames(publishedDevices(t, memory)))

	require.NoError(t, deleteDevice(t, memory, "tagged"))

	require.Equal(t, []string{"plain:port0"}, deviceNames(publishedDevices(t, memory)))
	require.ErrorIs(t, deleteDevice(t, memory, "tagged"), cpconfig.ErrNotFound)
}

// Test_DeleteDevice_RefusesAbsentOrTopologyDevice verifies that a delete
// of a device the generation does not publish, or of a topology port's
// device, publishes nothing and takes nothing.
func Test_DeleteDevice_RefusesAbsentOrTopologyDevice(t *testing.T) {
	cases := []struct {
		name   string
		device string
		want   error
	}{
		{"device not published", "absent", cpconfig.ErrNotFound},
		{"topology port's device", "port0", cpconfig.ErrTopologyDevice},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			before := sharedState(memory)

			err := deleteDevice(t, memory, tc.device)

			require.ErrorIs(t, err, tc.want)
			requireLeftAsFound[*layout.CpDevice](t, before, memory)
		})
	}
}

// Test_UpdateDevices_RefusesWeightSumPastBound verifies that a device
// whose pipelines each weigh within the bound but sum past it is refused
// by the contexts' build as an invalid argument, publishing nothing and
// taking nothing.
func Test_UpdateDevices_RefusesWeightSumPastBound(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	device, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "drop", Weight: 40000}, {Name: "dummy", Weight: 40000}},
	})
	require.NoError(t, err)

	err = updateDevices(t, memory, device)

	require.ErrorIs(t, err, cpconfig.ErrInvalidWeight)
	requireLeftAsFound(t, before, memory, device)
}

// Test_UpdateDevices_ReplacingLastDeviceReclaimsSupersededAgent verifies
// that a superseded agent whose device the published generation holds
// survives the sweeps, and that the update replacing that device reclaims
// it before it returns.
//
// The successor's device then counts on its own agent alone.
func Test_UpdateDevices_ReplacingLastDeviceReclaimsSupersededAgent(t *testing.T) {
	memory := newPublishedFixture(t)
	original := attachRestarting(t, memory)
	device := newPlainDevice(t, original, "virt", 1)
	require.NoError(t, updateDevices(t, memory, device))
	require.Equal(t, uint64(1), atomic.LoadUint64(&original.Agent.LoadedEntityCount), "the published device counts")
	require.ErrorIs(t, cpconfig.FreePlainDevice(device), cpconfig.ErrStillReferenced)

	// The attach sweeps the superseded agents and keeps the original.
	successor := attachRestarting(t, memory)
	require.Equal(t, 1, supersededCount(memory, "restarting"), "the agent of a published device stays")

	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, successor, "virt", 1)))

	require.Equal(t, uint64(1), atomic.LoadUint64(&successor.Agent.LoadedEntityCount))
	require.Zero(t, supersededCount(memory, "restarting"), "the replacement reclaims the original")
}

// Test_UpdateDevices_PinnedRetiredGenerationKeepsSupersededAgent verifies
// that a generation a reader pinned keeps the device of a superseded
// agent past its retirement, so the sweeps keep the agent, and that the
// pin's release frees the generation and reclaims the agent.
func Test_UpdateDevices_PinnedRetiredGenerationKeepsSupersededAgent(t *testing.T) {
	memory := newPublishedFixture(t)
	instance := memory.Instance()
	original := attachRestarting(t, memory)
	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, original, "virt", 1)))
	pinned, err := instance.Pin()
	require.NoError(t, err)
	successor := attachRestarting(t, memory)
	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, successor, "virt", 1)))
	require.NotSame(t, pinned.Gen, instance.Cp.CpConfigGen.Get(), "the pinned generation is retired")
	require.Equal(t, uint64(1), atomic.LoadUint64(&pinned.Gen.Refcnt), "the reader holds the last reference")
	require.Equal(t, uint64(1), atomic.LoadUint64(&original.Agent.LoadedEntityCount), "the retired generation holds the device")

	// The attach of another agent sweeps the superseded agents.
	_, err = agent.Attach(instance, "sweeping", uint64(restartingMemory))
	require.NoError(t, err)
	require.Equal(t, 1, supersededCount(memory, "restarting"), "the pinned generation keeps the original")

	pinned.Release()

	require.Zero(t, supersededCount(memory, "restarting"), "the last release reclaims the original")
}

// Test_UpdateDevices_RepublishedDeviceCountsOnce verifies that publishing
// the published device again leaves its agent's loaded count at one, so
// the device stays refused to free while published and frees once
// deleted.
func Test_UpdateDevices_RepublishedDeviceCountsOnce(t *testing.T) {
	memory := newPublishedFixture(t)
	owner := attachRestarting(t, memory)
	device := newPlainDevice(t, owner, "virt", 1)
	require.NoError(t, updateDevices(t, memory, device))
	require.Equal(t, uint64(1), atomic.LoadUint64(&owner.Agent.LoadedEntityCount))

	require.NoError(t, updateDevices(t, memory, device))

	require.Equal(t, uint64(1), atomic.LoadUint64(&owner.Agent.LoadedEntityCount), "the device counts once")
	require.ErrorIs(t, cpconfig.FreePlainDevice(device), cpconfig.ErrStillReferenced)
	require.NoError(t, deleteDevice(t, memory, "virt"))
	require.Zero(t, atomic.LoadUint64(&owner.Agent.LoadedEntityCount))
	require.NoError(t, cpconfig.FreePlainDevice(device))
}

// longestName returns a name of the letter that fills a field of that
// size but its terminating zero, the longest name the field holds whole.
func longestName(letter string, size int) string {
	return strings.Repeat(letter, size-1)
}

// Test_DeleteDevice_LongestNamesFoundAndDeleted verifies that a module,
// function, pipeline and device published under the longest names their
// fields hold are found by those names, and that the device and the
// module are deleted by them, giving the agent back every byte and its
// loaded count.
func Test_DeleteDevice_LongestNamesFoundAndDeleted(t *testing.T) {
	memory := newPublishedFixture(t)
	owner := attachRestarting(t, memory)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	moduleName := longestName("m", len(layout.CpModule{}.Name))
	functionName := longestName("f", len(layout.CpPipelineFunction{}.Name))
	pipelineName := longestName("p", len(layout.CpDevicePipeline{}.Name))
	deviceName := longestName("d", len(layout.CpDevice{}.Name))
	module, err := cpconfig.NewBlackhole(owner, moduleName)
	require.NoError(t, err)
	require.NoError(t, updateModules(t, memory, module))
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   functionName,
		Chains: []cpconfig.FunctionChainConfig{chainOf("longest", 1, moduleName)},
	}))
	require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: pipelineName, Functions: []string{functionName}}))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:  deviceName,
		Input: []cpconfig.DevicePipelineConfig{{Name: pipelineName, Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, updateDevices(t, memory, device))

	pinned, err := memory.Instance().Pin()
	require.NoError(t, err)
	require.Same(t, module, pinned.LookupModule("blackhole", moduleName))
	require.Same(t, device, pinned.LookupDevice("plain", deviceName))
	require.Contains(t, slices.Collect(pinned.ModulePositions("blackhole")), zone.ModulePosition{
		Device:     deviceName,
		Pipeline:   pipelineName,
		Function:   functionName,
		Chain:      "longest",
		ModuleType: "blackhole",
		ModuleName: moduleName,
	}, "the device runs the pipeline, the function and the module by their names")
	pinned.Release()

	require.NoError(t, deleteDevice(t, memory, deviceName))
	require.NoError(t, cpconfig.FreePlainDevice(device))
	require.NoError(t, cpconfig.DeleteModule(memory.Instance(), "blackhole", moduleName, memory.deliver()))
	require.NoError(t, cpconfig.FreeBlackhole(module))

	pinned, err = memory.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	require.Nil(t, pinned.LookupModule("blackhole", moduleName))
	require.Nil(t, pinned.LookupDevice("plain", deviceName))
	require.Zero(t, atomic.LoadUint64(&owner.Agent.LoadedEntityCount))
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
}

// Test_DeleteDevice_RefusesTopologyDeviceUnderLongerName verifies that a
// topology device is never deleted under a name longer than the field it
// is stored in: the name filling the field and the name a configured port
// name is cut to are refused as topology devices, a longer name as one
// the field cannot hold, and both devices stay published.
func Test_DeleteDevice_RefusesTopologyDeviceUnderLongerName(t *testing.T) {
	size := len(layout.CpDevice{}.Name)
	full := longestName("u", size)
	configured := longestName("q", 2*size)
	cut := longestName("q", size)
	memory := newFixture(t, nativetest.Config{
		Devices: []string{"port0", full, configured},
	})
	cases := []struct {
		name   string
		device string
		want   error
	}{
		{"name filling the field", full, cpconfig.ErrTopologyDevice},
		{"that name and one byte more", full + "x", cpconfig.ErrInvalidName},
		{"configured name the field cuts", configured, cpconfig.ErrInvalidName},
		{"configured name as the field cut it", cut, cpconfig.ErrTopologyDevice},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := sharedState(memory)

			err := deleteDevice(t, memory, tc.device)

			require.ErrorIs(t, err, tc.want)
			requireLeftAsFound[*layout.CpDevice](t, before, memory)
		})
	}
	pinned, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	require.NotNil(t, pinned.LookupDevice("plain", full), "the device of the full name stays published")
	require.NotNil(t, pinned.LookupDevice("plain", cut), "the device of the configured name stays published")
}

// growthPipelines is how many pipelines the growth fixture's device runs,
// enough to grow every worker's counter storage registry past its first
// capacity twice.
const growthPipelines = 20

// growthSeed returns the value a growth pipeline's counters are seeded
// with on a worker, of its own for every pipeline and worker.
func growthSeed(pipeline string, worker int) uint64 {
	var idx int
	_, _ = fmt.Sscanf(pipeline, "growth-%d", &idx)
	return uint64(idx+1)*16 + uint64(worker)
}

// seedGrowthCounters sets every value of every growth pipeline's storage
// in the published generation to that pipeline's seed on its worker.
func seedGrowthCounters(t *testing.T, memory *publishedFixture) {
	t.Helper()
	gen := memory.Instance().Cp.CpConfigGen.Get()
	seeded := 0
	roots := registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)
	for worker := range roots {
		storages := roots[worker].Get().CounterStorageRegistry.Get()
		items := registry.Slice(storages.Items.Get(), storages.Count)
		for idx := range items {
			pipeline := ""
			for _, tag := range items[idx].Tags[:items[idx].TagCount] {
				if shm.String(tag.Key[:]) == "pipeline" {
					pipeline = shm.String(tag.Value[:])
				}
			}
			if !strings.HasPrefix(pipeline, "growth-") {
				continue
			}
			storage := items[idx].Storage.Get()
			counters := storage.Registry.Get()
			handles := registry.Slice(storage.CounterValueHandles.Get(), counters.Count)
			for slot := range counters.Count {
				values := unsafe.Slice((*uint64)(unsafe.Pointer(handles[slot].Get())), counters.Counter(slot).Size)
				for value := range values {
					values[value] = growthSeed(pipeline, worker)
				}
			}
			seeded++
		}
	}
	require.Equal(t, 2*growthPipelines, seeded, "every pipeline's storage on both workers")
}

// Test_UpdateDevices_GrownStorageRegistryResolvesEveryStorage verifies
// that the counter storages of a device whose pipelines grow every
// worker's storage registry past its first capacity each resolve by
// their exact tags once the index was rehashed.
//
// A replacement of the device continues every pipeline's counters, seeded
// with values of their own pipeline and worker, which it finds by those
// tags in the previous generation's grown registry; the reader finds each
// pipeline's storage alone by its tags and every one by a predicate.
func Test_UpdateDevices_GrownStorageRegistryResolvesEveryStorage(t *testing.T) {
	memory := newPublishedFixture(t)
	config := cpconfig.DeviceConfig{Name: "virt"}
	var pipelines []cpconfig.PipelineConfig
	for idx := range growthPipelines {
		name := fmt.Sprintf("growth-%02d", idx)
		pipelines = append(pipelines, cpconfig.PipelineConfig{Name: name})
		config.Input = append(config.Input, cpconfig.DevicePipelineConfig{Name: name, Weight: 1})
	}
	require.NoError(t, updatePipelines(t, memory, pipelines...))
	first, err := cpconfig.NewPlainDevice(memory.owner, config)
	require.NoError(t, err)
	require.NoError(t, updateDevices(t, memory, first))
	seedGrowthCounters(t, memory)

	replacement, err := cpconfig.NewPlainDevice(memory.owner, config)
	require.NoError(t, err)
	require.NoError(t, updateDevices(t, memory, replacement))

	pinned, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	for _, pipeline := range pipelines {
		groups, err := pinned.Counters([]zone.CounterTag{
			{Key: "device", Value: "virt"},
			{Key: "pipeline", Value: pipeline.Name},
			{Key: "kind", Value: "pipeline"},
		})
		require.NoError(t, err)
		require.Len(t, groups, 1, "pipeline %q resolves to its storage alone", pipeline.Name)
		for _, counter := range groups[0].Counters {
			for worker, values := range counter.Values {
				want := growthSeed(pipeline.Name, worker)
				require.Equal(t, want, values[0], "pipeline %q continues %q on worker %d", pipeline.Name, counter.Name, worker)
			}
		}
	}
	groups, err := pinned.Counters([]zone.CounterTag{{Key: "device", Value: "virt"}, {Key: "pipeline", Value: "*"}})
	require.NoError(t, err)
	require.Len(t, groups, growthPipelines, "the predicate finds every pipeline's storage")
}

// Test_UpdateDevices_RefusesPipelineRunTwice verifies that a device entry
// running one pipeline twice, whose second storage would register under
// the tags of the first, fails the contexts' build, publishing nothing
// and taking nothing.
func Test_UpdateDevices_RefusesPipelineRunTwice(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	device, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "drop", Weight: 1}, {Name: "drop", Weight: 1}},
	})
	require.NoError(t, err)

	err = updateDevices(t, memory, device)

	require.ErrorIs(t, err, cpconfig.ErrStorageRegistered)
	requireLeftAsFound(t, before, memory, device)
}

// Test_UpdateDevices_DirectionHistory verifies that moving a pipeline
// between entries keeps each worker's history in its original direction.
//
// Draining a disabled entry and removing its pipelines lose no traffic.
func Test_UpdateDevices_DirectionHistory(t *testing.T) {
	memory := newPublishedFixture(t)
	frames := icmpPackets(t, 3)
	tags := []zone.CounterTag{{Key: "device", Value: "port0"}, {Key: "kind", Value: "device"}}
	check := func(received, dropped, passed uint64) {
		t.Helper()
		gen, err := memory.Instance().Pin()
		require.NoError(t, err)
		defer gen.Release()
		groups, err := gen.CountersByTags(tags, []string{"input_rx", "input_entry", "input_drop", "input_tx", "output_*"})
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Counters, 10)
		for _, counter := range groups[0].Counters {
			var want uint64
			switch counter.Name {
			case "input_rx", "input_entry":
				want = received
			case "input_drop":
				want = dropped
			case "input_tx":
				want = passed
			}
			require.Equal(t, [][]uint64{{0, 0}, {want, want * uint64(len(frames[0]))}}, counter.Values, counter.Name)
		}
	}
	send := func() {
		t.Helper()
		result, err := memory.Round(1, 0, frames...)
		require.NoError(t, err)
		require.Len(t, result.Drop, len(frames))
	}
	send()
	check(3, 3, 0)
	swapped, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "drop", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, updateDevices(t, memory, swapped))
	check(3, 3, 0)
	send()
	check(6, 3, 3)
	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, memory.owner, "port0", 0)))
	check(6, 3, 3)
	send()
	check(9, 6, 3)
	empty, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{Name: "port0"})
	require.NoError(t, err)
	require.NoError(t, updateDevices(t, memory, empty))
	check(9, 6, 3)
	send()
	check(12, 9, 3)
	require.NoError(t, updateDevices(t, memory, newPlainDevice(t, memory.owner, "port0", 1)))
	send()
	check(15, 12, 3)
}
