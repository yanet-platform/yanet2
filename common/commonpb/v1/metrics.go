package commonpb

import (
	"encoding/json"
	"math"
	"slices"

	"github.com/yanet-platform/yanet2/common/go/metrics"
)

// MarshalJSON renders histogram buckets for the gateway's HTTP translation
// layer, which encodes gRPC responses with plain encoding/json.
//
// That encoder rejects non-finite floats, and the final bucket of every
// histogram carries an upper bound of +Inf (see common/go/metrics). The
// binary protobuf wire format keeps non-finite bounds untouched, since
// Prometheus export depends on it, but the JSON rendering maps them to
// null, mirroring the Rust CLI's serde output for --format json.
func (m *Bucket) MarshalJSON() ([]byte, error) {
	type shadow struct {
		Count      uint64   `json:"count"`
		UpperBound *float64 `json:"upper_bound"`
	}

	s := shadow{Count: m.Count}
	if !math.IsInf(m.UpperBound, 0) && !math.IsNaN(m.UpperBound) {
		upperBound := m.UpperBound
		s.UpperBound = &upperBound
	}

	return json.Marshal(s)
}

// MetricTagsFromProto preserves repeated predicates on the same label.
func MetricTagsFromProto(tags []*MetricTag) []metrics.Label {
	result := make([]metrics.Label, 0, len(tags))
	for _, tag := range tags {
		result = append(result, metrics.Label{Name: tag.GetName(), Value: tag.GetValue()})
	}
	return result
}

func metricLabelsToProto(labels []metrics.Label) []*Label {
	values := make([]Label, len(labels))
	result := make([]*Label, len(labels))
	for idx, label := range labels {
		values[idx] = Label{Name: label.Name, Value: label.Value}
		result[idx] = &values[idx]
	}
	return result
}

// MetricSamplesToProto encodes samples in collection order.
func MetricSamplesToProto(samples []metrics.Sample) []*Metric {
	return MetricSamplesToProtoBatches([][]metrics.Sample{samples}, nil)
}

// MetricSamplesToProtoBatches filters and encodes batches in collection order.
//
// Filtering happens before protobuf values are built, while each collector's
// sample slice remains owned by that collector.
func MetricSamplesToProtoBatches(
	batches [][]metrics.Sample,
	tags []metrics.Label,
) []*Metric {
	metricCount := 0
	for _, batch := range batches {
		metricCount += len(batch)
	}

	values := make([]*metrics.Sample, 0, metricCount)
	for _, batch := range batches {
		for sampleIdx := range batch {
			sample := &batch[sampleIdx]
			if len(tags) != 0 && !metrics.Matches(sample.Labels, tags) {
				continue
			}
			values = append(values, sample)
		}
	}
	return metricSamplePointersToProto(values)
}

func metricSamplePointersToProto(samples []*metrics.Sample) []*Metric {
	values := make([]Metric, len(samples))
	result := make([]*Metric, len(samples))
	var previousSample *metrics.Sample
	var previousLabels []*Label
	for idx, sample := range samples {
		labels := previousLabels
		if previousSample == nil || !slices.Equal(sample.Labels, previousSample.Labels) {
			labels = metricLabelsToProto(sample.Labels)
		}
		metricSampleToProto(&values[idx], sample, labels)
		result[idx] = &values[idx]
		previousSample = sample
		previousLabels = labels
	}
	return result
}

func metricSampleToProto(metric *Metric, sample *metrics.Sample, labels []*Label) {
	metric.Name = sample.Name
	metric.Labels = labels
	switch sample.Type {
	case metrics.SampleTypeCounter:
		metric.Value = &Metric_Counter{Counter: sample.Counter}
	case metrics.SampleTypeGauge:
		metric.Value = &Metric_Gauge{Gauge: sample.Gauge}
	case metrics.SampleTypeHistogram:
		buckets := make([]*Bucket, len(sample.Histogram))
		var totalCount uint64
		for idx, bucket := range sample.Histogram {
			totalCount += bucket.Count
			buckets[idx] = &Bucket{Count: bucket.Count, UpperBound: bucket.UpperBound}
		}
		metric.Value = &Metric_Histogram{
			Histogram: &Histogram{Buckets: buckets, TotalCount: totalCount},
		}
	}
}
