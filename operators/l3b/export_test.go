//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"time"

	"go.uber.org/zap"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// RunInventoryFixture executes one inventory pass with persisted ownership.
func RunInventoryFixture(ctx context.Context, config *op.Config, client pb.L3BServiceClient) error {
	// This single pass must sync the entire inventory even on slow container storage.
	fixture := *config
	fixture.Timeout = max(fixture.Timeout, 30*time.Second)
	runner := op.ProcessFixture{Config: &fixture, Client: client, Log: zap.NewNop()}.New()
	lock, err := runner.Claim()
	if err != nil {
		return err
	}
	defer lock.Close()
	defer runner.CloseWitness()
	return runner.ReconcileOnce(ctx)
}

// RunInventoryRoutes uses the authenticated test connection for every loop.
func RunInventoryRoutes(ctx context.Context, config *op.Config, client pb.L3BServiceClient) error {
	return RunInventoryCycles(ctx, config, client, nil)
}

func RunInventoryCycles(ctx context.Context, config *op.Config, client pb.L3BServiceClient, before func(string)) error {
	return (op.ProcessFixture{Config: config, Client: client, Log: zap.NewNop(), BeforeCycle: before}.New()).Run(ctx)
}
