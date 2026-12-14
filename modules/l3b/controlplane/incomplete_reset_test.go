//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"crypto/sha256"
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3BModule_IncompleteReset verifies that missing contributors prevent
// a partial reset without interrupting traffic or independent accounting.
func Test_L3BModule_IncompleteReset(t *testing.T) {
	t.Run("last worker missing service storage", func(t *testing.T) { checkIncompleteReset(t, 1, "") })
	for worker := range 2 {
		for _, metric := range []string{"rx", "tx", "drop"} {
			t.Run(fmt.Sprintf("worker %d missing %s", worker, metric), func(t *testing.T) {
				checkIncompleteReset(t, worker, metric)
			})
		}
	}
}

// Worker zero processes a packet with one contributor disconnected.
func checkIncompleteReset(t *testing.T, disconnected int, metric string) {
	t.Helper()
	loseStorage := metric == ""
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	var publisher *l3b.ModulePublisher
	bindings := &pb.BindingList{}
	if loseStorage {
		domain, err := objectshm.ClockDomain()
		require.NoError(t, err)
		publisher, err = l3b.NewHealthPublisher(owner, []l3b.HealthAssignment{{
			ID:          "vs",
			VS:          "vs",
			Username:    "checker",
			Revision:    "revision",
			ClockDomain: domain,
			LeaseMs:     30000,
			Checks:      []l3b.HealthCheck{{Address: "192.0.2.1", ID: "probe", Retries: new(uint8(0)), MaxAgeMs: 30000}},
		}}, delivery)
		require.NoError(t, err)
		bindings.Members = []*pb.ObjectRef{incompleteResetService(t, publisher)}
	} else {
		publisher = l3b.NewModulePublisher(owner, delivery)
	}
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "test"})
	require.NoError(t, err)
	created, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: bindings},
		Permit: grant.Permit,
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	require.Len(t, frame, 60)
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
	require.Len(t, roots, 2)
	positions, known := cpconfig.ModulePositions(generation, "l3b", "test")
	require.True(t, known)
	require.Len(t, positions, 1)
	key := fmt.Sprintf("vs-%x", sha256.Sum256([]byte("vs")))
	var storages [2]*layout.CounterStorage
	for worker := range roots {
		root := roots[worker].Get()
		require.NotNil(t, root)
		if loseStorage {
			storages[worker] = cpconfig.LookupObjectStorage(root, objectshm.VirtualServiceObjectType, key)
		} else {
			item := cpconfig.LookupModuleStorage(root, positions[0])
			require.NotNil(t, item)
			storages[worker] = item.Storage.Get()
		}
		require.NotNil(t, storages[worker])
	}
	type cell = [layout.CounterManagedWords]uint64
	type pair = [2]uint64
	require.GreaterOrEqual(t, int(layout.CounterManagedWords), 6)
	lookup := func(worker int, metric string) *cell {
		t.Helper()
		storage := storages[worker]
		registry := storage.Registry.Get()
		require.NotNil(t, registry)
		index := cpconfig.LookupCounter(registry, metric)
		require.Less(t, index, registry.Count)
		entry := registry.Counter(index)
		require.EqualValues(t, 2, entry.Size)
		require.NotZero(t, entry.Flags&uint32(layout.CounterManagedPair))
		handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
		address := handles[index].Get()
		require.NotNil(t, address)
		return (*cell)(unsafe.Pointer(address))
	}
	// All modeled frames were 256 bytes except one of 255. The service
	// history predates this module path and the first healthy destination.
	const packets uint64 = 1 << 56
	const half uint64 = 1 << 63
	maximum := pair{packets, math.MaxUint64}
	seed := func(worker int, metric string, value pair) {
		t.Helper()
		words := lookup(worker, metric)
		require.Zero(t, *words)
		atomic.StoreUint64(&words[0], value[0])
		atomic.StoreUint64(&words[1], value[1])
	}
	metrics := []string{"rx", "tx", "drop"}
	if loseStorage {
		metrics = objectshm.ServiceMetrics()
		seed(0, "incoming", maximum)
		seed(0, "drop", maximum)
		seed(0, "ring_empty", maximum)
	} else {
		for worker, reason := range []string{"no_match", "unsupported_protocol"} {
			for _, metric := range []string{"rx", "drop", reason} {
				seed(worker, metric, pair{packets / 2, half - uint64(worker)})
			}
		}
	}
	// Keep resolved addresses even while a registry entry is disconnected.
	// A writer may invalidate its sequence without changing the period.
	snapshot := func(words *cell) [5]uint64 {
		var result [5]uint64
		for idx, word := range [...]int{0, 1, 3, 4, 5} {
			result[idx] = atomic.LoadUint64(&words[word])
		}
		return result
	}
	addresses := map[string]*cell{}
	before := map[string][5]uint64{}
	for worker := range storages {
		for _, metric := range metrics {
			label := fmt.Sprintf("worker %d %s", worker, metric)
			addresses[label] = lookup(worker, metric)
			before[label] = snapshot(addresses[label])
		}
	}
	checkMemory := func() {
		t.Helper()
		for label, words := range addresses {
			assert.Equal(t, before[label], snapshot(words), label)
		}
	}
	readModule := func() []*pb.CounterGroup {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, created.Accepted.Token, page.AcceptedToken)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.Adoption)
		require.Len(t, page.Groups, 2+len(bindings.Members))
		require.Equal(t, "module", string(page.Groups[0].SemanticId))
		require.Equal(t, "module:reasons", string(page.Groups[1].SemanticId))
		for _, group := range page.Groups {
			require.Equal(t, page.TargetPublication, group.Provenance)
		}
		return page.Groups
	}
	readService := func() []*pb.CounterGroup {
		t.Helper()
		response, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: "vs"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, proto.Equal(bindings.Members[0], page.Vs))
		require.Len(t, page.Groups, 2)
		require.Equal(t, "vs", string(page.Groups[0].SemanticId))
		for _, group := range page.Groups {
			require.Equal(t, page.VsState.Publication, group.Provenance)
		}
		return page.Groups
	}
	available := func(group *pb.CounterGroup, expected map[string]pair) {
		t.Helper()
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
		require.NotEmpty(t, group.AccumulationId)
		for _, value := range group.Values {
			want := expected[value.Metric]
			require.Equal(t, &want[0], value.Packets, value.Metric)
			require.Equal(t, &want[1], value.Bytes, value.Metric)
			delete(expected, value.Metric)
		}
		require.Empty(t, expected)
	}
	missing := func(group *pb.CounterGroup) {
		t.Helper()
		assert.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability, "%s", group.SemanticId)
		assert.Empty(t, group.AccumulationId)
		assert.Empty(t, group.Values)
	}
	// With no intervening traffic, a second read must not revive stale totals.
	readRestored := func(read func() []*pb.CounterGroup) []*pb.CounterGroup {
		t.Helper()
		first := read()
		missing(first[0])
		checkMemory()
		second := read()
		missing(second[0])
		checkMemory()
		for idx := range first {
			assert.True(t, proto.Equal(first[idx], second[idx]), "changed on reread: %s", first[idx].SemanticId)
		}
		return second
	}
	module := readModule()
	if loseStorage {
		service := readService()
		available(service[0], map[string]pair{"incoming": maximum, "drop": maximum, "ring_empty": maximum})
		available(service[1], map[string]pair{"forwarded": {}})
		available(module[0], map[string]pair{"rx": {}, "tx": {}, "drop": {}})
		available(module[1], map[string]pair{"no_match": {}})
		available(module[2], map[string]pair{"replied": {}})
		registered := roots[1].Get().CounterStorageRegistry.Get()
		items := unsafe.Slice(registered.Items.Get(), registered.Count)
		var last *layout.CpCounterStorage
		for idx := range items {
			if items[idx].Storage.Get() == storages[1] {
				require.Nil(t, last)
				last = &items[idx]
			}
		}
		require.NotNil(t, last)
		var after []*pb.CounterGroup
		func() {
			defer last.Storage.Set(storages[1])
			last.Storage.Set(nil)
			require.Nil(t, cpconfig.LookupObjectStorage(roots[1].Get(), objectshm.VirtualServiceObjectType, key))
			result, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			checkMemory()
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			require.Len(t, result.Output[0], 80)
			require.Equal(t, []byte{192, 0, 2, 1}, result.Output[0][30:34])
			for _, group := range readService() {
				missing(group)
			}
			after = readModule()
			available(after[0], map[string]pair{"rx": {1, 60}, "tx": {1, 80}, "drop": {}})
			require.Equal(t, module[0].AccumulationId, after[0].AccumulationId)
			require.True(t, proto.Equal(module[1], after[1]))
			require.True(t, proto.Equal(module[2], after[2]))
		}()
		// Reconnecting storage cannot justify a stale total. A separately
		// proven output must include the complete encapsulated frame.
		require.Same(t, storages[1], cpconfig.LookupObjectStorage(roots[1].Get(), objectshm.VirtualServiceObjectType, key))
		checkMemory()
		restored := readRestored(readService)
		for idx, group := range readModule() {
			assert.True(t, proto.Equal(after[idx], group), "changed after restore: %s", group.SemanticId)
		}
		if restored[1].Availability == pb.Availability_AVAILABILITY_AVAILABLE {
			available(restored[1], map[string]pair{"incoming": {1, 60}, "forwarded": {1, 80}})
			require.Equal(t, service[1].AccumulationId, restored[1].AccumulationId)
		} else {
			missing(restored[1])
		}
		return
	}
	available(module[0], map[string]pair{"rx": maximum, "drop": maximum, "tx": {}})
	reasons := func(misses uint64) map[string]pair {
		return map[string]pair{
			"no_match":             {packets/2 + misses, half + misses*60},
			"unsupported_protocol": {packets / 2, half - 1},
		}
	}
	available(module[1], reasons(0))
	registry := storages[disconnected].Registry.Get()
	handles := unsafe.Slice(storages[disconnected].CounterValueHandles.Get(), registry.Count)
	index := cpconfig.LookupCounter(registry, metric)
	require.Less(t, index, registry.Count)
	handle := &handles[index]
	output := handle.Get()
	require.NotNil(t, output)
	func() {
		defer handle.Set(output)
		handle.Set(nil)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		checkMemory()
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{frame}, result.Drop)
		after := readModule()
		missing(after[0])
		available(after[1], reasons(1))
		require.Equal(t, module[1].AccumulationId, after[1].AccumulationId)
	}()
	require.Same(t, output, handle.Get())
	checkMemory()
	restored := readRestored(readModule)
	available(restored[1], reasons(1))
	require.Equal(t, module[1].AccumulationId, restored[1].AccumulationId)
}

// incompleteResetService configures one healthy IPv4 destination without
// session writes so that a successful handoff has a known output length.
func incompleteResetService(t *testing.T, publisher *l3b.ModulePublisher) *pb.ObjectRef {
	t.Helper()
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	service := &pb.VirtualService{
		Name:            "vs",
		Parent:          &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation},
		Key:             &pb.VsKey{Vip: []byte{192, 0, 2, 20}, Port: new(uint32(80))},
		Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(),
		Ops:             new(true),
		MaxSessionSlots: new(uint32(1024)),
		SourceBaseIpv4:  []byte{192, 0, 2, 30},
		Reals:           &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}}}},
	}
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	reference := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	status, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: service.Name})
	require.NoError(t, err)
	require.Len(t, status.Page.Reals, 1)
	real := status.Page.Reals[0].Real
	_, err = publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
		Name:          service.Name,
		ExpectedToken: created.Accepted.Token,
		Targets:       []*pb.SetState{{Real: real, Enabled: new(true)}},
	})
	require.NoError(t, err)
	checker := l3b.ResolvedIdentity{Username: "checker", AuthMethod: l3b.AuthMethodX509}
	open := &pb.OpenHealthStreamRequest{AssignmentId: []byte(service.Name), ActivationId: status.Page.VsState.HealthActivationId}
	stream, err := publisher.OpenHealthStream(ctx, checker, open)
	require.NoError(t, err)
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	_, err = publisher.SubmitHealthView(ctx, checker, &pb.SubmitHealthViewRequest{
		Context: &pb.HealthContext{AssignmentId: open.AssignmentId, ActivationId: open.ActivationId, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("revision")},
		Checks:  []*pb.CheckerEvidence{{Vs: reference, Real: real, CheckerId: []byte("probe"), ProbeId: []byte("first"), Success: new(true), ProbeStartedMs: now, ProbeCompletedMs: now}},
	})
	require.NoError(t, err)
	return reference
}
