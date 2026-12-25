//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3BModule_ResizeSessionsThroughGateway checks that growth keeps both pins and the module binding.
func Test_L3BModule_ResizeSessionsThroughGateway(t *testing.T) {
	dataplane, client := sessionGateway(t)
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
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.GetAccepted().GetIncarnation()
	service.Metadata = new("preserve across growth")
	service.MaxSessionSlots = new(uint32(1024))
	name := service.Name
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE, name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	original := created.GetAccepted()
	ref := &pb.ObjectRef{Name: name, Incarnation: original.GetIncarnation()}
	config := &pb.ModuleConfig{Name: "test", Services: checkedService(t, client, service.Parent, ref), Metadata: new("bound")}
	bound, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: prepare(pb.Kind_KIND_MODULE_CONFIG, config.Name)})
	require.NoError(t, err)
	confirmed := proto.CloneOf(config)
	confirmed.Confirmed = &pb.BindingList{Members: []*pb.ObjectRef{ref}}
	binding, err := pb.EncodeModuleConfigExport(confirmed)
	require.NoError(t, err)
	snapshot := func() *pb.SnapshotPage {
		t.Helper()
		result, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		return result.GetPage()
	}
	descriptor, slots, states, err := pb.DecodeVirtualServiceExport(snapshot().GetChunk())
	require.NoError(t, err)
	require.EqualValues(t, 64, slots)
	require.Len(t, states, 2)
	checkVersion := func(version *pb.AcceptedVersion, front uint32, back *uint32) {
		t.Helper()
		page := snapshot()
		require.True(t, proto.Equal(version, page.GetAccepted()))
		body, err := pb.EncodeVirtualServiceExport(descriptor, front, states)
		require.NoError(t, err)
		require.Equal(t, body, page.GetChunk())
		serviceStatus, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name, Incarnation: ref.Incarnation})
		require.NoError(t, err)
		require.Equal(t, version.GetToken(), serviceStatus.GetPage().GetAcceptedToken())
		runtime := serviceStatus.GetPage().GetVsState()
		require.Equal(t, front, runtime.GetFrontSlots())
		require.Equal(t, back, runtime.BackSlots)
		module, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: config.Name})
		require.NoError(t, err)
		require.True(t, proto.Equal(bound.GetAccepted(), module.GetPage().GetAccepted()))
		require.Equal(t, binding, module.GetPage().GetChunk())
	}
	checkVersion(original, 64, nil)
	// Seed physical records only. All topology changes go through the public RPC.
	now, err := objectshm.MonotonicMillis()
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
					value.Port = uint16(state.Real.Key.GetPort())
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
	list := func(cursor []byte, limit uint32) *pb.SessionPage {
		t.Helper()
		result, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: name, Cursor: cursor, Limit: limit})
		require.NoError(t, err)
		page := result.GetPage()
		require.NoError(t, page.Validate())
		require.True(t, proto.Equal(ref, page.GetVs()))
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
	resize := func(version *pb.AcceptedVersion, target *uint32, want codes.Code) *pb.AcceptedVersion {
		t.Helper()
		result, err := client.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequest{Name: name, ExpectedToken: version.GetToken(), NewSlots: target})
		require.Equal(t, want, status.Code(err), "%v", err)
		if want != codes.OK {
			require.Nil(t, result)
			return nil
		}
		require.NotEmpty(t, result.GetAccepted().GetToken())
		require.Equal(t, ref.Incarnation, result.GetAccepted().GetIncarnation())
		return result.GetAccepted()
	}
	before := generation()
	resize(original, nil, codes.InvalidArgument)
	resize(original, new(uint32(0)), codes.InvalidArgument)
	resize(original, new(uint32(63)), codes.FailedPrecondition)
	require.True(t, proto.Equal(original, resize(original, new(uint32(64)), codes.OK)))
	require.Equal(t, before, generation())
	checkVersion(original, 64, nil)
	continued := list(first.NextCursor, 2)
	require.Len(t, continued.Records, 1)
	require.True(t, proto.Equal(old.Records[1], continued.Records[0]))
	t.Log("raw shrink refused, equal capacity preserved version, generation and cursor")
	grown := resize(original, new(uint32(65)), codes.OK)
	require.NotEqual(t, original.Token, grown.Token)
	checkVersion(grown, 128, new(uint32(64)))
	stale, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: name, Cursor: first.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err), "%v", err)
	require.Nil(t, stale)
	after := generation()
	resize(original, new(uint32(65)), codes.Aborted)
	resize(original, new(uint32(128)), codes.Aborted)
	resize(grown, new(uint32(129)), codes.FailedPrecondition)
	require.True(t, proto.Equal(grown, resize(grown, new(uint32(128)), codes.OK)))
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
		require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, record.LayerRole)
		require.True(t, proto.Equal(states[idx].Real, record.Real))
		expected := proto.CloneOf(record)
		expected.LayerRole = pb.LayerRole_LAYER_ROLE_BACK
		require.True(t, proto.Equal(expected, current.Records[idx]), "unexpected back record: %v", current.Records[idx])
	}
	t.Log("65 rounded to 128, stale token and cursor refused, second growth blocked, both pins and module binding preserved")
}
