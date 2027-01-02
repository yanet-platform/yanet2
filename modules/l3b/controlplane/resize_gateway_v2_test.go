//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3BModule_ResizeSessionsThroughGateway checks that growth keeps both pins and the module binding.
func Test_L3BModule_ResizeSessionsThroughGateway(t *testing.T) {
	dataplane, client := sessionGateway(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.Metadata = "preserve across growth"
	service.MaxSessionSlots = new(uint32(1024))
	name := service.Name
	created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
		Vs: service, Permit: prepare(pb.KindVirtualService, name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	original := created.Accepted
	ref := &pb.ObjectRefT{Name: name, Incarnation: original.Incarnation}
	config := &pb.ModuleConfigT{Name: "test", Services: checkedService(t, client, service.Parent, ref), Metadata: "bound"}
	bound, err := pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{Config: config, Permit: prepare(pb.KindModuleConfig, config.Name)})
	require.NoError(t, err)
	confirmed := pb.Clone(config, pb.GetRootAsModuleConfig)
	confirmed.Confirmed = &pb.BindingListT{Members: []*pb.ObjectRefT{ref}}
	binding, err := pb.EncodeModuleConfigExport(confirmed)
	require.NoError(t, err)
	snapshot := func() *pb.SnapshotPageT {
		t.Helper()
		result, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name})
		require.NoError(t, err)
		return result.Page
	}
	descriptor, slots, states, err := pb.DecodeVirtualState(snapshot().Chunk)
	require.NoError(t, err)
	require.EqualValues(t, 64, slots)
	require.Len(t, states, 2)
	checkVersion := func(version *pb.AcceptedVersionT, front uint32, back *uint32) {
		t.Helper()
		page := snapshot()
		require.True(t, pb.Equal(version, page.Accepted))
		body, err := pb.EncodeVirtualState(descriptor, front, states)
		require.NoError(t, err)
		require.Equal(t, body, page.Chunk)
		serviceStatus, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: name, Incarnation: ref.Incarnation})
		require.NoError(t, err)
		require.Equal(t, version.Token, serviceStatus.Page.AcceptedToken)
		runtime := serviceStatus.Page.VsState
		require.Equal(t, front, runtime.FrontSlots)
		require.Equal(t, back, runtime.BackSlots)
		module, err := pb.Call(ctx, client.GetModuleConfig, &pb.GetModuleConfigRequestT{Name: config.Name})
		require.NoError(t, err)
		require.True(t, pb.Equal(bound.Accepted, module.Page.Accepted))
		require.Equal(t, binding, module.Page.Chunk)
	}
	checkVersion(original, 64, nil)
	// Seed physical records only. All topology changes go through the public RPC.
	now, err := objectshm.WorkerMillis(dataplane.Instance())
	require.NoError(t, err)
	var tableName string
	func() {
		generation, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer generation.Release()
		for _, entry := range generation.Objects() {
			if entry.Type != objectshm.SessionTableObjectType {
				continue
			}
			tableName = entry.Name
			table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
			front := table.Table.Head.Load()
			require.NotNil(t, front)
			require.Nil(t, front.Next.Load())
			worker := &front.Counters(1)[0]
			for idx, state := range states {
				key := layout.L3sKey{Family: 4, Transport: 17, SrcAddr: [16]byte{10, 0, 0, byte(idx + 1)}}
				copy(key.DstAddr[:], service.Key.Vip)
				value := layout.L3sValue{Family: 4, Sequence: 2, ExpiresAt: now + 60_000 + uint64(idx)}
				if state.Real.Key.Port != nil {
					value.PortPresent = 1
					value.Port = uint16(pb.Value(state.Real.Key.Port))
				}
				copy(value.Destination[:], state.Real.Key.DestinationAddress)
				copy(value.Incarnation[:], state.Real.Incarnation)
				*(*layout.L3sKey)(statemap.Key(front, uint32(idx))) = key
				*(*layout.L3sValue)(statemap.Value(front, uint32(idx))) = value
				worker.MaxDeadline = max(worker.MaxDeadline, value.ExpiresAt)
			}
			front.KeyCursor = uint32(len(states))
			return
		}
		t.Fatal("missing session table")
	}()
	list := func(cursor []byte, limit uint32) *pb.SessionPageT {
		t.Helper()
		result, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: name, Cursor: cursor, Limit: limit})
		require.NoError(t, err)
		page := result.Page
		require.NoError(t, page.Validate())
		require.True(t, pb.Equal(ref, page.Vs))
		return page
	}
	first := list(nil, 1)
	require.NotEmpty(t, first.NextCursor)
	old := list(nil, 0)
	require.Len(t, old.Records, 2)
	generation := func() uint64 {
		t.Helper()
		value, err := dataplane.Instance().PublishedGeneration()
		require.NoError(t, err)
		return value
	}
	resize := func(version *pb.AcceptedVersionT, target *uint32, want codes.Code) *pb.AcceptedVersionT {
		t.Helper()
		result, err := pb.Call(ctx, client.ResizeVirtualServiceSessions, &pb.ResizeVirtualServiceSessionsRequestT{Name: name, ExpectedToken: version.Token, NewSlots: target})
		require.Equal(t, want, status.Code(err), "%v", err)
		if want != codes.OK {
			require.Nil(t, result)
			return nil
		}
		require.NotEmpty(t, result.Accepted.Token)
		require.Equal(t, ref.Incarnation, result.Accepted.Incarnation)
		return result.Accepted
	}
	before := generation()
	resize(original, nil, codes.InvalidArgument)
	resize(original, new(uint32(0)), codes.InvalidArgument)
	resize(original, new(uint32(63)), codes.FailedPrecondition)
	require.True(t, pb.Equal(original, resize(original, new(uint32(64)), codes.OK)))
	resize(original, new(uint32(1025)), codes.FailedPrecondition)
	require.Equal(t, before, generation())
	checkVersion(original, 64, nil)
	continued := list(first.NextCursor, 2)
	require.Len(t, continued.Records, 1)
	require.True(t, pb.Equal(old.Records[1], continued.Records[0]))
	t.Log("raw shrink refused, equal capacity preserved version, generation and cursor")
	grown := resize(original, new(uint32(65)), codes.OK)
	require.NotEqual(t, original.Token, grown.Token)
	checkVersion(grown, 128, new(uint32(64)))
	stale, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: name, Cursor: first.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err), "%v", err)
	require.Nil(t, stale)
	after := generation()
	resize(original, new(uint32(65)), codes.Aborted)
	resize(original, new(uint32(128)), codes.Aborted)
	resize(grown, new(uint32(129)), codes.FailedPrecondition)
	require.True(t, pb.Equal(grown, resize(grown, new(uint32(128)), codes.OK)))
	require.Equal(t, after, generation())
	checkVersion(grown, 128, new(uint32(64)))
	current := list(nil, 0)
	pinned, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	table := (*layout.L3bSessionTableObject)(unsafe.Pointer(pinned.LookupObject(objectshm.SessionTableObjectType, tableName)))
	require.NotNil(t, table)
	back := table.Table.Head.Load().Next.Load()
	require.NotNil(t, back)
	require.Equal(t, max(old.Records[0].ExpiresAtMs, old.Records[1].ExpiresAtMs), statemap.MaxDeadline(back))
	require.NotEqual(t, old.ChainId, current.ChainId)
	require.Len(t, current.Records, 2)
	for idx, record := range old.Records {
		require.Equal(t, pb.LayerRoleFront, record.LayerRole)
		require.True(t, pb.Equal(states[idx].Real, record.Real))
		expected := pb.Clone(record, pb.GetRootAsSessionRecord)
		expected.LayerRole = pb.LayerRoleBack
		require.True(t, pb.Equal(expected, current.Records[idx]), "unexpected back record: %v", current.Records[idx])
	}
	t.Log("65 rounded to 128, stale token and cursor refused, second growth blocked, both pins and module binding preserved")
}
