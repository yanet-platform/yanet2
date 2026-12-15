package guest_test

import (
	"bytes"
	"context"
	"maps"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Verify the operator's block or perform the fixture's final exclusion.
func checkVIPExclusion(t *testing.T, ctx context.Context, client pb.L3BServiceClient, alreadyBlocked bool) {
	t.Helper()
	const module = "l3b_0"
	readVS := func(name string) *pb.SnapshotPage {
		t.Helper()
		resp, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		p := resp.GetPage()
		require.True(t, p.GetComplete())
		require.Zero(t, p.Offset)
		require.EqualValues(t, len(p.Chunk), p.TotalBytes)
		require.Empty(t, p.NextCursor)
		return p
	}
	udp, tcp := readVS("l3b-svc"), readVS("tcp6")
	vs, _, _, err := pb.DecodeVirtualServiceExport(udp.Chunk)
	require.NoError(t, err)
	require.Equal(t, []byte{198, 51, 100, 10}, vs.GetKey().GetVip())
	other, _, _, err := pb.DecodeVirtualServiceExport(tcp.Chunk)
	require.NoError(t, err)
	require.NotEqual(t, vs.GetKey().GetVip(), other.GetKey().GetVip())
	full := &pb.ModuleConfig{
		Name: module,
		Bindings: &pb.BindingList{Members: []*pb.ObjectRef{
			{Name: vs.Name, Incarnation: udp.Accepted.Incarnation},
			{Name: other.Name, Incarnation: tcp.Accepted.Incarnation},
		}},
		Metadata: new(""),
	}
	read := func(want *pb.ModuleConfig) *pb.AcceptedVersion {
		t.Helper()
		resp, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: module})
		require.NoError(t, err)
		p := resp.GetPage()
		require.True(t, p.GetComplete())
		require.Zero(t, p.Offset)
		require.Empty(t, p.NextCursor)
		require.EqualValues(t, 1, p.EncodingVersion)
		body, err := pb.EncodeModuleConfigExport(want)
		require.NoError(t, err)
		require.EqualValues(t, len(body), p.TotalBytes)
		require.Equal(t, body, p.Chunk)
		require.NoError(t, p.Accepted.Validate())
		return p.Accepted
	}
	if alreadyBlocked {
		full.Bindings.Members = full.Bindings.Members[1:]
		version := read(full)
		waitModuleAdoption(t, ctx, client, module, version)
		return
	}
	before := read(full)
	workers, cohort := waitModuleAdoption(t, ctx, client, module, before)
	const data = "version: 2\nservices:\n  - {vip: '2001:db8:1::10', module: l3b_0, virtual_services: [tcp6]}\n"
	parse := func(text string, version uint64) *op.ServicesSnapshot {
		s, err := op.ReadServicesSnapshot(strings.NewReader(text), int64(len(text)), 4096, version)
		require.NoError(t, err)
		return s
	}
	snapshot := parse(data, 2)
	newer := parse(strings.Replace(data, "version: 2", "version: 3", 1), 3)
	different := parse("version: 2\nservices: []\n", 2)
	blocked := proto.CloneOf(full)
	blocked.Bindings = &pb.BindingList{}
	for idx, service := range []*pb.VirtualService{vs, other} {
		addr, ok := netip.AddrFromSlice(service.Key.Vip)
		require.True(t, ok)
		for _, row := range snapshot.Services {
			if row.VIP == addr.Unmap() {
				require.Equal(t, module, row.Module)
				require.Equal(t, []string{service.Name}, row.VirtualServices)
				blocked.Bindings.Members = append(blocked.Bindings.Members, full.Bindings.Members[idx])
			}
		}
	}
	require.Len(t, blocked.Bindings.Members, 1)
	require.Equal(t, "tcp6", blocked.Bindings.Members[0].Name)
	req := &pb.UpdateModuleConfigRequest{Config: blocked, ExpectedToken: before.Token}
	writes := 0
	apply := func(latest *op.ServicesSnapshot) *pb.AcceptedVersion {
		require.True(t, proto.Equal(before, read(full)))
		if !reflect.DeepEqual(snapshot, latest) {
			return nil
		}
		writes++
		updated, err := client.UpdateModuleConfig(ctx, req)
		require.NoError(t, err)
		return updated.GetAccepted()
	}
	require.Nil(t, apply(newer))
	require.Nil(t, apply(different))
	require.Nil(t, apply(nil))
	require.Zero(t, writes)
	after := apply(parse(data, 2))
	require.Equal(t, 1, writes)
	require.Equal(t, before.Incarnation, after.GetIncarnation())
	require.NotEqual(t, before.Token, after.GetToken())
	require.True(t, proto.Equal(after, read(blocked)))
	_, err = client.UpdateModuleConfig(ctx, req)
	require.Equal(t, codes.Aborted, status.Code(err))
	req.ExpectedToken = after.Token
	repeated, err := client.UpdateModuleConfig(ctx, req)
	require.NoError(t, err)
	require.True(t, proto.Equal(after, repeated.GetAccepted()))
	current, currentCohort := waitModuleAdoption(t, ctx, client, module, after)
	require.Equal(t, cohort, currentCohort)
	require.True(t, maps.Equal(workers, current))
	confirm := func(latest *op.ServicesSnapshot) bool {
		return proto.Equal(after, read(blocked)) && reflect.DeepEqual(snapshot, latest)
	}
	require.False(t, confirm(newer))
	require.False(t, confirm(different))
	require.True(t, confirm(parse(data, 2)))
	require.True(t, proto.Equal(udp, readVS("l3b-svc")))
	require.True(t, proto.Equal(tcp, readVS("tcp6")))
}

func waitModuleAdoption(t *testing.T, ctx context.Context, client pb.L3BServiceClient, name string, version *pb.AcceptedVersion) (map[string]bool, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		workers := make(map[string]bool)
		var cursor, publication, cohort []byte
		for pages := 0; pages < 128; pages++ {
			resp, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: name, Limit: 1, Cursor: cursor})
			if status.Code(err) == codes.Aborted {
				break
			}
			require.NoError(t, err)
			p := resp.GetPage()
			require.Equal(t, name, p.GetObject().GetName())
			require.Equal(t, version.Incarnation, p.Object.Incarnation)
			require.Equal(t, version.Token, p.AcceptedToken)
			if p.Adoption != pb.Adoption_ADOPTION_ADOPTED {
				break
			}
			if pages == 0 {
				publication, cohort = p.TargetPublication, p.Cohort
				require.NotEmpty(t, publication)
				require.NotEmpty(t, cohort)
			} else if !bytes.Equal(publication, p.TargetPublication) || !bytes.Equal(cohort, p.Cohort) {
				break
			}
			for _, w := range p.Workers {
				id := string(w.GetWorkerId())
				require.NotEmpty(t, id)
				require.False(t, workers[id])
				require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, w.Adoption)
				require.Equal(t, publication, w.Publication)
				workers[id] = true
			}
			require.NotNil(t, p.End)
			if p.End.Complete {
				require.Empty(t, p.End.NextCursor)
				require.NotEmpty(t, workers)
				return workers, cohort
			}
			require.NotEmpty(t, p.End.NextCursor)
			require.NotEqual(t, cursor, p.End.NextCursor)
			cursor = p.End.NextCursor
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("module adoption did not converge")
	return nil, nil
}
