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

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

func nativeUnrdup(t *testing.T, options ...cpconfig.UpdateOption) *unrdup.UnrdupService {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"unrdup"}, ObjectTypes: []string{"l3b_ownership"}})
	owner, err := agent.Attach(dataplane.Instance(), "unrdup", 16<<20)
	require.NoError(t, err)
	return unrdup.NewUnrdupService(unrdup.NewBackend(owner, append(options, cpconfig.WithDelivery(dataplane.Deliver))...))
}

func readPublished(t *testing.T, service *unrdup.UnrdupService) *pb.ShowConfigResponseT {
	t.Helper()
	shown, err := showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "unrdup0"})
	require.NoError(t, err)
	require.Equal(t, "unrdup0", shown.Name)
	return shown
}

// Test_Unrdup_EmptyProjection verifies that an empty live configuration
// keeps its revision and allows another name to publish services.
func Test_Unrdup_EmptyProjection(t *testing.T) {
	service := nativeUnrdup(t)
	requests := []*pb.UpdateConfigRequestT{
		{Name: "alpha", Config: &pb.ConfigT{Services: []*pb.ServiceT{}}},
		{Name: "beta", Config: budgetConfig(1)},
	}
	revisions := map[string][]byte{}
	for _, request := range requests {
		created, err := updateConfig(service, t.Context(), request)
		require.NoError(t, err)
		require.Len(t, created.Revision, 32)
		revisions[request.Name] = created.Revision
	}

	for _, request := range requests {
		read, err := showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: request.Name})
		require.NoError(t, err)
		require.Equal(t, revisions[request.Name], read.Revision)
		require.Equal(t, request.Config, read.Config)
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
		_, err := updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{Name: "alpha", Config: &pb.ConfigT{}})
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
		_, err := updateConfig(service, ctx, &pb.UpdateConfigRequestT{Name: "beta", Config: &pb.ConfigT{}})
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
	_, err = showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "alpha"})
	require.NoError(t, err)
	_, err = showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "beta"})
	require.Equal(t, codes.NotFound, status.Code(err))

	lock := &dp.Instance().Cp.AgentLock.Locked
	require.True(t, atomic.CompareAndSwapUint32(lock, 0, 1))
	defer atomic.StoreUint32(lock, 0)
	for _, read := range []func(context.Context) error{
		func(ctx context.Context) error {
			_, err := listConfigs(service, ctx)
			return err
		},
		func(ctx context.Context) error {
			_, err := showConfig(service, ctx, &pb.ShowConfigRequestT{Name: "alpha"})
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

// Test_UnrdupService_EmptyReplacement verifies that an empty configuration
// clears all services and sources while a missing configuration is refused.
func Test_UnrdupService_EmptyReplacement(t *testing.T) {
	service := nativeUnrdup(t)
	config := validConfig()
	config.SourceV6 = nil

	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(pb.NewUpdateConfigRequest("unrdup0", config, nil)))
	require.NoError(t, err)
	require.Equal(t, config, readPublished(t, service).Config)

	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(pb.NewUpdateConfigRequest("unrdup0", nil, readPublished(t, service).Revision)))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Equal(t, config, readPublished(t, service).Config)

	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(pb.NewUpdateConfigRequest("unrdup0", &pb.ConfigT{}, readPublished(t, service).Revision)))
	require.NoError(t, err)
	empty := readPublished(t, service).Config
	require.Nil(t, empty.SourceV4)
	require.Nil(t, empty.SourceV6)
	require.Empty(t, empty.Services)
}

// Test_UnrdupService_RefusedReplacement verifies that invalid input never
// reaches the backend and failed publication leaves the previous read intact.
func Test_UnrdupService_RefusedReplacement(t *testing.T) {
	var failure error
	service := nativeUnrdup(t, cpconfig.WithInstallCheck(func() error { return failure }))
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(pb.NewUpdateConfigRequest("unrdup0", validConfig(), nil)))
	require.NoError(t, err)
	invalid := validConfig()
	invalid.Services[0].Endpoints = append(invalid.Services[0].Endpoints, &pb.EndpointT{Port: 65536, Protocol: pb.ProtocolPROTOCOL_UDP, VsIncarnation: identity(5)})
	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(pb.NewUpdateConfigRequest("unrdup0", invalid, readPublished(t, service).Revision)))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Contains(t, status.Convert(err).Message(), "endpoints[1]: port")

	require.Equal(t, validConfig(), readPublished(t, service).Config)

	failure = shmalloc.ErrNoMemory
	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(pb.NewUpdateConfigRequest("unrdup0", &pb.ConfigT{}, readPublished(t, service).Revision)))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Equal(t, validConfig(), readPublished(t, service).Config)
}

// Test_UnrdupService_ListAndDelete verifies that the name is visible only
// between publication and deletion. Missing reads and deletes return NotFound.
func Test_UnrdupService_ListAndDelete(t *testing.T) {
	service := nativeUnrdup(t)
	request := fbtest.Receive(pb.NewListConfigsRequest())
	list, err := service.ListConfigs(t.Context(), request)
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(list).ConfigsLength())

	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(pb.NewUpdateConfigRequest("unrdup0", validConfig(), nil)))
	require.NoError(t, err)
	list, err = service.ListConfigs(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, []string{"unrdup0"}, fbtest.Receive(list).UnPack().Configs)

	remove := fbtest.Receive(pb.NewDeleteConfigRequest("unrdup0", readPublished(t, service).Revision))
	deleted, err := service.DeleteConfig(t.Context(), remove)
	require.NoError(t, err)
	require.NotNil(t, fbtest.Receive(deleted))
	list, err = service.ListConfigs(t.Context(), request)
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(list).ConfigsLength())

	_, err = service.ShowConfig(t.Context(), fbtest.Receive(pb.NewShowConfigRequest("unrdup0", false)))
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = service.DeleteConfig(t.Context(), remove)
	require.Equal(t, codes.NotFound, status.Code(err))
}
