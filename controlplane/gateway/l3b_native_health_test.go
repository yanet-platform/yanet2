//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"crypto/tls"
	"errors"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_Gateway_L3BNativeHealth verifies a full view from the assigned TLS client through publication.
func Test_Gateway_L3BNativeHealth(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	require.Contains(t, domain, "CLOCK_BOOTTIME")
	check := l3b.HealthCheck{ID: "http", Retries: new(uint8(0)), MaxAgeMs: 10_000}
	second := check
	second.ID, second.MaxAgeMs = "tcp", 20_000
	assignment := l3b.HealthAssignment{
		ID:          "edge-checks",
		VS:          "edge",
		Revision:    "revision-1",
		ClockDomain: domain,
		LeaseMs:     30_000,
		Checks:      []l3b.HealthCheck{check, second},
	}
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	otherAssignment := assignment
	otherAssignment.ID, otherAssignment.VS = "other-checks", "other"
	otherAssignment.ClockDomain = domain + "-different"
	config.Health = []l3b.HealthAssignment{assignment, otherAssignment}
	_, err = l3b.NewL3BModule(config)
	require.ErrorContains(t, err, "invalid or duplicate L3B health assignment")
	config.Health[1].ClockDomain = domain
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	var refuseNext atomic.Bool
	gate := cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if refuseNext.Swap(false) {
			return errors.New("test refusal before generation switch")
		}
		return nil
	})
	// Cancel the client after the generation switch but before the server can reply.
	var loseReply atomic.Bool
	request, cancelRequest := context.WithCancel(t.Context())
	defer cancelRequest()
	cut := cpconfig.WithPublished(func() {
		if loseReply.Swap(false) {
			cancelRequest()
		}
	})
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(gate, delivery, cut))
	require.NoError(t, err)
	dataplane.BindModule(t, module)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	authority := tlscert.NewCA(t)
	settings := gateway.DefaultConfig()
	settings.Auth = newX509AuthConfig(t, authority)
	address := startX509Gateway(t, authority, settings, gateway.WithService(struct{ gateway.Service }{module}))
	connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs:      authority.Pool(),
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{authority.IssueClient(t, "route-operator").Certificate},
	})))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := registeredL3BClient(t, connection)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.GetPermit()
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
	require.NoError(t, err)
	service := &pb.VirtualService{
		Name:            assignment.VS,
		Parent:          &pb.ObjectRef{Name: "parent", Incarnation: parent.GetAccepted().GetIncarnation()},
		Key:             &pb.VsKey{Vip: []byte{192, 0, 2, 20}},
		Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(),
		SourceBaseIpv4:  []byte{192, 0, 2, 30},
		MaxSessionSlots: new(uint32(1024)),
		Reals:           &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}, Port: new(uint32(0))}}}},
	}
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              prepare(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	read := func() *pb.SnapshotPage {
		t.Helper()
		response, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
		require.NoError(t, err)
		return response.GetPage()
	}
	_, _, states, err := pb.DecodeVirtualServiceExport(read().GetChunk())
	require.NoError(t, err)
	require.Len(t, states, 1)
	real := states[0].Real
	enabled, err := client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
		Name:          service.Name,
		ExpectedToken: created.GetAccepted().GetToken(),
		Targets:       []*pb.SetState{{Real: real, Enabled: new(true)}},
	})
	require.NoError(t, err)
	before := read()
	require.NotEmpty(t, before.GetAccepted().GetToken())
	require.True(t, proto.Equal(enabled.GetAccepted(), before.GetAccepted()))
	inspect := func() layout.RealServer {
		t.Helper()
		generation, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer generation.Release()
		for _, entry := range generation.Objects() {
			if entry.Type == objectshm.SessionTableObjectType {
				object := generation.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)
				require.NotNil(t, object)
				working := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
				require.EqualValues(t, 1, working.VirtualService.RealServerCount)
				server := working.VirtualService.RealServers.Get()
				require.NotNil(t, server)
				require.Equal(t, real.Incarnation, server.Incarnation[:])
				return *server
			}
		}
		t.Fatal("missing virtual service")
		return layout.RealServer{}
	}
	currentGeneration := func() uint64 {
		t.Helper()
		generation, err := dataplane.Instance().PublishedGeneration()
		require.NoError(t, err)
		return generation
	}
	checkConfig := func() {
		t.Helper()
		after := read()
		require.True(t, proto.Equal(before.GetAccepted(), after.GetAccepted()))
		require.Equal(t, before.GetChunk(), after.GetChunk())
	}
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.GetAccepted().GetIncarnation()}
	runtimeState := func() *pb.VsRuntime {
		t.Helper()
		state, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Incarnation: ref.Incarnation})
		require.NoError(t, err)
		require.Equal(t, before.GetAccepted().GetToken(), state.GetPage().GetAcceptedToken())
		require.Len(t, state.GetPage().GetReals(), 1)
		row := state.GetPage().GetReals()[0]
		require.True(t, proto.Equal(real, row.GetReal()))
		require.True(t, row.GetAdminEnabled())
		server := inspect()
		require.Equal(t, new(server.State == layout.RealState(layout.L3bRealEnabled)), row.EffectiveEnabled)
		require.Equal(t, server.EligibleUntilMs, row.GetDeadlineMs())
		require.Equal(t, state.GetPage().GetVsState().GetPublication(), row.GetPublication())
		return state.GetPage().GetVsState()
	}
	activation := runtimeState().GetHealthActivationId()
	require.NotEmpty(t, activation)
	require.Zero(t, inspect().State)
	// Unknown assignments must not publish a generation.
	beforeOpen, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	_, err = client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte("unknown"), ActivationId: activation})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	afterRefusal, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	require.Equal(t, beforeOpen, afterRefusal)
	open := &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment.ID), ActivationId: activation}
	sessions, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name, Limit: 1})
	require.NoError(t, err)
	require.Equal(t, []byte(domain), sessions.GetPage().GetClockDomain())
	require.Equal(t, beforeOpen, currentGeneration())
	stream, err := client.OpenHealthStream(ctx, open)
	require.NoError(t, err)
	require.NotEmpty(t, stream.GetStreamId())
	require.Positive(t, stream.GetValidForMs())
	require.LessOrEqual(t, stream.GetValidForMs(), assignment.LeaseMs)
	require.Zero(t, inspect().State)
	checkConfig()
	initial := &pb.HealthContext{
		AssignmentId:   open.AssignmentId,
		ActivationId:   activation,
		StreamId:       stream.GetStreamId(),
		Seq:            1,
		ConfigRevision: []byte(assignment.Revision),
	}
	beforeView := currentGeneration()
	checkClosed := func() {
		t.Helper()
		require.Equal(t, beforeView, currentGeneration())
		require.EqualValues(t, layout.L3bRealDisabled, inspect().State)
		checkConfig()
	}
	_, err = client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: initial})
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	checkClosed()
	started, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	// Distinguish probe start from completion and receipt when checking the deadline.
	require.Eventually(t, func() bool {
		now, err := objectshm.MonotonicMillis()
		return err == nil && now > started
	}, time.Second, time.Millisecond)
	completed, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	view := &pb.SubmitHealthViewRequest{
		Context: initial,
		Checks: []*pb.CheckerEvidence{{
			Vs:               ref,
			Real:             real,
			CheckerId:        []byte(check.ID),
			ProbeId:          []byte("probe-1"),
			ProbeStartedMs:   started,
			ProbeCompletedMs: completed,
			Success:          new(true),
		}},
	}
	_, err = client.SubmitHealthDelta(ctx, &pb.SubmitHealthDeltaRequest{Context: initial, Checks: view.Checks})
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	checkClosed()
	_, err = client.SubmitHealthView(ctx, view)
	require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
	checkClosed()
	other := proto.CloneOf(view.Checks[0])
	other.CheckerId, other.ProbeId = []byte(second.ID), []byte("tcp-1")
	view.Checks = append(view.Checks, other)
	// This native publisher returns its receipt after installing the generation.
	checkPublication := func(header *pb.HealthContext, outcome *pb.HealthOutcome) {
		t.Helper()
		require.Equal(t, header.Seq, outcome.GetAcceptedSequence())
		require.Equal(t, pb.OutcomeState_OUTCOME_STATE_PUBLISHED, outcome.GetState())
		require.NotEmpty(t, outcome.GetTargetPublication())
		require.Equal(t, outcome.GetTargetPublication(), runtimeState().GetPublication())
		checkConfig()
	}
	result, err := client.SubmitHealthView(ctx, view)
	require.NoError(t, err)
	outcome := result.GetOutcome()
	checkPublication(initial, outcome)
	published := inspect()
	require.EqualValues(t, layout.L3bRealEnabled, published.State)
	require.Equal(t, started+uint64(check.MaxAgeMs), published.EligibleUntilMs)
	accepted := currentGeneration()
	require.NotEqual(t, beforeView, accepted)
	checkActive := func() {
		t.Helper()
		current := inspect()
		require.Equal(t, published.State, current.State)
		require.Equal(t, published.EligibleUntilMs, current.EligibleUntilMs)
		checkConfig()
	}

	repeated, err := client.SubmitHealthView(ctx, view)
	require.NoError(t, err)
	require.True(t, proto.Equal(outcome, repeated.GetOutcome()))
	require.Equal(t, accepted, currentGeneration())
	checkActive()
	conflict := proto.CloneOf(view)
	conflict.Checks[0].Success = new(false)
	_, err = client.SubmitHealthView(ctx, conflict)
	require.Equal(t, codes.Aborted, status.Code(err), "%v", err)
	t.Logf("conflicting sequence refused: %s", status.Code(err))
	require.Equal(t, accepted, currentGeneration())
	checkActive()
	stored, err := client.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: initial})
	require.NoError(t, err)
	require.True(t, proto.Equal(outcome, stored.GetOutcome()))
	require.Equal(t, accepted, currentGeneration())
	checkActive()
	heartbeat := proto.CloneOf(initial)
	heartbeat.Seq = 2
	alive, err := client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: heartbeat})
	require.NoError(t, err)
	checkPublication(heartbeat, alive.GetOutcome())
	checkActive()

	next := proto.CloneOf(initial)
	next.Seq = 3
	failed := proto.CloneOf(view.Checks[0])
	failed.ProbeId = []byte("probe-2")
	require.Eventually(t, func() bool {
		now, err := objectshm.MonotonicMillis()
		return err == nil && now > completed
	}, time.Second, time.Millisecond)
	failed.ProbeStartedMs, err = objectshm.MonotonicMillis()
	require.NoError(t, err)
	failed.ProbeCompletedMs = failed.ProbeStartedMs
	failed.Success = new(false)
	delta := &pb.SubmitHealthDeltaRequest{Context: next, Checks: []*pb.CheckerEvidence{failed}}
	beforeFailure := currentGeneration()
	refuseNext.Store(true)
	_, err = client.SubmitHealthDelta(ctx, delta)
	require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	require.False(t, refuseNext.Load())
	missing, err := client.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: next})
	require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	require.Nil(t, missing)
	require.Equal(t, beforeFailure, currentGeneration())
	checkPublication(heartbeat, alive.GetOutcome())
	checkActive()
	loseReply.Store(true)
	lost, err := client.SubmitHealthDelta(request, delta)
	require.Equal(t, codes.Canceled, status.Code(err), "%v", err)
	require.Nil(t, lost)
	require.False(t, loseReply.Load())
	recovered, err := client.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: next})
	require.NoError(t, err)
	checkPublication(next, recovered.Outcome)
	require.Equal(t, beforeFailure+1, currentGeneration())
	require.EqualValues(t, layout.L3bRealDisabled, inspect().State)
	disabled, err := client.SubmitHealthDelta(ctx, delta)
	require.NoError(t, err)
	require.True(t, proto.Equal(recovered.Outcome, disabled.Outcome))
	t.Log("cancelled after generation switch: receipt recovered, retry preserved publication")
	checkPublication(next, disabled.GetOutcome())
	require.Equal(t, beforeFailure+1, currentGeneration())
	stored, err = client.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: next})
	require.NoError(t, err)
	require.True(t, proto.Equal(disabled.GetOutcome(), stored.GetOutcome()))
	t.Log("refused generation left the prior publication active and no receipt, identical delta succeeded on retry")
	require.NotEqual(t, outcome.GetTargetPublication(), disabled.GetOutcome().GetTargetPublication())
	require.EqualValues(t, layout.L3bRealDisabled, inspect().State)
	t.Logf("ABI %d: full view at generation %d, heartbeat kept probe deadline, failed check disabled real at generation %d, VS token and export preserved", layout.ModuleABIVersion, accepted, currentGeneration())

	// Evict the first result without allowing its successful probe to reopen admission.
	for seq := uint64(4); seq <= 257; seq++ {
		beat := proto.CloneOf(initial)
		beat.Seq = seq
		_, err := client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: beat})
		require.NoError(t, err)
	}
	latest := currentGeneration()
	_, err = client.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: initial})
	require.Equal(t, codes.Unavailable, status.Code(err))
	retained, err := client.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: heartbeat})
	require.NoError(t, err)
	require.True(t, proto.Equal(alive.Outcome, retained.Outcome))
	require.Equal(t, latest, currentGeneration())
	beat := proto.CloneOf(initial)
	beat.Seq = 258
	_, err = client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: beat})
	require.NoError(t, err)
	latest = currentGeneration()
	_, err = client.SubmitHealthView(ctx, view)
	require.Equal(t, codes.Unavailable, status.Code(err))
	beat.Seq++
	_, err = client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: beat})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, latest, currentGeneration())
	require.EqualValues(t, layout.L3bRealDisabled, inspect().State)
	t.Log("evicted lookup allowed the next heartbeat; evicted replay required a new stream")

	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	generation.Gen.Gen = math.MaxUint64
	generation.Release()
	_, err = client.OpenHealthStream(ctx, open)
	require.NoError(t, err)
	require.Zero(t, currentGeneration())
}
