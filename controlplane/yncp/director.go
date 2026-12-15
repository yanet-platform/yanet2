package yncp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/yanet-platform/yanet2/common/go/xbackoff"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
)

// dataplaneReadyTimeout is the maximum time NewDirector will wait for the
// dataplane to finish initializing its shared memory before returning an error.
const dataplaneReadyTimeout = 60 * time.Second

type options struct {
	Log              *zap.Logger
	LogLevel         *zap.AtomicLevel
	LogLevelObserver func(zapcore.Level)
}

func newOptions() *options {
	return &options{
		Log: zap.NewNop(),
	}
}

// DirectorOption is a function that configures the YANET controlplane
// director.
type DirectorOption func(*options)

// WithLog sets the logger for the YANET controlplane director.
func WithLog(log *zap.Logger) DirectorOption {
	return func(o *options) {
		o.Log = log
	}
}

// WithAtomicLogLevel sets the atomic logger level for the YANET controlplane
// director.
//
// This level can be changed at runtime.
func WithAtomicLogLevel(level *zap.AtomicLevel) DirectorOption {
	return func(o *options) {
		o.LogLevel = level
	}
}

// WithLogLevelObserver registers a function called with the new level every
// time the logging RPC changes it, alongside the atomic Go level.
func WithLogLevelObserver(observer func(zapcore.Level)) DirectorOption {
	return func(o *options) {
		o.LogLevelObserver = observer
	}
}

// Director is the YANET controlplane director.
//
// This is an entry point for the YANET controlplane. Its main purposes is to
// initialize basic configuration, set up the Gateway API, sidecar gRPC
// services and run them.
type Director struct {
	cfg     *Config
	shm     *zone.Storage
	gateway *gateway.Gateway
	log     *zap.Logger
}

// NewDirector creates a new YANET controlplane director using specified
// config.
func NewDirector(cfg *Config, options ...DirectorOption) (*Director, error) {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}

	log := opts.Log
	log.Info("initializing YANET controlplane ...")
	log.Info("parsed config", zap.Any("config", cfg))

	log.Debug("waiting for dataplane shared memory",
		zap.String("path", cfg.MemoryPath),
		zap.Uint32("instance_id", cfg.Gateway.InstanceID.Unwrap()),
	)
	waitCtx, cancel := context.WithTimeout(context.Background(), dataplaneReadyTimeout)
	defer cancel()
	var storage *zone.Storage
	var storageErr error

	// Every constructor failure releases the mapping; success transfers
	// ownership to the director until its services have closed.
	releaseStorage := true
	defer func() {
		if releaseStorage && storage != nil {
			if err := storage.Close(); err != nil {
				log.Warn("failed to close shared memory", zap.Error(err))
			}
		}
	}()

	retry := xbackoff.New(
		100*time.Millisecond,
		xbackoff.WithMax(2*time.Second),
		xbackoff.WithOnRetry(func(_ int, _ time.Duration, err error) {
			log.Debug("waiting for dataplane instances", zap.Error(err))
		}),
	)
	if err := retry.RunContext(waitCtx, func() error {
		storage, storageErr = zone.Attach(cfg.MemoryPath)
		_, pathError := errors.AsType[*os.PathError](storageErr)
		if pathError || errors.Is(storageErr, zone.ErrNotReady) {
			return storageErr
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf(
			"dataplane shared memory not ready after %s: %w",
			dataplaneReadyTimeout,
			err,
		)
	}
	if storageErr != nil {
		return nil, fmt.Errorf("failed to read dataplane shared memory %q: %w", cfg.MemoryPath, storageErr)
	}
	instanceID := cfg.Gateway.InstanceID.Unwrap()
	if int(instanceID) >= len(storage.Instances) {
		return nil, fmt.Errorf("shared memory %q holds no dataplane instance %d", cfg.MemoryPath, instanceID)
	}
	instance := storage.Instances[instanceID]
	log.Info("dataplane shared memory ready", zap.Uint32("instance_id", instanceID))

	// Natively attached modules wait for the instances only for what is
	// left of the director's wait.
	readyDeadline, _ := waitCtx.Deadline()
	bundle, err := bundle.NewBundle(
		cfg.Modules,
		cfg.Devices,
		bundle.WithLog(log),
		bundle.WithReadyDeadline(readyDeadline),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize bundle: %w", err)
	}

	// A device deleted through the Device service is reclaimed through
	// the hosted service that published it, so its handle is released
	// with the registry entry.
	var deviceOwners []builtin.DeviceOwner
	for _, service := range bundle.Services() {
		if owner, ok := service.(builtin.DeviceOwner); ok {
			deviceOwners = append(deviceOwners, owner)
		}
	}

	gatewayOptions := []gateway.GatewayOption{
		gateway.WithBuiltinService(
			builtin.NewLogging(opts.LogLevel,
				builtin.WithLoggingLog(log),
				builtin.WithLoggingLevelObserver(opts.LogLevelObserver),
			),
		),
		gateway.WithBuiltinService(
			builtin.NewInspect(instance),
		),
		gateway.WithBuiltinService(
			builtin.NewPipeline(instance, builtin.WithPipelineLog(log)),
		),
		gateway.WithBuiltinService(
			builtin.NewFunction(instance, builtin.WithFunctionLog(log)),
		),
		gateway.WithBuiltinService(
			builtin.NewCounters(instance, builtin.WithCountersLog(log)),
		),
		gateway.WithBuiltinService(
			builtin.NewDevice(instance, cfg.MemoryPath, deviceOwners),
		),
		gateway.WithBuiltinService(
			builtin.NewMemory(instance),
		),
		gateway.WithLog(log),
		gateway.WithAtomicLogLevel(opts.LogLevel),
	}
	for _, service := range bundle.Services() {
		// A second gRPC hop would lose the authenticated health principal.
		if _, ok := service.(*l3b.L3BModule); ok {
			gatewayOptions = append(gatewayOptions, gateway.WithBuiltinService(service))
			continue
		}
		gatewayOptions = append(gatewayOptions, gateway.WithService(service))
	}

	gw, err := gateway.NewGateway(cfg.Gateway, gatewayOptions...)
	if err != nil {
		err = fmt.Errorf("failed to create gateway: %w", err)
		for _, service := range bundle.Services() {
			if closer, ok := service.(io.Closer); ok {
				err = errors.Join(err, closer.Close())
			}
		}
		return nil, err
	}

	releaseStorage = false

	return &Director{
		cfg:     cfg,
		shm:     storage,
		gateway: gw,
		log:     log,
	}, nil
}

// Close closes the YANET controlplane director.
func (m *Director) Close() error {
	return errors.Join(m.gateway.Close(), m.shm.Close())
}

// Run runs the YANET controlplane director.
func (m *Director) Run(ctx context.Context) error {
	return m.gateway.Run(ctx)
}
