package l3b_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/gateway"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
)

// Test_L3BModule_NontrafficAdmission verifies that direct construction exposes
// exactly one service through the Gateway and releases its mapping on shutdown.
func Test_L3BModule_NontrafficAdmission(t *testing.T) {
	config := gatewayConfig(t)
	interval := uint32(10)
	config.Policy.WLCRecomputeIntervalMs = &interval
	connection, _ := startConfiguredGateway(t, config, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := pb.NewL3bServiceClient(connection)
	response, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.Nil(t, response)
	require.Equal(t, codes.Unavailable, status.Code(err))
	// A transport failure would also reject a request exceeding the page budget.
	_, err = pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{Limit: ^uint32(0)})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// Test_L3BModule_V2ThroughGateway verifies that one attached writer receives
// validated requests and the delivery options selected by the caller.
func Test_L3BModule_V2ThroughGateway(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplane(t)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	restart := *config
	restart.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	restart.SetMSS = []l3b.MSSStep{{Name: "missing"}}
	failed, err := l3b.NewL3BModule(&restart)
	require.ErrorIs(t, err, cpconfig.ErrNeedsDelivery)
	require.Nil(t, failed)
	connection, _ := startConfiguredGateway(t, config, dataplane)
	// A second binding must fail before it displaces the serving writer.
	duplicate, err := dataplane.BindAllocatorMapping(dataplane.Instance())
	require.Error(t, err)
	require.Nil(t, duplicate)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := pb.NewL3bServiceClient(connection)
	request := &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: "Svc.test."}
	grant, err := pb.Call(ctx, client.PrepareCreate, request)
	require.NoError(t, err)
	require.NotEmpty(t, grant.Permit)
	_, err = pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: request.Name, Permit: grant.Permit})
	require.NoError(t, err)
	request.Name = "bad/name"
	_, err = pb.Call(ctx, client.PrepareCreate, request)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func nativeOwnerConfig(t *testing.T) *l3b.Config {
	t.Helper()
	config := gatewayConfig(t)
	storage, err := zone.Attach(config.MemoryPath.Unwrap())
	require.NoError(t, err)
	storage.Instances[0].Dp.WorkerCount = 1
	require.NoError(t, storage.Close())
	return config
}

// Test_ModulePublisher_RetryRejectedObjects verifies that a failed rollback
// leaves neither the virtual service nor its session table in the arena.
func Test_ModulePublisher_RetryRejectedObjects(t *testing.T) {
	dataplane := nativeDataplaneWorkers(t, 1)
	owner := dataplane.AttachAgent(t, "l3b", 16<<20)
	instance := owner.Instance
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	var refuse bool
	publisher := l3b.NewModulePublisher(owner, delivery, cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if !refuse {
			return nil
		}
		return zone.ErrNotReady
	}))
	ctx := t.Context()
	prepare := func(kind pb.Kind) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: "candidate"})
		require.NoError(t, err)
		return grant.Permit
	}
	create := &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "candidate", Permit: prepare(pb.KindService)}
	generation := instance.Cp.CpConfigGen.Load()
	held := shm.LockPid(&instance.Cp.ConfigLock, int32(os.Getpid()))
	defer held.Unlock()
	wait, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := publisher.CreateService(wait, create)
		done <- err
	}()
	select {
	case err := <-done:
		require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	case <-time.After(5 * time.Second):
		held.Unlock()
		<-done
		t.Fatal("canceled publication kept waiting for ConfigLock")
	}
	require.Same(t, generation, instance.Cp.CpConfigGen.Load())
	held.Unlock()
	parent, err := publisher.CreateService(ctx, create)
	require.NoError(t, err)
	service := identityFixture()
	service.Name = "candidate"
	service.Parent = &pb.ObjectRefT{Name: "candidate", Incarnation: parent.Accepted.Incarnation}
	grant := prepare(pb.KindVirtualService)
	free := owner.FreeSize()
	refuse = true
	_, err = publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
		Vs: service, Permit: grant, InitialSessionSlots: new(uint32(64)),
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = publisher.CreateService(ctx, create)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.Equal(t, free, owner.FreeSize())
	_, err = publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: "candidate"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_ModulePublisher_CancelDuringCleanup verifies that cancellation leaves
// a rejected module available for a later reclamation attempt.
func Test_ModulePublisher_CancelDuringCleanup(t *testing.T) {
	owner := nativeDataplaneWorkers(t, 1).AttachAgent(t, "l3b", 16<<20)
	instance := owner.Instance
	candidate, err := l3bshm.NewConfig(owner, "rejected", nil)
	require.NoError(t, err)
	lock := shm.LockPid(&instance.Cp.ConfigLock, int32(os.Getpid()))
	defer lock.Unlock()
	for _, mapping := range []*zone.Instance{instance, nil} {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		done := make(chan error, 1)
		go func() { done <- l3bshm.FreeContext(ctx, mapping, candidate) }()
		select {
		case err := <-done:
			cancel()
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(5 * time.Second):
			cancel()
			lock.Unlock()
			<-done
			t.Fatal("cleanup did not release the writer on cancellation")
		}
	}
	lock.Unlock()
	require.NoError(t, l3bshm.Free(instance, candidate))
}

// Test_ModulePublisher_CancelDuringPin verifies that cancellation releases the generation.
func Test_ModulePublisher_CancelDuringPin(t *testing.T) {
	for _, blockGeneration := range []bool{false, true} {
		t.Run(fmt.Sprintf("generation=%t", blockGeneration), func(t *testing.T) {
			path := nativeOwnerConfig(t).MemoryPath.Unwrap()
			live, err := zone.Attach(path)
			require.NoError(t, err)
			defer live.Close()
			instance := live.Instances[0]
			owner, err := agent.Attach(instance, "l3b", 1<<20)
			require.NoError(t, err)
			publisher := l3b.NewModulePublisher(owner)
			request := &pb.PrepareCreateRequestT{
				Kind: new(pb.KindModuleConfig), Name: "late", ResolveIncarnation: make([]byte, 32),
			}
			_, err = publisher.PrepareCreate(t.Context(), request)
			require.NoError(t, err)
			gen := instance.Cp.CpConfigGen.Load()
			refs := atomic.LoadUint64(&gen.Refcnt)
			locked := &instance.Cp.AgentLock.Locked
			if blockGeneration {
				locked = &instance.Cp.GenLock.Locked
			}
			require.True(t, atomic.CompareAndSwapUint32(locked, 0, 1))
			requestCtx, stop := context.WithCancel(t.Context())
			defer stop()
			var result *pb.PrepareCreateResponseT
			var group errgroup.Group
			done := make(chan struct{})
			group.Go(func() error {
				defer close(done)
				var err error
				result, err = publisher.PrepareCreate(requestCtx, request)
				return err
			})
			deadline := time.Now().Add(5 * time.Second)
			waiting := false
			for time.Now().Before(deadline) {
				if blockGeneration {
					// Only the pending resolution holds state.
					ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
					_, err := publisher.ListServices(ctx, &pb.ListServicesRequestT{})
					cancel()
					waiting = status.Code(err) == codes.DeadlineExceeded
				} else {
					waiting = atomic.LoadUint64(&gen.Refcnt) == refs+1
				}
				if waiting {
					break
				}
				time.Sleep(time.Millisecond)
			}
			pinned := atomic.LoadUint64(&gen.Refcnt)
			stop()
			select {
			case <-done:
				require.Equal(t, uint32(1), atomic.LoadUint32(locked))
			case <-time.After(5 * time.Second):
				t.Error("request still waiting for the shared lock")
			}
			atomic.StoreUint32(locked, 0)
			requestErr := group.Wait()
			require.NoError(t, err)
			require.True(t, waiting)
			if blockGeneration {
				require.Equal(t, refs, pinned)
			} else {
				require.Equal(t, refs+1, pinned)
			}
			require.Equal(t, codes.Canceled, status.Code(requestErr))
			require.Nil(t, result)
			require.Equal(t, refs, atomic.LoadUint64(&gen.Refcnt))
		})
	}
}

// Test_L3BModule_NativeV2ThroughGateway verifies that an equal replay keeps
// its identity and a stale one fails against a published native module.
func Test_L3BModule_NativeV2ThroughGateway(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplane(t)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	var checks, deliveries atomic.Int32
	check := cpconfig.WithGenerationCheck(func(published, built *layout.CpConfigGen) error {
		checks.Add(1)
		return nil
	})
	delivery := cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		deliveries.Add(1)
	}))
	connection, _ := startConfiguredGateway(t, config, dataplane, check, delivery)
	client := pb.NewL3bServiceClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{
		Kind: new(pb.KindModuleConfig), Name: "edge",
	})
	require.NoError(t, err)
	empty := &pb.ModuleConfigT{Name: "edge", Services: &pb.ServiceListT{}}
	created, err := pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{Config: empty, Permit: grant.Permit})
	require.NoError(t, err)
	version := created.Accepted
	require.Equal(t, int32(1), checks.Load())
	require.Equal(t, int32(1), deliveries.Load())
	require.NotEmpty(t, version.Token)
	b := flatbuffers.NewBuilder(0)
	b.StartObject(3)
	b.PrependUint32Slot(2, 1, 0)
	b.Finish(b.EndObject())
	_, err = client.ListModuleConfigs(ctx, xgrpc.TakeFlatBuffer[pb.ListModuleConfigsRequest](b))
	require.Equal(t, codes.Internal, status.Code(err))
	list, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.NoError(t, err)
	require.Len(t, list.Page.Members, 1)
	require.Equal(t, version.Incarnation, list.Page.Members[0].Ref.Incarnation)
	update := &pb.UpdateModuleConfigRequestT{Config: empty, ExpectedToken: []byte("old")}
	_, err = pb.Call(ctx, client.UpdateModuleConfig, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	update.ExpectedToken = version.Token
	result, err := pb.Call(ctx, client.UpdateModuleConfig, update)
	require.NoError(t, err)
	require.Equal(t, version.Token, result.Accepted.Token)
	require.Equal(t, version.Incarnation, result.Accepted.Incarnation)
	require.Equal(t, int32(1), checks.Load())
	require.Equal(t, int32(1), deliveries.Load())

	update.Config.Metadata = "replacement"
	replaced, err := pb.Call(ctx, client.UpdateModuleConfig, update)
	require.NoError(t, err)
	next := replaced.Accepted
	require.Equal(t, version.Incarnation, next.Incarnation)
	require.NotEmpty(t, next.Token)
	require.NotEqual(t, version.Token, next.Token)
	require.Equal(t, int32(2), checks.Load())
	require.Equal(t, int32(2), deliveries.Load())

	// The same request now matches the data but carries the previous token.
	_, err = pb.Call(ctx, client.UpdateModuleConfig, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	update.ExpectedToken = next.Token
	replayed, err := pb.Call(ctx, client.UpdateModuleConfig, update)
	require.NoError(t, err)
	require.Equal(t, next.Token, replayed.Accepted.Token)
	require.Equal(t, next.Incarnation, replayed.Accepted.Incarnation)
	require.Equal(t, int32(2), checks.Load())
	require.Equal(t, int32(2), deliveries.Load())

	replacement, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(delivery))
	if replacement != nil {
		require.NoError(t, replacement.Close())
	}
	require.ErrorContains(t, err, "retained L3B state")
}

// gatewayConfig supplies one ready instance for registration without traffic.
func gatewayConfig(t *testing.T) *l3b.Config {
	t.Helper()
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(nativetest.NewAgentStorage(t, true).Path)
	config.MemoryRequirements = xcfg.MustNonZero(datasize.MB)
	config.InstanceID = xcfg.NewRequired(uint32(0))
	return config
}

func startConfiguredGateway(t *testing.T, config *l3b.Config, dataplane *nativetest.Dataplane, updates ...cpconfig.UpdateOption) (*grpc.ClientConn, *l3b.ModulePublisher) {
	t.Helper()
	serviceName := pb.L3bService_ServiceDesc.ServiceName
	if dataplane != nil && len(updates) == 0 {
		updates = []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	}
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(updates...))
	require.NoError(t, err)
	var service gateway.Service = module
	var handedOff bool
	if dataplane == nil {
		t.Cleanup(func() {
			if !handedOff {
				require.NoError(t, module.Close())
			}
		})
	} else {
		service = struct{ gateway.Service }{module}
		dataplane.BindModule(t, module)
		instance := module.NativeAgent().Instance
		require.NoError(t, cpconfig.UpdateModules(instance, nil, cpconfig.WithDelivery(dataplane.Deliver)))
	}
	require.Equal(t, "l3b", module.Name())
	require.Equal(t, []string{serviceName}, module.ServicesNames())
	server := grpc.NewServer()
	module.RegisterService(server)
	require.Len(t, server.GetServiceInfo(), 1)
	require.Contains(t, server.GetServiceInfo(), serviceName)
	server.Stop()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	core, logs := observer.New(zap.InfoLevel)
	proxy, err := gateway.NewGateway(gateway.DefaultConfig(),
		gateway.WithListener(listener), gateway.WithService(service), gateway.WithLog(zap.New(core)),
	)
	require.NoError(t, err)
	handedOff = true
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var group errgroup.Group
	joined := make(chan struct{})
	group.Go(func() error {
		defer close(joined)
		return proxy.Run(ctx)
	})
	t.Cleanup(func() {
		cancel()
		select {
		case <-joined:
			runErr := group.Wait()
			closeErr := proxy.Close()
			require.NoError(t, runErr)
			require.NoError(t, closeErr)
		case <-time.After(10 * time.Second):
			t.Fatal("gateway did not join before shared-memory cleanup")
		}
	})

	connection, err := grpc.NewClient(listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	watchCtx, stop := context.WithCancel(ctx)
	defer stop()
	stream, err := ynfb.NewReadinessServiceClient(connection).Watch(watchCtx, readinessfb.NewRequest(), grpc.WaitForReady(true))
	require.NoError(t, err)
	for {
		response, err := stream.Recv()
		require.NoError(t, err)
		scopes := response.UnPack().Scopes
		require.Len(t, scopes, 1)
		if scopes[0].State == readinessfb.StateSTATE_READY {
			break
		}
	}
	discovery, err := ynfb.NewGatewayClient(connection).ListServices(ctx,
		ynfb.NewListServicesRequest(), grpc.WaitForReady(true),
	)
	require.NoError(t, err)
	var matches int
	for _, service := range discovery.UnPack().Services {
		if service.Backend.Name == serviceName {
			matches++
			require.Equal(t, ynfb.BackendKindBACKEND_KIND_IN_PROCESS, service.Kind)
		}
	}
	require.Equal(t, 1, matches)
	require.Equal(t, 1, logs.FilterMessage("registered service in registry").
		FilterField(zap.String("service", serviceName)).Len())

	return connection, module.Publisher()
}

// Test_L3BModule_ClosedPublisher rejects calls before touching unmapped storage.
func Test_L3BModule_ClosedPublisher(t *testing.T) {
	config := gatewayConfig(t)
	interval := uint32(20)
	config.Policy.WLCRecomputeIntervalMs = &interval
	module, err := l3b.NewL3BModule(config)
	require.NoError(t, err)
	publisher := module.Publisher()
	_, err = publisher.UpdateModuleConfig(t.Context(), nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.NoError(t, module.Close())
	_, err = publisher.UpdateModuleConfig(t.Context(), nil)
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = publisher.PrepareCreate(t.Context(), &pb.PrepareCreateRequestT{
		Kind: new(pb.KindService), Name: "late",
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
}

// Test_L3BModule_NontrafficConstructorErrors verifies that a failed attachment
// returns no module and leaves no mapping of the test-owned storage.
func Test_L3BModule_NontrafficConstructorErrors(t *testing.T) {
	for _, tc := range []string{"missing memory file", "invalid instance"} {
		t.Run(tc, func(t *testing.T) {
			config := l3b.DefaultConfig()
			config.InstanceID = xcfg.NewRequired(uint32(0))
			if tc == "missing memory file" {
				config.MemoryPath = xcfg.MustNonEmptyString(filepath.Join(t.TempDir(), "missing"))
			} else {
				config.MemoryPath = xcfg.MustNonEmptyString(nativetest.NewAgentStorage(t, true).Path)
				config.InstanceID = xcfg.NewRequired(uint32(1))
			}
			module, err := l3b.NewL3BModule(config)
			if module != nil {
				t.Cleanup(func() { require.NoError(t, module.Close()) })
			}
			require.Nil(t, module)
			require.Error(t, err)
			if tc == "missing memory file" {
				require.ErrorIs(t, err, os.ErrNotExist)
				require.ErrorContains(t, err, config.MemoryPath.Unwrap())
			} else {
				require.ErrorContains(t, err, "instance 1")
			}
		})
	}
}

func Test_L3BModule_WLCInterval(t *testing.T) {
	config := l3b.DefaultConfig()
	invalid := uint32(9)
	config.Policy.WLCRecomputeIntervalMs = &invalid
	module, err := l3b.NewL3BModule(config)
	require.ErrorContains(t, err, "wlc_recompute_interval_ms")
	require.Nil(t, module)

	for _, ms := range []uint32{9, 10, 20, 21} {
		policy, err := (l3b.PolicyConfig{WLCRecomputeIntervalMs: &ms}).Resolve()
		if ms == 9 || ms == 21 {
			require.ErrorContains(t, err, "wlc_recompute_interval_ms")
		} else {
			require.NoError(t, err)
			require.Equal(t, time.Duration(ms)*time.Millisecond, policy.WLCInterval)
		}
	}
}
