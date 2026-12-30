package replay_test

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
	fwstatemapfb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapfb/v1"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// The sizes of the zones of the harness.
const (
	// dpMemory holds the dataplane's own structures.
	dpMemory = 64 << 20
	// cpOverhead covers what the control plane zone holds outside the
	// agent arenas: the execution contexts, the counter storage and the
	// configuration generations.
	cpOverhead = 512 << 20
	// defaultAgentSize is the arena of an agent nothing else sizes.
	defaultAgentSize = 256 << 20
	// deviceAgentSize caps the arena of a device control plane.
	deviceAgentSize = 64 << 20
	// minimumAgentSize is what an agent takes however small the zone is.
	minimumAgentSize = 64 << 20
)

// ringAgent is the agent the rings of a capture are served under: the
// packet dump hosts their service in production.
const ringAgent = "pdump"

// harnessPlan is what the shared memory of the harness holds.
type harnessPlan struct {
	// Ports are the names of the topology ports.
	Ports []string
	// Loaders are the names the harness loads the module types under.
	Loaders []string
	// Adapters names the device control plane services to start.
	Adapters []string
	// Objects are the object types loaded.
	Objects []string
	// Rings says the module types link rings, which the replay serves.
	Rings bool
	// NexthopCountersDisabled has the route service leave the counters of
	// its nexthops out, as the captured gateway did.
	NexthopCountersDisabled bool
	// Serviced are the module and device types whose control plane runs
	// in this process.
	Serviced []string
	// Agents is the arena size per agent name.
	Agents map[string]uint64
	// CpMemory is the size of the control plane zone.
	CPMemory uint64
	// Notes say what the plan had to leave out.
	Notes []string
}

// planHarness derives the shared memory of the harness from a snapshot,
// with the ports added on the command line.
//
// The ports of the harness are the backed devices of the capture, in the
// order of the registry: the dataplane creates a plain device per port,
// named as the port, and the bootstrap generation of the harness does the
// same. The replay creates every other device of the capture from its
// config, and two devices may not share a name. A device that no port
// backs drops what its output pipelines finish, as it does in the
// dataplane: its traffic leaves through a port that a forward rule names.
func planHarness(
	snapshot *yanetsnap.Snapshot,
	extraPorts []string,
	cpMemoryLimit uint64,
) harnessPlan {
	instance := snapshot.Instance
	infos := slices.Collect(instance.AllDevices())
	slices.SortFunc(infos, func(left, right ynfb.DeviceInfo) int {
		return cmp.Compare(left.Index(), right.Index())
	})
	var ports, moduleTypes, adapters []string
	for _, info := range infos {
		deviceType, name := string(info.Type()), string(info.Name())
		if deviceType == "plain" && !info.Logical() && !slices.Contains(ports, name) {
			ports = append(ports, name)
		}
		if !slices.Contains(adapters, deviceType) {
			adapters = append(adapters, deviceType)
		}
	}
	for _, port := range extraPorts {
		if !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	for module := range instance.AllDpModules() {
		moduleTypes = append(moduleTypes, string(module.Name()))
	}
	// The module types say which objects their configs can link. A map
	// the capture holds brings the object type of its kind, and a ring is
	// replayed with or without the packet dump that consumes it.
	objects := objectsOf(moduleTypes)
	for _, captured := range snapshot.Maps {
		objects = withObject(objects, mapObjectType(captured.Kind))
	}
	if len(snapshot.Rings) > 0 {
		objects = withObject(objects, "ring")
	}
	plan := makePlan(ports, moduleTypes, adapters, objects, func(objectType string) uint64 {
		return agentLimit(instance, objectType)
	}, cpMemoryLimit)
	plan.NexthopCountersDisabled = capturedWithoutNexthopCounters(snapshot)
	if plan.NexthopCountersDisabled {
		plan.Notes = append(plan.Notes,
			"the capture holds routes with no counter to a nexthop: the replay serves them with the counters of nexthops turned off")
	}
	return plan
}

// capturedWithoutNexthopCounters reports whether the capture says the
// gateway served its routes with the counters of their nexthops turned
// off. A read returns the name a nexthop was published with, and a gateway
// that counts fills every empty name in before it publishes: a nexthop
// without one was published by a gateway that does not count. A capture
// that holds no nexthop, or one with a name, leaves the counters on, which
// is the choice of the module by default.
func capturedWithoutNexthopCounters(snapshot *yanetsnap.Snapshot) bool {
	nexthops := 0
	for _, config := range snapshot.Configs {
		if config.Type != "route" {
			continue
		}
		routes, ok := config.Binary.(yanetsnap.RouteConfig)
		if !ok {
			continue
		}
		var entry routefb.FIBEntry
		var nexthop routefb.FIBNexthop
		for idx := range routes.Request.EntriesLength() {
			routes.Request.Entries(&entry, idx)
			for member := range entry.NexthopsLength() {
				entry.Nexthops(&nexthop, member)
				if len(nexthop.Counter()) != 0 {
					return false
				}
				nexthops++
			}
		}
	}
	return nexthops > 0
}

// mapObjectType is the type the dataplane publishes a map of the kind as.
func mapObjectType(kind fwstatemapfb.Kind) string {
	switch kind {
	case fwstatemapfb.KindV6:
		return fwstatemapshm.KindV6.ObjectType()
	case fwstatemapfb.KindNAT64:
		return fwstatemapshm.KindNAT64.ObjectType()
	}
	return fwstatemapshm.KindV4.ObjectType()
}

// withObject adds an object type to a list unless it is there already.
func withObject(objects []string, objectType string) []string {
	if slices.Contains(objects, objectType) {
		return objects
	}
	return append(objects, objectType)
}

// makePlan assembles what the harness holds from the ports, the module
// types, the device types and the object types asked for.
//
// An agent takes the arena the function sizes it with, or a default; the
// zone is capped at cpMemoryLimit when that is not zero, which scales
// every arena down together.
func makePlan(
	ports, moduleTypes, adapters, objects []string,
	agentSize func(objectType string) uint64,
	cpMemoryLimit uint64,
) harnessPlan {
	plan := harnessPlan{Agents: map[string]uint64{}}

	if len(ports) == 0 {
		ports = []string{"port0"}
		plan.Notes = append(plan.Notes, "no port is named, so the topology is port0 alone")
	}
	plan.Ports = slices.Clone(ports)

	// The loader of a module is named after its constructor, which spells
	// a hyphen of the registry name as an underscore.
	for _, moduleType := range moduleTypes {
		plan.Loaders = append(plan.Loaders, loaderName(moduleType))
		// Both firewall modules share one service and agent.
		if moduleType == "fwstate-receive" {
			if slices.Contains(moduleTypes, "fwstate") {
				continue
			}
			moduleType = "fwstate"
		}
		if inProcessType(moduleType) {
			plan.Serviced = append(plan.Serviced, moduleType)
		} else {
			plan.Notes = append(plan.Notes, fmt.Sprintf(
				"module type %s has no control plane in this tool: its configs are not replayed", moduleType,
			))
		}
	}
	plan.Objects = slices.Clone(objects)
	plan.Rings = slices.Contains(objects, "ring")

	// Every topology port needs the plain device service. The comparison
	// reports missing devices for any unsupported service.
	if !slices.Contains(adapters, "plain") {
		adapters = append([]string{"plain"}, adapters...)
	}
	for _, adapter := range adapters {
		if adapter != "plain" {
			plan.Notes = append(plan.Notes, fmt.Sprintf(
				"device type %s has no control plane in this tool: its devices are not replayed", adapter,
			))
			continue
		}
		plan.Adapters = append(plan.Adapters, adapter)
	}
	plan.Serviced = append(plan.Serviced, plan.Adapters...)

	total := uint64(cpOverhead)
	reserve := func(objectType string) {
		size := agentSize(objectType)
		if size == 0 {
			size = defaultAgentSize
		}
		if slices.Contains(plan.Adapters, objectType) {
			size = min(size, deviceAgentSize)
		}
		plan.Agents[objectType] = size
		total += size
	}
	for _, objectType := range plan.Serviced {
		reserve(objectType)
	}
	if plan.Rings {
		reserve(ringAgent)
	}
	plan.CPMemory = total
	if cpMemoryLimit > 0 && cpMemoryLimit < total {
		available := max(cpMemoryLimit, cpOverhead) - cpOverhead
		scale := float64(available) / float64(total-cpOverhead)
		for objectType, size := range plan.Agents {
			plan.Agents[objectType] = max(uint64(float64(size)*scale), minimumAgentSize)
		}
		plan.CPMemory = cpMemoryLimit
		plan.Notes = append(plan.Notes, fmt.Sprintf(
			"agent arenas scaled by %.2f to fit a control plane zone of %s",
			scale, byteSize(cpMemoryLimit),
		))
	}
	return plan
}

// loaderName is the name the harness loads a module type under.
func loaderName(moduleType string) string {
	switch moduleType {
	case "fwstate-receive":
		return "fwstate_receive"
	case "route-mpls":
		return "route_mpls"
	}
	return moduleType
}

// objectsOf lists the object types the configs of the module types link.
func objectsOf(moduleTypes []string) []string {
	has := func(moduleType string) bool { return slices.Contains(moduleTypes, moduleType) }
	var objects []string
	if has("acl") || has("fwstate") || has("fwstate-receive") {
		objects = append(objects, mapObjectType(fwstatemapfb.KindV4), mapObjectType(fwstatemapfb.KindV6))
	}
	if has("route") {
		objects = append(objects, "route_fib")
	}
	if has("nat64") {
		objects = append(objects, "nat64state_map")
	}
	if has("pdump") {
		objects = append(objects, "ring")
	}
	if has("l3b") {
		objects = append(objects, "l3b_session_table", "l3b_virtual_service")
	}
	return objects
}

// agentLimit is the arena the captured instance gave an agent.
func agentLimit(instance *ynfb.InstanceInfo, name string) uint64 {
	for agent := range instance.AllAgents() {
		if string(agent.Name()) != name {
			continue
		}
		limit := uint64(0)
		for agentInstance := range agent.AllInstances() {
			limit = max(limit, agentInstance.MemoryLimit())
		}
		return limit
	}
	return 0
}

// startDataplane creates the dataplane the plan describes, owned by the
// test: it goes when the test ends.
func startDataplane(tb testing.TB, plan harnessPlan) *nativetest.Dataplane {
	tb.Helper()
	return nativetest.NewDataplane(tb, nativetest.Config{
		CPMemory:    plan.CPMemory,
		DPMemory:    dpMemory,
		Workers:     1,
		Devices:     plan.Ports,
		Modules:     plan.Loaders,
		ObjectTypes: plan.Objects,
	})
}

// devices reads the device registry of the published generation in the
// order of the registry.
func devices(dataplane *nativetest.Dataplane) ([]zone.Device, error) {
	pinned, err := dataplane.Instance().Pin()
	if err != nil {
		return nil, fmt.Errorf("pin the published generation: %w", err)
	}
	defer pinned.Release()
	registry := pinned.Devices()
	sort.SliceStable(registry, func(left, right int) bool {
		return registry[left].Index < registry[right].Index
	})
	return registry, nil
}

// describeIngress lists the devices of the replayed configuration.
func describeIngress(registry []zone.Device, output io.Writer) {
	fmt.Fprintf(output, "devices of the replayed configuration (%d):\n", len(registry))
	for _, device := range registry {
		fmt.Fprintf(output, "  %d\t%s/%s\tin [%s] out [%s]\n",
			device.Index, device.Type, device.Name,
			describeBindings(device.Input), describeBindings(device.Output),
		)
	}
}

func describeBindings(pipelines []zone.DevicePipeline) string {
	names := make([]string, 0, len(pipelines))
	for _, pipeline := range pipelines {
		names = append(names, fmt.Sprintf("%s:%d", pipeline.Name, pipeline.Weight))
	}
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ", ")
}

// describeAgents lists the agents of a plan with their arenas.
func describeAgents(plan harnessPlan) string {
	names := sortedKeys(plan.Agents)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s %s", name, byteSize(plan.Agents[name])))
	}
	return strings.Join(parts, ", ")
}
