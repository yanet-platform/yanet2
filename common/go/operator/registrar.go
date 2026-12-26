package operator

import (
	"context"
	"fmt"
	"time"

	"github.com/cenkalti/backoff/v5"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

type gatewayRegRunnerOptions struct {
	Interval    time.Duration
	DialOptions []grpc.DialOption
	Log         *zap.Logger
}

func newGatewayRegRunnerOptions() *gatewayRegRunnerOptions {
	return &gatewayRegRunnerOptions{
		Interval: DefaultRegisterInterval,
		Log:      zap.NewNop(),
	}
}

// GatewayRegRunner periodically re-registers operator services in all
// configured gateways.
type GatewayRegRunner struct {
	gateways []GatewayConfig
	services []string
	interval time.Duration
	endpoint string
	// dialOptions follow the defaults of every gateway connection.
	dialOptions []grpc.DialOption
	log         *zap.Logger
}

// GatewayRegRunnerOption configures NewGatewayRegRunner.
type GatewayRegRunnerOption func(*gatewayRegRunnerOptions)

// WithGatewayRegInterval sets the period between registration attempts.
//
// A non-positive period falls back to the default.
func WithGatewayRegInterval(d time.Duration) GatewayRegRunnerOption {
	return func(o *gatewayRegRunnerOptions) {
		o.Interval = d
	}
}

// WithGatewayRegDialOptions adds gRPC dial options to every gateway
// connection of the runner; they cannot replace its transport credentials.
func WithGatewayRegDialOptions(options ...grpc.DialOption) GatewayRegRunnerOption {
	return func(o *gatewayRegRunnerOptions) {
		o.DialOptions = append(o.DialOptions, options...)
	}
}

// WithGatewayRegLog sets the logger for the registration runner.
func WithGatewayRegLog(log *zap.Logger) GatewayRegRunnerOption {
	return func(o *gatewayRegRunnerOptions) {
		o.Log = log
	}
}

// NewGatewayRegRunner creates a registration runner for all configured
// gateways, advertising the given endpoint verbatim to each of them.
func NewGatewayRegRunner(
	gateways []GatewayConfig,
	services []string,
	endpoint string,
	options ...GatewayRegRunnerOption,
) *GatewayRegRunner {
	opts := newGatewayRegRunnerOptions()
	for _, o := range options {
		o(opts)
	}

	if opts.Interval <= 0 {
		opts.Log.Warn("non-positive gateway registration interval, falling back to default",
			zap.Duration("configured", opts.Interval),
			zap.Duration("default", DefaultRegisterInterval),
		)
		opts.Interval = DefaultRegisterInterval
	}

	return &GatewayRegRunner{
		gateways:    gateways,
		services:    services,
		interval:    opts.Interval,
		endpoint:    endpoint,
		dialOptions: opts.DialOptions,
		log:         opts.Log,
	}
}

// Run heartbeats the given service set to every configured gateway.
func (m *GatewayRegRunner) Run(ctx context.Context) error {
	if len(m.gateways) == 0 {
		m.log.Warn("no gateways configured for operator registration",
			zap.Strings("services", m.services),
		)
		return nil
	}

	// Every gateway and retry can send the same immutable announcement.
	registrations := make([]registration, len(m.services))
	for idx, name := range m.services {
		registrations[idx] = registration{Name: name, Request: ynfb.NewRegisterRequest(name, m.endpoint)}
	}

	wg, ctx := errgroup.WithContext(ctx)
	for _, cfg := range m.gateways {
		log := m.log.With(
			zap.String("gateway", cfg.Name),
			zap.String("gateway_endpoint", cfg.Endpoint.Unwrap()),
		)

		conn, err := DialGatewayWith(cfg, m.dialOptions, xgrpc.WithCertificateStoreLog(log))
		if err != nil {
			return err
		}

		heartbeat := &gatewayHeartbeat{
			client:          ynfb.NewGatewayClient(conn),
			gatewayEndpoint: cfg.Endpoint.Unwrap(),
			registrations:   registrations,
			interval:        m.interval,
			log:             log.With(zap.Strings("services", m.services)),
		}

		wg.Go(func() error {
			defer func() {
				if err := conn.Close(); err != nil {
					log.Warn("failed to close gateway connection", zap.Error(err))
				}
			}()

			return heartbeat.Run(ctx)
		})
	}

	return wg.Wait()
}

// gatewayRegisterer is the part of the gateway API the heartbeat calls.
type gatewayRegisterer interface {
	Register(
		ctx context.Context,
		request *xgrpc.FlatBuffer[ynfb.RegisterRequest],
		options ...grpc.CallOption,
	) (*ynfb.RegisterResponse, error)
}

type registration struct {
	Name    string
	Request *xgrpc.FlatBuffer[ynfb.RegisterRequest]
}

// gatewayHeartbeat keeps a service set registered in one gateway.
type gatewayHeartbeat struct {
	client          gatewayRegisterer
	gatewayEndpoint string
	registrations   []registration
	interval        time.Duration
	log             *zap.Logger
}

// Run registers the services, waits interval and repeats until ctx is
// cancelled.
func (m *gatewayHeartbeat) Run(ctx context.Context) error {
	defer m.log.Info("stopped gateway registration heartbeat")

	for {
		if err := m.registerServices(ctx); err != nil {
			m.log.Warn("failed to register in gateway", zap.Error(err))
		}

		timer := time.NewTimer(m.interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// registerServices registers every service in the gateway concurrently.
//
// The attempt lasts half the interval at most, so a gateway that never
// answers cannot hold the heartbeat past it.
func (m *gatewayHeartbeat) registerServices(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, m.interval/2)
	defer cancel()

	wg, ctx := errgroup.WithContext(ctx)
	for _, service := range m.registrations {
		wg.Go(func() error {
			return m.registerService(ctx, service)
		})
	}

	return wg.Wait()
}

// registerService registers one service at the advertised endpoint,
// retrying transient failures until the attempt ends.
func (m *gatewayHeartbeat) registerService(ctx context.Context, service registration) error {
	_, err := backoff.Retry(ctx, func() (*ynfb.RegisterResponse, error) {
		return m.register(ctx, service)
	})

	return err
}

// register makes one registration call and marks a rejection that no retry
// can fix as permanent.
func (m *gatewayHeartbeat) register(
	ctx context.Context,
	service registration,
) (*ynfb.RegisterResponse, error) {
	log := m.log.With(zap.String("service", service.Name))

	response, err := m.client.Register(ctx, service.Request)
	if err != nil {
		if isPermanentRegisterError(err) {
			log.Error("gateway rejected registration permanently, abandoning this attempt", zap.Error(err))
			return nil, backoff.Permanent(fmt.Errorf(
				"gateway %q permanently rejected registration of service %q: %w",
				m.gatewayEndpoint, service.Name, err,
			))
		}
		log.Warn("failed to register in gateway", zap.Error(err))
		return nil, err
	}

	switch response.Status() {
	case ynfb.RegistrationStatusREGISTRATION_STATUS_REGISTERED:
		log.Info("registered in gateway")
	case ynfb.RegistrationStatusREGISTRATION_STATUS_UPDATED:
		log.Info("updated registration in gateway")
	case ynfb.RegistrationStatusREGISTRATION_STATUS_RENEWED:
		log.Debug("registration renewed in gateway")
	default:
		log.Info("registered in gateway")
	}

	return response, nil
}

// isPermanentRegisterError reports whether the gateway rejected the request
// itself or the caller's identity, which a retry cannot change.
func isPermanentRegisterError(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument,
		codes.Unauthenticated,
		codes.PermissionDenied:
		return true
	default:
		return false
	}
}
