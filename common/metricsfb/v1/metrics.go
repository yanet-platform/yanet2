// Package metricsfb encodes the shared metrics contract for gRPC services.
package metricsfb

import (
	"fmt"
	"slices"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// NewRequest preserves repeated predicates and their order.
func NewRequest(tags ...metrics.Label) *xgrpc.FlatBuffer[GetMetricsRequest] {
	builder := flatbuffers.NewBuilder(64)
	offsets := make([]flatbuffers.UOffsetT, len(tags))
	for idx, tag := range tags {
		name := builder.CreateString(tag.Name)
		value := builder.CreateString(tag.Value)
		MetricTagStart(builder)
		MetricTagAddName(builder, name)
		MetricTagAddValue(builder, value)
		offsets[idx] = MetricTagEnd(builder)
	}
	vector := builder.CreateVectorOfTables(offsets)
	GetMetricsRequestStart(builder)
	GetMetricsRequestAddTags(builder, vector)
	builder.Finish(GetMetricsRequestEnd(builder))
	return xgrpc.TakeFlatBuffer[GetMetricsRequest](builder)
}

func (m *GetMetricsRequest) Validate() error {
	var tag MetricTag
	for idx := range m.TagsLength() {
		m.Tags(&tag, idx)
		if !utf8.Valid(tag.Name()) || !utf8.Valid(tag.Value()) {
			return fmt.Errorf("tag %d must be valid UTF-8", idx)
		}
	}
	return nil
}

// Predicates returns all tag filters, including multiple filters on one label.
func (m *GetMetricsRequest) Predicates() []metrics.Label {
	predicates := make([]metrics.Label, m.TagsLength())
	var tag MetricTag
	for idx := range predicates {
		m.Tags(&tag, idx)
		predicates[idx] = metrics.Label{Name: string(tag.Name()), Value: string(tag.Value())}
	}
	return predicates
}

// Encode filters each collector's own slice before writing the selected values.
func Encode(tags []metrics.Label, batches ...[]metrics.Sample) (*xgrpc.FlatBuffer[GetMetricsResponse], error) {
	count := 0
	if len(tags) == 0 {
		for _, batch := range batches {
			count += len(batch)
		}
	}
	encoder := NewEncoder(count)
	for _, batch := range batches {
		for idx := range batch {
			sample := &batch[idx]
			if !metrics.Matches(sample.Labels, tags) {
				continue
			}
			if err := encoder.Append(sample); err != nil {
				return nil, err
			}
		}
	}
	return encoder.Finish(), nil
}

// Encoder writes a snapshot incrementally, including series from a rule iterator.
type Encoder struct {
	builder      *flatbuffers.Builder
	offsets      []flatbuffers.UOffsetT
	labels       []metrics.Label
	labelOffsets []flatbuffers.UOffsetT
	labelVector  flatbuffers.UOffsetT
}

// NewEncoder accepts a size hint of zero for a filtered or streaming source.
func NewEncoder(count int) *Encoder {
	// Reserve room for the metric, scalar value and a short set of labels.
	return &Encoder{
		builder: flatbuffers.NewBuilder(max(256, count*128)),
		offsets: make([]flatbuffers.UOffsetT, 0, count),
	}
}

// Append copies the sample into the response before the next iteration.
func (m *Encoder) Append(sample *metrics.Sample) error {
	// A collector can supply arbitrary bytes. All clients must be able to
	// read the selected names and values as UTF-8 strings.
	if !utf8.ValidString(sample.Name) {
		return fmt.Errorf("metric name must be valid UTF-8")
	}
	for idx, label := range sample.Labels {
		if !utf8.ValidString(label.Name) || !utf8.ValidString(label.Value) {
			return fmt.Errorf("metric %q label %d must be valid UTF-8", sample.Name, idx)
		}
	}
	builder := m.builder
	name := builder.CreateSharedString(sample.Name)
	labels := m.encodeLabels(sample.Labels)
	var kind Value
	var value flatbuffers.UOffsetT
	switch sample.Type {
	case metrics.SampleTypeCounter:
		kind = ValueCounter
		CounterStart(builder)
		CounterAddValue(builder, sample.Counter)
		value = CounterEnd(builder)
	case metrics.SampleTypeGauge:
		kind = ValueGauge
		GaugeStart(builder)
		GaugeAddValue(builder, sample.Gauge)
		value = GaugeEnd(builder)
	case metrics.SampleTypeHistogram:
		kind = ValueHistogram
		var total uint64
		HistogramStartBucketsVector(builder, len(sample.Histogram))
		for _, bucket := range slices.Backward(sample.Histogram) {
			total += bucket.Count
			CreateBucket(builder, bucket.Count, bucket.UpperBound)
		}
		buckets := builder.EndVector(len(sample.Histogram))
		HistogramStart(builder)
		HistogramAddBuckets(builder, buckets)
		HistogramAddTotalCount(builder, total)
		value = HistogramEnd(builder)
	default:
		return fmt.Errorf("metric %q has unsupported type %d", sample.Name, sample.Type)
	}
	MetricStart(builder)
	MetricAddName(builder, name)
	MetricAddLabels(builder, labels)
	MetricAddValueType(builder, kind)
	MetricAddValue(builder, value)
	m.offsets = append(m.offsets, MetricEnd(builder))
	return nil
}

// Consecutive counters of one worker or rule can share the entire vector.
// When only a trailing label changes, reuse the common prefix of tables.
func (m *Encoder) encodeLabels(labels []metrics.Label) flatbuffers.UOffsetT {
	if slices.Equal(m.labels, labels) {
		return m.labelVector
	}
	prefix := 0
	for prefix < min(len(labels), len(m.labels)) && labels[prefix] == m.labels[prefix] {
		prefix++
	}
	m.labelOffsets = m.labelOffsets[:prefix]
	for _, label := range labels[prefix:] {
		name := m.builder.CreateSharedString(label.Name)
		value := m.builder.CreateString(label.Value)
		LabelStart(m.builder)
		LabelAddName(m.builder, name)
		LabelAddValue(m.builder, value)
		m.labelOffsets = append(m.labelOffsets, LabelEnd(m.builder))
	}
	m.labels = append(m.labels[:prefix], labels[prefix:]...)
	m.labelVector = m.builder.CreateVectorOfTables(m.labelOffsets)
	return m.labelVector
}

// Finish transfers the completed response to the transport.
func (m *Encoder) Finish() *xgrpc.FlatBuffer[GetMetricsResponse] {
	vector := m.builder.CreateVectorOfTables(m.offsets)
	GetMetricsResponseStart(m.builder)
	GetMetricsResponseAddMetrics(m.builder, vector)
	m.builder.Finish(GetMetricsResponseEnd(m.builder))
	return xgrpc.TakeFlatBuffer[GetMetricsResponse](m.builder)
}
