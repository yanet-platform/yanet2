package builtin_test

import (
	"context"
	"fmt"
	"maps"
	"math"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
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

// countersClient connects to the same instance read by the metrics collector.
func countersClient(t *testing.T, service *builtin.Counters) *ynfb.CountersServiceClient {
	t.Helper()
	return ynfb.NewCountersServiceClient(builtinConnection(t, service.RegisterService))
}

// byTagsRequest builds a query with the supplied predicates in wire order.
func byTagsRequest(request *ynfb.CountersByTagsRequestT) *xgrpc.FlatBuffer[ynfb.CountersByTagsRequest] {
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.CountersByTagsRequest](builder)
}

// setWorkerCounter writes a named counter while the helper is idle.
func setWorkerCounter(t *testing.T, instance *zone.Instance, worker int, name string, values ...uint64) {
	t.Helper()
	registry := &instance.Dp.WorkerCounters
	storages := unsafe.Slice(instance.Dp.WorkerCounterStorages.Get(), instance.Dp.WorkerCount)
	handles := unsafe.Slice(storages[worker].Get().CounterValueHandles.Get(), registry.Count)
	for idx := range registry.Count {
		counter := registry.Counter(idx)
		if shm.Equal(counter.Name[:], name) {
			require.Equal(t, counter.Size, uint64(len(values)))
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
	metrics []metrics.Sample,
	name string,
	want map[string]string,
) *metrics.Sample {
	t.Helper()

	for _, metric := range metrics {
		if metric.Name != name {
			continue
		}

		got := make(map[string]string, len(metric.Labels))
		for _, label := range metric.Labels {
			got[label.Name] = label.Value
		}
		if maps.Equal(got, want) {
			return &metric
		}
	}

	return nil
}

// Test_Counters_WorkersReportsPoolGauges verifies that the worker snapshot
// carries each worker's pool occupancy as a presence-bearing field with
// the values the dataplane published.
func Test_Counters_WorkersReportsPoolGauges(t *testing.T) {
	harness := newCountersHarness(t, 2)

	client := countersClient(t, builtin.NewCounters(harness.Instance()))
	response, err := client.Workers(t.Context(), ynfb.NewWorkerCountersRequest())

	require.NoError(t, err)
	require.Equal(t, 2, response.WorkersLength())
	for worker := range response.AllWorkers() {
		pool := worker.RxMempool(nil)
		require.NotNil(t, pool, "worker %d pool must be present", worker.WorkerIdx())
		require.Equal(t, uint32(1024), pool.Capacity())
		require.Equal(t, uint32(1024), pool.Available())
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
		require.Equal(t, float64(1024), capacity.Gauge)

		available := metricByExactLabels(t, metrics, "worker_rx_mempool_available", labels)
		require.NotNil(
			t,
			available,
			"availability gauge with exactly the labels %v is missing",
			labels,
		)
		require.Equal(t, float64(1024), available.Gauge)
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
	require.Equal(t, uint64(7), chained.Counter)
}

// Test_Counters_WorkersRejectsInvalidPoolSnapshot verifies that a pool
// snapshot no healthy dataplane would publish fails the read naming the
// worker instead of rendering a plausible value.
func Test_Counters_WorkersRejectsInvalidPoolSnapshot(t *testing.T) {
	harness := newCountersHarness(t, 1)
	setWorkerCounter(t, harness.Instance(), 0, "rx_mempool_available", 5000)

	client := countersClient(t, builtin.NewCounters(harness.Instance()))
	response, err := client.Workers(t.Context(), ynfb.NewWorkerCountersRequest())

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
			strings.HasPrefix(metric.Name, "worker_"),
			"%s must be absent from the snapshot",
			metric.Name,
		)
	}

	warnings := logs.FilterMessage("failed to collect worker counters")
	require.Equal(t, 1, warnings.Len(), "the family failure must be logged once")
}

// Test_Counters_ByTagsValidationReleasesPin verifies that invalid filters report
// InvalidArgument and never leave a generation reference behind.
func Test_Counters_ByTagsValidationReleasesPin(t *testing.T) {
	tooManyTags := make([]*ynfb.CounterTagT, len(layout.CpCounterStorage{}.Tags)+1)
	for idx := range tooManyTags {
		tooManyTags[idx] = &ynfb.CounterTagT{Key: fmt.Sprintf("key%d", idx)}
	}
	harness := newCountersHarness(t, 1)
	service := builtin.NewCounters(harness.Instance())
	client := countersClient(t, service)
	cases := []struct {
		name    string
		request *ynfb.CountersByTagsRequestT
	}{
		{"malformed glob after catch all", &ynfb.CountersByTagsRequestT{Query: []string{"*", "["}}},
		{"NUL pattern", &ynfb.CountersByTagsRequestT{Query: []string{"a\x00b"}}},
		{"overlong pattern", &ynfb.CountersByTagsRequestT{Query: []string{strings.Repeat("x", 513)}}},
		{"too many patterns", &ynfb.CountersByTagsRequestT{Query: make([]string, 65)}},
		{"too many tags", &ynfb.CountersByTagsRequestT{Tags: tooManyTags}},
		{"duplicate tags", &ynfb.CountersByTagsRequestT{Tags: []*ynfb.CounterTagT{{Key: "kind"}, {Key: "kind"}}}},
		{"overlong tag", &ynfb.CountersByTagsRequestT{Tags: []*ynfb.CounterTagT{{Key: strings.Repeat("x", 80)}}}},
		{"NUL tag", &ynfb.CountersByTagsRequestT{Tags: []*ynfb.CounterTagT{{Value: "a\x00b"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(128)
			builder.Finish(tc.request.Pack(builder))
			request := ynfb.GetRootAsCountersByTagsRequest(builder.FinishedBytes(), 0)
			response, err := requireReadReleasesPin(t, harness, func() (*xgrpc.FlatBuffer[ynfb.CountersByTagsResponse], error) {
				return service.ByTags(t.Context(), request)
			})
			require.Nil(t, response)
			require.Equal(t, codes.InvalidArgument, status.Code(err))

			_, err = client.ByTags(t.Context(), xgrpc.TakeFlatBuffer[ynfb.CountersByTagsRequest](builder))
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.EqualError(t, request.Validate(), status.Convert(err).Message())
		})
	}
	response, err := requireReadReleasesPin(t, harness, func() (*ynfb.CountersByTagsResponse, error) {
		return client.ByTags(t.Context(), byTagsRequest(&ynfb.CountersByTagsRequestT{}))
	})
	require.NoError(t, err)
	require.Zero(t, response.GroupsLength())
}

// Test_Counters_ByTagsRereadsValuesAndPublications verifies that filtered responses
// are owned snapshots, and successive requests observe traffic and republishing.
func Test_Counters_ByTagsRereadsValuesAndPublications(t *testing.T) {
	topology := newServiceTopology(t)
	harness := topology.Dataplane
	client := countersClient(t, builtin.NewCounters(harness.Instance()))
	request := byTagsRequest(&ynfb.CountersByTagsRequestT{
		Tags:  []*ynfb.CounterTagT{{Key: "kind", Value: "function"}, {Key: "function", Value: "live"}},
		Query: []string{"inp*t", "input"},
	})
	read := func() *ynfb.CountersByTagsResponse {
		response, err := requireReadReleasesPin(t, harness, func() (*ynfb.CountersByTagsResponse, error) {
			return client.ByTags(t.Context(), request)
		})
		require.NoError(t, err)
		return response
	}
	inputPackets := func(response *ynfb.CountersByTagsResponse) uint64 {
		t.Helper()
		require.Equal(t, 1, response.GroupsLength())
		var group ynfb.CounterGroup
		response.Groups(&group, 0)
		require.Equal(t, 1, group.CountersLength())
		var counter ynfb.CounterInfo
		group.Counters(&counter, 0)
		require.Equal(t, "input", string(counter.Name()))
		var instance ynfb.CounterInstanceInfo
		require.True(t, counter.Instances(&instance, 0))
		require.Equal(t, 2, instance.ValuesLength())
		return instance.Values(0)
	}
	requireForwarding(t, topology, 1)
	first := read()
	require.Equal(t, uint64(1), inputPackets(first))
	requireForwarding(t, topology, 2)
	require.Equal(t, uint64(2), inputPackets(read()))
	require.Equal(t, uint64(1), inputPackets(first))
	_, err := topology.Pipeline.Update(t.Context(), ynfb.NewUpdatePipelineRequest("live", nil))
	require.NoError(t, err)
	require.Zero(t, read().GroupsLength())
	require.Equal(t, uint64(1), inputPackets(first))
}

// Test_Counters_ByTagsEndsWithItsRequest verifies that a request whose
// context ends while an update publishes reports which way it ended.
//
// The wait passes in the fake time of a synctest bubble.
func Test_Counters_ByTagsEndsWithItsRequest(t *testing.T) {
	harness := newCountersHarness(t, 1)
	service := builtin.NewCounters(harness.Instance())
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.CountersByTagsRequestT{}).Pack(builder))
	request := ynfb.GetRootAsCountersByTagsRequest(builder.FinishedBytes(), 0)
	lock := &harness.Instance().Cp.GenLock.Locked
	unlock := func() { shm.UnlockSpin(lock) }
	for want, bound := range map[codes.Code]func(context.Context) (context.Context, context.CancelFunc){
		codes.Canceled: func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(time.Second, cancel)
			return ctx, cancel
		},
		codes.DeadlineExceeded: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, time.Second)
		},
	} {
		t.Run(want.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// A request that outlives its context gets the lock after all.
				defer time.AfterFunc(time.Minute, unlock).Stop()
				defer unlock()
				ctx, cancel := bound(t.Context())
				defer cancel()
				shm.LockSpin(lock)

				response, err := service.ByTags(ctx, request)

				require.Nil(t, response)
				require.Equal(t, want, status.Code(err))
			})
		})
	}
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
	client := countersClient(t, builtin.NewCounters(instance))
	response, err := client.ByTags(t.Context(), byTagsRequest(&ynfb.CountersByTagsRequestT{}))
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
	client := countersClient(t, service)
	response, err := client.Workers(t.Context(), ynfb.NewWorkerCountersRequest())
	require.NoError(t, err)
	require.Equal(t, 1, response.WorkersLength())
	want := &ynfb.WorkerCounterT{
		WorkerIdx: 0, CoreId: 7, DeviceId: 3, QueueId: 4,
		MaxBurstSize: worker.RxBurstSize,
		RxBursts:     make([]uint64, worker.RxBurstSize+1),
		Iterations:   10, RxPackets: 11, RxBytes: 12, TxPackets: 13, TxBytes: 14,
		RemoteRxPackets: 15, RemoteTxPackets: 16,
		LocalTxDrops: 17, RemoteTxDrops: 18, RxChainedDrops: 19, Disposed: 20,
		RxMempool: &ynfb.WorkerRxMempoolT{Capacity: 100, Available: 40},
		Assignments: []*ynfb.WorkerAssignmentT{
			{DeviceId: 3, QueueId: 4, Weight: 2}, {DeviceId: 5, QueueId: 6, Weight: 9},
		},
	}
	var snapshot ynfb.WorkerCounter
	response.Workers(&snapshot, 0)
	require.Equal(t, want, snapshot.UnPack())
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
		require.Equal(t, value, metric.Counter, name)
	}
	histogram := metricByExactLabels(t, metrics, "worker_rx_bursts", labels).Histogram
	require.NotNil(t, histogram)
	require.Len(t, histogram, len(burstValues)+1)
	require.Zero(t, histogram[len(burstValues)].Count)
	for idx, count := range burstValues {
		require.Equal(t, count, histogram[idx].Count)
		require.Equal(t, float64(idx), histogram[idx].UpperBound)
	}
	require.True(t, math.IsInf(histogram[len(burstValues)].UpperBound, 1))
	setWorkerCounter(t, instance, 0, "iterations", 22)
	require.Equal(t, uint64(22), metricByExactLabels(t, service.Collect(), "worker_iterations", labels).Counter)
	require.Equal(t, uint64(10), snapshot.Iterations())
}

// Test_Counters_PortsAndMetrics verifies that RPC values and physical identity
// labels stay owned, reads stay fresh, and absent publication warns and omits.
func Test_Counters_PortsAndMetrics(t *testing.T) {
	fixture := new(struct {
		Dataplane layout.DpConfig
		Port      layout.DpPortCounters
		Storage   layout.CounterStorage
		Names     [layout.CounterNameChunkLen]layout.Counter
		Chunk     shm.Ptr[layout.Counter]
		Handle    shm.Ptr[byte]
		Value     uint64
	})
	fixture.Dataplane.PortCount = 1
	fixture.Dataplane.PortCounters.Set(&fixture.Port)
	fixture.Port.PortId = 9
	copy(fixture.Port.PortName[:], "port-nine")
	fixture.Port.Registry.Count = 1
	fixture.Chunk.Set(&fixture.Names[0])
	fixture.Port.Registry.NameChunkCount = 1
	fixture.Port.Registry.NameChunkCapacity = 1
	fixture.Port.Registry.NameChunks.Set(&fixture.Chunk)
	fixture.Port.Storage.Set(&fixture.Storage)
	fixture.Storage.Registry.Set(&fixture.Port.Registry)
	fixture.Storage.CounterValueHandles.Set(&fixture.Handle)
	copy(fixture.Names[0].Name[:], "rx_bytes")
	fixture.Names[0].Size = 1
	fixture.Handle.Set((*byte)(unsafe.Pointer(&fixture.Value)))
	fixture.Value = math.MaxUint64
	core, logs := observer.New(zapcore.WarnLevel)
	service := builtin.NewCounters(&zone.Instance{Dp: &fixture.Dataplane}, builtin.WithCountersLog(zap.New(core)))
	client := countersClient(t, service)
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.PortCountersRequestT{}).Pack(builder))
	request := xgrpc.TakeFlatBuffer[ynfb.PortCountersRequest](builder)
	response, err := client.Ports(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, &ynfb.PortCountersResponseT{Ports: []*ynfb.PortCountersGroupT{{
		PortId: 9, PortName: "port-nine", Counters: []*ynfb.PortCounterT{{Name: "rx_bytes", Value: math.MaxUint64}},
	}}}, response.UnPack())
	fixture.Value = 19
	metric := metricByExactLabels(t, service.CollectPortMetrics(), "port_counter_value", map[string]string{
		"port_id": "9", "port_name": "port-nine", "counter": "rx_bytes",
	})
	require.NotNil(t, metric)
	require.Equal(t, uint64(19), metric.Counter)
	require.Equal(t, uint64(math.MaxUint64), response.UnPack().Ports[0].Counters[0].Value)
	fixture.Dataplane.PortCounters.Set(nil)
	_, err = client.Ports(t.Context(), request)
	require.Equal(t, codes.Internal, status.Code(err))
	require.Empty(t, service.CollectPortMetrics())
	require.Equal(t, 1, logs.FilterMessage("failed to collect port counters").Len())
	fixture.Dataplane.PortCount = 0
	empty, err := client.Ports(t.Context(), request)
	require.NoError(t, err)
	require.Zero(t, empty.PortsLength())
	runtime.KeepAlive(fixture)
}
