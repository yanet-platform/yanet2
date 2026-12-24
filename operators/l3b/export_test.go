//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"errors"
	"time"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// runInventoryFixture executes one inventory pass with persisted ownership.
func runInventoryFixture(ctx context.Context, config *op.Config, client pb.L3BServiceClient) (failure error) {
	// This single pass must sync the entire inventory even on slow container storage.
	fixture := *config
	fixture.Timeout = max(fixture.Timeout, 30*time.Second)
	runner := op.NewProcess(&fixture, client)
	release, err := runner.Claim()
	if err != nil {
		return err
	}
	defer func() { failure = errors.Join(failure, release()) }()
	return runner.ReconcileOnce(ctx)
}
