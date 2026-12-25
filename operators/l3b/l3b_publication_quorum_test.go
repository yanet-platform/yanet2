//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	acl "github.com/yanet-platform/yanet2/operators/acl"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type publicationRead struct {
	ctx    context.Context
	kind   string
	resume chan error
}

type publicationClient struct {
	pb.L3BServiceClient
	reads   chan publicationRead
	pending *atomic.Bool
	rotate  *atomic.Bool
	grow    *atomic.Bool
}

// Pause before dispatch so the server returns actual evidence from the new publication.
func (m publicationClient) pause(ctx context.Context, kind string) error {
	read := publicationRead{ctx, kind, make(chan error, 1)}
	select {
	case m.reads <- read:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-read.resume:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m publicationClient) ApplyServicePolicy(ctx context.Context, r *pb.ApplyServicePolicyRequest, opts ...grpc.CallOption) (*pb.ApplyServicePolicyResponse, error) {
	if err := m.pause(ctx, "deny"); err != nil {
		return nil, err
	}
	return m.L3BServiceClient.ApplyServicePolicy(ctx, r, opts...)
}

func (m publicationClient) GetModuleConfigStatus(ctx context.Context, request *pb.GetModuleConfigStatusRequest, options ...grpc.CallOption) (*pb.GetModuleConfigStatusResponse, error) {
	if m.rotate.Load() {
		return m.L3BServiceClient.GetModuleConfigStatus(ctx, request, options...)
	}
	if err := m.pause(ctx, "workers"); err != nil {
		return nil, err
	}
	response, err := m.L3BServiceClient.GetModuleConfigStatus(ctx, request, options...)
	if err == nil && m.pending.Swap(false) {
		response.Page.Adoption = pb.Adoption_ADOPTION_PENDING
		response.Page.Workers[0].Adoption = pb.Adoption_ADOPTION_PENDING
		response.Page.Workers[0].Publication = nil
	}
	return response, err
}

func (m publicationClient) GetVirtualServiceStatus(ctx context.Context, request *pb.GetVirtualServiceStatusRequest, options ...grpc.CallOption) (*pb.GetVirtualServiceStatusResponse, error) {
	if request.Name == "A1" {
		return nil, status.Error(codes.Unavailable, "neighbour checker publishing")
	}
	if request.Name == "B1" && !m.rotate.Load() {
		if err := m.pause(ctx, "B1"); err != nil {
			return nil, err
		}
	}
	r, err := m.L3BServiceClient.GetVirtualServiceStatus(ctx, request, options...)
	if err == nil && request.Name == "B1" && m.grow.Swap(false) {
		r.Page.VsState.FrontOccupiedSlots = new(r.Page.VsState.FrontSlots)
	}
	if err == nil && request.Name == "B1" && m.rotate.Load() {
		r.Page.VsState.HealthActivationId = []byte("replacement")
	}
	return r, err
}

// publicationHealth keeps the selected real healthy even at zero quorum weight.
func publicationHealth(t *testing.T, fixture inventoryGateway, name string) func(uint32) []byte {
	t.Helper()
	page := fixture.read(name)
	ref := &pb.ObjectRef{Name: name, Incarnation: page.Accepted.Incarnation}
	fixture.refs[name] = ref
	_, _, states, err := pb.DecodeVirtualServiceExport(page.Chunk)
	require.NoError(t, err)
	status, err := fixture.client.GetVirtualServiceStatus(fixture.ctx, &pb.GetVirtualServiceStatusRequest{Name: name, Incarnation: ref.Incarnation})
	require.NoError(t, err)
	header := &pb.HealthContext{AssignmentId: []byte(name), ConfigRevision: []byte("r1"), ActivationId: status.Page.VsState.HealthActivationId}
	opened, err := fixture.client.OpenHealthStream(fixture.ctx, &pb.OpenHealthStreamRequest{AssignmentId: header.AssignmentId, ActivationId: header.ActivationId})
	require.NoError(t, err)
	header.StreamId = opened.StreamId
	return func(weight uint32) []byte {
		t.Helper()
		header.Seq++
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		var checks []*pb.CheckerEvidence
		for _, state := range states {
			enabled := *state.AdminEnabled
			check := &pb.CheckerEvidence{
				Vs: ref, Real: state.Real, CheckerId: []byte("http"),
				ProbeId:        fmt.Appendf(nil, "%s-%d-%t", name, header.Seq, enabled),
				ProbeStartedMs: now, ProbeCompletedMs: now, Success: &enabled,
			}
			if enabled && name == "B1" {
				check.QuorumWeight = &weight
			}
			checks = append(checks, check)
		}
		var outcome *pb.HealthOutcome
		if header.Seq == 1 {
			result, err := fixture.client.SubmitHealthView(fixture.ctx, &pb.SubmitHealthViewRequest{Context: header, Checks: checks})
			require.NoError(t, err)
			outcome = result.Outcome
		} else {
			result, err := fixture.client.SubmitHealthDelta(fixture.ctx, &pb.SubmitHealthDeltaRequest{Context: header, Checks: checks})
			require.NoError(t, err)
			outcome = result.Outcome
		}
		require.Equal(t, pb.OutcomeState_OUTCOME_STATE_PUBLISHED, outcome.GetState())
		require.NotEmpty(t, outcome.GetTargetPublication())
		return outcome.TargetPublication
	}
}

// Test_Gateway_L3BPublicationQuorum verifies that an interrupted renewal
// discards partial evidence and preserves hysteresis within the original budget.
func Test_Gateway_L3BPublicationQuorum(t *testing.T) {
	for idx, phase := range []string{"first workers", "real status", "last workers"} {
		t.Run(phase, func(t *testing.T) { checkPublicationQuorum(t, idx) })
	}
}

// checkPublicationQuorum pauses A after startup while its checker
// publishes updates during B's active lease.
func checkPublicationQuorum(t *testing.T, phase int) {
	t.Helper()
	fixture := inventoryWithWeights(t, true)
	config := fixture.config
	config.Owner = 1
	config.Interval, config.Timeout, config.Lease = 250*time.Millisecond, 3*time.Second, 10*time.Second
	config.Quorum = op.QuorumPolicy{Threshold: 2, Hysteresis: 1}
	fixture.publish("A1", "B1")
	require.NoError(t, runInventoryFixture(fixture.ctx, config, fixture.client))
	fixture.applyACL(t)
	healthPipeline(t, fixture.dataplane)
	neighbour := publicationHealth(t, fixture, "A1")
	weight := publicationHealth(t, fixture, "B1")
	neighbour(0)
	weight(3)
	before := fixture.read("B1")

	installed, err := fixture.client.UpdateModuleConfig(fixture.ctx, &pb.UpdateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Services: fixtureLinks(t, fixture.client), Metadata: new("shared")}, ExpectedToken: fixture.check().Token,
	})
	require.NoError(t, err)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
	require.NoError(t, err)
	config.Owner++
	ctx, cancel := context.WithCancel(fixture.ctx)
	via := publicationClient{fixture.client, make(chan publicationRead), new(atomic.Bool), new(atomic.Bool), new(atomic.Bool)}
	done := make(chan struct{})
	var failure error
	go func() {
		defer close(done)
		failure = op.NewProcess(config, via).Run(ctx)
	}()
	defer func() {
		cancel()
		listener.Close()
		<-done
	}()
	startup := map[string]bool{}
	command := func(action string, serial uint64) op.RouteCommand {
		t.Helper()
		deadline := time.Now().Add(config.Timeout + config.Interval)
		for {
			if ctx.Err() != nil {
				select {
				case <-done:
					return op.RouteCommand{}
				default:
				}
			}
			require.NoError(t, listener.SetDeadline(deadline))
			if ctx.Err() != nil {
				require.NoError(t, listener.SetDeadline(time.Now().Add(config.Interval)))
			}
			connection, err := listener.AcceptUnix()
			if ctx.Err() != nil && errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			require.NoError(t, err, "waiting for %s", action)
			require.NoError(t, connection.SetDeadline(deadline))
			var received op.RouteCommand
			err = json.NewDecoder(connection).Decode(&received)
			if ctx.Err() != nil && errors.Is(err, io.EOF) {
				connection.Close()
				continue
			}
			require.NoError(t, err)
			if received.Action == "withdraw" {
				err = json.NewEncoder(connection).Encode(received.WithdrawalID)
			}
			connection.Close()
			if ctx.Err() != nil {
				require.Equal(t, "withdraw", received.Action)
				continue
			}
			require.NoError(t, err)
			require.Equal(t, action, received.Action)
			if len(startup) < 2 {
				require.Contains(t, []string{"192.0.2.20/32", "192.0.2.21/32"}, received.VIP)
				require.False(t, startup[received.VIP])
				require.Equal(t, config.Owner, received.Owner)
				require.Equal(t, serial, received.Serial)
				startup[received.VIP] = true
				if len(startup) == 1 {
					continue
				}
				return received
			}
			require.Equal(t, op.WithdrawalID{VIP: "192.0.2.21/32", Owner: config.Owner, Serial: serial}, received.WithdrawalID)
			return received
		}
	}
	var budget time.Time
	resume := func(kind string, beforeRead func(), injected error) {
		t.Helper()
		select {
		case request := <-via.reads:
			require.Equal(t, kind, request.kind)
			deadline, ok := request.ctx.Deadline()
			require.True(t, ok)
			if budget.IsZero() {
				budget = deadline
				require.LessOrEqual(t, time.Until(budget), config.Timeout)
			}
			require.Equal(t, budget, deadline, "retry received a fresh budget")
			if beforeRead != nil {
				beforeRead()
			}
			require.NoError(t, request.ctx.Err())
			request.resume <- injected
		case <-done:
			t.Fatalf("operator exited: %v", failure)
		case <-time.After(config.Timeout + config.Interval):
			t.Fatalf("missing %s read", kind)
		}
	}
	read := func(kind string, beforeRead func()) {
		t.Helper()
		resume(kind, beforeRead, nil)
	}
	changed := status.Error(codes.Unavailable, "publication changed during observation")
	sequence := []string{"workers", "B1", "workers"}
	cycle := func(changeWeight *uint32, interrupt bool, failure error) {
		t.Helper()
		budget = time.Time{}
		var publication []byte
		read("B1", func() {
			if changeWeight != nil {
				publication = weight(*changeWeight)
			}
		})
		read("B1", nil) // Capacity is observed before the quorum scan.
		if interrupt {
			for _, kind := range sequence[:phase] {
				read(kind, nil)
			}
			resume(sequence[phase], func() { require.NotEqual(t, publication, neighbour(0)) }, failure)
			read("B1", nil) // Rebuild the serving target in the same cycle.
		}
		for _, kind := range sequence {
			read(kind, nil)
		}
	}
	command("withdraw", 1)
	cycle(nil, false, nil)
	first := command("announce", 1)
	if phase == 0 {
		budget = time.Time{}
		resume("B1", func() { neighbour(0) }, changed)
		read("B1", nil)
		read("B1", nil)
		read("workers", nil)
		read("B1", nil)
		read("workers", nil)
		continued := command("renew", 1)
		require.Equal(t, first.Ready+1, continued.Ready)
		first = continued

		budget = time.Time{}
		read("B1", nil)
		read("B1", nil)
		read("workers", func() { via.pending.Store(true) })
		read("B1", nil)
		read("workers", nil)
		read("B1", nil)
		read("workers", nil)
		renewed := command("renew", 1)
		require.Equal(t, first.Ready+1, renewed.Ready)
		first = renewed
	}
	cycle(new(uint32(2)), true, changed)
	renewed := command("renew", 1)
	require.Equal(t, first.Ready+1, renewed.Ready)
	first = renewed
	cycle(new(uint32(2)), true, nil)
	continued := command("renew", 1)
	require.Equal(t, first.Ready+1, continued.Ready)
	var now unix.Timespec
	require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &now))
	require.Less(t, time.Duration(now.Nano()), first.Until)
	require.Greater(t, continued.Until, first.Until)
	cycle(new(uint32(0)), true, nil)
	command("withdraw", 2)
	// An in-band observation must not resurrect the last positive decision.
	cycle(new(uint32(2)), false, nil)
	cycle(new(uint32(3)), false, nil)
	recovered := command("announce", 2)
	require.Equal(t, continued.Ready+1, recovered.Ready)
	cycle(nil, false, nil)
	require.Equal(t, recovered.Ready+1, command("renew", 2).Ready)
	require.True(t, proto.Equal(before, fixture.read("B1")))
	require.True(t, proto.Equal(installed.Accepted, fixture.check("A1", "B1")))
	// Opening a neighbour's stream and submitting its first view both publish.
	budget = time.Time{}
	read("B1", nil)
	read("B1", nil)
	read("workers", func() { neighbour = publicationHealth(t, fixture, "A1") })
	read("B1", nil)
	for _, kind := range sequence[:phase] {
		read(kind, nil)
	}
	read(sequence[phase], func() { neighbour(0) })
	read("B1", nil)
	read("workers", nil)
	read("B1", nil)
	read("workers", nil)
	require.Equal(t, recovered.Ready+2, command("renew", 2).Ready)

	if phase == 0 {
		budget = time.Time{}
		read("B1", nil)
		read("B1", func() { via.grow.Store(true) })
		read("B1", nil)
		for _, kind := range sequence {
			read(kind, nil)
		}
		require.Equal(t, recovered.Ready+3, command("renew", 2).Ready)
		after := fixture.read("B1")
		require.NotEqual(t, before.Accepted.Token, after.Accepted.Token)
		_, slots, _, err := pb.DecodeVirtualServiceExport(after.Chunk)
		require.NoError(t, err)
		require.EqualValues(t, 128, slots)
	}

	// A third crossing must not start another retry.
	budget = time.Time{}
	read("B1", nil)
	read("B1", nil)
	read("workers", func() {
		if phase == 0 {
			via.pending.Store(true)
		} else {
			neighbour(0)
		}
	})
	read("B1", nil)
	read("workers", func() { neighbour(0) })
	read("B1", nil)
	if phase == 0 {
		read("workers", func() { via.pending.Store(true) })
	} else {
		read("workers", nil)
		read("B1", nil)
		read("workers", func() { weight(3) })
	}
	command("withdraw", 3)
	cycle(nil, false, nil)
	command("announce", 3)
	budget = time.Time{}
	read("B1", nil)
	read("B1", nil)
	if phase == 0 {
		resume("workers", nil, status.Error(codes.Unavailable, "workers unavailable"))
	} else {
		resume("workers", nil, changed)
		read("B1", nil)
		read("workers", nil)
		resume("B1", nil, changed)
		read("B1", nil)
		resume("workers", nil, changed)
	}
	command("withdraw", 4)
	cycle(nil, false, nil)
	command("announce", 4)
	if phase == 0 {
		slow := &delayedOrder{L3BServiceClient: fixture.acl, pauseName: "parent", onRead: func(ctx context.Context, _ string) { <-ctx.Done() }}
		attempt, stop := context.WithTimeout(ctx, 50*time.Millisecond)
		require.ErrorIs(t, acl.Reconcile(attempt, slow, config.Services, fixture.rules), context.DeadlineExceeded)
		stop()
		cycle(nil, false, nil)
		command("renew", 4)
		require.NoError(t, os.Remove(fixture.rules))
		require.Error(t, acl.Reconcile(ctx, fixture.acl, config.Services, fixture.rules))
		cycle(nil, false, nil)
		command("renew", 4)
		accepted, acceptedVersion, err := op.ReadParent(ctx, fixture.client, "parent")
		require.NoError(t, err)
		for _, invalid := range []string{
			`{"policies":[]}`,
			`{"complete":false,"policies":[]}`,
			`{"complete":true,"policies":null}`,
			`{"complete":true,"policies":[{"policyRef":{"source":"test","key":"allow"},"revision":"1","denyAll":true}]}`,
			`{"complete":true,"policies":[{"policyRef":{"source":"test","key":"allow"},"revision":"2","rules":[{"kind":"RULE_KIND_L2","actions":[{"kind":"ACTION_KIND_PASS"}],"srcPortRanges":[{"from":70000,"to":70000}]}]}]}`,
		} {
			require.NoError(t, os.WriteFile(fixture.rules, []byte(invalid), 0600))
			require.Error(t, acl.Reconcile(ctx, fixture.acl, config.Services, fixture.rules))
			unchanged, observed, err := op.ReadParent(ctx, fixture.client, "parent")
			require.NoError(t, err)
			require.True(t, proto.Equal(accepted, unchanged))
			require.True(t, proto.Equal(acceptedVersion, observed))
			cycle(nil, false, nil)
			command("renew", 4)
		}
		permit, err := fixture.client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "retained"})
		require.NoError(t, err)
		held, err := fixture.client.CreateService(ctx, &pb.CreateServiceRequest{Name: "retained", PolicyRef: accepted.PolicyRef, Permit: permit.Permit})
		require.NoError(t, err)
		_, err = fixture.acl.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{
			Service: &pb.ObjectRef{Name: "retained", Incarnation: held.Accepted.Incarnation}, ExpectedToken: held.Accepted.Token, Policy: accepted.Policy,
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(fixture.rules, []byte(`{"complete":true,"policies":[]}`), 0600))
		paused := publicationClient{L3BServiceClient: fixture.acl, reads: make(chan publicationRead)}
		applied := make(chan error, 1)
		go func() { applied <- acl.Reconcile(ctx, paused, config.Services, fixture.rules) }()
		var write publicationRead
		select {
		case write = <-paused.reads:
			require.Equal(t, "deny", write.kind)
		case err := <-applied:
			t.Fatalf("expected protective write, got %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		prior, _, err := op.ReadParent(ctx, fixture.client, "parent")
		require.NoError(t, err)
		require.Equal(t, "1", prior.Policy.Revision)
		cycle(nil, false, nil)
		command("withdraw", 5)
		write.resume <- nil
		require.NoError(t, <-applied)
		blocked, version, err := op.ReadParent(ctx, fixture.client, "parent")
		require.NoError(t, err)
		require.True(t, blocked.Policy.GetDenyAll())
		require.NoError(t, os.WriteFile(fixture.rules, []byte(`{"complete":true,"policies":[{"policyRef":{"source":"test","key":"allow"},"revision":"2","denyAll":true}]}`), 0600))
		fixture.applyACL(t)
		intentional, same, err := op.ReadParent(ctx, fixture.client, "parent")
		require.NoError(t, err)
		require.True(t, proto.Equal(version, same))
		require.True(t, intentional.Policy.GetDenyAll())
		require.NotEqual(t, blocked.PolicyToken, intentional.PolicyToken)
		cycle(nil, false, nil)
		command("announce", 5)
		require.NoError(t, os.WriteFile(fixture.rules, []byte(`{"complete":true,"policies":[{"policyRef":{"source":"test","key":"allow"},"revision":"1","denyAll":true}]}`), 0600))
		require.Equal(t, codes.InvalidArgument, status.Code(acl.Reconcile(ctx, fixture.acl, config.Services, fixture.rules)))
		stillCurrent, observed, err := op.ReadParent(ctx, fixture.client, "parent")
		require.NoError(t, err)
		require.True(t, proto.Equal(intentional, stillCurrent))
		require.True(t, proto.Equal(same, observed))
		cycle(nil, false, nil)
		command("renew", 5)
	}
	budget = time.Time{}
	read("B1", nil)
	read("B1", nil)
	resume("workers", func() { via.rotate.Store(true) }, changed)
	if phase == 0 {
		command("withdraw", 6)
	} else {
		command("withdraw", 5)
	}
	cancel()
	command("withdraw", 0)
	<-done
	require.NoError(t, failure)
}
