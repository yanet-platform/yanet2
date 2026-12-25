package acl

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpbconv "github.com/yanet-platform/yanet2/common/go/filterpbconv/v1"
	"github.com/yanet-platform/yanet2/common/go/grpcmetrics"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/internal/aclconv"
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

// aclConfig is the published payload: the accepted rule document with
// its fwstate-map object names, and the compile metadata captured when
// the module was built, so metrics never call into a handle.
type aclConfig struct {
	rules      []*aclpb.Rule
	fw4MapName string
	fw6MapName string
	info       aclshm.ConfigInfo
}

// Rules returns the rules held by the config.
func (m *aclConfig) Rules() []*aclpb.Rule {
	return m.rules
}

// Info returns the compile metadata of the config's module.
func (m *aclConfig) Info() aclshm.ConfigInfo {
	return m.info
}

// Fw4MapName returns the name of the referenced v4 fwstate-map object.
func (m *aclConfig) Fw4MapName() string {
	return m.fw4MapName
}

// Fw6MapName returns the name of the referenced v6 fwstate-map object.
func (m *aclConfig) Fw6MapName() string {
	return m.fw6MapName
}

// CaptureInfo copies the compile metadata out of the published module,
// so reads never call into a handle.
func (m *aclConfig) CaptureInfo(handle ModuleHandle) {
	m.info = *handle.GetInfo()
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
	rules, err := ConvertRules(payload.Rules())
	if err != nil {
		return nil, err
	}

	handle, err := m.backend.NewModule(
		name, rules, payload.Fw4MapName(), payload.Fw6MapName(),
	)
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

	payload.CaptureInfo(handle)
	return handle, nil
}

func (m *publishBackend) Delete(name string) error {
	return m.backend.DeleteModule(name)
}

// ACLService implements the gRPC ACL service.
type ACLService struct {
	aclpb.UnimplementedACLServiceServer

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
			infos[name] = config.Info()
		}
	}

	return infos
}

func labeler(fullMethod string, req any) metrics.Labels {
	switch r := req.(type) {
	case *aclpb.UpdateConfigRequest:
		return metrics.Labels{"config": r.GetName()}
	case *aclpb.DeleteConfigRequest:
		return metrics.Labels{"config": r.GetName()}
	case *aclpb.ShowConfigRequest:
		return metrics.Labels{"config": r.GetName()}
	default:
		return nil
	}
}

// ConvertRules builds native classifier inputs shared by pipeline and embedded ACLs.
func ConvertRules(reqRules []*aclpb.Rule) ([]aclshm.ACLRule, error) {
	transportCount := 0
	for idx, reqRule := range reqRules {
		if reqRule == nil {
			return nil, fmt.Errorf("rules[%d]: missing rule", idx)
		}
		if err := aclpb.ValidateTransports(reqRule.Transports); err != nil {
			return nil, fmt.Errorf("rules[%d]: %w", idx, err)
		}
		transportCount += len(reqRule.Transports)
	}
	transportStorage := make([]aclshm.Transport, transportCount)
	rules := make([]aclshm.ACLRule, 0, len(reqRules))
	for idx, reqRule := range reqRules {
		devices, err := filterpbconv.ToDevices(reqRule.Devices)
		if err != nil {
			return nil, err
		}
		src4s, err := filterpbconv.ToNet4sFromNetworks(reqRule.Sources4)
		if err != nil {
			return nil, err
		}
		dst4s, err := filterpbconv.ToNet4sFromNetworks(reqRule.Destinations4)
		if err != nil {
			return nil, err
		}
		src6s, err := filterpbconv.ToNet6sFromNetworks(reqRule.Sources6)
		if err != nil {
			return nil, err
		}
		dst6s, err := filterpbconv.ToNet6sFromNetworks(reqRule.Destinations6)
		if err != nil {
			return nil, err
		}
		protoRanges, err := filterpbconv.ToProtoRanges(reqRule.ProtoRanges)
		if err != nil {
			return nil, err
		}
		srcPortRanges, err := filterpbconv.ToPortRanges(reqRule.SrcPortRanges)
		if err != nil {
			return nil, err
		}
		dstPortRanges, err := filterpbconv.ToPortRanges(reqRule.DstPortRanges)
		if err != nil {
			return nil, err
		}
		transports, err := aclconv.Transports(
			reqRule.Transports,
			transportStorage,
		)
		if err != nil {
			return nil, err
		}
		transportStorage = transportStorage[len(transports):]
		actions, err := toActions(reqRule.Actions)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid actions in rule: %v", err)
		}
		fragment, err := filterpbconv.ToFragment(reqRule.Fragment)
		if err != nil {
			return nil, err
		}
		rule := aclshm.ACLRule{
			Actions:       actions,
			Counter:       reqRule.GetCounter(),
			Devices:       devices,
			Src4s:         src4s,
			Dst4s:         dst4s,
			Src6s:         src6s,
			Dst6s:         dst6s,
			ProtoRanges:   protoRanges,
			Transports:    transports,
			SrcPortRanges: srcPortRanges,
			DstPortRanges: dstPortRanges,
			Fragment:      fragment,
			Kind:          aclshm.RuleKind(reqRule.GetKind()),
		}
		if err := rule.ValidateKind(); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "rule %d: %v", idx, err)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

func (m *ACLService) UpdateConfig(
	ctx context.Context,
	req *aclpb.UpdateConfigRequest,
) (*aclpb.UpdateConfigResponse, error) {
	name := req.GetName()
	fw4MapName := req.GetFwtableNameV4()
	fw6MapName := req.GetFwtableNameV6()
	rules := req.GetRules()

	for idx, rule := range rules {
		if err := rule.ValidateConditions(); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "rules[%d]: %v", idx, err)
		}
	}

	err := m.core.Mutate(name, func(current *aclConfig, ok bool) (*aclConfig, error) {
		if ok && current.Fw4MapName() == fw4MapName && current.Fw6MapName() == fw6MapName &&
			slices.EqualFunc(current.Rules(), rules, equalRule) {
			return nil, crud.ErrUnchanged
		}

		return &aclConfig{
			rules:      proto.CloneOf(req).GetRules(),
			fw4MapName: fw4MapName,
			fw6MapName: fw6MapName,
		}, nil
	})
	if err != nil {
		return nil, crud.PublishError(name, err, aclshm.ErrInvalidRule, classify.ErrInvalidRule)
	}

	return &aclpb.UpdateConfigResponse{}, nil
}

func (m *ACLService) ShowConfig(
	ctx context.Context,
	req *aclpb.ShowConfigRequest,
) (*aclpb.ShowConfigResponse, error) {
	name := req.GetName()
	config, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	response := &aclpb.ShowConfigResponse{
		Name:          name,
		Rules:         config.Rules(),
		FwtableNameV4: config.Fw4MapName(),
		FwtableNameV6: config.Fw6MapName(),
	}

	return proto.CloneOf(response), nil
}

func (m *ACLService) ListConfigs(
	ctx context.Context,
	req *aclpb.ListConfigsRequest,
) (*aclpb.ListConfigsResponse, error) {
	return &aclpb.ListConfigsResponse{Configs: m.core.List()}, nil
}

func (m *ACLService) DeleteConfig(
	ctx context.Context,
	req *aclpb.DeleteConfigRequest,
) (*aclpb.DeleteConfigResponse, error) {
	name := req.GetName()
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}
	m.log.Info("successfully deleted ACL module config", zap.String("name", name))

	return &aclpb.DeleteConfigResponse{}, nil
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
	req *aclpb.GetRulesCountersRequest,
) (*aclpb.GetRulesCountersResponse, error) {
	name := req.GetName()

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

	result := make([]*aclpb.RuleCounter, 0)
	for _, group := range groups {
		location := groupLocation(group.Tags)
		if name != "" && location["module_name"] != name {
			continue
		}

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

			result = append(result, &aclpb.RuleCounter{
				Config:   location["module_name"],
				Device:   location["device"],
				Pipeline: location["pipeline"],
				Function: location["function"],
				Chain:    location["chain"],
				Counter:  counter.Name,
				Packets:  packets,
				Bytes:    bytes,
			})
		}
	}

	return &aclpb.GetRulesCountersResponse{Counters: result}, nil
}
