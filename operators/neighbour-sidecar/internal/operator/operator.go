package operator

import (
	"fmt"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/rcucache"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
)

// Observation carries discovered neighbours and source-local link bindings.
type Observation struct {
	Entries neigh.NexthopCacheView
	Links   rcucache.CacheView[int, string]
}

type options struct {
	Log *zap.Logger
}

func newOptions() *options {
	return &options{Log: zap.NewNop()}
}

// Option configures sidecar logging.
type Option func(*options)

// WithLog selects the logger shared by discovery and publication.
func WithLog(log *zap.Logger) Option {
	return func(o *options) {
		o.Log = log
	}
}

// NewOperator connects the shared kernel monitor to a snapshot publisher.
func NewOperator(cfg *Config, options ...Option) (*operator.Operator[Observation], error) {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	table := neigh.NewNeighTable()
	kernel, err := table.CreateSource(cfg.TableName.Unwrap(), cfg.DefaultPriority, true)
	if err != nil {
		return nil, fmt.Errorf("failed to create neighbour source: %w", err)
	}
	tracker := readiness.NewTracker(
		[]readiness.ScopeSpec{{
			Name:                        publicationScope,
			ExpectedObservationInterval: cfg.Reconcile.Interval.Unwrap(),
		}},
		readiness.WithDrainLatch(),
		readiness.WithLog(opts.Log),
	)
	publisher, err := NewPublisher(cfg, tracker, WithPublisherLog(opts.Log))
	if err != nil {
		return nil, err
	}
	// Every committed discovery is published whole; nothing is published
	// before the first one.
	desired := operator.NewLatest[Observation]()
	monitor := neigh.NewNeighMonitor(table, kernel,
		neigh.WithLog(opts.Log),
		neigh.WithLinkMap(cfg.LinkMap),
		neigh.WithUpdateInterval(cfg.UpdateInterval.Unwrap()),
		neigh.WithOnHealthy(func() {
			desired.Publish(Observation{
				Entries: kernel.Cache.View(),
				Links:   kernel.Links.View(),
			})
		}),
	)
	// The gateways are alternative transports to one receiver, so the
	// publisher is the only target, and it reports its readiness itself.
	return operator.NewOperator(
		[]operator.Target[Observation]{{Name: "receiver", Actuator: publisher}},
		desired,
		operator.WithLog(opts.Log),
		operator.WithReconcile(cfg.Reconcile),
		operator.WithGRPCServer(cfg.Server),
		operator.WithReadiness("neighbour_sidecar", tracker),
		operator.WithWorkers(monitor.Run),
	), nil
}
