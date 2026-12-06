package builtin_test

import (
	"context"
	"fmt"
	"maps"
	"math"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// The gateway picks the services that report port metrics out of the ones
// it hosts by their method set alone, so a rename on either side would
// drop the port counters from that snapshot unnoticed.
var _ = gateway.NewPortMetricsService((*builtin.Counters)(nil))

// newCountersHarness returns an idle helper dataplane with seeded pool gauges.
func newCountersHarness(t *testing.T, workers int) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: 1 << 25,
		DPMemory: 1 << 20,
		Workers:  workers,
	})
}

// setWorkerCounter writes a named counter while the helper is idle.
func setWorkerCounter(t *testing.T, instance *zone.Instance, worker int, name string, values ...uint64) {
	t.Helper()
	registry := &instance.Dp.WorkerCounters
	names := unsafe.Slice(registry.Names.Get(), registry.Count)
	storages := unsafe.Slice(instance.Dp.WorkerCounterStorages.Get(), instance.Dp.WorkerCount)
	handles := unsafe.Slice(storages[worker].Get().CounterValueHandles.Get(), registry.Count)
	for idx := range names {
		if shm.Equal(names[idx].Name[:], name) {
			require.Equal(t, names[idx].Size, uint64(len(values)))
			copy(unsafe.Slice((*uint64)(unsafe.Pointer(handles[idx].Get())), len(values)), values)
			return
		}
	}
	t.Fatalf("worker counter %q not found", name)
}

// metricByExactLabels finds the metric carrying exactly the given name
// and label set — same names, same values, nothing extra — so a series
// with renamed or dropped labels cannot slip through a subset match.
func metricByExactLabels(
	t *testing.T,
	metrics []*commonpb.Metric,
	name string,
	want map[string]string,
) *commonpb.Metric {
	t.Helper()

	for _, metric := range metrics {
		if metric.GetName() != name {
			continue
		}

		got := make(map[string]string, len(metric.GetLabels()))
		for _, label := range metric.GetLabels() {
			got[label.GetName()] = label.GetValue()
		}
		if maps.Equal(got, want) {
			return metric
		}
	}

	return nil
}

// Test_Counters_WorkersReportsPoolGauges verifies that the worker snapshot
// carries each worker's pool occupancy as a presence-bearing field with
// the values the dataplane published.
func Test_Counters_WorkersReportsPoolGauges(t *testing.T) {
	harness := newCountersHarness(t, 2)

	svc := builtin.NewCounters(harness.Instance())

	response, err := svc.Workers(t.Context(), &ynpb.WorkerCountersRequest{})

	require.NoError(t, err)
	require.Len(t, response.GetWorkers(), 2)
	for _, worker := range response.GetWorkers() {
		require.NotNil(
			t,
			worker.GetRxMempool(),
			"worker %d pool must be present",
			worker.GetWorkerIdx(),
		)
		require.Equal(t, uint32(1024), worker.GetRxMempool().GetCapacity())
		require.Equal(t, uint32(1024), worker.GetRxMempool().GetAvailable())
	}
}

// Test_Counters_CollectEmitsPoolGauges verifies that the metrics snapshot
// publishes one capacity and one availability gauge per worker with the
// exact instance-and-worker identity in the labels — both workers, so a
// hardcoded identity fails — while the long-standing worker counters
// keep their original label set.
func Test_Counters_CollectEmitsPoolGauges(t *testing.T) {
	harness := newCountersHarness(t, 2)

	svc := builtin.NewCounters(harness.Instance())

	metrics := svc.Collect()

	// Worker identity (core and queue equal the worker index in the
	// harness), so the two expected label sets differ per worker.
	identity := []map[string]string{
		{
			"instance_id": "0",
			"worker_idx":  "0",
			"core_id":     "0",
			"device_id":   "0",
			"queue_id":    "0",
		},
		{
			"instance_id": "0",
			"worker_idx":  "1",
			"core_id":     "1",
			"device_id":   "0",
			"queue_id":    "1",
		},
	}
	for _, labels := range identity {
		capacity := metricByExactLabels(t, metrics, "worker_rx_mempool_capacity", labels)
		require.NotNil(
			t,
			capacity,
			"capacity gauge with exactly the labels %v is missing",
			labels,
		)
		require.Equal(t, float64(1024), capacity.GetGauge())

		available := metricByExactLabels(t, metrics, "worker_rx_mempool_available", labels)
		require.NotNil(
			t,
			available,
			"availability gauge with exactly the labels %v is missing",
			labels,
		)
		require.Equal(t, float64(1024), available.GetGauge())
	}

	disposed := metricByExactLabels(t, metrics, "worker_disposed", map[string]string{
		"worker_idx": "1",
		"core_id":    "1",
		"device_id":  "0",
		"queue_id":   "1",
	})
	require.NotNil(t, disposed, "existing counters must keep their label set")
}

// Test_Counters_CollectEmitsChainedDrops verifies that the worker's chained
// ingress drop counter surfaces as its own series with the standard worker
// label set, keeping it out of the generic disposed bucket.
func Test_Counters_CollectEmitsChainedDrops(t *testing.T) {
	harness := newCountersHarness(t, 1)
	setWorkerCounter(t, harness.Instance(), 0, "rx_chained_drops", 7)

	svc := builtin.NewCounters(harness.Instance())

	metrics := svc.Collect()

	chained := metricByExactLabels(t, metrics, "worker_rx_chained_drops", map[string]string{
		"worker_idx": "0",
		"core_id":    "0",
		"device_id":  "0",
		"queue_id":   "0",
	})
	require.NotNil(t, chained, "the chained drops series is missing")
	require.Equal(t, uint64(7), chained.GetCounter())
}

// Test_Counters_WorkersRejectsInvalidPoolSnapshot verifies that a pool
// snapshot no healthy dataplane would publish fails the read naming the
// worker instead of rendering a plausible value.
func Test_Counters_WorkersRejectsInvalidPoolSnapshot(t *testing.T) {
	harness := newCountersHarness(t, 1)
	setWorkerCounter(t, harness.Instance(), 0, "rx_mempool_available", 5000)

	svc := builtin.NewCounters(harness.Instance())

	response, err := svc.Workers(t.Context(), &ynpb.WorkerCountersRequest{})

	require.Nil(t, response)
	require.Equal(t, codes.Internal, status.Code(err))
	require.Contains(t, err.Error(), "worker 0")
}

// Test_Counters_CollectOmitsWorkerFamilyOnInvalidPoolSnapshot verifies
// that an unpublishable pool snapshot removes the whole worker family
// from the metrics snapshot and logs a warning, rather than emitting
// zero-valued gauges or a partial family.
func Test_Counters_CollectOmitsWorkerFamilyOnInvalidPoolSnapshot(t *testing.T) {
	harness := newCountersHarness(t, 1)
	setWorkerCounter(t, harness.Instance(), 0, "rx_mempool_capacity", 0)

	core, logs := observer.New(zapcore.WarnLevel)
	svc := builtin.NewCounters(harness.Instance(), builtin.WithCountersLog(zap.New(core)))

	metrics := svc.Collect()

	for _, metric := range metrics {
		require.False(
			t,
			strings.HasPrefix(metric.GetName(), "worker_"),
			"%s must be absent from the snapshot",
			metric.GetName(),
		)
	}

	warnings := logs.FilterMessage("failed to collect worker counters")
	require.Equal(t, 1, warnings.Len(), "the family failure must be logged once")
}

// Test_Counters_ByTagsValidationReleasesPin verifies that invalid filters report
// InvalidArgument and never leave a generation reference behind.
func Test_Counters_ByTagsValidationReleasesPin(t *testing.T) {
	tooManyTags := make([]*ynpb.CounterTag, len(layout.CpCounterStorage{}.Tags)+1)
	for idx := range tooManyTags {
		tooManyTags[idx] = &ynpb.CounterTag{Key: fmt.Sprintf("key%d", idx)}
	}
	harness := newCountersHarness(t, 1)
	service := builtin.NewCounters(harness.Instance())
	cases := []struct {
		name    string
		request *ynpb.CountersByTagsRequest
	}{
		{"malformed glob after catch all", &ynpb.CountersByTagsRequest{Query: []string{"*", "["}}},
		{"NUL pattern", &ynpb.CountersByTagsRequest{Query: []string{"a\x00b"}}},
		{"overlong pattern", &ynpb.CountersByTagsRequest{Query: []string{strings.Repeat("x", 513)}}},
		{"too many patterns", &ynpb.CountersByTagsRequest{Query: make([]string, 65)}},
		{"too many tags", &ynpb.CountersByTagsRequest{Tags: tooManyTags}},
		{"duplicate tags", &ynpb.CountersByTagsRequest{Tags: []*ynpb.CounterTag{{Key: "kind"}, {Key: "kind"}}}},
		{"overlong tag", &ynpb.CountersByTagsRequest{Tags: []*ynpb.CounterTag{{Key: strings.Repeat("x", 80)}}}},
		{"NUL tag", &ynpb.CountersByTagsRequest{Tags: []*ynpb.CounterTag{{Value: "a\x00b"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response, err := requireReadReleasesPin(t, harness, func() (*ynpb.CountersByTagsResponse, error) {
				return service.ByTags(t.Context(), tc.request)
			})
			require.Nil(t, response)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			called := false
			_, err = xgrpc.ValidateUnaryInterceptor()(
				t.Context(), tc.request, nil,
				func(ctx context.Context, request any) (any, error) {
					called = true
					return service.ByTags(ctx, request.(*ynpb.CountersByTagsRequest))
				},
			)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.False(t, called, "invalid RPC must be rejected before pinning")
		})
	}
	response, err := requireReadReleasesPin(t, harness, func() (*ynpb.CountersByTagsResponse, error) {
		return service.ByTags(t.Context(), &ynpb.CountersByTagsRequest{})
	})
	require.NoError(t, err)
	require.Empty(t, response.Groups)
}

// Test_Counters_ByTagsRereadsValuesAndPublications verifies that filtered responses
// are owned snapshots, and successive requests observe traffic and republishing.
func Test_Counters_ByTagsRereadsValuesAndPublications(t *testing.T) {
	topology := newServiceTopology(t)
	harness := topology.Dataplane
	service := builtin.NewCounters(harness.Instance())
	request := &ynpb.CountersByTagsRequest{
		Tags:  []*ynpb.CounterTag{{Key: "kind", Value: "function"}, {Key: "function", Value: "live"}},
		Query: []string{"inp*t", "input"},
	}
	read := func() *ynpb.CountersByTagsResponse {
		response, err := requireReadReleasesPin(t, harness, func() (*ynpb.CountersByTagsResponse, error) {
			return service.ByTags(t.Context(), request)
		})
		require.NoError(t, err)
		return response
	}
	requireForwarding(t, topology, 1)
	first := read()
	require.Len(t, first.Groups, 1)
	require.Len(t, first.Groups[0].Counters, 1)
	require.Equal(t, "input", first.Groups[0].Counters[0].Name)
	require.Equal(t, uint64(1), first.Groups[0].Counters[0].Instances[0].Values[0])
	requireForwarding(t, topology, 2)
	require.Equal(t, uint64(2), read().Groups[0].Counters[0].Instances[0].Values[0])
	require.Equal(t, uint64(1), first.Groups[0].Counters[0].Instances[0].Values[0])
	_, err := topology.Pipeline.Update(t.Context(), &ynpb.UpdatePipelineRequest{
		Pipeline: &ynpb.Pipeline{Id: &commonpb.PipelineId{Name: "live"}},
	})
	require.NoError(t, err)
	require.Empty(t, read().Groups)
	require.Equal(t, "input", first.Groups[0].Counters[0].Name)
	require.Equal(t, uint64(1), first.Groups[0].Counters[0].Instances[0].Values[0])
}

// Test_Counters_ByTagsMarksOutdatedCounters verifies that a counter the
// running configuration no longer registers reaches the response marked
// outdated and still listed with the values it stopped at, while the
// ones it registers arrive unmarked and keep counting.
func Test_Counters_ByTagsMarksOutdatedCounters(t *testing.T) {
	topology := newServiceTopology(t)
	service := builtin.NewCounters(topology.Dataplane.Instance())
	request := &ynpb.CountersByTagsRequest{Tags: []*ynpb.CounterTag{
		{Key: "kind", Value: "module"}, {Key: "module_name", Value: "forward"},
	}}
	// ruleCounterRead is how a rule counter of the module reads: whether
	// outdated, and its values per worker in index order.
	type ruleCounterRead struct {
		outdated bool
		values   [][]uint64
	}
	// ruleCounters returns the rule counters listed, by name.
	ruleCounters := func() map[string]ruleCounterRead {
		response, err := requireReadReleasesPin(t, topology.Dataplane, func() (*ynpb.CountersByTagsResponse, error) {
			return service.ByTags(t.Context(), request)
		})
		require.NoError(t, err)
		require.Len(t, response.GetGroups(), 1)
		got := map[string]ruleCounterRead{}
		for _, counter := range response.GetGroups()[0].GetCounters() {
			switch counter.GetName() {
			case "forwarded", "rerouted":
				var values [][]uint64
				for _, instance := range counter.GetInstances() {
					values = append(values, instance.GetValues())
				}
				got[counter.GetName()] = ruleCounterRead{
					outdated: counter.GetOutdated(),
					values:   values,
				}
			}
		}
		return got
	}

	requireForwarding(t, topology, 1)
	before := ruleCounters()
	counted := before["forwarded"].values
	require.Len(
		t,
		counted,
		int(topology.Dataplane.Instance().Dp.WorkerCount),
		"the counter is listed with every worker's values",
	)
	require.Len(t, counted[0], 2, "a rule counter holds packets and bytes")
	require.Equal(t, uint64(1), counted[0][0], "worker 0 counted the frame")
	require.Positive(t, counted[0][1])
	require.Equal(t, map[string]ruleCounterRead{"forwarded": {values: counted}}, before)

	module, err := forwardshm.NewConfig(topology.Owner, "forward", []forwardshm.ForwardRule{{
		Target: "port1", Mode: forwardshm.ModeOut, Counter: "rerouted",
	}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(
		topology.Dataplane.Instance(),
		[]*layout.CpModule{module},
		cpconfig.WithDelivery(topology.Dataplane.Deliver),
	))
	requireForwarding(t, topology, 2)

	// The second frame counts into the new name only: the same frame
	// gives it the values the carried name stopped at.
	require.Equal(t, map[string]ruleCounterRead{
		"forwarded": {outdated: true, values: counted},
		"rerouted":  {values: counted},
	}, ruleCounters())
}

// Test_Counters_ByTagsReadFailureIsInternal verifies that an invalid publication
// fails as Internal without trying to traverse the out-of-zone generation.
func Test_Counters_ByTagsReadFailureIsInternal(t *testing.T) {
	harness := newCountersHarness(t, 1)
	instance := harness.Instance()
	published := instance.Cp.CpConfigGen.Get()
	other := nativetest.NewDataplane(t, nativetest.Config{})
	foreign := other.Instance().Cp.CpConfigGen.Get()
	instance.Cp.CpConfigGen.Set(foreign)
	defer instance.Cp.CpConfigGen.Set(published)
	response, err := builtin.NewCounters(instance).ByTags(t.Context(), &ynpb.CountersByTagsRequest{})
	require.Nil(t, response)
	require.Equal(t, codes.Internal, status.Code(err))
}

// Test_Counters_WorkerFieldsAndMetrics verifies that RPC fields, assignment
// labels and histogram buckets preserve fresh worker counter values.
func Test_Counters_WorkerFieldsAndMetrics(t *testing.T) {
	harness := newCountersHarness(t, 1)
	instance := harness.Instance()
	for name, values := range map[string][]uint64{
		"iterations": {10}, "rx": {11, 12}, "tx": {13, 14},
		"remote_rx": {15, 150}, "remote_tx": {16, 160},
		"local_tx_drops": {17}, "remote_tx_drops": {18},
		"rx_chained_drops": {19}, "disposed": {20},
		"rx_mempool_capacity": {100}, "rx_mempool_available": {40},
	} {
		setWorkerCounter(t, instance, 0, name, values...)
	}
	worker := instance.Dp.Workers.Get().Get()
	worker.CoreId = 7
	worker.Idx = 99
	original := worker.Assignments.Get()
	originalCount := worker.AssignmentCount
	assignmentBytes := 2 * unsafe.Sizeof(layout.DpWorkerAssignment{})
	allocation := shmalloc.ContextAlloc(&instance.Dp.MemoryContext, assignmentBytes)
	require.NotNil(t, allocation)
	assignments := unsafe.Slice((*layout.DpWorkerAssignment)(allocation), 2)
	assignments[0] = layout.DpWorkerAssignment{DeviceId: 3, QueueId: 4, Weight: 2}
	assignments[1] = layout.DpWorkerAssignment{DeviceId: 5, QueueId: 6, Weight: 9}
	worker.Assignments.Set(&assignments[0])
	worker.AssignmentCount = 2
	defer func() {
		worker.Assignments.Set(original)
		worker.AssignmentCount = originalCount
		shmalloc.ContextFree(&instance.Dp.MemoryContext, allocation, assignmentBytes)
	}()
	service := builtin.NewCounters(instance)
	response, err := service.Workers(t.Context(), &ynpb.WorkerCountersRequest{})
	require.NoError(t, err)
	require.Len(t, response.Workers, 1)
	want := &ynpb.WorkerCounter{
		WorkerIdx: 0, CoreId: 7, DeviceId: 3, QueueId: 4,
		MaxBurstSize: worker.RxBurstSize,
		RxBursts:     make([]uint64, worker.RxBurstSize+1),
		Iterations:   10, RxPackets: 11, RxBytes: 12, TxPackets: 13, TxBytes: 14,
		RemoteRxPackets: 15, RemoteTxPackets: 16,
		LocalTxDrops: 17, RemoteTxDrops: 18, RxChainedDrops: 19, Disposed: 20,
		RxMempool: &ynpb.WorkerRxMempool{Capacity: 100, Available: 40},
		Assignments: []*ynpb.WorkerAssignment{
			{DeviceId: 3, QueueId: 4, Weight: 2}, {DeviceId: 5, QueueId: 6, Weight: 9},
		},
	}
	require.True(t, proto.Equal(want, response.Workers[0]), "%v", response.Workers[0])
	burstValues := make([]uint64, worker.RxBurstSize+1)
	burstValues[0], burstValues[1] = 3, 5
	setWorkerCounter(t, instance, 0, "rx_bursts", burstValues...)
	metrics := service.Collect()
	labels := map[string]string{"worker_idx": "0", "core_id": "7", "assignments": "3/4,5/6"}
	for name, value := range map[string]uint64{
		"iterations": 10, "rx_packets": 11, "rx_bytes": 12,
		"tx_packets": 13, "tx_bytes": 14, "remote_rx_packets": 15, "remote_tx_packets": 16,
		"local_tx_drops": 17, "remote_tx_drops": 18, "rx_chained_drops": 19, "disposed": 20,
	} {
		metric := metricByExactLabels(t, metrics, "worker_"+name, labels)
		require.NotNil(t, metric, name)
		require.Equal(t, value, metric.GetCounter(), name)
	}
	histogram := metricByExactLabels(t, metrics, "worker_rx_bursts", labels).GetHistogram()
	require.NotNil(t, histogram)
	require.Equal(t, uint64(8), histogram.TotalCount)
	require.Len(t, histogram.Buckets, len(burstValues)+1)
	for idx, count := range burstValues {
		require.Equal(t, count, histogram.Buckets[idx].Count)
		require.Equal(t, float64(idx), histogram.Buckets[idx].UpperBound)
	}
	require.True(t, math.IsInf(histogram.Buckets[len(burstValues)].UpperBound, 1))
	setWorkerCounter(t, instance, 0, "iterations", 22)
	require.Equal(t, uint64(22), metricByExactLabels(t, service.Collect(), "worker_iterations", labels).GetCounter())
	require.Equal(t, uint64(10), response.Workers[0].Iterations)
}

// Test_Counters_PortsAndMetrics verifies that RPC values and physical identity
// labels stay owned, reads stay fresh, and absent publication warns and omits.
func Test_Counters_PortsAndMetrics(t *testing.T) {
	fixture := new(struct {
		Dataplane layout.DpConfig
		Port      layout.DpPortCounters
		Storage   layout.CounterStorage
		Name      layout.Counter
		Handle    shm.Ptr[byte]
		Value     uint64
	})
	fixture.Dataplane.PortCount = 1
	fixture.Dataplane.PortCounters.Set(&fixture.Port)
	fixture.Port.PortId = 9
	copy(fixture.Port.PortName[:], "port-nine")
	fixture.Port.Registry.Count = 1
	fixture.Port.Registry.Names.Set(&fixture.Name)
	fixture.Port.Storage.Set(&fixture.Storage)
	fixture.Storage.Registry.Set(&fixture.Port.Registry)
	fixture.Storage.CounterValueHandles.Set(&fixture.Handle)
	copy(fixture.Name.Name[:], "rx_bytes")
	fixture.Name.Size = 1
	fixture.Handle.Set((*byte)(unsafe.Pointer(&fixture.Value)))
	fixture.Value = 17
	core, logs := observer.New(zapcore.WarnLevel)
	service := builtin.NewCounters(&zone.Instance{Dp: &fixture.Dataplane}, builtin.WithCountersLog(zap.New(core)))
	response, err := service.Ports(t.Context(), &ynpb.PortCountersRequest{})
	require.NoError(t, err)
	require.True(t, proto.Equal(&ynpb.PortCountersResponse{Ports: []*ynpb.PortCountersGroup{{
		PortId: 9, PortName: "port-nine", Counters: []*ynpb.PortCounter{{Name: "rx_bytes", Value: 17}},
	}}}, response))
	fixture.Value = 19
	metric := metricByExactLabels(t, service.CollectPortMetrics(), "port_counter_value", map[string]string{
		"port_id": "9", "port_name": "port-nine", "counter": "rx_bytes",
	})
	require.NotNil(t, metric)
	require.Equal(t, uint64(19), metric.GetCounter())
	require.Equal(t, uint64(17), response.Ports[0].Counters[0].Value)
	fixture.Dataplane.PortCounters.Set(nil)
	_, err = service.Ports(t.Context(), &ynpb.PortCountersRequest{})
	require.Equal(t, codes.Internal, status.Code(err))
	require.Empty(t, service.CollectPortMetrics())
	require.Equal(t, 1, logs.FilterMessage("failed to collect port counters").Len())
	fixture.Dataplane.PortCount = 0
	empty, err := service.Ports(t.Context(), &ynpb.PortCountersRequest{})
	require.NoError(t, err)
	require.Empty(t, empty.Ports)
	runtime.KeepAlive(fixture)
}
