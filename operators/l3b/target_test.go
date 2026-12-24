package l3boperator_test

import (
	"context"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type targetClient struct {
	*servingClient
	moduleReads int
}

func splitExport(body, cursor, incarnation, token []byte) *pb.SnapshotPage {
	p := &pb.SnapshotPage{
		Accepted:        &pb.AcceptedVersion{Incarnation: incarnation, Token: token},
		EncodingVersion: 1,
		TotalBytes:      uint64(len(body)),
		Chunk:           body[:1],
		NextCursor:      []byte("second"),
	}
	if len(cursor) != 0 {
		p.Offset = 1
		p.Chunk = body[1:]
		p.NextCursor = nil
		p.Complete = true
	}
	return p
}

func (m *targetClient) GetModuleConfig(_ context.Context, req *pb.GetModuleConfigRequest, _ ...grpc.CallOption) (*pb.GetModuleConfigResponse, error) {
	require.Equal(m.t, m.target.Module.Name, req.Name)
	if len(req.Cursor) == 0 {
		m.moduleReads++
	}
	members := []*pb.ObjectRef{m.target.Services[0].Ref, {Name: "other", Incarnation: []byte("other")}}
	if m.fault == "membership changed" && m.moduleReads > 1 {
		members = members[1:]
	}
	body, err := pb.EncodeModuleConfigExport(&pb.ModuleConfig{Name: req.Name, Services: pb.NewServiceList(nil), Confirmed: &pb.BindingList{Members: members}})
	require.NoError(m.t, err)
	p := splitModule(body, req.Cursor, m.target.Module.Incarnation, m.target.ModuleToken)
	if p.Complete && m.fault == "short module" {
		p.Chunk = p.Chunk[:len(p.Chunk)-1]
	}
	if p.Complete && m.fault == "module token" {
		p.Accepted.Token = []byte("new")
	}
	return &pb.GetModuleConfigResponse{Page: p}, nil
}

func (m *targetClient) GetVirtualService(_ context.Context, req *pb.GetVirtualServiceRequest, _ ...grpc.CallOption) (*pb.GetVirtualServiceResponse, error) {
	v := m.target.Services[0]
	addr := []byte{192, 0, 2, 7}
	if req.Name == "other" && m.fault != "extra contributor" {
		addr[3]++
	}
	vs := &pb.VirtualService{
		Name:            req.Name,
		Retiring:        m.fault == "retiring "+req.Name,
		Key:             &pb.VsKey{Vip: addr, Protocol: pb.Transport_TRANSPORT_TCP.Enum()},
		Parent:          v.Parent,
		Reals:           pb.NewRealList(nil),
		Scheduler:       v.Scheduler.Enum(),
		SourceBaseIpv4:  []byte{203, 0, 113, 1},
		MaxSessionSlots: new(uint32(128)),
	}
	if m.fault == "other module" && req.Name == "remote" {
		addr[3] = 9
	}
	if m.fault == "unknown sibling" && (req.Name == "pending" || req.Name == "unknown") {
		addr[3] = 9
		vs.Key.Port = new(uint32(80))
		if req.Name == "unknown" {
			vs.Key.Port = new(uint32(443))
		}
	}
	var states []pb.AcceptedRealState
	for _, ref := range v.Reals {
		vs.Reals = pb.NewRealList(append(vs.Reals.Items(), &pb.Real{Key: ref.Key}))
		states = append(states, pb.AcceptedRealState{Real: ref, ConfiguredWeight: 1, AdminEnabled: new(true)})
	}
	if m.fault == "missing real state" {
		states = states[:1]
	}
	body, err := pb.EncodeVirtualServiceExport(vs, 64, states)
	require.NoError(m.t, err)
	p := splitExport(body, req.Cursor, []byte(req.Name), v.Token)
	if p.Complete {
		switch m.fault {
		case "VS gap":
			p.Offset++
		case "VS recreated":
			p.Accepted.Incarnation = []byte("new")
		case "lost second page":
			return nil, status.Error(codes.Unavailable, "interrupted")
		}
	}
	return &pb.GetVirtualServiceResponse{Page: p}, nil
}

func TestReadServingTarget(t *testing.T) {
	for _, fault := range []string{"valid", "retiring vs", "retiring other", "membership changed", "extra contributor", "missing contributor", "missing real state", "VS gap", "VS recreated", "short module", "module token", "lost second page"} {
		t.Run(fault, func(t *testing.T) {
			fixture := servingFixture()
			client := &targetClient{servingClient: &servingClient{t: t, target: fixture, fault: fault}}
			row := op.VIPService{VIP: netip.MustParseAddr("192.0.2.7"), Module: fixture.Module.Name, VirtualServices: []string{"vs"}}
			if fault == "missing contributor" {
				row.VirtualServices = append(row.VirtualServices, "missing")
			}
			target, err := op.ReadServingTarget(t.Context(), client, row)
			if fault != "valid" && fault != "retiring other" {
				require.Error(t, err)
				require.Empty(t, target)
				if fault == "lost second page" {
					require.Equal(t, codes.Unavailable, status.Code(err))
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, 2, client.moduleReads)
			require.Len(t, target.Services, 1)
			client.virtual = 0
			until, err := op.CheckServing(t.Context(), client, target, func() uint64 { return 41 })
			require.NoError(t, err)
			require.EqualValues(t, 42, until)
		})
	}
}

func splitModule(body, cursor, incarnation, token []byte) *pb.SnapshotPage {
	p := splitExport(body, cursor, incarnation, token)
	p.EncodingVersion = 2
	return p
}
