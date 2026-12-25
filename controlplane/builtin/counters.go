package builtin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

// Counters is an in-process gRPC service for retrieving counters.
type Counters struct {
	ynpb.UnimplementedCountersServiceServer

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
	return []string{ynpb.CountersService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Counters) RegisterService(server *grpc.Server) {
	ynpb.RegisterCountersServiceServer(server, m)
}

func (m *Counters) encodeCounters(
	counterValues []zone.Counter,
) []*ynpb.CounterInfo {
	res := make([]*ynpb.CounterInfo, 0, len(counterValues))

	for _, counter := range counterValues {
		out := &ynpb.CounterInfo{
			Name: counter.Name,
		}

		for iidx := range counter.Values {
			out.Instances = append(
				out.Instances,
				&ynpb.CounterInstanceInfo{
					Values: counter.Values[iidx],
				},
			)
		}

		res = append(res, out)
	}

	return res
}

// ByTags returns counters grouped by tag set, filtered by the request's
// tag predicates and name patterns.
func (m *Counters) ByTags(
	ctx context.Context,
	request *ynpb.CountersByTagsRequest,
) (*ynpb.CountersByTagsResponse, error) {
	reqTags := request.GetTags()
	tags := make([]zone.CounterTag, len(reqTags))
	for idx, tag := range reqTags {
		tags[idx] = zone.CounterTag{
			Key:   tag.GetKey(),
			Value: tag.GetValue(),
		}
	}

	generation, err := m.instance.Pin()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer generation.Release()
	groups, err := generation.CountersByTags(tags, request.GetQuery())
	if err != nil {
		if errors.Is(err, zone.ErrInvalidQuery) ||
			errors.Is(err, zone.ErrInvalidTag) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	response := &ynpb.CountersByTagsResponse{
		Groups: make([]*ynpb.CounterGroup, 0, len(groups)),
	}
	for _, group := range groups {
		pbTags := make([]*ynpb.CounterTag, 0, len(group.Tags))
		for _, tag := range group.Tags {
			pbTags = append(pbTags, &ynpb.CounterTag{
				Key:   tag.Key,
				Value: tag.Value,
			})
		}
		response.Groups = append(response.Groups, &ynpb.CounterGroup{
			Tags:     pbTags,
			Counters: m.encodeCounters(group.Counters),
		})
	}

	return response, nil
}

// Workers returns a per-worker snapshot: cumulative polling and traffic
// counters plus the RX pool occupancy gauges.
func (m *Counters) Workers(
	ctx context.Context,
	request *ynpb.WorkerCountersRequest,
) (*ynpb.WorkerCountersResponse, error) {
	workers, err := m.instance.WorkerCounters()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	response := &ynpb.WorkerCountersResponse{
		Workers: make([]*ynpb.WorkerCounter, 0, len(workers)),
	}
	for _, worker := range workers {
		var pool *ynpb.WorkerRxMempool
		if worker.RxMempool != nil {
			pool = &ynpb.WorkerRxMempool{
				Capacity:  worker.RxMempool.Capacity,
				Available: worker.RxMempool.Available,
			}
		}

		assignments := make([]*ynpb.WorkerAssignment, 0, len(worker.Assignments))
		for _, assignment := range worker.Assignments {
			assignments = append(assignments, &ynpb.WorkerAssignment{
				DeviceId: assignment.DeviceID,
				QueueId:  assignment.QueueID,
				Weight:   assignment.Weight,
			})
		}

		stageTicks := make([]*ynpb.WorkerStageTicks, 0, len(worker.StageTicks))
		for _, stage := range worker.StageTicks {
			stageTicks = append(stageTicks, &ynpb.WorkerStageTicks{Stage: stage.Stage, Ticks: stage.Ticks})
		}
		response.Workers = append(response.Workers, &ynpb.WorkerCounter{
			StageTicks:      stageTicks,
			WorkerIdx:       worker.WorkerIdx,
			CoreId:          worker.CoreID,
			DeviceId:        worker.DeviceID,
			QueueId:         worker.QueueID,
			MaxBurstSize:    worker.MaxBurstSize,
			RxBursts:        worker.RxBursts,
			Iterations:      worker.Iterations,
			RxPackets:       worker.RxPackets,
			RxBytes:         worker.RxBytes,
			TxPackets:       worker.TxPackets,
			TxBytes:         worker.TxBytes,
			RemoteRxPackets: worker.RemoteRxPackets,
			RemoteTxPackets: worker.RemoteTxPackets,
			LocalTxDrops:    worker.LocalTxDrops,
			RemoteTxDrops:   worker.RemoteTxDrops,
			RxChainedDrops:  worker.RxChainedDrops,
			Disposed:        worker.Disposed,
			RxMempool:       pool,
			Assignments:     assignments,
		})
	}

	return response, nil
}

func (m *Counters) Ports(
	ctx context.Context,
	request *ynpb.PortCountersRequest,
) (*ynpb.PortCountersResponse, error) {
	counters, err := m.instance.PortCounters()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	response := &ynpb.PortCountersResponse{
		Ports: make([]*ynpb.PortCountersGroup, 0, len(counters)),
	}
	for _, group := range counters {
		counterValues := make([]*ynpb.PortCounter, 0, len(group.Counters))
		for _, counter := range group.Counters {
			counterValues = append(counterValues, &ynpb.PortCounter{
				Name:  counter.Name,
				Value: counter.Value,
			})
		}
		response.Ports = append(response.Ports, &ynpb.PortCountersGroup{
			PortId:   uint32(group.PortID),
			PortName: group.PortName,
			Counters: counterValues,
		})
	}

	return response, nil
}

// Collect returns a generic metrics snapshot for worker counters.
//
// A family that fails to collect is omitted from the snapshot, so a
// consumer sees a gap for that scrape rather than stale values.
func (m *Counters) Collect() []*commonpb.Metric {
	metrics := make([]*commonpb.Metric, 0)

	if workers, err := m.instance.WorkerCounters(); err == nil {
		metrics = append(metrics, workerMetrics(workers, uint32(m.instance.Index))...)
	} else {
		m.log.Warn("failed to collect worker counters", zap.Error(err))
	}

	return metrics
}

// CollectPortMetrics returns a metrics snapshot of the hardware port
// counters, which describe the ports themselves and read the same from
// every instance.
//
// A snapshot that fails to collect comes back empty, so a consumer sees a
// gap for that scrape rather than stale values.
func (m *Counters) CollectPortMetrics() []*commonpb.Metric {
	metrics := make([]*commonpb.Metric, 0)

	if ports, err := m.instance.PortCounters(); err == nil {
		metrics = append(metrics, PortMetrics(ports)...)
	} else {
		m.log.Warn("failed to collect port counters", zap.Error(err))
	}

	return metrics
}

// PortMetrics converts a port counter snapshot into cumulative counters.
func PortMetrics(ports []zone.PortGroup) []*commonpb.Metric {
	metrics := make([]*commonpb.Metric, 0)
	for _, port := range ports {
		portID := strconv.FormatUint(uint64(port.PortID), 10)
		for _, counter := range port.Counters {
			metrics = append(metrics, commonpb.NewMetricCounter(
				"port_counter_value",
				counter.Value,
				&commonpb.Label{Name: "port_id", Value: portID},
				&commonpb.Label{Name: "port_name", Value: port.PortName},
				&commonpb.Label{Name: "counter", Value: counter.Name},
			))
		}
	}
	return metrics
}

// workerMetricLabels labels one worker's aggregate series.
//
// A single-assignment worker keeps the long-standing device_id/queue_id
// labels so existing time series are not recreated. A worker polling
// several queues has no single device or queue to name: its aggregates
// carry an assignments label listing every polled pair instead.
func workerMetricLabels(worker zone.WorkerCounter) []*commonpb.Label {
	labels := []*commonpb.Label{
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
		labels = append(labels, &commonpb.Label{
			Name: "assignments", Value: strings.Join(pairs, ","),
		})
		return labels
	}
	labels = append(labels,
		&commonpb.Label{Name: "device_id", Value: strconv.FormatUint(uint64(worker.DeviceID), 10)},
		&commonpb.Label{Name: "queue_id", Value: strconv.FormatUint(uint64(worker.QueueID), 10)},
	)
	return labels
}

func workerMetrics(workers []zone.WorkerCounter, instanceID uint32) []*commonpb.Metric {
	metrics := make([]*commonpb.Metric, 0)
	instance := strconv.FormatUint(uint64(instanceID), 10)
	for _, worker := range workers {
		labels := workerMetricLabels(worker)

		metrics = append(metrics,
			commonpb.NewMetricCounter("worker_iterations", worker.Iterations, labels...),
			commonpb.NewMetricCounter("worker_rx_packets", worker.RxPackets, labels...),
			commonpb.NewMetricCounter("worker_rx_bytes", worker.RxBytes, labels...),
			commonpb.NewMetricCounter("worker_tx_packets", worker.TxPackets, labels...),
			commonpb.NewMetricCounter("worker_tx_bytes", worker.TxBytes, labels...),
			commonpb.NewMetricCounter("worker_remote_rx_packets", worker.RemoteRxPackets, labels...),
			commonpb.NewMetricCounter("worker_remote_tx_packets", worker.RemoteTxPackets, labels...),
			commonpb.NewMetricCounter("worker_local_tx_drops", worker.LocalTxDrops, labels...),
			commonpb.NewMetricCounter("worker_remote_tx_drops", worker.RemoteTxDrops, labels...),
			commonpb.NewMetricCounter("worker_rx_chained_drops", worker.RxChainedDrops, labels...),
			commonpb.NewMetricCounter("worker_disposed", worker.Disposed, labels...),
		)

		for _, stage := range worker.StageTicks {
			stageLabels := append([]*commonpb.Label{{Name: "stage", Value: stage.Stage}}, labels...)
			metrics = append(metrics, commonpb.NewMetricCounter("worker_stage_ticks", stage.Ticks, stageLabels...))
		}

		// The pool gauges are the only worker series keyed by
		// instance: a pool identity only exists inside its instance,
		// while the counters above keep their long-standing label
		// set so existing time series are not recreated.
		if worker.RxMempool != nil {
			poolLabels := append(
				[]*commonpb.Label{{Name: "instance_id", Value: instance}},
				labels...,
			)
			metrics = append(metrics,
				commonpb.NewMetricGauge(
					"worker_rx_mempool_capacity",
					float64(worker.RxMempool.Capacity),
					poolLabels...,
				),
				commonpb.NewMetricGauge(
					"worker_rx_mempool_available",
					float64(worker.RxMempool.Available),
					poolLabels...,
				),
			)
		}

		if len(worker.RxBursts) > 0 {
			metrics = append(metrics, makeHistogram(
				"worker_rx_bursts",
				worker.RxBursts,
				labels...,
			))
		}
	}
	return metrics
}

// makeHistogram builds a histogram metric from a slice of raw per-bucket
// counts. The bucket at index i holds the number of RX polls that returned
// exactly i packets, so its upper bound is i (packets per burst).
func makeHistogram(name string, counts []uint64, labels ...*commonpb.Label) *commonpb.Metric {
	buckets := make([]*commonpb.Bucket, 0, len(counts)+1)
	var totalCount uint64
	for i, count := range counts {
		totalCount += count
		buckets = append(buckets, &commonpb.Bucket{
			Count:      count,
			UpperBound: float64(i),
		})
	}
	buckets = append(buckets, &commonpb.Bucket{
		Count:      0,
		UpperBound: math.Inf(1),
	})

	return &commonpb.Metric{
		Name:   name,
		Labels: labels,
		Value: &commonpb.Metric_Histogram{
			Histogram: &commonpb.Histogram{
				Buckets:    buckets,
				TotalCount: totalCount,
			},
		},
	}
}
