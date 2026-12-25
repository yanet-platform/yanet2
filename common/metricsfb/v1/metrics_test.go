package metricsfb_test

import (
	"math"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/common/metricsfb/metricstest"
	metricsfb "github.com/yanet-platform/yanet2/common/metricsfb/v1"
)

// Test_Encode_Values verifies the scalar kinds, exact counters and raw bucket
// counts in a snapshot spanning multiple sources.
func Test_Encode_Values(t *testing.T) {
	labels := []metrics.Label{{Name: "z", Value: "first"}, {Name: "a", Value: "last"}}
	samples := []metrics.Sample{
		metrics.NewCounterSample("exact", math.MaxUint64, labels...),
		metrics.NewGaugeSample("zero", 0, labels...),
		metrics.NewCounterSample("zero", 0),
		metrics.NewGaugeSample("temperature", -0.5),
		metrics.NewHistogramSample("duration", []metrics.BucketSnapshot{
			{Count: 1<<53 + 1, UpperBound: 1},
			{Count: 2, UpperBound: math.Inf(1)},
		}, labels...),
	}
	message, err := metricsfb.Encode(nil, samples[:2], nil, samples[2:])
	require.NoError(t, err)
	response := fbtest.Receive(message)
	require.Equal(t, samples, metricstest.Samples(response))
	var series metricsfb.Metric
	require.True(t, response.Metrics(&series, 4))
	var table flatbuffers.Table
	require.True(t, series.Value(&table))
	var histogram metricsfb.Histogram
	histogram.Init(table.Bytes, table.Pos)
	require.Equal(t, uint64(1<<53+3), histogram.TotalCount())
}

// Test_Encoder_ReusableLabels verifies that changing or shrinking the input
// slice cannot alter labels of previously appended counters.
func Test_Encoder_ReusableLabels(t *testing.T) {
	encoder := metricsfb.NewEncoder(0)
	labels := []metrics.Label{{Name: "config", Value: "test"}, {Name: "counter", Value: "first"}}
	sample := metrics.NewCounterSample("packets", 1, labels...)
	require.NoError(t, encoder.Append(&sample))
	labels[1].Value = "second"
	require.NoError(t, encoder.Append(&sample))
	sample.Labels = labels[:1]
	require.NoError(t, encoder.Append(&sample))
	labels[0].Value = "other"
	got := metricstest.Samples(fbtest.Receive(encoder.Finish()))
	require.Len(t, got, 3)
	require.Equal(t, "first", got[0].Labels[1].Value)
	require.Equal(t, "second", got[1].Labels[1].Value)
	require.Equal(t, []metrics.Label{{Name: "config", Value: "test"}}, got[2].Labels)
}

// Test_GetMetricsRequest_Predicates verifies repeated and empty filters and
// rejects invalid UTF-8 before the request reaches a collector.
func Test_GetMetricsRequest_Predicates(t *testing.T) {
	tags := []metrics.Label{{Name: "x", Value: "*"}, {Name: "x", Value: "v"}, {Name: "y", Value: ""}}
	request := fbtest.Receive(metricsfb.NewRequest(tags...))
	require.NoError(t, request.Validate())
	require.Equal(t, tags, request.Predicates())
	for _, tag := range []metrics.Label{{Name: "\xff"}, {Value: "\xff"}} {
		require.Error(t, fbtest.Receive(metricsfb.NewRequest(tag)).Validate())
	}
}

// Test_Encode_InvalidText verifies that a collector cannot publish a
// response that some clients would reject as invalid UTF-8.
func Test_Encode_InvalidText(t *testing.T) {
	for _, sample := range []metrics.Sample{
		metrics.NewCounterSample("\xff", 1),
		metrics.NewCounterSample("requests", 1, metrics.Label{Name: "\xff"}),
		metrics.NewCounterSample("requests", 1, metrics.Label{Name: "config", Value: "\xff"}),
	} {
		message, err := metricsfb.Encode(nil, []metrics.Sample{sample})
		require.ErrorContains(t, err, "UTF-8")
		require.Nil(t, message)
	}
}

// Test_Encode_UnknownType verifies that a bad sample cannot produce a
// response with a missing union payload.
func Test_Encode_UnknownType(t *testing.T) {
	response, err := metricsfb.Encode(nil, []metrics.Sample{{Name: "unknown"}})
	require.Error(t, err)
	require.Nil(t, response)
}
