package l3boperator_test

import (
	"context"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type blockedClient struct {
	*targetClient
	installed bool
	excluded  [][]byte
}

func (m *blockedClient) GetModuleConfig(_ context.Context, request *pb.GetModuleConfigRequest, _ ...grpc.CallOption) (*pb.GetModuleConfigResponse, error) {
	members := []*pb.ObjectRef{{Name: "other", Incarnation: []byte("other")}}
	if m.installed {
		members = append(members, m.target.Services[0].Ref)
	}
	body, err := pb.EncodeModuleConfigExport(&pb.ModuleConfig{Name: request.Name, ExcludedVips: m.excluded, Services: &pb.ServiceList{Members: []*pb.ServiceBinding{{Service: m.target.Services[0].Parent, MembershipRevision: []byte("revision")}}}, Confirmed: &pb.BindingList{Members: members}})
	require.NoError(m.t, err)
	return &pb.GetModuleConfigResponse{Page: splitModule(body, request.Cursor, m.target.Module.Incarnation, m.target.ModuleToken)}, nil
}

func (m *blockedClient) GetVirtualServiceStatus(ctx context.Context, request *pb.GetVirtualServiceStatusRequest, options ...grpc.CallOption) (*pb.GetVirtualServiceStatusResponse, error) {
	m.virtual = 0
	if len(request.Cursor) > 0 {
		m.virtual = 1
	}
	reply, err := m.servingClient.GetVirtualServiceStatus(ctx, request, options...)
	if err == nil && m.target.Services[0].Scheduler == pb.Scheduler_SCHEDULER_WLC && (!m.installed || m.fault == "still unready") {
		state := reply.Page.VsState
		state.Wlc = &pb.WlcStatus{Mode: pb.Scheduler_SCHEDULER_WLC, Availability: pb.Availability_AVAILABILITY_UNAVAILABLE}
		for _, group := range state.Readiness {
			if group.Scope == pb.ReadinessScope_READINESS_SCOPE_WLC || group.Scope == pb.ReadinessScope_READINESS_SCOPE_SERVING {
				group.Ready = new(false)
			}
		}
	}
	return reply, err
}

func (m *blockedClient) UpdateModuleConfig(_ context.Context, request *pb.UpdateModuleConfigRequest, _ ...grpc.CallOption) (*pb.UpdateModuleConfigResponse, error) {
	require.False(m.t, m.installed)
	require.Equal(m.t, m.target.ModuleToken, request.ExpectedToken)
	require.Equal(m.t, m.target.Publication, request.ExpectedPublication)
	require.EqualValues(m.t, 42, request.GetAdmitBeforeMs())
	require.Nil(m.t, request.Config.Confirmed)
	require.Len(m.t, request.Config.Services.GetMembers(), 1)
	require.True(m.t, proto.Equal(m.target.Services[0].Parent, request.Config.Services.GetMembers()[0].Service))
	require.Equal(m.t, []byte("revision"), request.Config.Services.GetMembers()[0].MembershipRevision)
	if m.fault == "other module" {
		require.Equal(m.t, [][]byte{{192, 0, 2, 9}}, request.Config.ExcludedVips)
	}
	m.excluded = request.Config.ExcludedVips
	m.installed = true
	m.target.ModuleToken = []byte("restored")
	m.target.Publication = []byte("after")
	service := &m.target.Services[0]
	switch m.fault {
	case "lost adoption":
		m.fault = "mixed module"
	case "new VS token":
		service.Token = []byte("new token")
	case "new activation":
		service.Activation = []byte("new activation")
	case "new real":
		service.Reals[0].Incarnation = []byte("c")
	case "new scheduler":
		service.Scheduler = pb.Scheduler_SCHEDULER_WRR
	}
	return &pb.UpdateModuleConfigResponse{Accepted: &pb.AcceptedVersion{Incarnation: m.target.Module.Incarnation, Token: m.target.ModuleToken}}, nil
}

// TestReadmitVIPOnce verifies that only a fresh, adopted projection can restore readiness.
func TestReadmitVIPOnce(t *testing.T) {
	for _, fault := range []string{
		"valid", "other module", "same VIP", "wrong module", "VS recreated", "extra contributor", "intent changed",
		"policy pending", "unknown sibling", "lost adoption", "expired", "no quorum", "absent parent",
		"new VS token", "new activation", "new real", "new scheduler",
		"unlinked WLC", "still unready", "WLC without quorum",
	} {
		t.Run(fault, func(t *testing.T) {
			client := &blockedClient{targetClient: &targetClient{servingClient: &servingClient{t: t, target: servingFixture(), fault: fault}}}
			if fault == "unlinked WLC" || fault == "still unready" || fault == "WLC without quorum" {
				client.target.Services[0].Scheduler = pb.Scheduler_SCHEDULER_WLC
			}
			identity := op.BindingIdentity{Module: "6d6f64756c65", Services: map[string]string{"vs": "7673"}}
			if fault == "wrong module" {
				identity.Module = "01"
			}
			policy := op.QuorumPolicy{Weights: map[string]map[string]uint64{"7673": {"61": 1, "62": 1}}}
			if fault == "new real" {
				policy.Weights["7673"]["63"] = 1
			}
			if fault == "no quorum" || fault == "WLC without quorum" {
				policy.Threshold = 2
			}
			row := op.VIPService{VIP: netip.MustParseAddr("192.0.2.7"), Module: "module", VirtualServices: []string{"vs"}}
			row.BindingOrder = []string{"other", "vs"}
			if fault == "unknown sibling" {
				row.BindingOrder = []string{"other", "pending", "vs"}
			}
			row.Parents = map[string]bool{"service": fault != "absent parent"}
			checks := 0
			current := func() bool { checks++; return checks == 1 || fault != "intent changed" }
			check := func(target op.ServingTarget, workers map[string]bool, cohort []byte) error {
				require.Len(t, workers, 2)
				require.Equal(t, []byte("cohort"), cohort)
				if fault == "policy pending" {
					return op.ErrIncomplete
				}
				return nil
			}
			target, err := op.ReadmitVIPOnce(t.Context(), client, row, identity, &op.Quorum{}, policy, func() uint64 { return 41 }, current, check)
			switch fault {
			case "valid", "other module", "lost adoption", "new VS token", "new activation", "new real", "new scheduler", "unlinked WLC", "still unready":
				require.True(t, client.installed)
			default:
				require.False(t, client.installed)
			}
			if fault == "valid" || fault == "other module" || fault == "unlinked WLC" {
				require.NoError(t, err)
				require.Equal(t, []byte("after"), target.Publication)
			} else {
				require.Error(t, err)
				require.Empty(t, target)
			}
		})
	}
}

func (m *blockedClient) ListVirtualServices(_ context.Context, req *pb.ListVirtualServicesRequest, _ ...grpc.CallOption) (*pb.ListVirtualServicesResponse, error) {
	members := []*pb.ObjectRef{{Name: "other", Incarnation: []byte("other")}}
	if m.fault == "other module" || m.fault == "same VIP" {
		members = append(members, &pb.ObjectRef{Name: "remote", Incarnation: []byte("remote")})
	}
	if m.fault == "unknown sibling" {
		for _, name := range []string{"pending", "unknown"} {
			members = append(members, &pb.ObjectRef{Name: name, Incarnation: []byte(name)})
		}
	}
	members = append(members, m.target.Services[0].Ref)
	return &pb.ListVirtualServicesResponse{Page: &pb.InventoryPage{Complete: true, MembershipRevision: []byte("revision"), Members: members}}, nil
}
