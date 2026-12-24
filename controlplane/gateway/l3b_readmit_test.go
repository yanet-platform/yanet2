//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Let another writer publish immediately before or after the real O07.
type readmitClient struct {
	pb.L3BServiceClient
	before       func(*pb.UpdateModuleConfigRequest)
	after        func(*pb.AcceptedVersion)
	loseResponse bool
}

func (m readmitClient) UpdateModuleConfig(ctx context.Context, req *pb.UpdateModuleConfigRequest, opts ...grpc.CallOption) (*pb.UpdateModuleConfigResponse, error) {
	m.before(req)
	response, err := m.L3BServiceClient.UpdateModuleConfig(ctx, req, opts...)
	if m.after != nil && err == nil {
		m.after(response.Accepted)
	}
	if m.loseResponse && err == nil {
		return nil, status.Error(codes.Unavailable, "lost response after commit")
	}
	return response, err
}

// Readmission starts with a live health stream and one session on the VIP.
func checkGatewayReadmit(t *testing.T, ctx context.Context, client pb.L3BServiceClient, service *pb.VirtualService,
	stream *pb.HealthContext, probe func(string) *pb.CheckerEvidence, original *pb.SessionPage,
) {
	t.Helper()
	clock := func() uint64 {
		ms, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return ms
	}
	require.True(t, original.GetComplete())
	require.Len(t, original.Records, 1)
	require.NotEmpty(t, original.ChainId)
	require.NotEmpty(t, original.Records[0].LayerId)
	row := op.VIPService{
		VIP:             netip.MustParseAddr("192.0.2.20"),
		Module:          "test",
		VirtualServices: []string{service.Name},
	}
	other := proto.CloneOf(service)
	other.Name = "other"
	other.Key.Vip = []byte{192, 0, 2, 21}
	grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: other.Name})
	require.NoError(t, err)
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  other,
		Permit:              grant.GetPermit(),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	keep := &pb.ObjectRef{Name: other.Name, Incarnation: created.GetAccepted().GetIncarnation()}
	row.BindingOrder = []string{service.Name, other.Name}
	full := &pb.ModuleConfig{
		Name:     row.Module,
		Metadata: new("retained"),
		Services: gatewayLinks(t, client, service.Parent),
	}
	initial, err := op.ReadServingTarget(ctx, client, row)
	require.NoError(t, err)
	installed, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
		Config: full, ExpectedToken: initial.ModuleToken, ExpectedPublication: initial.Publication, AdmitBeforeMs: new(clock() + 10000),
	})
	require.NoError(t, err)
	check := func(config *pb.ModuleConfig, version *pb.AcceptedVersion) {
		t.Helper()
		result, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: row.Module})
		require.NoError(t, err)
		page := result.GetPage()
		require.True(t, page.GetComplete())
		require.Empty(t, page.NextCursor)
		require.Zero(t, page.Offset)
		require.EqualValues(t, 2, page.EncodingVersion)
		require.True(t, proto.Equal(version, page.Accepted))
		want := proto.CloneOf(config)
		want.Confirmed = &pb.BindingList{Members: []*pb.ObjectRef{original.Vs, keep}}
		if len(config.ExcludedVips) > 0 {
			want.Confirmed.Members = want.Confirmed.Members[1:]
		}
		body, err := pb.EncodeModuleConfigExport(want)
		require.NoError(t, err)
		require.EqualValues(t, len(body), page.TotalBytes)
		require.Equal(t, body, page.Chunk)
		sessions, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name})
		require.NoError(t, err)
		got := sessions.GetPage()
		require.True(t, got.GetComplete())
		require.Less(t, got.NowMs, original.Records[0].ExpiresAtMs)
		// Only the observation time may differ before the next packet.
		got.NowMs = original.NowMs
		require.True(t, proto.Equal(original, got), "session changed: %v", got)
	}
	check(full, installed.GetAccepted())
	current := func() bool { return true }
	blocked, err := op.ExcludeVIPOnce(ctx, client, initial.Module, row.VIP, current)
	require.NoError(t, err)
	require.NotEqual(t, installed.Accepted.Token, blocked.Token)
	remaining := proto.CloneOf(full)
	remaining.ExcludedVips = [][]byte{row.VIP.AsSlice()}
	check(remaining, blocked)
	vsID := hex.EncodeToString(original.Vs.Incarnation)
	realID := hex.EncodeToString(original.Records[0].Real.Incarnation)
	identity := op.BindingIdentity{
		Module:   hex.EncodeToString(initial.Module.Incarnation),
		Services: map[string]string{service.Name: vsID},
	}
	policy := op.QuorumPolicy{
		Threshold: 2,
		Weights:   map[string]map[string]uint64{vsID: {realID: 1}},
	}
	var quorum op.Quorum
	guard := readmitClient{L3BServiceClient: client, before: func(*pb.UpdateModuleConfigRequest) {
		t.Fatal("readmission attempted without quorum")
	}}
	admit := func() (op.ServingTarget, error) {
		return op.ReadmitVIPOnce(ctx, guard, row, identity, &quorum, policy, clock, current, gatewayPolicy(ctx, client))
	}
	denied, err := admit()
	require.Error(t, err)
	require.Empty(t, denied)
	check(remaining, blocked)
	policy.Threshold = 1
	publication := func() []byte {
		t.Helper()
		status, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: row.Module})
		require.NoError(t, err)
		require.Equal(t, blocked.Token, status.GetPage().GetAcceptedToken())
		return status.Page.TargetPublication
	}
	for _, reason := range []string{"expiry", "publication"} {
		writes := 0
		guard.before = func(request *pb.UpdateModuleConfigRequest) {
			writes++
			require.True(t, proto.Equal(full, request.Config))
			require.Equal(t, blocked.Token, request.ExpectedToken)
			require.Equal(t, publication(), request.ExpectedPublication)
			deadline := request.GetAdmitBeforeMs()
			require.Greater(t, deadline, clock())
			if reason == "expiry" {
				for clock() < deadline {
					require.NoError(t, ctx.Err())
					time.Sleep(time.Millisecond)
				}
				require.Equal(t, request.ExpectedPublication, publication())
				return
			}
			header := proto.CloneOf(stream)
			header.Seq = 3
			_, err := client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: header})
			require.NoError(t, err)
			require.NotEqual(t, request.ExpectedPublication, publication())
			require.Less(t, clock(), deadline)
		}
		denied, err = admit()
		require.Equal(t, 1, writes, reason)
		require.Equal(t, codes.Aborted, status.Code(err), "%s: %v", reason, err)
		require.Empty(t, denied)
		check(remaining, blocked)
		if reason == "expiry" {
			header := proto.CloneOf(stream)
			header.Seq = 2
			_, err = client.SubmitHealthDelta(ctx, &pb.SubmitHealthDeltaRequest{
				Context: header,
				Checks:  []*pb.CheckerEvidence{probe("readmit-fresh")},
			})
			require.NoError(t, err)
		}
	}
	// An intervening edit must win even if it only changes metadata.
	guard.before = func(request *pb.UpdateModuleConfigRequest) {
		remaining.Metadata = new("neighbour changed")
		result, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: remaining, ExpectedToken: request.ExpectedToken})
		require.NoError(t, err)
		blocked = result.Accepted
	}
	_, err = admit()
	require.Equal(t, codes.Aborted, status.Code(err))
	check(remaining, blocked)
	full.Metadata = remaining.Metadata
	prior := publication()
	writes := 0
	guard.before = func(request *pb.UpdateModuleConfigRequest) {
		writes++
		require.True(t, proto.Equal(full, request.Config))
	}
	guard.loseResponse = true
	_, err = admit()
	require.Equal(t, codes.Unavailable, status.Code(err))
	restored, err := op.ReadServingTarget(ctx, guard, row)
	require.NoError(t, err)
	require.Equal(t, 1, writes)
	require.True(t, proto.Equal(initial.Module, restored.Module))
	require.NotEqual(t, blocked.Token, restored.ModuleToken)
	require.NotEqual(t, prior, restored.Publication)
	require.Len(t, restored.Services, 1)
	require.True(t, proto.Equal(original.Vs, restored.Services[0].Ref))
	require.Equal(t, initial.Services[0].Token, restored.Services[0].Token)
	check(full, &pb.AcceptedVersion{Incarnation: blocked.Incarnation, Token: restored.ModuleToken})
	until, err := quorum.Check(ctx, client, restored, policy, clock)
	require.NoError(t, err)
	require.Greater(t, until, clock())

	// A metadata edit keeps the real eligible but invalidates the pre-O07 check.
	blocked, err = op.ExcludeVIPOnce(ctx, client, initial.Module, row.VIP, current)
	require.NoError(t, err)
	guard.loseResponse = false
	var committed *pb.AcceptedVersion
	var updated *pb.AcceptedVersion
	guard.after = func(version *pb.AcceptedVersion) {
		committed = version
		edited := proto.CloneOf(service)
		edited.Metadata = new("changed after readmission")
		result, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: edited, ExpectedToken: restored.Services[0].Token})
		require.NoError(t, err)
		updated = result.Accepted
		require.NotEqual(t, restored.Services[0].Token, updated.Token)
	}
	denied, err = admit()
	require.Error(t, err)
	require.Empty(t, denied)
	require.Equal(t, 2, writes)
	check(full, committed)
	fresh, err := op.ReadServingTarget(ctx, client, row)
	require.NoError(t, err)
	require.Equal(t, updated.Token, fresh.Services[0].Token)
	until, err = quorum.Check(ctx, client, fresh, policy, clock)
	require.NoError(t, err)
	require.Greater(t, until, clock())
}

// gatewayPolicy requires a policy token and test/allow revision 1 for each target incarnation.
func gatewayPolicy(ctx context.Context, client pb.L3BServiceClient) op.PolicyCheck {
	return func(target op.ServingTarget, workers map[string]bool, cohort []byte) error {
		for _, service := range target.Services {
			state, version, err := op.ReadParent(ctx, client, service.Parent.Name)
			if err != nil {
				return err
			}
			if !proto.Equal(state.PolicyRef, &pb.PolicyRef{Source: "test", Key: "allow"}) || state.Policy.GetRevision() != "1" || !bytes.Equal(version.Incarnation, service.Parent.Incarnation) || len(state.PolicyToken) == 0 {
				return op.ErrIncomplete
			}
		}
		return nil
	}
}
