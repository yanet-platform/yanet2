//go:build linux && (amd64 || arm64)

package l3boperator

import (
	"context"
	"time"

	"go.uber.org/zap"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// RunInventoryFixture executes one inventory pass with persisted ownership.
func RunInventoryFixture(ctx context.Context, config *Config, client pb.L3BServiceClient) error {
	// This single pass must sync the entire inventory even on slow container storage.
	fixture := *config
	fixture.Timeout = max(fixture.Timeout, 10*time.Second)
	runner := &process{config: &fixture, client: client, writers: map[string]chan struct{}{}, log: zap.NewNop()}
	for _, module := range config.Managed {
		runner.writers[module] = make(chan struct{}, 1)
	}
	lock, err := runner.claim()
	if err != nil {
		return err
	}
	defer lock.Close()
	defer runner.witnessFile.Close()
	return runner.parentsOnce(ctx)
}

// RunInventoryRoutes uses the authenticated test connection for every loop.
func RunInventoryRoutes(ctx context.Context, config *Config, client pb.L3BServiceClient) error {
	return RunInventoryCycles(ctx, config, client, nil)
}

func RunInventoryCycles(ctx context.Context, config *Config, client pb.L3BServiceClient, before func(string)) error {
	return (&process{config: config, client: client, log: zap.NewNop(), beforeCycle: before}).Run(ctx)
}
