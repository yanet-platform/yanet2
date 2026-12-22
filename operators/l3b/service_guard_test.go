package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type parentRemovalClient struct {
	pb.L3BServiceClient
	t       *testing.T
	version *pb.AcceptedVersion
	fault   string
	listed  bool
	deletes int
}

func (m *parentRemovalClient) GetService(_ context.Context, req *pb.GetServiceRequest, _ ...grpc.CallOption) (*pb.GetServiceResponse, error) {
	require.Equal(m.t, "parent", req.Name)
	body, err := pb.EncodeServiceExport(req.Name)
	require.NoError(m.t, err)
	p := splitExport(body, req.Cursor, m.version.Incarnation, m.version.Token)
	if p.Complete && m.fault == "changed during O22" {
		p.Accepted.Token = []byte("other")
	}
	return &pb.GetServiceResponse{Page: p}, nil
}

func (m *parentRemovalClient) ListVirtualServices(_ context.Context, req *pb.ListVirtualServicesRequest, _ ...grpc.CallOption) (*pb.ListVirtualServicesResponse, error) {
	require.Equal(m.t, "parent", req.GetParent().GetName())
	require.Equal(m.t, m.version.Incarnation, req.Parent.Incarnation)
	m.listed = true
	page := &pb.InventoryPage{End: &pb.PageEnd{Complete: true}, Scope: &pb.ListScope{Service: req.Parent}}
	switch m.fault {
	case "unlinked child":
		page.Members = []*pb.InventoryRow{{Name: "vs", Incarnation: []byte("child")}}
	case "wrong parent":
		page.Scope.Service = &pb.ObjectRef{Name: req.Parent.Name, Incarnation: []byte("other")}
	case "partial membership":
		page.End.Complete = false
		page.End.NextCursor = []byte("more")
	case "membership unavailable":
		return nil, status.Error(codes.Unavailable, "O05 unavailable")
	}
	return &pb.ListVirtualServicesResponse{Page: page}, nil
}

func (m *parentRemovalClient) DeleteService(_ context.Context, req *pb.DeleteServiceRequest, _ ...grpc.CallOption) (*pb.DeleteServiceResponse, error) {
	m.deletes++
	require.True(m.t, m.listed)
	require.Equal(m.t, "parent", req.Name)
	require.Equal(m.t, []byte("owned-token"), req.ExpectedToken)
	switch m.fault {
	case "concurrent enrollment":
		return nil, status.Error(codes.FailedPrecondition, "new member")
	case "CAS conflict":
		return nil, status.Error(codes.Aborted, "stale token")
	case "lost reply":
		return nil, status.Error(codes.Unavailable, "outcome unknown")
	}
	return &pb.DeleteServiceResponse{}, nil
}

func TestDeleteEmptyOwnedService(t *testing.T) {
	for _, fault := range []string{
		"empty", "still desired", "partial snapshot", "unowned", "old version", "same version different contents",
		"owner changed", "A-B-A", "same name recreated", "stale token", "changed during O22", "unlinked child",
		"wrong parent", "partial membership", "membership unavailable", "concurrent enrollment", "CAS conflict", "lost reply",
	} {
		t.Run(fault, func(t *testing.T) {
			decision := op.ServiceRemoval{
				Name:    "parent",
				Owner:   7,
				Version: 4,
				Digest:  sha256.Sum256([]byte("full parent inventory")),
				Owned:   &pb.AcceptedVersion{Incarnation: []byte("original"), Token: []byte("owned-token")},
			}
			client := &parentRemovalClient{t: t, version: proto.CloneOf(decision.Owned), fault: fault}
			latest := decision
			switch fault {
			case "unowned":
				decision.Owned = nil
			case "old version":
				latest.Version++
			case "same version different contents":
				latest.Digest = sha256.Sum256([]byte("different"))
			case "same name recreated":
				client.version.Incarnation = []byte("replacement")
			case "stale token":
				client.version.Token = []byte("other")
			}
			current := func(d op.ServiceRemoval) bool {
				if client.listed {
					switch fault {
					case "owner changed":
						latest.Owner = 8
					case "A-B-A":
						latest.Version = 6
					}
				}
				return fault != "partial snapshot" && fault != "still desired" && d.Owner == latest.Owner &&
					d.Version == latest.Version && d.Digest == latest.Digest && proto.Equal(d.Owned, latest.Owned)
			}
			err := op.DeleteEmptyOwnedService(t.Context(), client, decision, current)
			want, write := map[string]codes.Code{
				"empty":                 codes.OK,
				"concurrent enrollment": codes.FailedPrecondition,
				"CAS conflict":          codes.Aborted,
				"lost reply":            codes.Unavailable,
			}[fault]
			if write {
				require.Equal(t, 1, client.deletes)
				require.Equal(t, want, status.Code(err))
			} else {
				require.Error(t, err)
				require.Zero(t, client.deletes)
			}
		})
	}
}
