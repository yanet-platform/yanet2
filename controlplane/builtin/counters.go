package builtin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Counters is an in-process gRPC service for retrieving counters.
type Counters struct {
	instance *zone.Instance
	log      *zap.Logger
}

// CountersOption configures the Counters constructor.
type CountersOption func(*countersOptions)

type countersOptions struct {
	Log *zap.Logger
}

func newCountersOptions() *countersOptions {
	return &countersOptions{
		Log: zap.NewNop(),
	}
}

// WithCountersLog sets the logger for the counters service.
func WithCountersLog(log *zap.Logger) CountersOption {
	return func(o *countersOptions) {
		o.Log = log
	}
}

// NewCounters serves snapshots from a validated dataplane instance.
func NewCounters(instance *zone.Instance, options ...CountersOption) *Counters {
	opts := newCountersOptions()
	for _, o := range options {
		o(opts)
	}

	return &Counters{
		instance: instance,
		log:      opts.Log,
	}
}

// Name returns the service name.
func (m *Counters) Name() string { return "counters" }

// Endpoint returns empty string indicating in-process service.
func (m *Counters) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names served by this service.
func (m *Counters) ServicesNames() []string {
	return []string{ynfb.CountersService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Counters) RegisterService(server *grpc.Server) {
	ynfb.RegisterCountersServiceServer(server, m)
}

// Empty selections need only the response table and its root offset.
func newCounterBuilder(entries int) *flatbuffers.Builder {
	if entries == 0 {
		return flatbuffers.NewBuilder(16)
	}
	return flatbuffers.NewBuilder(4096)
}

// ByTags returns counters grouped by tag set, filtered by the request's
// tag predicates and name patterns.
func (m *Counters) ByTags(
	ctx context.Context,
	request *ynfb.CountersByTagsRequest,
) (*xgrpc.FlatBuffer[ynfb.CountersByTagsResponse], error) {
	tags := make([]zone.CounterTag, request.TagsLength())
	var tag ynfb.CounterTag
	for idx := range tags {
		request.Tags(&tag, idx)
		tags[idx] = zone.CounterTag{Key: string(tag.Key()), Value: string(tag.Value())}
	}
	query := make([]string, request.QueryLength())
	for idx := range query {
		query[idx] = string(request.Query(idx))
	}

	generation, err := m.instance.Pin()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer generation.Release()
	groups, err := generation.CountersByTags(tags, query)
	if err != nil {
		if errors.Is(err, zone.ErrInvalidQuery) ||
			errors.Is(err, zone.ErrInvalidTag) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	builder := newCounterBuilder(len(groups))
	offset := packTables(builder, groups, packCounterGroup)
	ynfb.CountersByTagsResponseStart(builder)
	ynfb.CountersByTagsResponseAddGroups(builder, offset)
	builder.Finish(ynfb.CountersByTagsResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ynfb.CountersByTagsResponse](builder), nil
}

func packCounterGroup(builder *flatbuffers.Builder, group zone.CounterGroup) flatbuffers.UOffsetT {
	tags := packTables(builder, group.Tags, packCounterTag)
	counters := packTables(builder, group.Counters, packCounter)
	ynfb.CounterGroupStart(builder)
	ynfb.CounterGroupAddTags(builder, tags)
	ynfb.CounterGroupAddCounters(builder, counters)
	return ynfb.CounterGroupEnd(builder)
}

func packCounterTag(builder *flatbuffers.Builder, tag zone.CounterTag) flatbuffers.UOffsetT {
	info := ynfb.CounterTagT{Key: tag.Key, Value: tag.Value}
	return info.Pack(builder)
}

func packCounter(builder *flatbuffers.Builder, counter zone.Counter) flatbuffers.UOffsetT {
	name := builder.CreateString(counter.Name)
	instances := packTables(builder, counter.Values, packCounterValues)
	ynfb.CounterInfoStart(builder)
	ynfb.CounterInfoAddName(builder, name)
	ynfb.CounterInfoAddInstances(builder, instances)
	return ynfb.CounterInfoEnd(builder)
}

func packCounterValues(builder *flatbuffers.Builder, values []uint64) flatbuffers.UOffsetT {
	info := ynfb.CounterInstanceInfoT{Values: values}
	return info.Pack(builder)
}

// Workers returns polling and traffic counters and RX pool occupancy gauges.
func (m *Counters) Workers(
	ctx context.Context,
	request *ynfb.WorkerCountersRequest,
) (*xgrpc.FlatBuffer[ynfb.WorkerCountersResponse], error) {
	workers, err := m.instance.WorkerCounters()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	builder := newCounterBuilder(len(workers))
	offset := packTables(builder, workers, packWorkerCounter)
	ynfb.WorkerCountersResponseStart(builder)
	ynfb.WorkerCountersResponseAddWorkers(builder, offset)
	builder.Finish(ynfb.WorkerCountersResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ynfb.WorkerCountersResponse](builder), nil
}

func packWorkerCounter(builder *flatbuffers.Builder, worker zone.WorkerCounter) flatbuffers.UOffsetT {
	ynfb.WorkerCounterStartRxBurstsVector(builder, len(worker.RxBursts))
	for _, count := range slices.Backward(worker.RxBursts) {
		builder.PrependUint64(count)
	}
	bursts := builder.EndVector(len(worker.RxBursts))
	ynfb.WorkerCounterStartAssignmentsVector(builder, len(worker.Assignments))
	for _, assignment := range slices.Backward(worker.Assignments) {
		ynfb.CreateWorkerAssignment(builder, assignment.DeviceID, assignment.QueueID, assignment.Weight)
	}
	assignments := builder.EndVector(len(worker.Assignments))

	ynfb.WorkerCounterStart(builder)
	ynfb.WorkerCounterAddWorkerIdx(builder, worker.WorkerIdx)
	ynfb.WorkerCounterAddCoreId(builder, worker.CoreID)
	ynfb.WorkerCounterAddDeviceId(builder, worker.DeviceID)
	ynfb.WorkerCounterAddQueueId(builder, worker.QueueID)
	ynfb.WorkerCounterAddMaxBurstSize(builder, worker.MaxBurstSize)
	ynfb.WorkerCounterAddRxBursts(builder, bursts)
	ynfb.WorkerCounterAddIterations(builder, worker.Iterations)
	ynfb.WorkerCounterAddRxPackets(builder, worker.RxPackets)
	ynfb.WorkerCounterAddRxBytes(builder, worker.RxBytes)
	ynfb.WorkerCounterAddTxPackets(builder, worker.TxPackets)
	ynfb.WorkerCounterAddTxBytes(builder, worker.TxBytes)
	ynfb.WorkerCounterAddRemoteRxPackets(builder, worker.RemoteRxPackets)
	ynfb.WorkerCounterAddRemoteTxPackets(builder, worker.RemoteTxPackets)
	ynfb.WorkerCounterAddLocalTxDrops(builder, worker.LocalTxDrops)
	ynfb.WorkerCounterAddRemoteTxDrops(builder, worker.RemoteTxDrops)
	ynfb.WorkerCounterAddRxChainedDrops(builder, worker.RxChainedDrops)
	ynfb.WorkerCounterAddDisposed(builder, worker.Disposed)
	if pool := worker.RxMempool; pool != nil {
		ynfb.WorkerCounterAddRxMempool(builder, ynfb.CreateWorkerRxMempool(builder, pool.Capacity, pool.Available))
	}
	ynfb.WorkerCounterAddAssignments(builder, assignments)
	return ynfb.WorkerCounterEnd(builder)
}

// Ports returns cumulative extended statistics for every physical port.
func (m *Counters) Ports(
	ctx context.Context,
	request *ynfb.PortCountersRequest,
) (*xgrpc.FlatBuffer[ynfb.PortCountersResponse], error) {
	ports, err := m.instance.PortCounters()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	builder := newCounterBuilder(len(ports))
	offset := packTables(builder, ports, packPortCounters)
	ynfb.PortCountersResponseStart(builder)
	ynfb.PortCountersResponseAddPorts(builder, offset)
	builder.Finish(ynfb.PortCountersResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ynfb.PortCountersResponse](builder), nil
}

func packPortCounters(builder *flatbuffers.Builder, port zone.PortGroup) flatbuffers.UOffsetT {
	name := builder.CreateString(port.PortName)
	counters := packTables(builder, port.Counters, packPortCounter)
	ynfb.PortCountersGroupStart(builder)
	ynfb.PortCountersGroupAddPortId(builder, uint32(port.PortID))
	ynfb.PortCountersGroupAddPortName(builder, name)
	ynfb.PortCountersGroupAddCounters(builder, counters)
	return ynfb.PortCountersGroupEnd(builder)
}

func packPortCounter(builder *flatbuffers.Builder, counter zone.PortCounter) flatbuffers.UOffsetT {
	info := ynfb.PortCounterT{Name: counter.Name, Value: counter.Value}
	return info.Pack(builder)
}

// Collect returns a generic metrics snapshot for worker counters.
//
// A family that fails to collect is omitted from the snapshot, so a
// consumer sees a gap for that scrape rather than stale values.
func (m *Counters) Collect() []metrics.Sample {
	workers, err := m.instance.WorkerCounters()
	if err != nil {
		m.log.Warn("failed to collect worker counters", zap.Error(err))
		return []metrics.Sample{}
	}
	return workerMetrics(workers, uint32(m.instance.Index))
}

// CollectPortMetrics returns a metrics snapshot of the hardware port
// counters, which describe the ports themselves and read the same from
// every instance.
//
// A snapshot that fails to collect comes back empty, so a consumer sees a
// gap for that scrape rather than stale values.
func (m *Counters) CollectPortMetrics() []metrics.Sample {
	ports, err := m.instance.PortCounters()
	if err != nil {
		m.log.Warn("failed to collect port counters", zap.Error(err))
		return []metrics.Sample{}
	}
	return PortMetrics(ports)
}

// PortMetrics converts a port counter snapshot into cumulative counters.
func PortMetrics(ports []zone.PortGroup) []metrics.Sample {
	sampleCount := 0
	for _, port := range ports {
		sampleCount += len(port.Counters)
	}
	samples := make([]metrics.Sample, 0, sampleCount)
	labelArena := make([][3]metrics.Label, sampleCount)
	for _, port := range ports {
		portID := strconv.FormatUint(uint64(port.PortID), 10)
		for _, counter := range port.Counters {
			sampleIdx := len(samples)
			labelArena[sampleIdx] = [3]metrics.Label{
				{Name: "port_id", Value: portID},
				{Name: "port_name", Value: port.PortName},
				{Name: "counter", Value: counter.Name},
			}
			samples = append(samples, metrics.NewCounterSample(
				"port_counter_value", counter.Value,
				labelArena[sampleIdx][:]...,
			))
		}
	}
	return samples
}

// workerMetricLabels labels one worker's aggregate series.
//
// A single-assignment worker keeps the long-standing device_id/queue_id
// labels so existing time series are not recreated. A worker polling
// several queues has no single device or queue to name: its aggregates
// carry an assignments label listing every polled pair instead.
func workerMetricLabels(worker zone.WorkerCounter) []metrics.Label {
	labels := []metrics.Label{
		{Name: "worker_idx", Value: strconv.FormatUint(uint64(worker.WorkerIdx), 10)},
		{Name: "core_id", Value: strconv.FormatUint(uint64(worker.CoreID), 10)},
	}
	if len(worker.Assignments) > 1 {
		pairs := make([]string, 0, len(worker.Assignments))
		for _, assignment := range worker.Assignments {
			pairs = append(pairs, fmt.Sprintf(
				"%d/%d", assignment.DeviceID, assignment.QueueID,
			))
		}
		labels = append(labels, metrics.Label{
			Name: "assignments", Value: strings.Join(pairs, ","),
		})
		return labels
	}
	labels = append(labels,
		metrics.Label{Name: "device_id", Value: strconv.FormatUint(uint64(worker.DeviceID), 10)},
		metrics.Label{Name: "queue_id", Value: strconv.FormatUint(uint64(worker.QueueID), 10)},
	)
	return labels
}

func workerMetrics(workers []zone.WorkerCounter, instanceID uint32) []metrics.Sample {
	// Each worker has 11 counters, plus at most two pool gauges and one histogram.
	samples := make([]metrics.Sample, 0, 14*len(workers))
	instance := strconv.FormatUint(uint64(instanceID), 10)
	for _, worker := range workers {
		labels := workerMetricLabels(worker)

		samples = append(samples,
			metrics.NewCounterSample("worker_iterations", worker.Iterations, labels...),
			metrics.NewCounterSample("worker_rx_packets", worker.RxPackets, labels...),
			metrics.NewCounterSample("worker_rx_bytes", worker.RxBytes, labels...),
			metrics.NewCounterSample("worker_tx_packets", worker.TxPackets, labels...),
			metrics.NewCounterSample("worker_tx_bytes", worker.TxBytes, labels...),
			metrics.NewCounterSample("worker_remote_rx_packets", worker.RemoteRxPackets, labels...),
			metrics.NewCounterSample("worker_remote_tx_packets", worker.RemoteTxPackets, labels...),
			metrics.NewCounterSample("worker_local_tx_drops", worker.LocalTxDrops, labels...),
			metrics.NewCounterSample("worker_remote_tx_drops", worker.RemoteTxDrops, labels...),
			metrics.NewCounterSample("worker_rx_chained_drops", worker.RxChainedDrops, labels...),
			metrics.NewCounterSample("worker_disposed", worker.Disposed, labels...),
		)

		// The pool gauges are the only worker series keyed by
		// instance: a pool identity only exists inside its instance,
		// while the counters above keep their long-standing label
		// set so existing time series are not recreated.
		if worker.RxMempool != nil {
			poolLabels := append(
				[]metrics.Label{{Name: "instance_id", Value: instance}},
				labels...,
			)
			samples = append(samples,
				metrics.NewGaugeSample(
					"worker_rx_mempool_capacity",
					float64(worker.RxMempool.Capacity),
					poolLabels...,
				),
				metrics.NewGaugeSample(
					"worker_rx_mempool_available",
					float64(worker.RxMempool.Available),
					poolLabels...,
				),
			)
		}

		if len(worker.RxBursts) > 0 {
			samples = append(samples, makeHistogram(
				"worker_rx_bursts",
				worker.RxBursts,
				labels...,
			))
		}
	}
	return samples
}

// makeHistogram builds a histogram metric from a slice of raw per-bucket
// counts. The bucket at index i holds the number of RX polls that returned
// exactly i packets, so its upper bound is i (packets per burst).
func makeHistogram(name string, counts []uint64, labels ...metrics.Label) metrics.Sample {
	buckets := make([]metrics.BucketSnapshot, 0, len(counts)+1)
	for idx, count := range counts {
		buckets = append(buckets, metrics.BucketSnapshot{
			Count:      count,
			UpperBound: float64(idx),
		})
	}
	buckets = append(buckets, metrics.BucketSnapshot{UpperBound: math.Inf(1)})

	return metrics.NewHistogramSample(name, buckets, labels...)
}
