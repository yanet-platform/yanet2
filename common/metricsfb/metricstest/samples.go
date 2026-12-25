// Package metricstest reads metrics snapshots in service tests.
package metricstest

import (
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	metricsfb "github.com/yanet-platform/yanet2/common/metricsfb/v1"
)

// Samples decodes each series in wire order for comparison with the source.
func Samples(response *metricsfb.GetMetricsResponse) []metrics.Sample {
	samples := make([]metrics.Sample, response.MetricsLength())
	var metric metricsfb.Metric
	for idx := range samples {
		response.Metrics(&metric, idx)
		samples[idx] = sample(&metric)
	}
	return samples
}

func sample(metric *metricsfb.Metric) metrics.Sample {
	name := string(metric.Name())
	var labels []metrics.Label
	var label metricsfb.Label
	for idx := range metric.LabelsLength() {
		metric.Labels(&label, idx)
		labels = append(labels, metrics.Label{Name: string(label.Name()), Value: string(label.Value())})
	}
	var table flatbuffers.Table
	metric.Value(&table)
	switch metric.ValueType() {
	case metricsfb.ValueCounter:
		var counter metricsfb.Counter
		counter.Init(table.Bytes, table.Pos)
		return metrics.NewCounterSample(name, counter.Value(), labels...)
	case metricsfb.ValueGauge:
		var gauge metricsfb.Gauge
		gauge.Init(table.Bytes, table.Pos)
		return metrics.NewGaugeSample(name, gauge.Value(), labels...)
	case metricsfb.ValueHistogram:
		var histogram metricsfb.Histogram
		histogram.Init(table.Bytes, table.Pos)
		buckets := make([]metrics.BucketSnapshot, histogram.BucketsLength())
		var bucket metricsfb.Bucket
		for idx := range buckets {
			histogram.Buckets(&bucket, idx)
			buckets[idx] = metrics.BucketSnapshot{Count: bucket.Count(), UpperBound: bucket.UpperBound()}
		}
		return metrics.NewHistogramSample(name, buckets, labels...)
	default:
		panic("missing metric value")
	}
}
