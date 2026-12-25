/*
Package metrics provides thread-safe metric primitives for collecting
application telemetry data including counters, gauges, and histograms.
*/
package metrics

import (
	"cmp"
	"maps"
	"slices"
)

// Label is a name and value pair whose position is preserved on export.
type Label struct {
	Name  string
	Value string
}

func (m Label) GetName() string  { return m.Name }
func (m Label) GetValue() string { return m.Value }

// Labels holds the unordered part of a metric identity.
type Labels map[string]string

// LabelsFromMap returns labels in deterministic name order.
func LabelsFromMap(labels Labels) []Label {
	result := make([]Label, 0, len(labels))
	for name, value := range labels {
		result = append(result, Label{Name: name, Value: value})
	}
	slices.SortFunc(result, func(left, right Label) int {
		return cmp.Compare(left.Name, right.Name)
	})

	return result
}

// SampleType distinguishes counters from gauges even when both read zero.
type SampleType uint8

const (
	SampleTypeInvalid SampleType = iota
	SampleTypeCounter
	SampleTypeGauge
	SampleTypeHistogram
)

// Sample is a snapshot that collectors can export through any transport.
//
// The metric kind selects exactly one value. A histogram records raw counts
// per bucket, including the final bucket with upper bound +Inf. Callers must
// treat shared labels and buckets as read-only.
type Sample struct {
	Name      string
	Labels    []Label
	Type      SampleType
	Counter   uint64
	Gauge     float64
	Histogram []BucketSnapshot
}

// NewCounterSample records the exact unsigned counter value.
func NewCounterSample(name string, value uint64, labels ...Label) Sample {
	return Sample{
		Name:    name,
		Labels:  labels,
		Type:    SampleTypeCounter,
		Counter: value,
	}
}

// NewGaugeSample preserves the supplied label order.
func NewGaugeSample(name string, value float64, labels ...Label) Sample {
	return Sample{
		Name:   name,
		Labels: labels,
		Type:   SampleTypeGauge,
		Gauge:  value,
	}
}

// NewHistogramSample builds a histogram sample from raw bucket counts.
func NewHistogramSample(name string, buckets []BucketSnapshot, labels ...Label) Sample {
	return Sample{
		Name:      name,
		Labels:    labels,
		Type:      SampleTypeHistogram,
		Histogram: buckets,
	}
}

// GetLabels returns the shared, read-only labels in export order.
func (m Sample) GetLabels() []Label {
	return m.Labels
}

func (a Labels) Equals(b Labels) bool {
	return maps.Equal(a, b)
}

func (a Labels) Clone() Labels {
	return maps.Clone(a)
}

type MetricID struct {
	Name   string
	Labels Labels
}

func (a MetricID) Equals(b MetricID) bool {
	return a.Name == b.Name && a.Labels.Equals(b.Labels)
}

func (a MetricID) Clone() MetricID {
	return MetricID{
		Name:   a.Name,
		Labels: a.Labels.Clone(),
	}
}

type Metric[T any] struct {
	ID    MetricID
	Value T
}
