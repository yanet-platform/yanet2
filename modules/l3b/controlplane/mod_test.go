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
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	readinesspb "github.com/yanet-platform/yanet2/common/readinesspb/v1"
	"github.com/yanet-platform/yanet2/controlplane/gateway"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpbv2 "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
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
	client := l3bpbv2.NewL3BServiceClient(connection)
	response, err := client.ListModuleConfigs(ctx, &l3bpbv2.ListModuleConfigsRequest{})
	require.Nil(t, response)
	require.Equal(t, codes.Unavailable, status.Code(err))
	// A transport failure would also reject a request exceeding the page budget.
	_, err = client.ListModuleConfigs(ctx, &l3bpbv2.ListModuleConfigsRequest{Limit: ^uint32(0)})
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
	client := l3bpbv2.NewL3BServiceClient(connection)
	request := &l3bpbv2.PrepareCreateRequest{Kind: l3bpbv2.Kind_KIND_SERVICE.Enum(), Name: "Svc.test."}
	grant, err := client.PrepareCreate(ctx, request)
	require.NoError(t, err)
	require.NotEmpty(t, grant.GetPermit())
	_, err = client.CreateService(ctx, &l3bpbv2.CreateServiceRequest{PolicyRef: &l3bpbv2.PolicyRef{Source: "test", Key: "allow"}, Name: request.Name, Permit: grant.GetPermit()})
	require.NoError(t, err)
	request.Name = "bad/name"
	_, err = client.PrepareCreate(ctx, request)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = client.OpenHealthStream(ctx, &l3bpbv2.OpenHealthStreamRequest{
		AssignmentId: []byte("assignment"),
	})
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
	prepare := func(kind l3bpbv2.Kind) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &l3bpbv2.PrepareCreateRequest{Kind: kind.Enum(), Name: "candidate"})
		require.NoError(t, err)
		return grant.Permit
	}
	create := &l3bpbv2.CreateServiceRequest{PolicyRef: &l3bpbv2.PolicyRef{Source: "test", Key: "allow"}, Name: "candidate", Permit: prepare(l3bpbv2.Kind_KIND_SERVICE)}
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
	service.Parent = &l3bpbv2.ObjectRef{Name: "candidate", Incarnation: parent.Accepted.Incarnation}
	grant := prepare(l3bpbv2.Kind_KIND_VIRTUAL_SERVICE)
	free := owner.FreeSize()
	refuse = true
	_, err = publisher.CreateVirtualService(ctx, &l3bpbv2.CreateVirtualServiceRequest{
		Vs: service, Permit: grant, InitialSessionSlots: new(uint32(64)),
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = publisher.CreateService(ctx, create)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	require.Equal(t, free, owner.FreeSize())
	_, err = publisher.GetVirtualService(ctx, &l3bpbv2.GetVirtualServiceRequest{Name: "candidate"})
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
			request := &l3bpbv2.PrepareCreateRequest{
				Kind: l3bpbv2.Kind_KIND_MODULE_CONFIG.Enum(), Name: "late", ResolveIncarnation: make([]byte, 32),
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
			var result *l3bpbv2.PrepareCreateResponse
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
					// Only the pending resolution holds state. Without contention a
					// publisher with no assignments immediately returns Unavailable.
					ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
					_, err := publisher.OpenHealthStream(ctx, &l3bpbv2.OpenHealthStreamRequest{
						AssignmentId: []byte("probe"), ActivationId: []byte("epoch"),
					})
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
	client := l3bpbv2.NewL3BServiceClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	grant, err := client.PrepareCreate(ctx, &l3bpbv2.PrepareCreateRequest{
		Kind: l3bpbv2.Kind_KIND_MODULE_CONFIG.Enum(), Name: "edge",
	})
	require.NoError(t, err)
	empty := &l3bpbv2.ModuleConfig{Name: "edge", Services: &l3bpbv2.ServiceList{}}
	created, err := client.CreateModuleConfig(ctx, &l3bpbv2.CreateModuleConfigRequest{Config: empty, Permit: grant.GetPermit()})
	require.NoError(t, err)
	version := created.GetAccepted()
	require.Equal(t, int32(1), checks.Load())
	require.Equal(t, int32(1), deliveries.Load())
	require.NotEmpty(t, version.GetToken())
	invalidList := &l3bpbv2.ListModuleConfigsRequest{}
	field := protowire.AppendTag(nil, 1000, protowire.VarintType)
	invalidList.ProtoReflect().SetUnknown(protowire.AppendVarint(field, 1))
	_, err = client.ListModuleConfigs(ctx, invalidList)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	list, err := client.ListModuleConfigs(ctx, &l3bpbv2.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, list.GetPage().GetMembers(), 1)
	require.Equal(t, version.GetIncarnation(), list.GetPage().GetMembers()[0].GetIncarnation())
	update := &l3bpbv2.UpdateModuleConfigRequest{Config: empty, ExpectedToken: []byte("old")}
	_, err = client.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	update.ExpectedToken = version.GetToken()
	result, err := client.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.Equal(t, version.GetToken(), result.GetAccepted().GetToken())
	require.Equal(t, version.GetIncarnation(), result.GetAccepted().GetIncarnation())
	require.Equal(t, int32(1), checks.Load())
	require.Equal(t, int32(1), deliveries.Load())

	update.Config.Metadata = new("replacement")
	replaced, err := client.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	next := replaced.GetAccepted()
	require.Equal(t, version.GetIncarnation(), next.GetIncarnation())
	require.NotEmpty(t, next.GetToken())
	require.NotEqual(t, version.GetToken(), next.GetToken())
	require.Equal(t, int32(2), checks.Load())
	require.Equal(t, int32(2), deliveries.Load())

	// The same request now matches the data but carries the previous token.
	_, err = client.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	update.ExpectedToken = next.GetToken()
	replayed, err := client.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.Equal(t, next.GetToken(), replayed.GetAccepted().GetToken())
	require.Equal(t, next.GetIncarnation(), replayed.GetAccepted().GetIncarnation())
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
	serviceName := l3bpbv2.L3BService_ServiceDesc.ServiceName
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
	stream, err := ynpb.NewReadinessServiceClient(connection).Watch(watchCtx, &readinesspb.ReadyRequest{}, grpc.WaitForReady(true))
	require.NoError(t, err)
	for {
		response, err := stream.Recv()
		require.NoError(t, err)
		require.Len(t, response.Scopes, 1)
		if response.Scopes[0].State == readinesspb.State_STATE_READY {
			break
		}
	}
	discovery, err := ynpb.NewGatewayClient(connection).ListServices(ctx,
		&ynpb.ListServicesRequest{}, grpc.WaitForReady(true),
	)
	require.NoError(t, err)
	var matches int
	for _, service := range discovery.GetServices() {
		if service.GetBackend().GetName() == serviceName {
			matches++
			require.Equal(t, ynpb.BackendKind_BACKEND_KIND_IN_PROCESS, service.GetKind())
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
	require.NoError(t, module.Close())
	_, err = publisher.PrepareCreate(t.Context(), &l3bpbv2.PrepareCreateRequest{
		Kind: l3bpbv2.Kind_KIND_SERVICE.Enum(), Name: "late",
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
