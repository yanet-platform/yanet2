package operator

import (
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/metrics"
)

// Resource kinds reported via OnResourceUpdated.
const (
	kindPipeline    = "pipeline"
	kindDevicePlain = "device-plain"
	kindDeviceVlan  = "device-vlan"
)

// Metrics is the pipeline operator's own observability sink; the reconcile
// and gateway apply families come from the operator framework.
type Metrics struct {
	gateways []*GatewayMetrics
}

// NewMetrics combines the metrics of every gateway.
func NewMetrics(gateways []*GatewayMetrics) *Metrics {
	return &Metrics{
		gateways: gateways,
	}
}

func (m *Metrics) Collect() []*commonpb.Metric {
	out := []*commonpb.Metric{}
	for _, gateway := range m.gateways {
		out = append(out, gateway.Collect()...)
	}

	return out
}

// GatewayMetrics is the per-gateway implementation of
// GatewayActuatorMetricsObserver.
type GatewayMetrics struct {
	name string

	resourceUpdate       map[string]*metrics.Counter
	resourceUpdateErrors map[string]*metrics.Counter
}

func NewGatewayMetrics(name string) *GatewayMetrics {
	kinds := []string{kindPipeline, kindDevicePlain, kindDeviceVlan}

	resourceUpdate := make(map[string]*metrics.Counter, len(kinds))
	resourceUpdateErrors := make(map[string]*metrics.Counter, len(kinds))
	for _, kind := range kinds {
		resourceUpdate[kind] = &metrics.Counter{}
		resourceUpdateErrors[kind] = &metrics.Counter{}
	}

	return &GatewayMetrics{
		name:                 name,
		resourceUpdate:       resourceUpdate,
		resourceUpdateErrors: resourceUpdateErrors,
	}
}

func (m *GatewayMetrics) OnResourceUpdated(kind string, err error) {
	if counter, ok := m.resourceUpdate[kind]; ok {
		counter.Inc()
	}

	if err != nil {
		if counter, ok := m.resourceUpdateErrors[kind]; ok {
			counter.Inc()
		}
	}
}

func (m *GatewayMetrics) Collect() []*commonpb.Metric {
	gateway := commonpb.NewLabel("gateway", m.name)
	out := []*commonpb.Metric{}

	for kind, counter := range m.resourceUpdate {
		out = append(out, commonpb.NewMetricCounter(
			"pipeline_operator_resource_update_total",
			counter.Load(),
			gateway, commonpb.NewLabel("kind", kind),
		))
	}
	for kind, counter := range m.resourceUpdateErrors {
		out = append(out, commonpb.NewMetricCounter(
			"pipeline_operator_resource_update_errors_total",
			counter.Load(),
			gateway, commonpb.NewLabel("kind", kind),
		))
	}

	return out
}
