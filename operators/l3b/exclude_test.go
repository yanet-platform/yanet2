package l3boperator_test

import (
	"context"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type exclusionClient struct {
	pb.L3BServiceClient
	t      *testing.T
	mod    *pb.ModuleConfig
	token  []byte
	writes int
	fault  string
}

func (m *exclusionClient) GetModuleConfig(_ context.Context, req *pb.GetModuleConfigRequest, _ ...grpc.CallOption) (*pb.GetModuleConfigResponse, error) {
	body, err := pb.EncodeModuleConfigExport(m.mod)
	require.NoError(m.t, err)
	return &pb.GetModuleConfigResponse{Page: splitModule(body, req.Cursor, []byte("module"), m.token)}, nil
}

func (m *exclusionClient) GetVirtualService(_ context.Context, req *pb.GetVirtualServiceRequest, _ ...grpc.CallOption) (*pb.GetVirtualServiceResponse, error) {
	vip := []byte{192, 0, 2, 7}
	if req.Name == "new" {
		vip[3] = 9
	}
	if req.Name == "keep1" || req.Name == "keep2" {
		vip[3] = 8
	}
	port := uint32(80)
	if req.Name == "drop2" || req.Name == "keep2" {
		port = 443
	}
	vs := &pb.VirtualService{
		Name:      req.Name,
		Retiring:  m.fault == "retiring sibling" && req.Name == "keep1",
		Key:       &pb.VsKey{Vip: vip, Protocol: pb.Transport_TRANSPORT_TCP.Enum(), Port: &port},
		Parent:    &pb.ObjectRef{Name: "parent", Incarnation: []byte("p")},
		Reals:     pb.NewRealList(nil),
		Scheduler: pb.Scheduler_SCHEDULER_HASH.Enum(),
	}
	body, err := pb.EncodeVirtualServiceExport(vs, 64, nil)
	require.NoError(m.t, err)
	p := splitExport(body, req.Cursor, []byte(req.Name), []byte("vs"))
	if m.fault == "recreated VS" {
		p.Accepted.Incarnation = []byte("replacement")
	}
	return &pb.GetVirtualServiceResponse{Page: p}, nil
}

func (m *exclusionClient) UpdateModuleConfig(_ context.Context, req *pb.UpdateModuleConfigRequest, _ ...grpc.CallOption) (*pb.UpdateModuleConfigResponse, error) {
	m.writes++
	require.Equal(m.t, m.token, req.ExpectedToken)
	if m.fault == "conflict" {
		return nil, status.Error(codes.Aborted, "stale token")
	}
	members := m.mod.Confirmed.Members
	m.mod = proto.CloneOf(req.Config)
	m.mod.Confirmed = &pb.BindingList{}
	for _, member := range members {
		if (member.Name == "keep1" && m.fault != "retiring sibling") || member.Name == "keep2" {
			m.mod.Confirmed.Members = append(m.mod.Confirmed.Members, member)
		}
	}
	m.token = []byte("after")
	if m.fault == "lost reply" {
		return nil, status.Error(codes.Unavailable, "lost reply")
	}
	return &pb.UpdateModuleConfigResponse{Accepted: &pb.AcceptedVersion{Incarnation: []byte("module"), Token: m.token}}, nil
}

func (m *exclusionClient) GetModuleConfigStatus(_ context.Context, req *pb.GetModuleConfigStatusRequest, _ ...grpc.CallOption) (*pb.GetModuleConfigStatusResponse, error) {
	p := &pb.PublicationStatusPage{
		Object:            &pb.ObjectRef{Name: req.Name, Incarnation: []byte("module")},
		AcceptedToken:     m.token,
		TargetPublication: []byte("published"),
		Cohort:            []byte("pair"),
		Adoption:          pb.Adoption_ADOPTION_ADOPTED,
		End:               &pb.PageEnd{NextCursor: []byte("second")},
	}
	w := &pb.WorkerStatus{WorkerId: []byte("first"), Adoption: p.Adoption, Publication: p.TargetPublication}
	if len(req.Cursor) != 0 {
		w.WorkerId = req.Cursor
		p.End = &pb.PageEnd{Complete: true}
		switch m.fault {
		case "lagging worker":
			w.Publication = nil
		case "publication changed":
			p.TargetPublication = []byte("other")
		}
	}
	p.Workers = []*pb.WorkerStatus{w}
	return &pb.GetModuleConfigStatusResponse{Page: p}, nil
}

type detachedClient struct {
	*exclusionClient
	continuations int
}

func (m *detachedClient) GetModuleConfigStatus(ctx context.Context, request *pb.GetModuleConfigStatusRequest, options ...grpc.CallOption) (*pb.GetModuleConfigStatusResponse, error) {
	reply, err := m.exclusionClient.GetModuleConfigStatus(ctx, request, options...)
	if err != nil {
		return nil, err
	}
	page := reply.Page
	page.Adoption = pb.Adoption_ADOPTION_NOT_APPLICABLE
	page.Workers, page.Cohort = nil, nil
	if len(request.Cursor) != 0 {
		m.continuations++
		if m.continuations == 2 {
			switch m.fault {
			case "lost page":
				return nil, status.Error(codes.Unavailable, "lost page")
			case "worker appeared":
				page.Workers = []*pb.WorkerStatus{{WorkerId: []byte("worker")}}
			case "final publication changed":
				page.TargetPublication = []byte("new")
			case "missing end":
				page.End = nil
			}
		}
	}
	return reply, nil
}

// Test_ExcludeVIPOnce_Detached verifies that exclusion of the last VIP
// needs two complete observations even without active workers.
func Test_ExcludeVIPOnce_Detached(t *testing.T) {
	for _, fault := range []string{"complete", "lost page", "worker appeared", "final publication changed", "missing end"} {
		t.Run(fault, func(t *testing.T) {
			module := &pb.ObjectRef{Name: "module", Incarnation: []byte("module")}
			client := &detachedClient{exclusionClient: &exclusionClient{
				t: t, fault: fault, token: []byte("before"),
				mod: &pb.ModuleConfig{Name: module.Name, Services: pb.NewServiceList(nil), Confirmed: &pb.BindingList{Members: []*pb.ObjectRef{
					{Name: "drop1", Incarnation: []byte("drop1")},
				}}},
			}}
			confirmed, err := op.ExcludeVIPOnce(t.Context(), client, module, netip.MustParseAddr("192.0.2.7"), func() bool { return true })
			require.Equal(t, 1, client.writes)
			if fault == "complete" {
				require.NoError(t, err)
				require.Equal(t, []byte("after"), confirmed.Token)
			} else {
				require.Error(t, err)
				require.Nil(t, confirmed)
			}
			require.Equal(t, 2, client.continuations)
		})
	}
}

func TestExcludeVIPAcrossProjections(t *testing.T) {
	vip := netip.MustParseAddr("192.0.2.7")
	controller := op.NewRouteController(vip.String() + "/32")
	id := op.WithdrawalID{vip.String() + "/32", 1, 1}
	var log []op.RouteCommand
	step := func(in op.RouteInput) {
		t.Helper()
		in.Owner = 1
		require.NoError(t, controller.Step(in, func(cmd op.RouteCommand) error { log = append(log, cmd); return nil }))
	}
	step(op.RouteInput{Now: 1, Generation: 1, Admitted: true})
	step(op.RouteInput{Now: 2, Confirmed: &id})
	step(op.RouteInput{Now: 3, Ready: &op.RouteReady{id, 1, 1, 3, 20}})
	step(op.RouteInput{Now: 4, Generation: 2, Planned: true})
	var projections []*exclusionClient
	for _, name := range []string{"east", "west"} {
		mod := &pb.ModuleConfig{Name: name, Services: pb.NewServiceList(nil), Confirmed: &pb.BindingList{Members: []*pb.ObjectRef{{Name: "drop1", Incarnation: []byte("drop1")}, {Name: "keep1", Incarnation: []byte("keep1")}}}}
		projections = append(projections, &exclusionClient{t: t, mod: mod, token: []byte("before")})
	}
	projections[1].fault = "lagging worker"
	for attempt := range 2 {
		complete := true
		for _, c := range projections {
			ref := &pb.ObjectRef{Name: c.mod.Name, Incarnation: []byte("module")}
			_, err := op.ExcludeVIPOnce(t.Context(), c, ref, vip, func() bool { return true })
			if err != nil {
				complete = false
			}
			require.Equal(t, 1, c.writes)
			require.Len(t, c.mod.Confirmed.Members, 1)
			require.Equal(t, "keep1", c.mod.Confirmed.Members[0].Name)
		}
		require.Equal(t, attempt == 1, complete)
		step(op.RouteInput{Now: 5, Generation: 2, BlockPublished: complete})
		require.Len(t, log, 2+attempt)
		projections[1].fault = ""
	}
	require.Equal(t, op.RouteCommand{WithdrawalID: op.WithdrawalID{id.VIP, 1, 2}, Action: "withdraw"}, log[2])
}

func TestExcludeVIPRetiringSibling(t *testing.T) {
	mod := &pb.ModuleConfig{Name: "module", Services: pb.NewServiceList(nil), Confirmed: &pb.BindingList{}}
	for _, name := range []string{"drop1", "keep1", "keep2"} {
		mod.Confirmed.Members = append(mod.Confirmed.Members, &pb.ObjectRef{Name: name, Incarnation: []byte(name)})
	}
	c := &exclusionClient{t: t, mod: mod, token: []byte("before"), fault: "retiring sibling"}
	ref := &pb.ObjectRef{Name: mod.Name, Incarnation: []byte("module")}
	version, err := op.ExcludeVIPOnce(t.Context(), c, ref, netip.MustParseAddr("192.0.2.7"), func() bool { return true })
	require.NoError(t, err)
	require.Equal(t, []byte("after"), version.Token)
	require.Equal(t, 1, c.writes)
	require.Len(t, c.mod.Confirmed.Members, 1)
	require.True(t, proto.Equal(mod.Confirmed.Members[2], c.mod.Confirmed.Members[0]))
	require.Equal(t, [][]byte{{192, 0, 2, 7}, {192, 0, 2, 9}}, c.mod.ExcludedVips)
}

func TestExcludeVIPOnce(t *testing.T) {
	for _, fault := range []string{"ok", "pending sibling", "last VIP", "lost reply", "conflict", "lagging worker", "publication changed", "recreated VS", "intent changed"} {
		t.Run(fault, func(t *testing.T) {
			mod := &pb.ModuleConfig{Name: "module", Metadata: new("preserve"), Services: pb.NewServiceList(nil), Confirmed: &pb.BindingList{}}
			for _, name := range []string{"keep2", "drop1", "keep1", "drop2"} {
				if fault != "last VIP" || name == "drop1" || name == "drop2" {
					mod.Confirmed.Members = append(mod.Confirmed.Members, &pb.ObjectRef{Name: name, Incarnation: []byte(name)})
				}
			}
			c := &exclusionClient{t: t, mod: mod, token: []byte("before"), fault: fault}
			ref := &pb.ObjectRef{Name: mod.Name, Incarnation: []byte("module")}
			checks := 0
			apply := func() (*pb.AcceptedVersion, error) {
				return op.ExcludeVIPOnce(t.Context(), c, ref, netip.MustParseAddr("192.0.2.7"), func() bool {
					checks++
					return c.fault != "intent changed" || checks == 1
				})
			}
			v, err := apply()
			if fault == "pending sibling" {
				require.Equal(t, [][]byte{{192, 0, 2, 7}, {192, 0, 2, 9}}, c.mod.ExcludedVips)
			}
			if fault == "ok" || fault == "last VIP" || fault == "pending sibling" {
				require.NoError(t, err)
				require.Equal(t, "after", string(v.Token))
			} else {
				require.Error(t, err)
				require.Nil(t, v)
			}
			if fault == "recreated VS" || fault == "intent changed" {
				require.Zero(t, c.writes)
				return
			}
			if fault == "conflict" {
				require.Equal(t, codes.Aborted, status.Code(err))
				require.True(t, proto.Equal(mod, c.mod))
				return
			}
			c.fault = ""
			v, err = apply()
			require.NoError(t, err)
			require.Equal(t, "after", string(v.Token))
			require.Equal(t, 1, c.writes)
			require.Equal(t, "preserve", c.mod.GetMetadata())
			require.NotNil(t, c.mod.Confirmed)
			if fault == "last VIP" {
				require.Empty(t, c.mod.Confirmed.Members)
			} else {
				require.Len(t, c.mod.Confirmed.Members, 2)
				require.True(t, proto.Equal(mod.Confirmed.Members[0], c.mod.Confirmed.Members[0]))
				require.True(t, proto.Equal(mod.Confirmed.Members[2], c.mod.Confirmed.Members[1]))
			}
		})
	}
}

func (m *exclusionClient) ListVirtualServices(_ context.Context, req *pb.ListVirtualServicesRequest, _ ...grpc.CallOption) (*pb.ListVirtualServicesResponse, error) {
	members := m.mod.Confirmed.Members
	var retiring []string
	if m.fault == "retiring sibling" {
		retiring = []string{"keep1"}
	}
	if m.fault == "pending sibling" || m.fault == "retiring sibling" {
		members = append(members, &pb.ObjectRef{Name: "new", Incarnation: []byte("new")})
	}
	return &pb.ListVirtualServicesResponse{Page: &pb.InventoryPage{Complete: true, MembershipRevision: []byte("revision"), Members: members, Retiring: retiring}}, nil
}
