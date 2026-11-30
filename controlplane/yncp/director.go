package yncp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/yanet-platform/yanet2/common/go/xbackoff"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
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
//
// This is how the director drives lib/logging's C gate from a runtime
// level change without this package depending on cgo itself.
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
	shm     *ffi.SharedMemory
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
	var shm *ffi.SharedMemory
	// storage is the native view of the mapping; it borrows the mapping,
	// so it needs no release of its own.
	var storage *zone.Storage
	var storageErr error

	// The deferred release below covers every failure return from here to
	// the final success, so a failure path added later does not need its
	// own copy. shm stays nil if no attach ever succeeded.
	releaseShm := true
	defer func() {
		if releaseShm && shm != nil {
			if err := shm.Detach(); err != nil {
				log.Warn("failed to detach shared memory", zap.Error(err))
			}
		}
	}()

	bo := xbackoff.New(100*time.Millisecond, xbackoff.WithMax(2*time.Second))
	if err := bo.RunContext(waitCtx, func() error {
		if shm == nil {
			attached, err := ffi.AttachSharedMemory(cfg.MemoryPath)
			if err != nil {
				return fmt.Errorf("failed to attach to shared memory %q: %w", cfg.MemoryPath, err)
			}
			shm = attached
		}
		if !shm.DataplaneReady(cfg.Gateway.InstanceID.Unwrap()) {
			return errors.New("dataplane shared memory not ready")
		}
		// The native view needs every instance ready, as the natively
		// attached modules do; any other refusal of the storage is final.
		storage, storageErr = shm.Storage()
		if errors.Is(storageErr, zone.ErrNotReady) {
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
			builtin.NewInspect(cfg.Gateway.InstanceID.Unwrap(), shm, instance),
		),
		gateway.WithBuiltinService(
			builtin.NewPipeline(cfg.Gateway.InstanceID.Unwrap(), shm, builtin.WithPipelineLog(log)),
		),
		gateway.WithBuiltinService(
			builtin.NewFunction(cfg.Gateway.InstanceID.Unwrap(), shm, builtin.WithFunctionLog(log)),
		),
		gateway.WithBuiltinService(
			builtin.NewCounters(cfg.Gateway.InstanceID.Unwrap(), shm, builtin.WithCountersLog(log)),
		),
		gateway.WithBuiltinService(
			builtin.NewDevice(instance, cfg.MemoryPath, deviceOwners),
		),
		gateway.WithBuiltinService(
			builtin.NewMemory(cfg.Gateway.InstanceID.Unwrap(), shm),
		),
		gateway.WithLog(log),
		gateway.WithAtomicLogLevel(opts.LogLevel),
	}
	for _, service := range bundle.Services() {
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

	releaseShm = false

	return &Director{
		cfg:     cfg,
		shm:     shm,
		gateway: gw,
		log:     log,
	}, nil
}

// Close closes the YANET controlplane director.
func (m *Director) Close() error {
	return errors.Join(m.gateway.Close(), m.shm.Detach())
}

// Run runs the YANET controlplane director.
func (m *Director) Run(ctx context.Context) error {
	return m.gateway.Run(ctx)
}
