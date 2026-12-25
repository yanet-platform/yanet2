package acl

import (
	"context"
	"errors"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/grpcmetrics"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
)

// ModuleHandle is a handle to an ACL module configuration written to
// shared memory. The handle is fully built at construction and never
// updated afterwards; Free releases it.
type ModuleHandle interface {
	Free() error
	Module() *layout.CpModule
	GetInfo() *aclshm.ConfigInfo
}

// Backend abstracts shared-memory operations for the ACL service.
type Backend interface {
	// NewModule allocates a new ACL module config in shared memory with
	// the ruleset compiled into it and the named fwstate-map objects
	// linked. The returned handle is not yet published to the dataplane.
	NewModule(
		name string,
		rules []aclshm.ACLRule,
		fw4MapName, fw6MapName string,
	) (ModuleHandle, error)
	// UpdateModule publishes handle to dp_config_gen so the dataplane
	// picks it up on the next round.
	UpdateModule(handle ModuleHandle) error
	// DeleteModule removes a module config from the dataplane.
	DeleteModule(name string) error
	// Pin pins the generation the dataplane runs now for counter and
	// position reads; the reader releases it when the read ends.
	Pin() (*zone.Generation, error)
}

// Option configures an ACLService.
type Option func(*options)

// options holds the optional parameters for ACLService construction.
type options struct {
	Metrics grpcmetrics.Factory
	Log     *zap.Logger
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

// WithMetrics sets the gRPC metrics factory.
//
// When unset, no metrics are collected.
func WithMetrics(factory grpcmetrics.Factory) Option {
	return func(o *options) {
		o.Metrics = factory
	}
}

// aclConfig retains the immutable request and compile metadata for readers.
// The decoded rules live only until the backend builds the module.
type aclConfig struct {
	Snapshot *aclsnapshot.Snapshot
	Rules    []aclshm.ACLRule
	Info     aclshm.ConfigInfo
}

// publishBackend adapts the two-phase compile and publish seam of the ACL
// backend to the single update of the shared core.
//
// The update captures the module's compile metadata into the payload
// before the core stores it, keeping the handle opaque to the reads.
type publishBackend struct {
	backend Backend
	log     *zap.Logger
}

func (m *publishBackend) Update(name string, payload *aclConfig) (crud.Handle, error) {
	map4, map6 := payload.Snapshot.MapNames()
	handle, err := m.backend.NewModule(name, payload.Rules, map4, map6)
	payload.Rules = nil
	if err != nil {
		return nil, err
	}

	if err := m.backend.UpdateModule(handle); err != nil {
		if err := handle.Free(); err != nil {
			m.log.Error("failed to free unpublished acl module",
				zap.Error(err))
		}
		return nil, fmt.Errorf("failed to update module: %w", err)
	}

	payload.Info = *handle.GetInfo()
	return handle, nil
}

func (m *publishBackend) Delete(name string) error {
	return m.backend.DeleteModule(name)
}

// ACLService implements the gRPC ACL service.
type ACLService struct {
	backend Backend
	core    *crud.Core[*aclConfig]
	metrics *grpcmetrics.ServerMetrics

	// moduleMetricsFlight coalesces concurrent structural counter
	// scrapes into one shared collection of per-position reads, run
	// without holding a config lock like every shared-memory read.
	moduleMetricsFlight metricsFlight[[]*commonpb.Metric]
	// ruleMetricsFlight coalesces concurrent per-rule counter reads of
	// both rule RPCs into one shared-memory read, equally without
	// holding a config lock.
	ruleMetricsFlight metricsFlight[[]zone.CounterGroup]

	log *zap.Logger
}

// NewACLService creates an ACL gRPC service backed by the given Backend.
func NewACLService(backend Backend, options ...Option) *ACLService {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}

	m := &ACLService{
		backend: backend,
		core: crud.NewCore[*aclConfig](&publishBackend{
			backend: backend,
			log:     opts.Log,
		}),
		moduleMetricsFlight: newMetricsFlight[[]*commonpb.Metric]("module_metrics"),
		ruleMetricsFlight:   newMetricsFlight[[]zone.CounterGroup]("rule_metrics"),
		log:                 opts.Log,
	}
	if opts.Metrics != nil {
		m.metrics = opts.Metrics(m.retention)
	}

	return m
}

// UnaryServerInterceptor returns the service's gRPC metrics interceptor, or nil
// when metrics are not configured.
func (m *ACLService) UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	if m.metrics == nil {
		return nil
	}

	return m.metrics.UnaryServerInterceptor()
}

// retention keeps metrics for active configs.
func (m *ACLService) retention() func(metrics.MetricID) bool {
	names := m.core.List()
	live := make(map[string]struct{}, len(names))
	for _, name := range names {
		live[name] = struct{}{}
	}

	return func(id metrics.MetricID) bool {
		config := id.Labels["config"]
		if config == "" {
			return true
		}

		_, ok := live[config]
		return ok
	}
}

// configInfos returns the compile metadata of every published config.
func (m *ACLService) configInfos() map[string]aclshm.ConfigInfo {
	names := m.core.List()
	infos := make(map[string]aclshm.ConfigInfo, len(names))
	for _, name := range names {
		if config, ok := m.core.Get(name); ok {
			infos[name] = config.Info
		}
	}

	return infos
}

func labeler(fullMethod string, request any) metrics.Labels {
	switch message := request.(type) {
	case *aclfb.UpdateConfigRequest:
		return metrics.Labels{"config": string(message.Name())}
	case *aclfb.DeleteConfigRequest:
		return metrics.Labels{"config": string(message.Name())}
	case *aclfb.ShowConfigRequest:
		return metrics.Labels{"config": string(message.Name())}
	default:
		return nil
	}
}

func (m *ACLService) UpdateConfig(
	ctx context.Context,
	request *aclfb.UpdateConfigRequest,
) (*xgrpc.FlatBuffer[aclfb.UpdateConfigResponse], error) {
	snapshot, rules, err := aclsnapshot.TakeRequest(request)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	name := snapshot.Name()
	err = m.core.Mutate(name, func(current *aclConfig, ok bool) (*aclConfig, error) {
		if ok && current.Snapshot.Equal(snapshot) {
			return nil, crud.ErrUnchanged
		}
		return &aclConfig{Snapshot: snapshot, Rules: rules}, nil
	})
	if err != nil {
		return nil, crud.PublishError(name, err, aclshm.ErrInvalidRule, classify.ErrInvalidRule)
	}

	builder := flatbuffers.NewBuilder(16)
	aclfb.UpdateConfigResponseStart(builder)
	builder.Finish(aclfb.UpdateConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[aclfb.UpdateConfigResponse](builder), nil
}

func (m *ACLService) ShowConfig(
	ctx context.Context,
	request *aclfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[aclfb.ShowConfigResponse], error) {
	name := string(request.Name())
	config, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}
	return config.Snapshot.ShowConfig(), nil
}

func (m *ACLService) ListConfigs(
	ctx context.Context,
	request *aclfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[aclfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(0)
	names := m.core.List()
	offsets := make([]flatbuffers.UOffsetT, len(names))
	for idx, name := range names {
		offsets[idx] = builder.CreateString(name)
	}
	configs := builder.CreateVectorOfTables(offsets)
	aclfb.ListConfigsResponseStart(builder)
	aclfb.ListConfigsResponseAddConfigs(builder, configs)
	builder.Finish(aclfb.ListConfigsResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[aclfb.ListConfigsResponse](builder), nil
}

func (m *ACLService) DeleteConfig(
	ctx context.Context,
	request *aclfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[aclfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}
	m.log.Info("successfully deleted ACL module config", zap.String("name", name))

	builder := flatbuffers.NewBuilder(16)
	aclfb.DeleteConfigResponseStart(builder)
	builder.Finish(aclfb.DeleteConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[aclfb.DeleteConfigResponse](builder), nil
}

// GetRulesCounters returns the per-rule counters of the named config, or of
// every config when the request names none.
//
// The counters come from the same merged read the rule metrics scrape
// uses, so the two requests never read the family concurrently.
// Counters whose packets and bytes are both zero across all workers are
// omitted, matching the metrics read.
func (m *ACLService) GetRulesCounters(
	ctx context.Context,
	request *aclfb.GetRulesCountersRequest,
) (*xgrpc.FlatBuffer[aclfb.GetRulesCountersResponse], error) {
	name := string(request.Name())

	if name != "" {
		if _, ok := m.core.Get(name); !ok {
			return nil, status.Errorf(codes.NotFound, "config %q not found", name)
		}
	}

	groups, err := m.readRuleCounterGroups(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, status.Errorf(
			codes.Internal, "failed to read rule counters: %v", err,
		)
	}

	builder := flatbuffers.NewBuilder(0)
	var offsets []flatbuffers.UOffsetT
	for _, group := range groups {
		location := groupLocation(group.Tags)
		if name != "" && location["module_name"] != name {
			continue
		}

		var config, device, pipeline, function, chain flatbuffers.UOffsetT
		for _, counter := range group.Counters {
			var packets, bytes uint64
			for _, workerVals := range counter.Values {
				if len(workerVals) > 0 {
					packets += workerVals[0]
				}
				if len(workerVals) > 1 {
					bytes += workerVals[1]
				}
			}

			if packets == 0 && bytes == 0 {
				continue
			}

			if config == 0 {
				config = builder.CreateSharedString(location["module_name"])
				device = builder.CreateSharedString(location["device"])
				pipeline = builder.CreateSharedString(location["pipeline"])
				function = builder.CreateSharedString(location["function"])
				chain = builder.CreateSharedString(location["chain"])
			}
			counterName := builder.CreateString(counter.Name)
			aclfb.RuleCounterStart(builder)
			aclfb.RuleCounterAddConfig(builder, config)
			aclfb.RuleCounterAddDevice(builder, device)
			aclfb.RuleCounterAddPipeline(builder, pipeline)
			aclfb.RuleCounterAddFunction(builder, function)
			aclfb.RuleCounterAddChain(builder, chain)
			aclfb.RuleCounterAddCounter(builder, counterName)
			aclfb.RuleCounterAddPackets(builder, packets)
			aclfb.RuleCounterAddBytes(builder, bytes)
			offsets = append(offsets, aclfb.RuleCounterEnd(builder))
		}
	}

	counters := builder.CreateVectorOfTables(offsets)
	aclfb.GetRulesCountersResponseStart(builder)
	aclfb.GetRulesCountersResponseAddCounters(builder, counters)
	builder.Finish(aclfb.GetRulesCountersResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[aclfb.GetRulesCountersResponse](builder), nil
}
