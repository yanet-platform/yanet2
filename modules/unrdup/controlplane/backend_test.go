//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
)

// Test_Unrdup_EmptyProjection verifies that an empty live configuration
// keeps its revision and allows another name to publish services.
func Test_Unrdup_EmptyProjection(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"unrdup"}, ObjectTypes: []string{"l3b_ownership"}})
	owner, err := agent.Attach(dataplane.Instance(), "unrdup", 16<<20)
	require.NoError(t, err)
	service := unrdup.NewUnrdupService(unrdup.NewBackend(owner, cpconfig.WithDelivery(dataplane.Deliver)))
	requests := []*pb.UpdateConfigRequest{
		{Name: "alpha", Config: &pb.Config{}},
		{Name: "beta", Config: budgetConfig(1)},
	}
	revisions := map[string][]byte{}
	for _, request := range requests {
		created, err := service.UpdateConfig(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, created.Revision, 32)
		revisions[request.Name] = created.Revision
	}

	for _, request := range requests {
		read, err := service.ShowConfig(t.Context(), &pb.ShowConfigRequest{Name: request.Name})
		require.NoError(t, err)
		require.Equal(t, revisions[request.Name], read.Revision)
		require.True(t, proto.Equal(request.Config, read.Config))
	}
}

// Test_Unrdup_WriterCancellation keeps the first proposal pending while a second caller times out.
func Test_Unrdup_WriterCancellation(t *testing.T) {
	dp := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"unrdup"}})
	owner, err := agent.Attach(dp.Instance(), "unrdup", 16<<20)
	require.NoError(t, err)
	entered, resume := make(chan struct{}), make(chan struct{})
	deliver := func(config *layout.DpConfig, generation *layout.CpConfigGen) error {
		if generation.Verdict.State == layout.CpConfigGenVerdictPrepare {
			close(entered)
			<-resume
		}
		return dp.Deliver(config, generation)
	}
	service := unrdup.NewUnrdupService(unrdup.NewBackend(owner, cpconfig.WithDelivery(deliver)))
	done := make(chan error, 1)
	go func() {
		_, err := service.UpdateConfig(t.Context(), &pb.UpdateConfigRequest{Name: "alpha", Config: &pb.Config{}})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("proposal stalled before delivery")
	case err := <-done:
		t.Fatalf("proposal did not reach delivery: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	waiting := make(chan error, 1)
	go func() {
		_, err := service.UpdateConfig(ctx, &pb.UpdateConfigRequest{Name: "beta", Config: &pb.Config{}})
		waiting <- err
	}()
	select {
	case err = <-waiting:
	case <-time.After(5 * time.Second):
		t.Error("writer ignored cancellation")
	}
	close(resume)
	require.NoError(t, <-done)
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	_, err = service.ShowConfig(t.Context(), &pb.ShowConfigRequest{Name: "alpha"})
	require.NoError(t, err)
	_, err = service.ShowConfig(t.Context(), &pb.ShowConfigRequest{Name: "beta"})
	require.Equal(t, codes.NotFound, status.Code(err))

	lock := &dp.Instance().Cp.AgentLock.Locked
	require.True(t, atomic.CompareAndSwapUint32(lock, 0, 1))
	defer atomic.StoreUint32(lock, 0)
	for _, read := range []func(context.Context) error{
		func(ctx context.Context) error {
			_, err := service.ListConfigs(ctx, &pb.ListConfigsRequest{})
			return err
		},
		func(ctx context.Context) error {
			_, err := service.ShowConfig(ctx, &pb.ShowConfigRequest{Name: "alpha"})
			return err
		},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		go func() { waiting <- read(ctx) }()
		select {
		case err := <-waiting:
			cancel()
			require.Equal(t, codes.DeadlineExceeded, status.Code(err))
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("read ignored cancellation")
		}
	}
}
