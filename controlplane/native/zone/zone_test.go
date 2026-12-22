//go:build linux && (amd64 || arm64)

package zone_test

import (
	"fmt"
	"iter"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// agentLimit is the memory limit of the agent that publishes the
// topology.
const agentLimit = 4 * datasize.MB

// published is a dataplane of two workers to which an agent published two
// blackhole configurations, a function whose chain runs the first one, a
// pipeline of that function, an empty pipeline and a plain device whose
// input and output run them.
type published struct {
	Dataplane *nativetest.Dataplane
	Instance  *zone.Instance
	Owner     *agent.Agent
	// AttachedAt is the generation published when the agent attached.
	AttachedAt uint64
}

// newPublished returns a dataplane that loads the blackhole module, the
// plain device and the ring object, with the published topology.
func newPublished(t *testing.T) *published {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(32 * datasize.MB),
		Workers:     2,
		Devices:     []string{"port0"},
		Modules:     []string{"blackhole"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"ring"},
	})
	instance := dataplane.Instance()
	attachedAt := instance.Cp.CpConfigGen.Get().Gen
	owner, err := agent.Attach(instance, "native-demo", uint64(agentLimit))
	require.NoError(t, err)
	m := &published{Dataplane: dataplane, Instance: instance, Owner: owner, AttachedAt: attachedAt}

	var modules []*layout.CpModule
	for _, name := range []string{"first", "second"} {
		module, err := cpconfig.NewBlackhole(owner, name)
		require.NoError(t, err)
		modules = append(modules, module)
	}
	require.NoError(t, cpconfig.UpdateModules(instance, modules, m.Deliver()))
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "drop",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{
				Name:    "drop_chain",
				Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "first"}},
			},
		}},
	}}, m.Deliver()))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "drop", Functions: []string{"drop"}},
		{Name: "dummy"},
	}, m.Deliver()))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "drop", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, m.Deliver()))
	return m
}

// Deliver returns the option that hands a publication to the dataplane's
// workers.
func (m *published) Deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Dataplane.Deliver)
}

// Generation returns the number of the published generation.
func (m *published) Generation() uint64 {
	return m.Instance.Cp.CpConfigGen.Get().Gen
}

// publishedModules returns the module configurations the pinned
// generation publishes.
func publishedModules(t *testing.T, instance *zone.Instance) []zone.Module {
	t.Helper()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	return generation.Modules()
}

// Test_Storage_ReadsPublishedTopology verifies that the native readers
// report the workers, module types, published configurations and agents
// of the topology an agent published.
func Test_Storage_ReadsPublishedTopology(t *testing.T) {
	memory := newPublished(t)
	for worker := range 2 {
		_, err := memory.Dataplane.Round(worker, 0)
		require.NoError(t, err)
	}
	native := memory.Instance

	cases := []struct {
		name  string
		check func(t *testing.T)
	}{
		{"numa node", func(t *testing.T) {
			// The harness runs its one instance on the first node.
			require.Zero(t, native.Dp.NumaIdx)
		}},
		{"workers", func(t *testing.T) {
			got, err := native.Workers()
			require.NoError(t, err)
			require.Len(t, got, 2)
			for idx, worker := range got {
				// The harness pins each worker to the core of its
				// index with the dataplane burst size, and each
				// worker polls its own queue of the one device.
				require.Equal(t, zone.Worker{
					Index:       uint64(idx),
					CoreID:      uint32(idx),
					RxBurstSize: 32,
					Generation:  memory.Generation(),
					Assignments: []zone.Assignment{{DeviceID: 0, QueueID: uint32(idx), Weight: 1}},
				}, worker)
			}
		}},
		{"dataplane module types", func(t *testing.T) {
			var got []string
			for _, module := range native.DataplaneModules() {
				got = append(got, module.Name)
			}
			require.Equal(t, []string{"blackhole"}, got)
		}},
		{"published module configurations", func(t *testing.T) {
			require.ElementsMatch(t, []zone.Module{
				{Type: "blackhole", Name: "first", Agent: "native-demo"},
				{Type: "blackhole", Name: "second", Agent: "native-demo"},
			}, publishedModules(t, native))
		}},
		{"agents", func(t *testing.T) {
			agents := native.Agents()
			require.Len(t, agents, 1)
			agents[0].LoadedEntityCount = 0
			require.Equal(t, zone.Agent{
				Name:        "native-demo",
				Pid:         int32(os.Getpid()),
				MemoryLimit: uint64(agentLimit),
				Generation:  memory.AttachedAt,
				Instances: []zone.AgentInstance{{
					Pid:         int32(os.Getpid()),
					MemoryLimit: uint64(agentLimit),
					Generation:  memory.AttachedAt,
					FreeBytes:   uint64(shmalloc.FreeSize(&memory.Owner.Agent.BlockAllocator)),
				}},
			}, agents[0])
		}},
		{"loaded entity count", func(t *testing.T) {
			agents := native.Agents()
			require.Len(t, agents, 1)
			// The two module configurations and the device.
			require.Equal(t, uint64(3), agents[0].LoadedEntityCount)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.check)
	}
}

// agentNamed returns the agent of the name the instance lists.
func agentNamed(t *testing.T, instance *zone.Instance, name string) zone.Agent {
	t.Helper()
	for _, entry := range instance.Agents() {
		if entry.Name == name {
			return entry
		}
	}
	require.Fail(t, "no agent of that name", name)
	return zone.Agent{}
}

// Test_Instance_AgentsReportsAttachmentMemory verifies that a fresh
// agent reports its whole limit free less what it allocated.
func Test_Instance_AgentsReportsAttachmentMemory(t *testing.T) {
	memory := newPublished(t)
	fresh, err := agent.Attach(memory.Instance, "fresh", uint64(agentLimit))
	require.NoError(t, err)
	const used = 4096
	require.NotNil(t, shmalloc.ContextAlloc(&fresh.Agent.MemoryContext, used))

	require.Equal(t, []zone.AgentInstance{{
		Pid:         int32(os.Getpid()),
		MemoryLimit: uint64(agentLimit),
		Generation:  memory.Generation(),
		FreeBytes:   uint64(agentLimit) - used,
	}}, agentNamed(t, memory.Instance, "fresh").Instances)
}

// Test_Instance_AgentsListsSupersededAttachments verifies that an agent
// attached again under its name lists the earlier one, which still holds
// configurations, as a superseded attachment with its own memory, after
// the latest one.
func Test_Instance_AgentsListsSupersededAttachments(t *testing.T) {
	memory := newPublished(t)
	_, err := agent.Attach(memory.Instance, "native-demo", uint64(2*agentLimit))
	require.NoError(t, err)
	earlierFree := uint64(shmalloc.FreeSize(&memory.Owner.Agent.BlockAllocator))
	require.Less(t, earlierFree, uint64(agentLimit), "the earlier agent holds its configurations")

	got := agentNamed(t, memory.Instance, "native-demo")

	require.Equal(t, 1, got.Superseded)
	require.Equal(t, []zone.AgentInstance{
		{
			Pid:         int32(os.Getpid()),
			MemoryLimit: uint64(2 * agentLimit),
			Generation:  memory.Generation(),
			FreeBytes:   uint64(2 * agentLimit),
		},
		{
			Pid:         int32(os.Getpid()),
			MemoryLimit: uint64(agentLimit),
			Generation:  memory.AttachedAt,
			FreeBytes:   earlierFree,
		},
	}, got.Instances)
}

// Test_Generation_ModulesSkipsDeleted verifies that a module configuration
// deleted after its publication is not reported by a later generation.
func Test_Generation_ModulesSkipsDeleted(t *testing.T) {
	memory := newPublished(t)
	require.NoError(t, cpconfig.DeleteModule(memory.Instance, "blackhole", "second", memory.Deliver()))

	modules := publishedModules(t, memory.Instance)
	require.Len(t, modules, 1)
	require.Equal(t, "first", modules[0].Name)
}

// readRace runs readers that repeat a read while writers write, and keeps
// the writers writing until a read ran wholly among their writes.
type readRace struct {
	// writing is set once a writer made its first write.
	writing atomic.Bool
	// raced is set once a read ran wholly among the writes, or failed.
	raced atomic.Bool
}

// Writes yields the index of each write a writer makes: count of them, then
// more until a read ran wholly among the writes.
//
// A failed read also lets the writer stop at its count.
func (m *readRace) Writes(count int) iter.Seq[int] {
	return func(yield func(int) bool) {
		for idx := 0; idx < count || !m.raced.Load(); idx++ {
			if !yield(idx) {
				return
			}
			m.writing.Store(true)
		}
	}
}

// Run starts readers repeating the read, starts the writers once every
// reader completed a read, and stops the readers once the writers return.
//
// A failed read or write fails the test, and so do writers none of which
// takes its writes from the race.
func (m *readRace) Run(t *testing.T, readers int, read func() error, write func(writers *errgroup.Group)) {
	t.Helper()
	var readGroup, writeGroup errgroup.Group
	var stop atomic.Bool
	ready := make(chan struct{}, readers)
	for range readers {
		readGroup.Go(func() error {
			signal := sync.OnceFunc(func() { ready <- struct{}{} })
			defer signal()
			for !stop.Load() {
				among := m.writing.Load()
				err := read()
				if among || err != nil {
					m.raced.Store(true)
				}
				if err != nil {
					return err
				}
				signal()
				// Reads back to back would keep the writers backing off
				// on the locks the reads take.
				runtime.Gosched()
			}
			return nil
		})
	}
	for range readers {
		<-ready
	}
	write(&writeGroup)
	written := writeGroup.Wait()
	stop.Store(true)

	require.NoError(t, written)
	require.NoError(t, readGroup.Wait())
	require.True(t, m.raced.Load(), "a read ran among the writes")
}

// The shape of the agent listing race: each writer supersedes the agent
// of its name again and again, and a grower attaches agents of new names,
// while readers list the agents.
const (
	listRaceReaders  = 2
	listRaceAttaches = 200
	listRaceGrowth   = 64
	// listGrowPrefix opens the names of the grower's agents.
	listGrowPrefix = "list-race-grow-"
	// listGrowLimit is the memory limit of the grower's agents.
	listGrowLimit = 64 * datasize.KB
)

// Test_Instance_Agents_RacesAttachments verifies that listing the agents
// under the agent lock alone stays whole while writers supersede the
// agents of their names and a grower's agents of new names grow the
// registry, each growth replacing its array.
//
// Each attach of a writer sweeps the drained predecessors, and every
// fourth one publishes a device that keeps its agent until a later
// publication replaces it. A listing that slipped onto a swept agent or
// a replaced array shows up as a crash, a sanitizer report or a torn
// entry; after the race every grower's agent is listed and no agent of a
// writer keeps more than the predecessor its published device holds.
func Test_Instance_Agents_RacesAttachments(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(64 * datasize.MB),
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
	})
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	names := []string{"list-race-a", "list-race-b"}
	for _, name := range names {
		_, err := agent.Attach(instance, name, uint64(agentLimit))
		require.NoError(t, err)
	}
	read := func() error {
		listed := instance.Agents()
		writers := 0
		for _, entry := range listed {
			limit := uint64(listGrowLimit)
			if slices.Contains(names, entry.Name) {
				limit = uint64(agentLimit)
				writers++
			} else if !strings.HasPrefix(entry.Name, listGrowPrefix) {
				return fmt.Errorf("the listing holds a torn agent %+v", entry)
			}
			for _, attachment := range entry.Instances {
				if attachment.MemoryLimit != limit || attachment.Pid != int32(os.Getpid()) {
					return fmt.Errorf("the listing holds a torn attachment %+v of agent %q", attachment, entry.Name)
				}
			}
		}
		if writers != len(names) {
			return fmt.Errorf("the listing holds %d of the writers' %d agents", writers, len(names))
		}
		return nil
	}

	var race readRace
	race.Run(t, listRaceReaders, read, func(writers *errgroup.Group) {
		for _, name := range names {
			writers.Go(func() error {
				for idx := range race.Writes(listRaceAttaches) {
					owner, err := agent.Attach(instance, name, uint64(agentLimit))
					if err != nil {
						return err
					}
					if idx%4 != 0 {
						continue
					}
					device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{Name: "race-dev-" + name})
					if err != nil {
						return err
					}
					if err := cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver); err != nil {
						return err
					}
				}
				return nil
			})
		}
		writers.Go(func() error {
			for idx := range listRaceGrowth {
				if _, err := agent.Attach(instance, fmt.Sprintf("%s%02d", listGrowPrefix, idx), uint64(listGrowLimit)); err != nil {
					return err
				}
			}
			return nil
		})
	})

	require.Len(t, instance.Agents(), len(names)+listRaceGrowth, "every agent is listed")
	for _, name := range names {
		require.LessOrEqual(t, agentNamed(t, instance, name).Superseded, 1, "agent %q keeps no drained predecessor", name)
	}
}
