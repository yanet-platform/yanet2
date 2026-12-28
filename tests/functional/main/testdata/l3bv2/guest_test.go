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
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	gateway "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	blackhole "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholefb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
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

// checkedPID checks the time namespace while the selected process is alive.
func checkedPID(t *testing.T, name string) int {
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
	return process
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
	services, err := gateway.NewGatewayClient(connection).ListServices(ctx, gateway.NewListServicesRequest())
	require.NoError(t, err)
	count := 0
	for _, service := range services.UnPack().Services {
		if service.Backend.Name == pb.L3bService_ServiceDesc.ServiceName {
			require.Equal(t, gateway.BackendKindBACKEND_KIND_IN_PROCESS, service.Kind)
			count++
		}
	}
	require.Equal(t, 1, count)
	checkedPID(t, "yanet-controlplane")
	client := pb.NewL3bServiceClient(fixtureConnection(t, "acl"))
	_, err = pb.Call(ctx, client.BatchUpdateRealServerState, &pb.BatchUpdateRealServerStateRequestT{})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	return ctx, connection
}

func firstPublication(t *testing.T, ctx context.Context, connection *grpc.ClientConn) {
	t.Helper()
	client := pb.NewL3bServiceClient(connection)
	_, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "early"})
	require.Equal(t, codes.Unavailable, status.Code(err))
	// Resolution reaches the same publisher without requiring worker adoption.
	resolve := &pb.PrepareCreateRequestT{
		Kind: new(pb.KindModuleConfig), Name: "early", ResolveIncarnation: make([]byte, 32),
	}
	resolved, err := pb.Call(ctx, client.PrepareCreate, resolve)
	require.NoError(t, err)
	require.Equal(t, resolve.ResolveIncarnation, resolved.ResolvedIncarnation)
	require.Empty(t, resolved.CurrentIncarnation)
	_, err = pb.Call(ctx, blackhole.NewBlackholeServiceClient(connection).UpdateConfig, &blackhole.UpdateConfigRequestT{Name: "initial"})
	require.NoError(t, err)
	t.Log("Unavailable before first publication")
}

const storagePath = "/dev/hugepages/yanet"

// Test_Gateway_StorageReady runs after the interface appears and before control plane startup.
func Test_Gateway_StorageReady(t *testing.T) {
	require.Eventually(t, func() bool {
		storage, err := zone.Attach(storagePath)
		if err != nil {
			return false
		}
		defer storage.Close()
		return len(storage.Instances) == 1 && storage.Instances[0].Dp.WorkerCount > 0
	}, 15*time.Second, 50*time.Millisecond)
	require.Empty(t, executables(t, "yanet-controlplane"))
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
	process := checkedPID(t, "yanet-dataplane")
	client := pb.NewL3bServiceClient(connection)
	_, err = pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	list, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.NoError(t, err)
	require.Len(t, list.Page.Members, 1)
	member := list.Page.Members[0].Ref
	require.Equal(t, "empty", member.Name)
	original := member.Incarnation
	require.NotEqual(t, previous, original)
	resolve := &pb.PrepareCreateRequestT{
		Kind: new(pb.KindModuleConfig), Name: "empty", ResolveIncarnation: original,
	}
	resolved, err := pb.Call(ctx, client.PrepareCreate, resolve)
	require.NoError(t, err)
	require.Equal(t, original, resolved.ResolvedIncarnation)
	require.Equal(t, original, resolved.CurrentIncarnation)
	require.Empty(t, resolved.Permit)
	config := boundModule(t, ctx, client)
	stored, err := pb.Call(ctx, client.GetModuleConfig, &pb.GetModuleConfigRequestT{Name: "empty"})
	require.NoError(t, err)
	expected, err := os.ReadFile("l3b-linked")
	require.NoError(t, err)
	require.Equal(t, expected, stored.Page.Chunk)
	require.NotEqual(t, token, stored.Page.Accepted.Token)
	config.Metadata = "updated"
	update := &pb.UpdateModuleConfigRequestT{
		Config: config, ExpectedToken: token,
	}
	_, err = pb.Call(ctx, client.UpdateModuleConfig, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	token = stored.Page.Accepted.Token
	update.ExpectedToken = token
	refreshed, err := pb.Call(ctx, client.UpdateModuleConfig, update)
	require.NoError(t, err)
	require.NotEqual(t, token, refreshed.Accepted.Token)
	token = refreshed.Accepted.Token
	update.ExpectedToken = token
	repeated, err := pb.Call(ctx, client.UpdateModuleConfig, update)
	require.NoError(t, err)
	require.Equal(t, original, repeated.Accepted.Incarnation)
	require.Equal(t, token, repeated.Accepted.Token)
	update.ExpectedToken[0] ^= 1
	_, err = pb.Call(ctx, client.UpdateModuleConfig, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	t.Log("previous deployment token rejected; equal update with fresh token retained version")
	grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "second"})
	require.NoError(t, err)
	require.EqualValues(t, 90000, grant.ValidForMs)
	second := &pb.CreateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "second", Services: &pb.ServiceListT{}}, Permit: grant.Permit,
	}
	update.ExpectedToken[0] ^= 1
	resume := pauseWorkers(t, process)
	done := make(chan error, 1)
	go func() {
		_, err := pb.Call(ctx, client.CreateModuleConfig, second)
		done <- err
	}()
	require.Eventually(t, func() bool {
		_, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
		return status.Code(err) == codes.Unavailable
	}, 5*time.Second, 50*time.Millisecond)
	observe := func(want pb.Adoption) *pb.PublicationStatusPageT {
		response, err := pb.Call(ctx, client.GetServiceStatus, &pb.GetServiceStatusRequestT{Name: "l3b-svc"})
		require.NoError(t, err)
		page := response.Page
		require.Equal(t, want, page.Adoption)
		require.NotEmpty(t, page.TargetPublication)
		require.NotEmpty(t, page.Cohort)
		require.NotEmpty(t, page.Workers)
		require.NotEmpty(t, page.PolicyToken)
		require.NotEmpty(t, page.PolicyPublication)
		require.Len(t, page.Groups, 1)
		group := page.Groups[0]
		require.Equal(t, []byte("acl:rule 0"), group.SemanticId)
		require.Equal(t, page.PolicyToken, group.AccumulationId)
		require.Equal(t, page.PolicyPublication, group.Provenance)
		require.Equal(t, pb.AvailabilityAvailable, group.Availability)
		require.Len(t, group.Values, 1)
		require.NotNil(t, group.Values[0].Packets)
		require.NotNil(t, group.Values[0].Bytes)
		for _, worker := range page.Workers {
			require.Equal(t, want, worker.Adoption)
			if want == pb.AdoptionAdopted {
				require.Equal(t, page.TargetPublication, worker.Publication)
			} else {
				require.Empty(t, worker.Publication)
			}
		}
		return page
	}
	pending := observe(pb.AdoptionPending)
	busy, cancelBusy := context.WithTimeout(ctx, 3*time.Second)
	defer cancelBusy()
	// Resolution needs the writer but does not wait for worker adoption.
	_, err = pb.Call(busy, client.PrepareCreate, resolve)
	require.Equal(t, codes.Unavailable, status.Code(err))
	results := make(chan error, 3)
	go func() {
		_, err := pb.Call(busy, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "third"})
		results <- err
	}()
	go func() {
		_, err := pb.Call(busy, client.CreateModuleConfig, second)
		results <- err
	}()
	go func() {
		_, err := pb.Call(busy, client.UpdateModuleConfig, update)
		results <- err
	}()
	for range 3 {
		err := <-results
		require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	}
	resume()
	require.NoError(t, <-done)
	resolved, err = pb.Call(ctx, client.PrepareCreate, resolve)
	require.NoError(t, err)
	require.Equal(t, original, resolved.CurrentIncarnation)
	adopted := observe(pb.AdoptionAdopted)
	require.Equal(t, pending.TargetPublication, adopted.TargetPublication)
	require.Equal(t, pending.Cohort, adopted.Cohort)
	require.Equal(t, pending.AcceptedToken, adopted.AcceptedToken)
	require.Equal(t, pending.PolicyToken, adopted.PolicyToken)
	require.Equal(t, pending.PolicyPublication, adopted.PolicyPublication)
	t.Logf("service adoption pending then adopted by %d workers with unchanged target", len(adopted.Workers))
	_, err = pb.Call(ctx, client.UpdateModuleConfig, update)
	require.NoError(t, err)
	t.Log("busy publisher refused three concurrent writes; original create and retried update succeeded")
	list, err = pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.NoError(t, err)
	require.Len(t, list.Page.Members, 2)
	require.Equal(t, original, list.Page.Members[0].Ref.Incarnation)
	require.Equal(t, "second", list.Page.Members[1].Ref.Name)
	first, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{Limit: 1})
	require.NoError(t, err)
	require.NotEmpty(t, first.Page.NextCursor)
	continuation := &pb.ListModuleConfigsRequestT{Cursor: first.Page.NextCursor}
	damaged := pb.Clone(continuation, pb.GetRootAsListModuleConfigsRequest)
	damaged.Cursor[len(damaged.Cursor)/2] ^= 1
	invalid, err := pb.Call(ctx, client.ListModuleConfigs, damaged)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, invalid)
	wrong, err := pb.Call(ctx, client.ListServices, &pb.ListServicesRequestT{Cursor: continuation.Cursor})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, wrong)
	last, err := pb.Call(ctx, client.ListModuleConfigs, continuation)
	require.NoError(t, err)
	require.Len(t, last.Page.Members, 1)
	require.Equal(t, "second", last.Page.Members[0].Ref.Name)
	t.Log("damaged and wrong-purpose cursors refused without a page; original cursor resumed")
	permit, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "temporary"})
	require.NoError(t, err)
	late, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "temporary"})
	require.NoError(t, err)
	for range 2 {
		closed, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{
			Kind: new(pb.KindModuleConfig), Name: "temporary", ResolveIncarnation: late.PlannedIncarnation,
		})
		require.NoError(t, err)
		require.Equal(t, late.PlannedIncarnation, closed.ResolvedIncarnation)
		require.Nil(t, closed.CurrentIncarnation)
		require.Empty(t, closed.Permit)
	}
	_, err = pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "temporary", Services: &pb.ServiceListT{}}, Permit: late.Permit,
	})
	require.Equal(t, codes.Aborted, status.Code(err))
	temporary, err := pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "temporary", Services: &pb.ServiceListT{}}, Permit: permit.Permit,
	})
	require.NoError(t, err)
	require.Equal(t, permit.PlannedIncarnation, temporary.Accepted.Incarnation)
	t.Log("late create refused after repeated resolution; independent permit accepted")
	_, err = pb.Call(ctx, client.DeleteModuleConfig, &pb.DeleteModuleConfigRequestT{Name: "temporary", ExpectedToken: temporary.Accepted.Token})
	require.NoError(t, err)
	stale, err := pb.Call(ctx, client.ListModuleConfigs, continuation)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Nil(t, stale)
	fresh, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.NoError(t, err)
	require.Len(t, fresh.Page.MembershipRevision, 32)
	require.NotEqual(t, list.Page.MembershipRevision, fresh.Page.MembershipRevision)
	list.Page.MembershipRevision = fresh.Page.MembershipRevision
	require.True(t, pb.Equal(list, fresh))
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
	process := checkedPID(t, "yanet-dataplane")
	client := pb.NewL3bServiceClient(connection)
	_, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.NoError(t, err)
	resume := pauseWorkers(t, process)
	done := make(chan error, 1)
	go func() {
		_, err := pb.Call(ctx, blackhole.NewBlackholeServiceClient(connection).UpdateConfig, &blackhole.UpdateConfigRequestT{Name: "bootstrap"})
		done <- err
	}()
	require.Eventually(t, func() bool {
		_, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
		return status.Code(err) == codes.Unavailable
	}, 5*time.Second, 50*time.Millisecond)
	_, err = pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "early"})
	require.Equal(t, codes.Unavailable, status.Code(err))
	t.Log("list and prepare returned Unavailable during worker adoption")
	resume()
	require.NoError(t, <-done)
	before, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.NoError(t, err)
	require.True(t, before.Page.Complete)
	require.Empty(t, before.Page.Members)
	checkModuleNames(t, ctx, client)
	grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: "empty"})
	require.NoError(t, err)
	request := &pb.CreateModuleConfigRequestT{Config: &pb.ModuleConfigT{Name: "empty", Services: &pb.ServiceListT{}}, Permit: grant.Permit}
	result, err := pb.Call(ctx, client.CreateModuleConfig, request)
	require.NoError(t, err)
	require.NotEmpty(t, result.Accepted.Token)
	require.NotEmpty(t, result.Accepted.Incarnation)
	require.Equal(t, grant.PlannedIncarnation, result.Accepted.Incarnation)
	_, err = pb.Call(ctx, client.CreateModuleConfig, request)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	after, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.NoError(t, err)
	require.Len(t, after.Page.Members, 1)
	member := after.Page.Members[0].Ref
	require.Equal(t, "empty", member.Name)
	require.Equal(t, result.Accepted.Incarnation, member.Incarnation)
	require.NoError(t, os.WriteFile("l3b-incarnation", member.Incarnation, 0600))
	t.Log("one v2 registration; empty bindings published; duplicate refused; identity matched")
	checkVirtualService(t, ctx, client)
	bind := &pb.UpdateModuleConfigRequestT{Config: boundModule(t, ctx, client), ExpectedToken: result.Accepted.Token}
	linked, err := pb.Call(ctx, client.UpdateModuleConfig, bind)
	require.NoError(t, err)
	require.Equal(t, member.Incarnation, linked.Accepted.Incarnation)
	require.NotEqual(t, bind.ExpectedToken, linked.Accepted.Token)
	_, err = pb.Call(ctx, client.UpdateModuleConfig, bind)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.NoError(t, os.WriteFile("l3b-token", linked.Accepted.Token, 0600))
	members, err := pb.Call(ctx, client.ListVirtualServices, &pb.ListVirtualServicesRequestT{Parent: bind.Config.Services.Members[0].Service})
	require.NoError(t, err)
	bind.Config.Confirmed = &pb.BindingListT{Members: members.Page.References()}
	body, err := pb.EncodeModuleConfigExport(bind.Config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile("l3b-linked", body, 0600))
	t.Log("module linked to virtual service; previous token rejected")
}

// checkModuleNames keeps common prefixes live together to expose truncation.
func checkModuleNames(t *testing.T, ctx context.Context, client *pb.L3bServiceClient) {
	t.Helper()
	prefix := strings.Repeat("m", 78)
	names := []string{prefix, prefix + "m", prefix + "n"}
	tokens := map[string][]byte{}
	for _, name := range names {
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: name})
		require.NoError(t, err)
		created, err := pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{
			Config: &pb.ModuleConfigT{Name: name, Services: &pb.ServiceListT{}}, Permit: grant.Permit,
		})
		require.NoError(t, err)
		tokens[name] = created.Accepted.Token
	}
	_, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindModuleConfig), Name: prefix + "mm"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	list, err := pb.Call(ctx, client.ListModuleConfigs, &pb.ListModuleConfigsRequestT{})
	require.NoError(t, err)
	require.Len(t, list.Page.Members, len(names))
	for idx, name := range names {
		require.Equal(t, name, list.Page.Members[idx].Ref.Name)
		stored, err := pb.Call(ctx, client.GetModuleConfig, &pb.GetModuleConfigRequestT{Name: name})
		require.NoError(t, err)
		require.Equal(t, tokens[name], stored.Page.Accepted.Token)
		_, err = pb.Call(ctx, client.DeleteModuleConfig, &pb.DeleteModuleConfigRequestT{Name: name, ExpectedToken: tokens[name]})
		require.NoError(t, err)
	}
	t.Log("module names: distinct final byte at 79 bytes; 80 rejected")
}

// checkDeletion verifies the dependency order for a linked service.
func checkDeletion(t *testing.T, ctx context.Context, client *pb.L3bServiceClient, token []byte) {
	t.Helper()
	const name = "l3b-svc"
	parent, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: name})
	require.NoError(t, err)
	service, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name})
	require.NoError(t, err)
	removeParent := &pb.DeleteServiceRequestT{Name: name, ExpectedToken: parent.Page.Accepted.Token}
	remove := &pb.DeleteVirtualServiceRequestT{Name: name, ExpectedToken: service.Page.Accepted.Token}
	_, err = pb.Call(ctx, client.DeleteService, removeParent)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = pb.Call(ctx, client.DeleteVirtualService, remove)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	retired, err := pb.Call(ctx, client.RetireVirtualService, &pb.RetireVirtualServiceRequestT{Name: name, ExpectedToken: remove.ExpectedToken})
	require.NoError(t, err)
	remove.ExpectedToken = retired.Accepted.Token
	_, err = pb.Call(ctx, client.DeleteModuleConfig, &pb.DeleteModuleConfigRequestT{Name: "empty", ExpectedToken: token})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.DeleteVirtualService, remove)
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.DeleteService, removeParent)
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name})
	require.Equal(t, codes.NotFound, status.Code(err))
	t.Log("linked deletions refused; module, virtual service and parent removed in order")
}

// boundModule names the exact service incarnation published in this guest.
func boundModule(t *testing.T, ctx context.Context, client *pb.L3bServiceClient) *pb.ModuleConfigT {
	t.Helper()
	service, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: "l3b-svc"})
	require.NoError(t, err)
	target := &pb.ObjectRefT{Name: "l3b-svc", Incarnation: service.Page.Accepted.Incarnation}
	list, err := pb.Call(ctx, client.ListVirtualServices, &pb.ListVirtualServicesRequestT{Parent: target})
	require.NoError(t, err)
	require.True(t, list.Page.Complete)
	require.Len(t, list.Page.Members, 1)
	return &pb.ModuleConfigT{Name: "empty", Metadata: "linked", Services: &pb.ServiceListT{Members: []*pb.ServiceBindingT{{Service: target, MembershipRevision: list.Page.MembershipRevision}}}}
}

func checkVirtualService(t *testing.T, ctx context.Context, client *pb.L3bServiceClient) {
	t.Helper()
	const name = "l3b-svc"
	checkSessions := func(version *pb.AcceptedVersionT) {
		t.Helper()
		result, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: name})
		require.NoError(t, err)
		page := result.Page
		require.NoError(t, page.Validate())
		require.True(t, page.Complete)
		require.Empty(t, page.Records)
		require.Equal(t, version.Incarnation, page.Vs.Incarnation)
		namespace, err := os.Readlink("/proc/self/ns/time")
		require.NoError(t, err)
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		require.NoError(t, err)
		require.Equal(t, "YANET_WORKER:0:"+strings.TrimSpace(string(boot))+":"+namespace, string(page.ClockDomain))
		require.NotEmpty(t, page.ChainId)
	}
	read := func() *pb.SnapshotPageT {
		result, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name})
		require.NoError(t, err)
		require.True(t, result.Page.Complete)
		return result.Page
	}
	prepare := func(kind pb.Kind) []byte {
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		require.EqualValues(t, 90000, grant.ValidForMs)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{Name: name, PolicyRef: &pb.PolicyRefT{Source: "guest", Key: name}, Permit: prepare(pb.KindService)})
	require.NoError(t, err)
	policy := &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "guest", Key: name}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}}
	_, err = pb.Call(ctx, client.ApplyServicePolicy, policy)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	acl := pb.NewL3bServiceClient(fixtureConnection(t, "acl"))
	_, err = pb.Call(ctx, acl.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: "forbidden"})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = pb.Call(ctx, acl.UpdateService, &pb.UpdateServiceRequestT{
		Name: name, ExpectedToken: parent.Accepted.Token, PolicyRef: &pb.PolicyRefT{Source: "guest", Key: "other"},
	})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	_, err = pb.Call(ctx, acl.ApplyServicePolicy, policy)
	require.NoError(t, err)
	t.Log("Gateway rejected ACL Service permit and update and L3B policy write with PermissionDenied; original policy target accepted")
	service := &pb.VirtualServiceT{Name: name, Parent: &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation},
		MaxSessionSlots: new(uint32(1024)),
		Key:             &pb.VsKeyT{Vip: []byte{198, 51, 100, 10}, Protocol: new(pb.TransportUdp), Port: new(uint32(53))},
		Scheduler:       new(pb.SchedulerHash), SourceBaseIpv4: []byte{10, 0, 0, 1},
		SourceTemplateIpv6: &pb.Ipv6SourceTemplateT{Address: []byte{0x20, 1, 0x0d, 0xb8, 15: 1}},
		Reals: &pb.RealListT{Members: []*pb.RealT{
			{Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}, Port: new(uint32(0))}},
			{Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}}, InitialWeight: new(uint32(50))},
		}},
	}
	created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{Vs: service, Permit: prepare(pb.KindVirtualService), InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	checkSessions(created.Accepted)
	conflict, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindVirtualService), Name: "overlap"})
	require.NoError(t, err)
	service.Name = "overlap"
	service.Key.Port = nil
	_, err = pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{Vs: service, Permit: conflict.Permit})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	service.Name = name
	service.Key.Port = new(uint32(53))
	initial, _, states, err := pb.DecodeVirtualState(read().Chunk)
	require.NoError(t, err)
	require.Equal(t, new(uint32(0)), initial.SessionTimeouts.TcpSyn)
	require.EqualValues(t, 321, pb.Value(initial.SessionTimeouts.TcpEstablished))
	require.EqualValues(t, 765, pb.Value(initial.SessionTimeouts.TcpTimeWait))
	_, err = pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: name, Limit: 1234})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: name, Limit: 1235})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	t.Log("policy: permit 90000 ms, TCP classes 0/321/765 ms, list limit 1234")
	require.Len(t, states, 2)
	// Observations are sorted by key, independently of the authored order.
	withoutPort, portZero := states[0].Real, states[1].Real
	require.Nil(t, withoutPort.Key.Port)
	require.NotNil(t, portZero.Key.Port)
	require.Zero(t, pb.Value(portZero.Key.Port))
	require.False(t, *states[0].AdminEnabled)
	require.False(t, *states[1].AdminEnabled)
	change := &pb.UpdateRealServerStateRequestT{Name: name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetStateT{{Real: portZero, Enabled: new(true)}}}
	enabled, err := pb.Call(ctx, client.UpdateRealServerState, change)
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.UpdateRealServerState, change)
	require.Equal(t, codes.Aborted, status.Code(err))
	current := read()
	require.Equal(t, created.Accepted.Incarnation, current.Accepted.Incarnation)
	require.Equal(t, enabled.Accepted.Token, current.Accepted.Token)
	_, _, states, err = pb.DecodeVirtualState(current.Chunk)
	require.NoError(t, err)
	require.Len(t, states, 2)
	require.True(t, *states[1].AdminEnabled)
	require.Equal(t, uint32(1), states[1].ConfiguredWeight)
	replace := &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: current.Accepted.Token}
	service.Key.Port = new(uint32(54))
	_, err = pb.Call(ctx, client.UpdateVirtualService, replace)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	service.Key.Port = new(uint32(53))
	for _, explicit := range []string{"ops=false", "IPv6 prefix=/128"} {
		repeated := pb.Clone(replace, pb.GetRootAsUpdateVirtualServiceRequest)
		if explicit == "ops=false" {
			repeated.Vs.Ops = new(false)
		} else {
			repeated.Vs.SourceTemplateIpv6.PrefixLength = new(uint32(128))
		}
		result, err := pb.Call(ctx, client.UpdateVirtualService, repeated)
		require.NoError(t, err)
		require.True(t, pb.Equal(current.Accepted, result.Accepted))
		require.True(t, pb.Equal(current, read()))
		t.Logf("explicit %s retained VS token and export", explicit)
	}
	service.Reals.Members[0].InitialWeight = new(uint32(9))
	replay, err := pb.Call(ctx, client.UpdateVirtualService, replace)
	require.NoError(t, err)
	require.Equal(t, replace.ExpectedToken, replay.Accepted.Token)
	service.Metadata = "updated"
	changed, err := pb.Call(ctx, client.UpdateVirtualService, replace)
	require.NoError(t, err)
	require.NotEqual(t, replace.ExpectedToken, changed.Accepted.Token)
	_, err = pb.Call(ctx, client.UpdateVirtualService, replace)
	require.Equal(t, codes.Aborted, status.Code(err))
	current = read()
	descriptor, slots, updated, err := pb.DecodeVirtualState(current.Chunk)
	require.NoError(t, err)
	require.Equal(t, "updated", descriptor.Metadata)
	require.Equal(t, uint32(64), slots)
	require.Len(t, updated, 2)
	require.Equal(t, portZero.Incarnation, updated[1].Real.Incarnation)
	require.True(t, *updated[1].AdminEnabled)
	require.Equal(t, uint32(1), updated[1].ConfiguredWeight)
	t.Log("unlinked overlap and key change refused; replacement retained real identity, admin and weight")
	members := descriptor.Reals.Members
	require.Len(t, members, 2)
	require.NotNil(t, members[0].Key.Port)
	require.Nil(t, members[1].Key.Port)
	members[0], members[1] = members[1], members[0]
	change.ExpectedToken = changed.Accepted.Token
	reordered, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{
		Vs: descriptor, ExpectedToken: change.ExpectedToken,
	})
	require.NoError(t, err)
	require.NotEqual(t, change.ExpectedToken, reordered.Accepted.Token)
	_, err = pb.Call(ctx, client.UpdateRealServerState, change)
	require.Equal(t, codes.Aborted, status.Code(err))
	change.ExpectedToken = reordered.Accepted.Token
	repeated, err := pb.Call(ctx, client.UpdateRealServerState, change)
	require.NoError(t, err)
	require.Equal(t, change.ExpectedToken, repeated.Accepted.Token)
	current = read()
	require.Equal(t, change.ExpectedToken, current.Accepted.Token)
	require.Equal(t, created.Accepted.Incarnation, current.Accepted.Incarnation)
	descriptor, _, updated, err = pb.DecodeVirtualState(current.Chunk)
	require.NoError(t, err)
	require.Len(t, descriptor.Reals.Members, 2)
	require.Nil(t, descriptor.Reals.Members[0].Key.Port)
	require.NotNil(t, descriptor.Reals.Members[1].Key.Port)
	require.Len(t, updated, 2)
	require.Nil(t, updated[0].Real.Key.Port)
	require.Equal(t, withoutPort.Incarnation, updated[0].Real.Incarnation)
	require.Equal(t, uint32(50), updated[0].ConfiguredWeight)
	require.False(t, *updated[0].AdminEnabled)
	require.NotNil(t, updated[1].Real.Key.Port)
	require.Zero(t, pb.Value(updated[1].Real.Key.Port))
	require.Equal(t, portZero.Incarnation, updated[1].Real.Incarnation)
	require.Equal(t, uint32(1), updated[1].ConfiguredWeight)
	require.True(t, *updated[1].AdminEnabled)
	t.Log("reorder kept absent port weight 50 and port zero weight 1; stale replay aborted; current replay retained token")
	t.Log("service and virtual service created; stale token refused; admin and weight retained")
}
