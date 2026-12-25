//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Gateway_L3BBindingOrder verifies that recovery preserves interleaved VIPs
// when multiple bindings are absent and a successful update loses its reply.
func Test_Gateway_L3BBindingOrder(t *testing.T) {
	t.Run("cold admission", func(t *testing.T) { checkGatewayBindingOrder(t, true) })
	t.Run("shared module recovery", func(t *testing.T) { checkGatewayBindingOrder(t, false) })
}

// checkGatewayBindingOrder starts with empty bindings on cold admission or the authored order on recovery.
func checkGatewayBindingOrder(t *testing.T, cold bool) {
	t.Helper()
	const desired = `version: 1
binding_order: {test: [A1, B1, A2, C1]}
services:
  - {vip: 192.0.2.20, module: test, virtual_services: [A2, A1]}
  - {vip: 192.0.2.21, module: test, virtual_services: [B1]}
  - {vip: 192.0.2.22, module: test, virtual_services: [C1]}
`
	snapshot, err := op.ReadServicesSnapshot(strings.NewReader(desired), int64(len(desired)), 4096, 1)
	require.NoError(t, err)
	require.Len(t, snapshot.Services, 3)
	rows := snapshot.Services
	order := []string{"A1", "B1", "A2", "C1"}
	for _, row := range rows {
		require.Equal(t, order, row.BindingOrder)
	}
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		CPMemory:    256 << 20,
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b", "forward"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryRequirements = xcfg.MustNonZero(64 * datasize.MB)
	for _, name := range order {
		config.Health = append(config.Health, l3b.HealthAssignment{
			ID: name, VS: name, Revision: "r1", ClockDomain: domain, LeaseMs: 30000,
			Checks: []l3b.HealthCheck{{ID: "http", Retries: new(uint8(0)), MaxAgeMs: 20000}},
		})
	}
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(delivery))
	require.NoError(t, err)
	dataplane.BindModule(t, module)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	authority := tlscert.NewCA(t)
	settings := gateway.DefaultConfig()
	settings.Auth = newX509AuthConfig(t, authority)
	address := startX509Gateway(t, authority, settings, gateway.WithService(struct{ gateway.Service }{module}))
	connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs: authority.Pool(), MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{authority.IssueClient(t, "route-operator").Certificate},
	})))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := registeredL3BClient(t, connection)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	clock := func() uint64 {
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return now
	}
	permit := func(kind pb.Kind, name string) []byte {
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	links := map[string]*pb.ServiceBinding{}
	refs := map[string]*pb.ObjectRef{}
	policy := op.QuorumPolicy{Threshold: 1, Weights: map[string]map[string]uint64{}}
	for idx, name := range []string{"A1", "B1", "A2", "C1", "X"} {
		parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: name, Permit: permit(pb.Kind_KIND_SERVICE, name)})
		require.NoError(t, err)
		_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
		require.NoError(t, err)
		service := &pb.VirtualService{
			Name:            name,
			Parent:          &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation},
			Key:             &pb.VsKey{Vip: []byte{192, 0, 2, []byte{20, 21, 20, 22, 23}[idx]}, Protocol: pb.Transport_TRANSPORT_UDP.Enum(), Port: new(uint32(80 + idx))},
			Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(),
			SourceBaseIpv4:  []byte{192, 0, 2, 30},
			MaxSessionSlots: new(uint32(1024)),
			Reals:           &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}}}},
		}
		created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
			Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, name), InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		links[name] = gatewayLinks(t, client, service.Parent).GetMembers()[0]
		refs[name] = &pb.ObjectRef{Name: name, Incarnation: created.Accepted.Incarnation}
		if name == "X" {
			continue
		}
		request := &pb.GetVirtualServiceStatusRequest{Name: name, Incarnation: refs[name].Incarnation}
		observed, err := client.GetVirtualServiceStatus(ctx, request)
		require.NoError(t, err)
		require.Len(t, observed.GetPage().GetReals(), 1)
		real := observed.Page.Reals[0].Real
		policy.Weights[hex.EncodeToString(created.Accepted.Incarnation)] = map[string]uint64{hex.EncodeToString(real.Incarnation): 1}
		_, err = client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetState{{Real: real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		observed, err = client.GetVirtualServiceStatus(ctx, request)
		require.NoError(t, err)
		activation := observed.Page.VsState.HealthActivationId
		stream, err := client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(name), ActivationId: activation})
		require.NoError(t, err)
		now := clock()
		_, err = client.SubmitHealthView(ctx, &pb.SubmitHealthViewRequest{
			Context: &pb.HealthContext{AssignmentId: []byte(name), ActivationId: activation, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("r1")},
			Checks:  []*pb.CheckerEvidence{{Vs: refs[name], Real: real, CheckerId: []byte("http"), ProbeId: []byte(name), ProbeStartedMs: now, ProbeCompletedMs: now, Success: new(true)}},
		})
		require.NoError(t, err)
	}
	var excluded [][]byte
	bindings := func(names ...string) *pb.ModuleConfig {
		value := &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: &pb.ServiceList{}, ExcludedVips: excluded}
		for _, name := range names {
			value.Services.Members = append(value.Services.Members, links[name])
		}
		return value
	}
	initial := order
	if cold {
		initial = nil
	}
	created, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: bindings(initial...), Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test")})
	require.NoError(t, err)
	healthPipeline(t, dataplane)
	ref := &pb.ObjectRef{Name: "test", Incarnation: created.Accepted.Incarnation}
	check := func(names ...string) *pb.AcceptedVersion {
		t.Helper()
		result, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: ref.Name})
		require.NoError(t, err)
		require.True(t, result.Page.Complete)
		require.Equal(t, ref.Incarnation, result.Page.Accepted.Incarnation)
		want := bindings(names...)
		want.Confirmed = &pb.BindingList{}
		for _, name := range names {
			want.Confirmed.Members = append(want.Confirmed.Members, refs[name])
		}
		body, err := pb.EncodeModuleConfigExport(want)
		require.NoError(t, err)
		require.Equal(t, body, result.Page.Chunk)
		return result.Page.Accepted
	}
	current := func() bool { return true }
	admit := func(via pb.L3BServiceClient, idx int, now func() uint64) (op.ServingTarget, error) {
		row := rows[idx]
		identity := op.BindingIdentity{Module: hex.EncodeToString(ref.Incarnation), Services: map[string]string{}}
		for _, name := range row.VirtualServices {
			identity.Services[name] = hex.EncodeToString(refs[name].Incarnation)
		}
		return op.ReadmitVIPOnce(ctx, via, row, identity, &op.Quorum{}, policy, now, current, gatewayPolicy(ctx, via))
	}
	ready := func(idx int) op.ServingTarget {
		t.Helper()
		target, err := op.ReadServingTarget(ctx, client, rows[idx])
		require.NoError(t, err)
		deadline, err := new(op.Quorum).Check(ctx, client, target, policy, clock)
		require.NoError(t, err)
		require.Greater(t, deadline, clock())
		_, err = new(op.Quorum).Check(ctx, client, target, policy, func() uint64 { return deadline })
		require.Error(t, err)
		return target
	}
	blocked := readmitClient{L3BServiceClient: client, before: func(*pb.UpdateModuleConfigRequest) { t.Fatal("unexpected publication") }}
	require.True(t, proto.Equal(created.Accepted, check(initial...)))
	if cold {
		_, err = admit(blocked, 0, func() uint64 { return ^uint64(0) })
		require.Error(t, err)
		require.True(t, proto.Equal(created.Accepted, check()))
		_, err = admit(client, 0, clock)
		require.NoError(t, err, "cold admission into a wired empty module")
		check("A1", "A2")
		_, err = admit(client, 2, clock)
		require.NoError(t, err)
		check("A1", "A2", "C1")
		_, err = admit(client, 1, clock)
		require.NoError(t, err)
		final := check(order...)
		require.Equal(t, final.Token, ready(0).ModuleToken)
		return
	}
	neighbour := ready(2)
	writes := 0
	lost := readmitClient{L3BServiceClient: client, loseResponse: true, before: func(request *pb.UpdateModuleConfigRequest) {
		writes++
		wanted := bindings("B1", "C1")
		excluded = [][]byte{rows[0].VIP.AsSlice()}
		wanted.ExcludedVips = excluded
		require.True(t, proto.Equal(wanted, request.Config))
	}}
	_, err = op.ExcludeVIPOnce(ctx, lost, ref, rows[0].VIP, current)
	require.Equal(t, codes.Unavailable, status.Code(err))
	afterLoss := check("B1", "C1")
	replayed, err := op.ExcludeVIPOnce(ctx, blocked, ref, rows[0].VIP, current)
	require.NoError(t, err)
	require.True(t, proto.Equal(afterLoss, replayed))
	_, err = op.CheckServing(ctx, client, neighbour, clock)
	require.Error(t, err)
	fresh := ready(2)
	require.NotEqual(t, neighbour.Publication, fresh.Publication)
	require.True(t, proto.Equal(neighbour.Services[0].Ref, fresh.Services[0].Ref))
	require.Equal(t, neighbour.Services[0].Token, fresh.Services[0].Token)
	// An incompatible order must not be silently repaired while admitting A.
	swapped, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: bindings("C1", "B1"), ExpectedToken: afterLoss.Token})
	require.NoError(t, err)
	_, err = op.ReadServingTarget(ctx, client, rows[2])
	require.Error(t, err)
	_, err = admit(blocked, 0, clock)
	require.Error(t, err)
	require.True(t, proto.Equal(swapped.Accepted, check("C1", "B1")))
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: bindings("B1", "C1"), ExpectedToken: swapped.Accepted.Token})
	require.NoError(t, err)
	_, err = op.ExcludeVIPOnce(ctx, client, ref, rows[1].VIP, current)
	require.NoError(t, err)
	excluded = [][]byte{rows[0].VIP.AsSlice(), rows[1].VIP.AsSlice()}
	only := check("C1")
	legacy := bindings()
	member, err := proto.Marshal(links["C1"])
	require.NoError(t, err)
	items := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), member)
	legacy.Services.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), items))
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: legacy, ExpectedToken: only.Token})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.True(t, proto.Equal(only, check("C1")))
	publication, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
	require.NoError(t, err)
	unknown, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
		Config: bindings("X", "C1"), ExpectedToken: only.Token, ExpectedPublication: publication.Page.TargetPublication, AdmitBeforeMs: new(clock() + 10000),
	})
	require.NoError(t, err)
	_, err = op.ReadServingTarget(ctx, client, rows[2])
	require.Error(t, err)
	_, err = admit(blocked, 0, clock)
	require.Error(t, err)
	require.True(t, proto.Equal(unknown.Accepted, check("X", "C1")))
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: bindings("C1"), ExpectedToken: unknown.Accepted.Token})
	require.NoError(t, err)
	before := check("C1")
	lost.before = func(request *pb.UpdateModuleConfigRequest) {
		writes++
		excluded = [][]byte{rows[1].VIP.AsSlice()}
		require.True(t, proto.Equal(bindings("A1", "A2", "C1"), request.Config))
		require.Equal(t, before.Token, request.ExpectedToken)
		require.NotEmpty(t, request.ExpectedPublication)
		require.Greater(t, request.GetAdmitBeforeMs(), clock())
	}
	_, err = admit(lost, 0, clock)
	require.Equal(t, codes.Unavailable, status.Code(err))
	restored := check("A1", "A2", "C1")
	require.NotEqual(t, before.Token, restored.Token)
	require.Equal(t, restored.Token, ready(0).ModuleToken)
	require.Equal(t, 2, writes)
	_, err = admit(client, 1, clock)
	require.NoError(t, err)
	excluded = nil
	final := check(order...)
	for idx := range rows {
		require.Equal(t, final.Token, ready(idx).ModuleToken)
	}
}

// Test_Gateway_L3BReadyBoundary verifies that a neighbour change requires fresh
// evidence and that withdrawal takes precedence over renewal at lease expiry.
func Test_Gateway_L3BReadyBoundary(t *testing.T) {
	const vip = "192.0.2.22/32"
	route := op.NewRouteController(vip)
	id := op.WithdrawalID{VIP: vip, Owner: 7, Serial: 1}
	step := func(input op.RouteInput, action string) {
		t.Helper()
		input.Owner = 7
		var commands []op.RouteCommand
		require.NoError(t, route.Step(input, func(command op.RouteCommand) error {
			commands = append(commands, command)
			return nil
		}))
		if action == "" {
			require.Empty(t, commands)
			return
		}
		require.Len(t, commands, 1)
		require.Equal(t, action, commands[0].Action)
		if action == "withdraw" {
			require.Equal(t, id, commands[0].WithdrawalID)
		} else {
			require.Equal(t, input.Ready.Sequence, commands[0].Ready)
			require.Equal(t, input.Ready.Until, commands[0].Until)
		}
	}
	step(op.RouteInput{Now: 1}, "withdraw")
	step(op.RouteInput{Now: 2, Confirmed: &id}, "")
	step(op.RouteInput{Now: 3, Admitted: true, Generation: 1}, "")
	evidence := &op.RouteReady{WithdrawalID: id, Sequence: 1, Generation: 1, Issued: 4, Until: 10}
	step(op.RouteInput{Now: 4, Ready: evidence}, "announce")
	step(op.RouteInput{Now: 5, Admitted: true, Generation: 2}, "")
	evidence.Sequence, evidence.Issued = 2, 6
	step(op.RouteInput{Now: 6, Ready: evidence}, "")
	evidence.Generation, evidence.Issued = 2, 5
	step(op.RouteInput{Now: 6, Ready: evidence}, "")
	evidence.Issued, evidence.Until = 6, 12
	step(op.RouteInput{Now: 6, Ready: evidence}, "renew")
	evidence.Sequence, evidence.Issued, evidence.Until = 3, 11, 20
	id.Serial++
	step(op.RouteInput{Now: 12, Ready: evidence}, "withdraw")
	step(op.RouteInput{Now: 13, Confirmed: &id}, "")
	evidence.Issued = 14
	step(op.RouteInput{Now: 14, Ready: evidence}, "")
	evidence.WithdrawalID = id
	step(op.RouteInput{Now: 14, Ready: evidence}, "announce")
}

// gatewayLinks binds one parent whose membership fits on a single page.
func gatewayLinks(t *testing.T, c pb.L3BServiceClient, parent *pb.ObjectRef) *pb.ServiceList {
	t.Helper()
	r, err := c.ListVirtualServices(t.Context(), &pb.ListVirtualServicesRequest{Parent: parent})
	require.NoError(t, err)
	require.True(t, r.Page.Complete)
	return &pb.ServiceList{Members: []*pb.ServiceBinding{{Service: parent, MembershipRevision: r.Page.MembershipRevision}}}
}
