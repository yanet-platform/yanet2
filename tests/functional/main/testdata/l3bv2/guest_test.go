package guest_test

import (
	"context"
	"os"

	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	gateway "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	blackhole "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholepb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

func executables(t *testing.T, name string) []string {
	t.Helper()
	entries, err := filepath.Glob("/proc/[0-9]*/exe")
	require.NoError(t, err)
	var matches []string
	for _, entry := range entries {
		if target, err := os.Readlink(entry); err == nil && filepath.Base(target) == name {
			matches = append(matches, entry)
		}
	}
	return matches
}

// processDescriptor checks the time namespace while the selected process is alive.
func processDescriptor(t *testing.T, name string) (int, int) {
	t.Helper()
	matches := executables(t, name)
	require.Len(t, matches, 1)
	process, err := strconv.Atoi(filepath.Base(filepath.Dir(matches[0])))
	require.NoError(t, err)
	descriptor, err := unix.PidfdOpen(process, 0)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Close(descriptor) })
	target, err := os.Readlink(matches[0])
	require.NoError(t, err)
	require.Equal(t, name, filepath.Base(target))
	local, err := os.Stat("/proc/self/ns/time")
	require.NoError(t, err)
	remote, err := os.Stat(filepath.Join(filepath.Dir(matches[0]), "ns/time"))
	require.NoError(t, err)
	require.True(t, os.SameFile(local, remote), "%s uses a different time namespace", name)
	events, err := unix.Poll([]unix.PollFd{{Fd: int32(descriptor), Events: unix.POLLIN}}, 0)
	require.NoError(t, err)
	require.Zero(t, events, "%s exited during clock verification", name)
	return descriptor, process
}

// Pause packet workers only: the assigner must still accept the proposal.
func pauseWorkers(t *testing.T, process int) func() {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join("/proc", strconv.Itoa(process), "task", "*", "comm"))
	require.NoError(t, err)
	// Linux ties the debugger relationship to the calling OS thread.
	runtime.LockOSThread()
	paused := []int{}
	attached := 0
	resume := func() {
		if paused == nil {
			return
		}
		for _, thread := range paused {
			if err := unix.PtraceDetach(thread); err != nil {
				t.Errorf("resume worker %d: %v", thread, err)
				continue
			}
			attached--
		}
		paused = nil
		// Exiting while locked retires the tracer thread and releases any
		// worker that failed to reach a detachable stop.
		if attached != 0 {
			t.FailNow()
		}
		runtime.UnlockOSThread()
	}
	t.Cleanup(resume)
	for _, entry := range entries {
		name, err := os.ReadFile(entry)
		if os.IsNotExist(err) {
			continue
		}
		require.NoError(t, err)
		if string(name) != "yanet-worker\n" {
			continue
		}
		thread, err := strconv.Atoi(filepath.Base(filepath.Dir(entry)))
		require.NoError(t, err)
		require.NoError(t, unix.PtraceSeize(thread))
		attached++
		require.NoError(t, unix.PtraceInterrupt(thread))
		var state unix.WaitStatus
		for {
			_, err := unix.Wait4(thread, &state, unix.WALL, nil)
			if err != unix.EINTR {
				require.NoError(t, err)
				break
			}
		}
		require.True(t, state.Stopped())
		if state.TrapCause() != unix.PTRACE_EVENT_STOP {
			require.NoError(t, unix.PtraceCont(thread, int(state.StopSignal())))
			t.Fatalf("worker %d stopped for %v before the interrupt", thread, state.StopSignal())
		}
		paused = append(paused, thread)
	}
	require.NotEmpty(t, paused)
	return resume
}

func moduleGateway(t *testing.T) (context.Context, *grpc.ClientConn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	connection := fixtureConnection(t, "client")
	services, err := gateway.NewGatewayClient(connection).ListServices(ctx, &gateway.ListServicesRequest{})
	require.NoError(t, err)
	count := 0
	for _, service := range services.GetServices() {
		if service.GetBackend().GetName() == pb.L3BService_ServiceDesc.ServiceName {
			require.Equal(t, gateway.BackendKind_BACKEND_KIND_IN_PROCESS, service.GetKind())
			count++
		}
	}
	require.Equal(t, 1, count)
	processDescriptor(t, "yanet-controlplane")
	client := pb.NewL3BServiceClient(connection)
	_, err = client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{
		AssignmentId: []byte("assignment"), ActivationId: []byte("activation"),
	})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	return ctx, connection
}

func firstPublication(t *testing.T, ctx context.Context, connection *grpc.ClientConn) {
	t.Helper()
	client := pb.NewL3BServiceClient(connection)
	_, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "early"})
	require.Equal(t, codes.Unavailable, status.Code(err))
	// Resolution reaches the same publisher without requiring worker adoption.
	resolve := &pb.PrepareCreateRequest{
		Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "early", ResolveIncarnation: make([]byte, 32),
	}
	resolved, err := client.PrepareCreate(ctx, resolve)
	require.NoError(t, err)
	require.Equal(t, resolve.ResolveIncarnation, resolved.GetResolvedIncarnation())
	require.Empty(t, resolved.GetCurrentIncarnation())
	_, err = blackhole.NewBlackholeServiceClient(connection).UpdateConfig(ctx, &blackhole.UpdateConfigRequest{Name: "initial"})
	require.NoError(t, err)
	t.Log("Unavailable before first publication")
}

const storagePath = "/dev/hugepages/yanet"

// Test_Gateway_StorageReady runs after the interface appears and before control plane startup.
func Test_Gateway_StorageReady(t *testing.T) {
	require.Eventually(t, func() bool {
		storage, err := zone.AttachLive(storagePath)
		if err != nil {
			return false
		}
		defer storage.Close()
		return len(storage.Instances) == 1 && storage.Instances[0].Dp.WorkerCount > 0
	}, 15*time.Second, 50*time.Millisecond)
	require.Empty(t, executables(t, "yanet-controlplane"))
}

// Test_Gateway_DataplaneExit rejects reads and writes even with an outstanding permit.
func Test_Gateway_DataplaneExit(t *testing.T) {
	ctx, connection := moduleGateway(t)
	descriptor, _ := processDescriptor(t, "yanet-dataplane")
	firstPublication(t, ctx, connection)
	client := pb.NewL3BServiceClient(connection)
	prepare := &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "late"}
	grant, err := client.PrepareCreate(ctx, prepare)
	require.NoError(t, err)
	require.NoError(t, unix.PidfdSendSignal(descriptor, unix.SIGKILL, nil, 0))
	events, err := unix.Poll([]unix.PollFd{{Fd: int32(descriptor), Events: unix.POLLIN}}, 5000)
	require.NoError(t, err)
	require.Equal(t, 1, events)
	storage, err := zone.Attach(storagePath)
	require.NoError(t, err)
	defer storage.Close()
	_, err = client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	// Exercise admission with the generation lock unavailable.
	instance := storage.Instances[0]
	lockCtx, cancelLock := context.WithTimeout(ctx, time.Second)
	defer cancelLock()
	require.True(t, instance.LockContext(lockCtx, &instance.Cp.GenLock.Locked), "generation lock stayed busy")
	defer shm.UnlockSpin(&instance.Cp.GenLock.Locked)
	_, err = client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = client.PrepareCreate(ctx, prepare)
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "late", Services: pb.NewServiceList(nil)}, Permit: grant.GetPermit()})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = client.PrepareCreate(ctx, &pb.PrepareCreateRequest{})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	t.Log("dataplane exited; list, prepare and create returned Unavailable")
	_, err = gateway.NewGatewayClient(connection).ListServices(ctx, &gateway.ListServicesRequest{})
	require.NoError(t, err)
}

// Test_Gateway_ColdStart verifies that fresh storage fences previous tokens.
func Test_Gateway_ColdStart(t *testing.T) {
	ctx, connection := moduleGateway(t)
	firstPublication(t, ctx, connection)
	previous, err := os.ReadFile("l3b-incarnation")
	require.NoError(t, err)
	token, err := os.ReadFile("l3b-token")
	require.NoError(t, err)
	publishModule(t, ctx, connection)
	_, process := processDescriptor(t, "yanet-dataplane")
	client := pb.NewL3BServiceClient(connection)
	list, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, list.GetPage().GetMembers(), 1)
	member := list.GetPage().GetMembers()[0]
	require.Equal(t, "empty", member.GetName())
	original := member.GetIncarnation()
	require.NotEqual(t, previous, original)
	resolve := &pb.PrepareCreateRequest{
		Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "empty", ResolveIncarnation: original,
	}
	resolved, err := client.PrepareCreate(ctx, resolve)
	require.NoError(t, err)
	require.Equal(t, original, resolved.ResolvedIncarnation)
	require.Equal(t, original, resolved.CurrentIncarnation)
	require.Empty(t, resolved.Permit)
	config := boundModule(t, ctx, client)
	stored, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "empty"})
	require.NoError(t, err)
	expected, err := os.ReadFile("l3b-linked")
	require.NoError(t, err)
	require.Equal(t, expected, stored.GetPage().GetChunk())
	require.NotEqual(t, token, stored.GetPage().GetAccepted().GetToken())
	config.Metadata = new("updated")
	update := &pb.UpdateModuleConfigRequest{
		Config: config, ExpectedToken: token,
	}
	_, err = client.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	token = stored.GetPage().GetAccepted().GetToken()
	update.ExpectedToken = token
	refreshed, err := client.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.NotEqual(t, token, refreshed.Accepted.Token)
	token = refreshed.Accepted.Token
	update.ExpectedToken = token
	repeated, err := client.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.Equal(t, original, repeated.GetAccepted().GetIncarnation())
	require.Equal(t, token, repeated.GetAccepted().GetToken())
	update.ExpectedToken[0] ^= 1
	_, err = client.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	t.Log("previous deployment token rejected; equal update with fresh token retained version")
	grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "second"})
	require.NoError(t, err)
	require.EqualValues(t, 90000, grant.ValidForMs)
	second := &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "second", Services: pb.NewServiceList(nil)}, Permit: grant.GetPermit(),
	}
	update.ExpectedToken[0] ^= 1
	resume := pauseWorkers(t, process)
	done := make(chan error, 1)
	go func() {
		_, err := client.CreateModuleConfig(ctx, second)
		done <- err
	}()
	require.Eventually(t, func() bool {
		_, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
		return status.Code(err) == codes.Unavailable
	}, 5*time.Second, 50*time.Millisecond)
	observe := func(want pb.Adoption) *pb.PublicationStatusPage {
		response, err := client.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: "l3b-svc"})
		require.NoError(t, err)
		page := response.GetPage()
		require.Equal(t, want, page.GetAdoption())
		require.NotEmpty(t, page.GetTargetPublication())
		require.NotEmpty(t, page.GetCohort())
		require.NotEmpty(t, page.GetWorkers())
		require.NotEmpty(t, page.PolicyToken)
		require.NotEmpty(t, page.PolicyPublication)
		require.Len(t, page.Groups, 1)
		group := page.Groups[0]
		require.Equal(t, []byte("acl:rule 0"), group.SemanticId)
		require.Equal(t, page.PolicyToken, group.AccumulationId)
		require.Equal(t, page.PolicyPublication, group.Provenance)
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
		require.Len(t, group.Values, 1)
		require.NotNil(t, group.Values[0].Packets)
		require.NotNil(t, group.Values[0].Bytes)
		for _, worker := range page.GetWorkers() {
			require.Equal(t, want, worker.GetAdoption())
			if want == pb.Adoption_ADOPTION_ADOPTED {
				require.Equal(t, page.GetTargetPublication(), worker.GetPublication())
			} else {
				require.Empty(t, worker.GetPublication())
			}
		}
		return page
	}
	pending := observe(pb.Adoption_ADOPTION_PENDING)
	busy, cancelBusy := context.WithTimeout(ctx, 3*time.Second)
	defer cancelBusy()
	// Resolution needs the writer but does not wait for worker adoption.
	_, err = client.PrepareCreate(busy, resolve)
	require.Equal(t, codes.Unavailable, status.Code(err))
	results := make(chan error, 3)
	go func() {
		_, err := client.PrepareCreate(busy, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "third"})
		results <- err
	}()
	go func() {
		_, err := client.CreateModuleConfig(busy, second)
		results <- err
	}()
	go func() {
		_, err := client.UpdateModuleConfig(busy, update)
		results <- err
	}()
	for range 3 {
		err := <-results
		require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	}
	resume()
	require.NoError(t, <-done)
	resolved, err = client.PrepareCreate(ctx, resolve)
	require.NoError(t, err)
	require.Equal(t, original, resolved.GetCurrentIncarnation())
	adopted := observe(pb.Adoption_ADOPTION_ADOPTED)
	require.Equal(t, pending.GetTargetPublication(), adopted.GetTargetPublication())
	require.Equal(t, pending.GetCohort(), adopted.GetCohort())
	require.Equal(t, pending.GetAcceptedToken(), adopted.GetAcceptedToken())
	require.Equal(t, pending.PolicyToken, adopted.PolicyToken)
	require.Equal(t, pending.PolicyPublication, adopted.PolicyPublication)
	t.Logf("service adoption pending then adopted by %d workers with unchanged target", len(adopted.Workers))
	_, err = client.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	t.Log("busy publisher refused three concurrent writes; original create and retried update succeeded")
	list, err = client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, list.GetPage().GetMembers(), 2)
	require.Equal(t, original, list.GetPage().GetMembers()[0].GetIncarnation())
	require.Equal(t, "second", list.GetPage().GetMembers()[1].GetName())
	first, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, first.Page.NextCursor)
	continuation := &pb.ListModuleConfigsRequest{Cursor: first.Page.NextCursor}
	damaged := proto.CloneOf(continuation)
	damaged.Cursor[len(damaged.Cursor)/2] ^= 1
	invalid, err := client.ListModuleConfigs(ctx, damaged)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, invalid)
	wrong, err := client.ListServices(ctx, &pb.ListServicesRequest{Cursor: continuation.Cursor})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, wrong)
	last, err := client.ListModuleConfigs(ctx, continuation)
	require.NoError(t, err)
	require.Len(t, last.Page.Members, 1)
	require.Equal(t, "second", last.Page.Members[0].Name)
	t.Log("damaged and wrong-purpose cursors refused without a page; original cursor resumed")
	permit, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "temporary"})
	require.NoError(t, err)
	late, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "temporary"})
	require.NoError(t, err)
	for range 2 {
		closed, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{
			Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "temporary", ResolveIncarnation: late.PlannedIncarnation,
		})
		require.NoError(t, err)
		require.Equal(t, late.PlannedIncarnation, closed.ResolvedIncarnation)
		require.Nil(t, closed.CurrentIncarnation)
		require.Empty(t, closed.Permit)
	}
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "temporary", Services: pb.NewServiceList(nil)}, Permit: late.Permit,
	})
	require.Equal(t, codes.Aborted, status.Code(err))
	temporary, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "temporary", Services: pb.NewServiceList(nil)}, Permit: permit.Permit,
	})
	require.NoError(t, err)
	require.Equal(t, permit.PlannedIncarnation, temporary.Accepted.Incarnation)
	t.Log("late create refused after repeated resolution; independent permit accepted")
	_, err = client.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: "temporary", ExpectedToken: temporary.Accepted.Token})
	require.NoError(t, err)
	stale, err := client.ListModuleConfigs(ctx, continuation)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Nil(t, stale)
	fresh, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.True(t, proto.Equal(list, fresh))
	t.Log("restored module names and identities did not revive the cursor")
	checkDeletion(t, ctx, client, token)
}

// Test_Gateway_ModulePublication saves the identities needed by the cold start test.
func Test_Gateway_ModulePublication(t *testing.T) {
	ctx, connection := moduleGateway(t)
	publishModule(t, ctx, connection)
}

func publishModule(t *testing.T, ctx context.Context, connection *grpc.ClientConn) {
	t.Helper()
	_, process := processDescriptor(t, "yanet-dataplane")
	client := pb.NewL3BServiceClient(connection)
	_, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	resume := pauseWorkers(t, process)
	done := make(chan error, 1)
	go func() {
		_, err := blackhole.NewBlackholeServiceClient(connection).UpdateConfig(ctx, &blackhole.UpdateConfigRequest{Name: "bootstrap"})
		done <- err
	}()
	require.Eventually(t, func() bool {
		_, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
		return status.Code(err) == codes.Unavailable
	}, 5*time.Second, 50*time.Millisecond)
	_, err = client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "early"})
	require.Equal(t, codes.Unavailable, status.Code(err))
	t.Log("list and prepare returned Unavailable during worker adoption")
	resume()
	require.NoError(t, <-done)
	before, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.True(t, before.GetPage().GetComplete())
	require.Empty(t, before.GetPage().GetMembers())
	checkModuleNames(t, ctx, client)
	grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "empty"})
	require.NoError(t, err)
	request := &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "empty", Services: pb.NewServiceList(nil)}, Permit: grant.GetPermit()}
	result, err := client.CreateModuleConfig(ctx, request)
	require.NoError(t, err)
	require.NotEmpty(t, result.GetAccepted().GetToken())
	require.NotEmpty(t, result.GetAccepted().GetIncarnation())
	require.Equal(t, grant.PlannedIncarnation, result.Accepted.Incarnation)
	_, err = client.CreateModuleConfig(ctx, request)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	after, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, after.GetPage().GetMembers(), 1)
	member := after.GetPage().GetMembers()[0]
	require.Equal(t, "empty", member.GetName())
	require.Equal(t, result.GetAccepted().GetIncarnation(), member.GetIncarnation())
	require.NoError(t, os.WriteFile("l3b-incarnation", member.GetIncarnation(), 0600))
	t.Log("one v2 registration; empty bindings published; duplicate refused; identity matched")
	checkVirtualService(t, ctx, client)
	bind := &pb.UpdateModuleConfigRequest{Config: boundModule(t, ctx, client), ExpectedToken: result.GetAccepted().GetToken()}
	linked, err := client.UpdateModuleConfig(ctx, bind)
	require.NoError(t, err)
	require.Equal(t, member.GetIncarnation(), linked.GetAccepted().GetIncarnation())
	require.NotEqual(t, bind.GetExpectedToken(), linked.GetAccepted().GetToken())
	_, err = client.UpdateModuleConfig(ctx, bind)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.NoError(t, os.WriteFile("l3b-token", linked.GetAccepted().GetToken(), 0600))
	members, err := client.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: bind.Config.Services.Items()[0].Service})
	require.NoError(t, err)
	bind.Config.Confirmed = &pb.BindingList{Members: members.Page.Members}
	body, err := pb.EncodeModuleConfigExport(bind.Config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile("l3b-linked", body, 0600))
	t.Log("module linked to virtual service; previous token rejected")
}

// checkModuleNames keeps common prefixes live together to expose truncation.
func checkModuleNames(t *testing.T, ctx context.Context, client pb.L3BServiceClient) {
	t.Helper()
	prefix := strings.Repeat("m", 78)
	names := []string{prefix, prefix + "m", prefix + "n"}
	tokens := map[string][]byte{}
	for _, name := range names {
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: name})
		require.NoError(t, err)
		created, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: name, Services: pb.NewServiceList(nil)}, Permit: grant.Permit,
		})
		require.NoError(t, err)
		tokens[name] = created.Accepted.Token
	}
	_, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: prefix + "mm"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	list, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, list.Page.Members, len(names))
	for idx, name := range names {
		require.Equal(t, name, list.Page.Members[idx].Name)
		stored, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: name})
		require.NoError(t, err)
		require.Equal(t, tokens[name], stored.Page.Accepted.Token)
		_, err = client.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: name, ExpectedToken: tokens[name]})
		require.NoError(t, err)
	}
	t.Log("module names: distinct final byte at 79 bytes; 80 rejected")
}

// checkDeletion verifies the dependency order for a linked service.
func checkDeletion(t *testing.T, ctx context.Context, client pb.L3BServiceClient, token []byte) {
	t.Helper()
	const name = "l3b-svc"
	parent, err := client.GetService(ctx, &pb.GetServiceRequest{Name: name})
	require.NoError(t, err)
	service, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
	require.NoError(t, err)
	removeParent := &pb.DeleteServiceRequest{Name: name, ExpectedToken: parent.GetPage().GetAccepted().GetToken()}
	remove := &pb.DeleteVirtualServiceRequest{Name: name, ExpectedToken: service.GetPage().GetAccepted().GetToken()}
	_, err = client.DeleteService(ctx, removeParent)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = client.DeleteVirtualService(ctx, remove)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	retired, err := client.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequest{Name: name, ExpectedToken: remove.ExpectedToken})
	require.NoError(t, err)
	remove.ExpectedToken = retired.Accepted.Token
	_, err = client.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: "empty", ExpectedToken: token})
	require.NoError(t, err)
	_, err = client.DeleteVirtualService(ctx, remove)
	require.NoError(t, err)
	_, err = client.DeleteService(ctx, removeParent)
	require.NoError(t, err)
	_, err = client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
	require.Equal(t, codes.NotFound, status.Code(err))
	t.Log("linked deletions refused; module, virtual service and parent removed in order")
}

// boundModule names the exact service incarnation published in this guest.
func boundModule(t *testing.T, ctx context.Context, client pb.L3BServiceClient) *pb.ModuleConfig {
	t.Helper()
	service, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "l3b-svc"})
	require.NoError(t, err)
	target := &pb.ObjectRef{Name: "l3b-svc", Incarnation: service.Page.Accepted.Incarnation}
	list, err := client.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: target})
	require.NoError(t, err)
	require.True(t, list.Page.Complete)
	require.Len(t, list.Page.Members, 1)
	return &pb.ModuleConfig{Name: "empty", Metadata: new("linked"), Services: pb.NewServiceList([]*pb.ServiceBinding{{Service: target, MembershipRevision: list.Page.MembershipRevision}})}
}

func checkVirtualService(t *testing.T, ctx context.Context, client pb.L3BServiceClient) {
	t.Helper()
	const name = "l3b-svc"
	checkSessions := func(version *pb.AcceptedVersion) {
		t.Helper()
		result, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: name})
		require.NoError(t, err)
		page := result.GetPage()
		require.NoError(t, page.Validate())
		require.True(t, page.GetComplete())
		require.Empty(t, page.GetRecords())
		require.Equal(t, version.GetIncarnation(), page.GetVs().GetIncarnation())
		namespace, err := os.Readlink("/proc/self/ns/time")
		require.NoError(t, err)
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		require.NoError(t, err)
		require.Equal(t, "CLOCK_BOOTTIME:"+strings.TrimSpace(string(boot))+":"+namespace, string(page.GetClockDomain()))
		require.NotEmpty(t, page.GetChainId())
	}
	read := func() *pb.SnapshotPage {
		result, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		require.True(t, result.GetPage().GetComplete())
		return result.GetPage()
	}
	prepare := func(kind pb.Kind) []byte {
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		require.EqualValues(t, 90000, grant.ValidForMs)
		return grant.GetPermit()
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: name, PolicyRef: &pb.PolicyRef{Source: "guest", Key: name}, Permit: prepare(pb.Kind_KIND_SERVICE)})
	require.NoError(t, err)
	policy := &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "guest", Key: name}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}}
	_, err = client.ApplyServicePolicy(ctx, policy)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	acl := pb.NewL3BServiceClient(fixtureConnection(t, "acl"))
	_, err = acl.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "forbidden"})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = acl.UpdateService(ctx, &pb.UpdateServiceRequest{
		Name: name, ExpectedToken: parent.Accepted.Token, PolicyRef: &pb.PolicyRef{Source: "guest", Key: "other"},
	})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = acl.ApplyServicePolicy(ctx, policy)
	require.NoError(t, err)
	t.Log("Gateway rejected ACL Service permit and update and L3B policy write with PermissionDenied; original policy target accepted")
	service := &pb.VirtualService{Name: name, Parent: &pb.ObjectRef{Name: name, Incarnation: parent.GetAccepted().GetIncarnation()},
		MaxSessionSlots: new(uint32(1024)),
		Key:             &pb.VsKey{Vip: []byte{198, 51, 100, 10}, Protocol: pb.Transport_TRANSPORT_UDP.Enum(), Port: new(uint32(53))},
		Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(), SourceBaseIpv4: []byte{10, 0, 0, 1},
		SourceTemplateIpv6: &pb.Ipv6SourceTemplate{Address: []byte{0x20, 1, 0x0d, 0xb8, 15: 1}},
		Reals: pb.NewRealList([]*pb.Real{
			{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}, Port: new(uint32(0))}},
			{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}, InitialWeight: new(uint32(50))},
		}),
	}
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE), InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	checkSessions(created.GetAccepted())
	conflict, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: "overlap"})
	require.NoError(t, err)
	service.Name = "overlap"
	service.Key.Port = nil
	_, err = client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: conflict.GetPermit()})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	service.Name = name
	service.Key.Port = new(uint32(53))
	initial, _, states, err := pb.DecodeVirtualServiceExport(read().GetChunk())
	require.NoError(t, err)
	require.Equal(t, new(uint32(0)), initial.SessionTimeouts.TcpSyn)
	require.EqualValues(t, 321, initial.SessionTimeouts.GetTcpEstablished())
	require.EqualValues(t, 765, initial.SessionTimeouts.GetTcpTimeWait())
	_, err = client.ListSessions(ctx, &pb.ListSessionsRequest{Name: name, Limit: 1234})
	require.NoError(t, err)
	_, err = client.ListSessions(ctx, &pb.ListSessionsRequest{Name: name, Limit: 1235})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	t.Log("policy: permit 90000 ms, TCP classes 0/321/765 ms, list limit 1234")
	require.Len(t, states, 2)
	// Observations are sorted by key, independently of the authored order.
	withoutPort, portZero := states[0].Real, states[1].Real
	require.Nil(t, withoutPort.GetKey().Port)
	require.NotNil(t, portZero.GetKey().Port)
	require.Zero(t, portZero.GetKey().GetPort())
	require.False(t, *states[0].AdminEnabled)
	require.False(t, *states[1].AdminEnabled)
	change := &pb.UpdateRealServerStateRequest{Name: name, ExpectedToken: created.GetAccepted().GetToken(), Targets: []*pb.SetState{{Real: portZero, Enabled: new(true)}}}
	enabled, err := client.UpdateRealServerState(ctx, change)
	require.NoError(t, err)
	_, err = client.UpdateRealServerState(ctx, change)
	require.Equal(t, codes.Aborted, status.Code(err))
	setWeight := &pb.UpdateRealServerWeightRequest{
		Name: name, ExpectedToken: enabled.GetAccepted().GetToken(),
		Targets: []*pb.SetWeight{{Real: portZero, Weight: new(uint32(7))}},
	}
	weight, err := client.UpdateRealServerWeight(ctx, setWeight)
	require.NoError(t, err)
	current := read()
	require.Equal(t, created.GetAccepted().GetIncarnation(), current.GetAccepted().GetIncarnation())
	require.Equal(t, weight.GetAccepted().GetToken(), current.GetAccepted().GetToken())
	_, _, states, err = pb.DecodeVirtualServiceExport(current.GetChunk())
	require.NoError(t, err)
	require.Len(t, states, 2)
	require.True(t, *states[1].AdminEnabled)
	require.Equal(t, uint32(7), states[1].ConfiguredWeight)
	replace := &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: current.GetAccepted().GetToken()}
	service.Key.Port = new(uint32(54))
	_, err = client.UpdateVirtualService(ctx, replace)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	service.Key.Port = new(uint32(53))
	for _, explicit := range []string{"ops=false", "IPv6 prefix=/128"} {
		repeated := proto.CloneOf(replace)
		if explicit == "ops=false" {
			repeated.Vs.Ops = new(false)
		} else {
			repeated.Vs.SourceTemplateIpv6.PrefixLength = new(uint32(128))
		}
		result, err := client.UpdateVirtualService(ctx, repeated)
		require.NoError(t, err)
		require.True(t, proto.Equal(current.Accepted, result.Accepted))
		require.True(t, proto.Equal(current, read()))
		t.Logf("explicit %s retained VS token and export", explicit)
	}
	service.Reals.Items()[0].InitialWeight = new(uint32(9))
	replay, err := client.UpdateVirtualService(ctx, replace)
	require.NoError(t, err)
	require.Equal(t, replace.ExpectedToken, replay.GetAccepted().GetToken())
	service.Metadata = new("updated")
	changed, err := client.UpdateVirtualService(ctx, replace)
	require.NoError(t, err)
	require.NotEqual(t, replace.ExpectedToken, changed.GetAccepted().GetToken())
	_, err = client.UpdateVirtualService(ctx, replace)
	require.Equal(t, codes.Aborted, status.Code(err))
	current = read()
	descriptor, slots, updated, err := pb.DecodeVirtualServiceExport(current.GetChunk())
	require.NoError(t, err)
	require.Equal(t, "updated", descriptor.GetMetadata())
	require.Equal(t, uint32(64), slots)
	require.Len(t, updated, 2)
	require.Equal(t, portZero.GetIncarnation(), updated[1].Real.GetIncarnation())
	require.True(t, *updated[1].AdminEnabled)
	require.Equal(t, uint32(7), updated[1].ConfiguredWeight)
	t.Log("unlinked overlap and key change refused; replacement retained real identity, admin and weight")
	members := descriptor.GetReals().Items()
	require.Len(t, members, 2)
	require.NotNil(t, members[0].GetKey().Port)
	require.Nil(t, members[1].GetKey().Port)
	members[0], members[1] = members[1], members[0]
	setWeight.ExpectedToken = changed.GetAccepted().GetToken()
	reordered, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{
		Vs: descriptor, ExpectedToken: setWeight.ExpectedToken,
	})
	require.NoError(t, err)
	require.NotEqual(t, setWeight.ExpectedToken, reordered.GetAccepted().GetToken())
	_, err = client.UpdateRealServerWeight(ctx, setWeight)
	require.Equal(t, codes.Aborted, status.Code(err))
	setWeight.ExpectedToken = reordered.GetAccepted().GetToken()
	repeated, err := client.UpdateRealServerWeight(ctx, setWeight)
	require.NoError(t, err)
	require.Equal(t, setWeight.ExpectedToken, repeated.GetAccepted().GetToken())
	current = read()
	require.Equal(t, setWeight.ExpectedToken, current.GetAccepted().GetToken())
	require.Equal(t, created.GetAccepted().GetIncarnation(), current.GetAccepted().GetIncarnation())
	descriptor, _, updated, err = pb.DecodeVirtualServiceExport(current.GetChunk())
	require.NoError(t, err)
	require.Len(t, descriptor.GetReals().Items(), 2)
	require.Nil(t, descriptor.Reals.Items()[0].GetKey().Port)
	require.NotNil(t, descriptor.Reals.Items()[1].GetKey().Port)
	require.Len(t, updated, 2)
	require.Nil(t, updated[0].Real.GetKey().Port)
	require.Equal(t, withoutPort.GetIncarnation(), updated[0].Real.GetIncarnation())
	require.Equal(t, uint32(50), updated[0].ConfiguredWeight)
	require.False(t, *updated[0].AdminEnabled)
	require.NotNil(t, updated[1].Real.GetKey().Port)
	require.Zero(t, updated[1].Real.GetKey().GetPort())
	require.Equal(t, portZero.GetIncarnation(), updated[1].Real.GetIncarnation())
	require.Equal(t, uint32(7), updated[1].ConfiguredWeight)
	require.True(t, *updated[1].AdminEnabled)
	t.Log("reorder kept absent port weight 50 and port zero weight 7; stale replay aborted; current replay retained token")
	t.Log("service and virtual service created; stale token refused; admin and weight retained")
}
