package modulebase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/common/go/xbackoff"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// readyTimeout bounds the wait for every dataplane instance of the storage
// to be ready when no deadline is given, as long as the director waits
// for its own.
const readyTimeout = 60 * time.Second

// nativeAttachment is an agent attached without cgo together with the
// mapping of the storage it lives in.
type nativeAttachment struct {
	Agent *agent.Agent

	storage *zone.Storage
}

// attachNative attaches the named agent once all instances in its storage
// are ready.
//
// A failed attach releases the mapping. A bus fault requires a process
// restart against the new arena.
func attachNative(cfg agent.AttachConfig, name string, opts *options) (*nativeAttachment, error) {
	log := opts.Log
	path := cfg.MemoryPath.Unwrap()
	instanceID := cfg.InstanceID.Unwrap()
	log.Debug("mapping shared memory",
		zap.String("agent", name),
		zap.Uint32("instance_id", instanceID),
		zap.Stringer("size", cfg.MemoryRequirements),
	)

	storage, err := attachReady(path, opts, log)
	if err != nil {
		return nil, fmt.Errorf("failed to attach to shared memory %q: %w", path, err)
	}
	if int(instanceID) >= len(storage.Instances) {
		return nil, errors.Join(
			fmt.Errorf("shared memory %q holds no dataplane instance %d", path, instanceID),
			storage.Close(),
		)
	}
	instance := storage.Instances[instanceID]
	guard := opts.RegistrationGuard
	if opts.CheckGeneration != nil {
		guard = func() bool {
			return instance.DataplaneAlive() && (opts.RegistrationGuard == nil || opts.RegistrationGuard())
		}
	}
	owner, err := agent.AttachGuarded(instance, name, uint64(cfg.MemoryRequirements.Unwrap()), opts.CheckGeneration, guard)
	if err != nil {
		return nil, errors.Join(
			fmt.Errorf("failed to attach agent to shared memory: %w", err),
			storage.Close(),
		)
	}
	return &nativeAttachment{Agent: owner, storage: storage}, nil
}

// attachReady waits for an empty file to be sized and for all instances
// to publish readiness. Other errors fail immediately.
func attachReady(path string, opts *options, log *zap.Logger) (*zone.Storage, error) {
	attach := zone.Attach
	if opts.CheckGeneration != nil {
		attach = zone.AttachLive
	}
	deadline := opts.ReadyDeadline
	if deadline.IsZero() {
		deadline = time.Now().Add(readyTimeout)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	retry := xbackoff.New(
		10*time.Millisecond,
		xbackoff.WithMax(2*time.Second),
		xbackoff.WithOnRetry(func(_ int, _ time.Duration, err error) {
			log.Debug("waiting for dataplane instances", zap.Error(err))
		}),
	)
	var storage *zone.Storage
	var attachErr error
	waitErr := retry.RunContext(ctx, func() error {
		storage, attachErr = attach(path)
		if errors.Is(attachErr, zone.ErrNotReady) {
			return attachErr
		}
		return nil
	})
	if waitErr != nil {
		return nil, fmt.Errorf("instances not ready by %s: %w", deadline.Format(time.RFC3339), attachErr)
	}
	return storage, attachErr
}

// Close unmaps the storage.
//
// The agent itself needs no detach: C's detach does nothing either.
func (m *nativeAttachment) Close() error {
	return m.storage.Close()
}
