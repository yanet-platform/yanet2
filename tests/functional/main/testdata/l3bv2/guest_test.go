package guest_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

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
	connection, err := grpc.NewClient("127.0.0.1:8080", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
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
	require.Equal(t, codes.Unavailable, status.Code(err))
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
	descriptor, pid := processDescriptor(t, "yanet-dataplane")
	cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	require.NoError(t, err)
	args := strings.Split(strings.TrimSuffix(string(cmdline), "\x00"), "\x00")
	require.Len(t, args, 2)
	require.Equal(t, "yanet-dataplane", filepath.Base(args[0]))
	firstPublication(t, ctx, connection)
	client := pb.NewL3BServiceClient(connection)
	prepare := &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "late"}
	grant, err := client.PrepareCreate(ctx, prepare)
	require.NoError(t, err)
	require.NoError(t, unix.PidfdSendSignal(descriptor, unix.SIGKILL, nil, 0))
	events, err := unix.Poll([]unix.PollFd{{Fd: int32(descriptor), Events: unix.POLLIN}}, 5000)
	require.NoError(t, err)
	require.Equal(t, 1, events)
	// The old control plane still pins this inode. Reinitialization must wait.
	file, err := os.OpenFile(storagePath, os.O_RDWR, 0)
	require.NoError(t, err)
	defer file.Close()
	lock := unix.Flock_t{Type: unix.F_WRLCK, Len: 2}
	require.ErrorIs(t, unix.FcntlFlock(file.Fd(), unix.F_OFD_SETLK, &lock), unix.EAGAIN)
	before, err := file.Stat()
	require.NoError(t, err)
	// An earlier configuration failure must not count as a refused restart.
	watch, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	require.NoError(t, err)
	defer unix.Close(watch)
	_, err = unix.InotifyAddWatch(watch, storagePath, unix.IN_CLOSE_WRITE)
	require.NoError(t, err)
	restart := exec.CommandContext(ctx, args[0], args[1])
	out, err := restart.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	require.NotZero(t, exit.ExitCode(), "%s", out)
	require.True(t, exit.Exited(), "%s", out)
	var event [unix.SizeofInotifyEvent]byte
	n, err := unix.Read(watch, event[:])
	require.NoError(t, err, "%s", out)
	require.Equal(t, len(event), n)
	lock = unix.Flock_t{Type: unix.F_WRLCK, Len: 2}
	require.NoError(t, unix.FcntlFlock(file.Fd(), unix.F_OFD_GETLK, &lock))
	require.EqualValues(t, unix.F_RDLCK, lock.Type)
	require.EqualValues(t, 0, lock.Start)
	require.EqualValues(t, 1, lock.Len)
	after, err := os.Stat(storagePath)
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after))
	require.Equal(t, before.Size(), after.Size())
	require.Equal(t, before.ModTime(), after.ModTime())
	storage, err := zone.Attach(storagePath)
	require.NoError(t, err)
	defer storage.Close()
	_, err = client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	// Exercise admission with the generation lock unavailable.
	locked := &storage.Instances[0].Cp.GenLock.Locked
	for deadline := time.Now().Add(time.Second); !atomic.CompareAndSwapUint32(locked, 0, 1); {
		require.True(t, time.Now().Before(deadline), "generation lock stayed busy")
		runtime.Gosched()
	}
	defer atomic.StoreUint32(locked, 0)
	_, err = client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = client.PrepareCreate(ctx, prepare)
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "late", Bindings: &pb.BindingList{}}, Permit: grant.GetPermit()})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = client.PrepareCreate(ctx, &pb.PrepareCreateRequest{})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	t.Log("dataplane exited; list, prepare and create returned Unavailable")
	_, err = gateway.NewGatewayClient(connection).ListServices(ctx, &gateway.ListServicesRequest{})
	require.NoError(t, err)
}

// Test_Gateway_Recovery checks retained identities and policy after a control plane restart.
func Test_Gateway_Recovery(t *testing.T) {
	ctx, connection := moduleGateway(t)
	_, process := processDescriptor(t, "yanet-dataplane")
	client := pb.NewL3BServiceClient(connection)
	namespace, err := os.Readlink("/proc/self/ns/time")
	require.NoError(t, err)
	before, err := os.ReadFile("l3b-time-namespace")
	require.NoError(t, err)
	require.Equal(t, string(before), namespace)
	checkVirtualService(t, ctx, client, true)
	original, err := os.ReadFile("l3b-incarnation")
	require.NoError(t, err)
	list, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
	require.NoError(t, err)
	require.Len(t, list.GetPage().GetMembers(), 1)
	member := list.GetPage().GetMembers()[0]
	require.Equal(t, "empty", member.GetName())
	require.Equal(t, original, member.GetIncarnation())
	resolve := &pb.PrepareCreateRequest{
		Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "empty", ResolveIncarnation: original,
	}
	resolved, err := client.PrepareCreate(ctx, resolve)
	require.NoError(t, err)
	require.Equal(t, original, resolved.ResolvedIncarnation)
	require.Equal(t, original, resolved.CurrentIncarnation)
	require.Empty(t, resolved.Permit)
	t.Log("creation identity resolved after control plane restart")
	token, err := os.ReadFile("l3b-token")
	require.NoError(t, err)
	config := boundModule(t, ctx, client)
	stored, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "empty"})
	require.NoError(t, err)
	expected, err := pb.EncodeModuleConfigExport(config)
	require.NoError(t, err)
	require.Equal(t, expected, stored.GetPage().GetChunk())
	require.NotEqual(t, token, stored.GetPage().GetAccepted().GetToken())
	t.Log("binding and metadata retained across control plane restart")
	update := &pb.UpdateModuleConfigRequest{
		Config: config, ExpectedToken: token,
	}
	_, err = client.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	token = stored.GetPage().GetAccepted().GetToken()
	update.ExpectedToken = token
	repeated, err := client.UpdateModuleConfig(ctx, update)
	require.NoError(t, err)
	require.Equal(t, original, repeated.GetAccepted().GetIncarnation())
	require.Equal(t, token, repeated.GetAccepted().GetToken())
	update.ExpectedToken[0] ^= 1
	_, err = client.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	t.Log("previous owner token rejected after restart; equal update with fresh token retained version")
	grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "second"})
	require.NoError(t, err)
	require.EqualValues(t, 80000, grant.ValidForMs)
	second := &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "second", Bindings: &pb.BindingList{}}, Permit: grant.GetPermit(),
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
		require.Empty(t, page.GetGroups())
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
		Config: &pb.ModuleConfig{Name: "temporary", Bindings: &pb.BindingList{}}, Permit: late.Permit,
	})
	require.Equal(t, codes.Aborted, status.Code(err))
	temporary, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "temporary", Bindings: &pb.BindingList{}}, Permit: permit.Permit,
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
	t.Log("control plane restarted; identity retained through second publication")
	checkDeletion(t, ctx, client, token)
}

// Test_Gateway_ColdStart starts without a published generation.
func Test_Gateway_ColdStart(t *testing.T) {
	ctx, connection := moduleGateway(t)
	firstPublication(t, ctx, connection)
	publishModule(t, ctx, connection)
}

// Test_Gateway_ModulePublication saves the identities needed by the recovery test.
func Test_Gateway_ModulePublication(t *testing.T) {
	ctx, connection := moduleGateway(t)
	publishModule(t, ctx, connection)
}

func publishModule(t *testing.T, ctx context.Context, connection *grpc.ClientConn) {
	t.Helper()
	_, process := processDescriptor(t, "yanet-dataplane")
	client := pb.NewL3BServiceClient(connection)
	namespace, err := os.Readlink("/proc/self/ns/time")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile("l3b-time-namespace", []byte(namespace), 0600))
	_, err = client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{})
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
	request := &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "empty", Bindings: &pb.BindingList{}}, Permit: grant.GetPermit()}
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
	checkVirtualService(t, ctx, client, false)
	bind := &pb.UpdateModuleConfigRequest{Config: boundModule(t, ctx, client), ExpectedToken: result.GetAccepted().GetToken()}
	linked, err := client.UpdateModuleConfig(ctx, bind)
	require.NoError(t, err)
	require.Equal(t, member.GetIncarnation(), linked.GetAccepted().GetIncarnation())
	require.NotEqual(t, bind.GetExpectedToken(), linked.GetAccepted().GetToken())
	_, err = client.UpdateModuleConfig(ctx, bind)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.NoError(t, os.WriteFile("l3b-token", linked.GetAccepted().GetToken(), 0600))
	t.Log("module linked to virtual service; previous token rejected")
}

// checkModuleNames keeps common prefixes live together to expose truncation.
func checkModuleNames(t *testing.T, ctx context.Context, client pb.L3BServiceClient) {
	t.Helper()
	prefix := strings.Repeat("m", 255)
	names := []string{prefix[:79], prefix[:80], prefix, prefix[:254] + "n"}
	tokens := map[string][]byte{}
	for _, name := range names {
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: name})
		require.NoError(t, err)
		created, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: name, Bindings: &pb.BindingList{}}, Permit: grant.Permit,
		})
		require.NoError(t, err)
		tokens[name] = created.Accepted.Token
	}
	_, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: prefix + "m"})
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
	t.Log("module names: 79, 80 and 255 bytes retained; distinct final byte; 256 rejected")
}

// checkDeletion verifies the dependency order after a new agent takes over.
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
	service, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: "l3b-svc"})
	require.NoError(t, err)
	target := &pb.ObjectRef{Name: "l3b-svc", Incarnation: service.GetPage().GetAccepted().GetIncarnation()}
	return &pb.ModuleConfig{Name: "empty", Metadata: new("linked"), Bindings: &pb.BindingList{Members: []*pb.ObjectRef{target}}}
}

func checkVirtualService(t *testing.T, ctx context.Context, client pb.L3BServiceClient, recovering bool) {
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
		if recovering {
			before, err := os.ReadFile("l3b-chain")
			require.NoError(t, err)
			require.Equal(t, before, page.GetChainId())
		} else {
			require.NoError(t, os.WriteFile("l3b-chain", page.GetChainId(), 0600))
		}
		t.Logf("session chain %x, empty physical view, recovery=%t", page.GetChainId(), recovering)
	}
	read := func() *pb.SnapshotPage {
		result, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		require.True(t, result.GetPage().GetComplete())
		return result.GetPage()
	}
	if recovering {
		before, err := os.ReadFile("l3b-vs-export")
		require.NoError(t, err)
		current := read()
		require.Equal(t, before, current.GetChunk())
		checkSessions(current.GetAccepted())
		oldToken, err := os.ReadFile("l3b-vs-token")
		require.NoError(t, err)
		require.NotEqual(t, oldToken, current.GetAccepted().GetToken())
		descriptor, _, _, err := pb.DecodeVirtualServiceExport(before)
		require.NoError(t, err)
		require.EqualValues(t, 321, descriptor.SessionTimeouts.GetTcpEstablished())
		_, err = client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: descriptor, ExpectedToken: oldToken})
		require.Equal(t, codes.Aborted, status.Code(err))
		descriptor.SessionTimeouts.TcpEstablished = nil
		updated, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: descriptor, ExpectedToken: current.Accepted.Token})
		require.NoError(t, err)
		require.NotEqual(t, current.Accepted.Token, updated.Accepted.Token)
		replaced, _, _, err := pb.DecodeVirtualServiceExport(read().Chunk)
		require.NoError(t, err)
		require.EqualValues(t, 654, replaced.SessionTimeouts.GetTcpEstablished())
		require.Equal(t, new(uint32(0)), replaced.SessionTimeouts.TcpSyn)
		t.Log("restart kept TCP 321 ms; full replacement inherited 654 ms and retained SYN 0")
		oldParent, err := os.ReadFile("l3b-parent-token")
		require.NoError(t, err)
		_, err = client.DeleteService(ctx, &pb.DeleteServiceRequest{Name: name, ExpectedToken: oldParent})
		require.Equal(t, codes.Aborted, status.Code(err))
		t.Log("previous owner service and VS tokens rejected")
		t.Log("virtual service export retained across control plane restart")
		return
	}
	prepare := func(kind pb.Kind) []byte {
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		require.EqualValues(t, 90000, grant.ValidForMs)
		return grant.GetPermit()
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: prepare(pb.Kind_KIND_SERVICE)})
	require.NoError(t, err)
	service := &pb.VirtualService{Name: name, Parent: &pb.ObjectRef{Name: name, Incarnation: parent.GetAccepted().GetIncarnation()},
		MaxSessionSlots: new(uint32(1024)),
		Key:             &pb.VsKey{Vip: []byte{198, 51, 100, 10}, Protocol: pb.Transport_TRANSPORT_UDP.Enum(), Port: new(uint32(53))},
		Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(), SourceBaseIpv4: []byte{10, 0, 0, 1},
		SourceTemplateIpv6: &pb.Ipv6SourceTemplate{Address: []byte{0x20, 1, 0x0d, 0xb8, 15: 1}},
		Reals: &pb.RealList{Members: []*pb.Real{
			{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}, Port: new(uint32(0))}},
			{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}, InitialWeight: new(uint32(50))},
		}},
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
	service.Reals.Members[0].InitialWeight = new(uint32(9))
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
	members := descriptor.GetReals().GetMembers()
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
	require.Len(t, descriptor.GetReals().GetMembers(), 2)
	require.Nil(t, descriptor.Reals.Members[0].GetKey().Port)
	require.NotNil(t, descriptor.Reals.Members[1].GetKey().Port)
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
	require.NoError(t, os.WriteFile("l3b-vs-export", current.GetChunk(), 0600))
	require.NoError(t, os.WriteFile("l3b-vs-token", current.GetAccepted().GetToken(), 0600))
	require.NoError(t, os.WriteFile("l3b-parent-token", parent.GetAccepted().GetToken(), 0600))
	t.Log("service and virtual service created; stale token refused; admin and weight retained")
}
