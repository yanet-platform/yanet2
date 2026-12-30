package fwstate

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/grpcmetrics"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
)

// Option configures an FWStateService.
type Option func(*options)

// MutationObserver observes a mutation's lifecycle in the config
// store: before it enters the store's writer section, once an admitted
// mutation is about to touch shared memory inside that section, and as
// that work ends. A delete of a name the store does not hold reports only
// the first phase, even when it removes a config an earlier process left
// in shared memory. It observes synchronization but never controls it,
// and lets tests prove ordering between concurrent mutations.
type MutationObserver interface {
	ObserveFWStateMutation(operation, phase string)
}

// WithMutationObserver installs an observer receiving every mutation's
// lock lifecycle events.
func WithMutationObserver(observer MutationObserver) Option {
	return func(o *options) {
		o.Observer = observer
	}
}

// options holds the optional parameters for FWStateService construction.
type options struct {
	Metrics  grpcmetrics.Factory
	Observer MutationObserver
	Log      *zap.Logger
}

func newOptions() *options {
	return &options{
		Log: zap.NewNop(),
	}
}

// WithLog sets the service logger.
func WithLog(log *zap.Logger) Option {
	return func(o *options) {
		o.Log = log
	}
}

// WithMetrics enables collection of gRPC call metrics using the supplied
// factory.
//
// The factory owns label extraction and bucketing. The service injects its own
// retention provider at construction time. Use [NewMetricsFactory] to build a
// factory scoped to this module's services.
func WithMetrics(factory grpcmetrics.Factory) Option {
	return func(o *options) {
		o.Metrics = factory
	}
}

// NewMetricsFactory returns a [grpcmetrics.Factory] pre-bound to this module's
// own labeler and service filter, applying any extra options (e.g. custom
// histogram buckets) supplied by the caller.
//
// The [grpcmetrics.Retention] is injected by the service itself at construction
// time, so it must not be passed here.
func NewMetricsFactory(extra ...grpcmetrics.Option) grpcmetrics.Factory {
	opts := make([]grpcmetrics.Option, 0, len(extra)+2)
	opts = append(opts, grpcmetrics.WithLabeler(labeler))

	// Scope the collector to this module's own services.
	opts = append(opts, grpcmetrics.WithServiceFilter(
		func(service string) bool {
			return service == FWStateServiceName ||
				service == FWStateMetricsServiceName
		},
	))
	opts = append(opts, extra...)
	return grpcmetrics.NewFactory(opts...)
}

const (
	// moduleType is the registered shared-memory type for fwstate configs.
	moduleType = "fwstate"
)

// The two service names scope the module's metrics on a shared server.
var (
	FWStateServiceName        = fwstatefb.FWStateService_ServiceDesc.ServiceName
	FWStateMetricsServiceName = fwstatefb.MetricsService_ServiceDesc.ServiceName
)

// crudObserver forwards the shared core's mutation lifecycle to this
// module's observer.
type crudObserver struct {
	observer MutationObserver
}

func (m crudObserver) ObserveMutation(operation, phase string) {
	m.observer.ObserveFWStateMutation(operation, phase)
}

// Backend publishes complete snapshots and reads counters from one generation.
type Backend interface {
	Receiver() Backend
	Update(name string, config *fwstatefb.ShowConfigResponse) (crud.Handle, error)
	Delete(name string) error
	ModuleCounters(names []string) ([]CounterView, error)
}

// FWStateService implements the gRPC service for FWState management.
type FWStateService struct {
	fwstatefb.UnimplementedFWStateServiceServer

	// The immutable read snapshot outlives the shared-memory handle.
	receiver *crud.Core[*fwstatefb.ShowConfigResponse]
	core     *crud.Core[*fwstatefb.ShowConfigResponse]

	backend Backend

	metrics *grpcmetrics.ServerMetrics

	log *zap.Logger
}

// NewFWStateService creates a new FWState service.
//
// When the WithMetrics option is supplied, gRPC call metrics are collected and
// exposed through the module's MetricsService.
func NewFWStateService(
	backend Backend,
	options ...Option,
) *FWStateService {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}

	var coreOptions []crud.Option
	if opts.Observer != nil {
		coreOptions = append(coreOptions,
			crud.WithMutationObserver(crudObserver{observer: opts.Observer}))
	}

	m := &FWStateService{
		core:    crud.NewCore(backend, coreOptions...),
		backend: backend,
		log:     opts.Log,
	}
	if backend != nil {
		m.receiver = crud.NewCore(backend.Receiver(), coreOptions...)
	}
	if opts.Metrics != nil {
		m.metrics = opts.Metrics(m.retention)
	}

	return m
}

// UnaryServerInterceptor returns the service's gRPC metrics interceptor, or
// nil when metrics are not configured.
func (m *FWStateService) UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	if m.metrics == nil {
		return nil
	}

	return m.metrics.UnaryServerInterceptor()
}

func labeler(fullMethod string, request any) metrics.Labels {
	if named, ok := request.(interface{ Name() []byte }); ok {
		return metrics.Labels{"config": string(named.Name())}
	}
	return nil
}

func (m *FWStateService) UpdateConfig(
	ctx context.Context,
	request *fwstatefb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[fwstatefb.UpdateConfigResponse], error) {
	name := string(request.Name())
	m.log.Debug("update fwstate config", zap.String("config", name))

	err := m.store(request.Receive()).Mutate(name, func(current *fwstatefb.ShowConfigResponse, ok bool) (*fwstatefb.ShowConfigResponse, error) {
		next := request.Merge(current)
		if err := next.SyncConfig(nil).ValidateTarget(request.Receive()); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid sync config: %v", err)
		}
		return next, nil
	})
	if err != nil {
		return nil, crud.PublishError(name, err, fwstateshm.ErrInvalidConfig)
	}

	m.log.Info("updated fwstate module", zap.String("config", name))
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&fwstatefb.UpdateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[fwstatefb.UpdateConfigResponse](builder), nil
}

func (m *FWStateService) ShowConfig(
	ctx context.Context,
	request *fwstatefb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[fwstatefb.ShowConfigResponse], error) {
	name := string(request.Name())
	config, ok := m.store(request.Receive()).Get(name)
	if !ok {
		if !request.OkIfNotFound() {
			return nil, status.Errorf(codes.NotFound, "config %q not found", name)
		}
		builder := flatbuffers.NewBuilder(32)
		builder.Finish((&fwstatefb.ShowConfigResponseT{}).Pack(builder))
		return xgrpc.TakeFlatBuffer[fwstatefb.ShowConfigResponse](builder), nil
	}
	return xgrpc.WrapFlatBuffer[fwstatefb.ShowConfigResponse](config.Table().Bytes), nil
}

func (m *FWStateService) ListConfigs(
	ctx context.Context,
	request *fwstatefb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[fwstatefb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(128)
	builder.Finish((&fwstatefb.ListConfigsResponseT{Configs: m.store(request.Receive()).List()}).Pack(builder))
	return xgrpc.TakeFlatBuffer[fwstatefb.ListConfigsResponse](builder), nil
}

func (m *FWStateService) DeleteConfig(
	ctx context.Context,
	request *fwstatefb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[fwstatefb.DeleteConfigResponse], error) {
	name := string(request.Name())

	if err := m.store(request.Receive()).Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}

	m.log.Info("deleted fwstate module config", zap.String("name", name))
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&fwstatefb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[fwstatefb.DeleteConfigResponse](builder), nil
}

func (m *FWStateService) store(receive bool) *crud.Core[*fwstatefb.ShowConfigResponse] {
	if receive {
		return m.receiver
	}
	return m.core
}
