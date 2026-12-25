//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"path/filepath"
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func sessionGateway(t *testing.T) (*nativetest.Dataplane, pb.L3BServiceClient) {
	t.Helper()
	dataplane, client, _ := sessionGatewayWithPublisher(t)
	return dataplane, client
}

// sessionGatewayWithPublisher exposes the same owner for scans with a controlled cancellation point.
func sessionGatewayWithPublisher(t *testing.T) (*nativetest.Dataplane, pb.L3BServiceClient, *l3b.ModulePublisher) {
	t.Helper()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplane(t)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	connection, publisher := startConfiguredGateway(t, config, dataplane)
	require.NotNil(t, publisher)
	return dataplane, pb.NewL3BServiceClient(connection), publisher
}

// A contended copy checks for cancellation before rereading the same slot.
type slotRetryContext struct {
	context.Context
	onRetry func()
}

func (m slotRetryContext) Done() <-chan struct{} {
	// Pinning also calls Done before the scan reaches the contended slot.
	pc, _, _, ok := runtime.Caller(1)
	if ok && runtime.FuncForPC(pc).Entry() == reflect.ValueOf(objectshm.ReadStableSlot).Pointer() {
		m.onRetry()
	}
	return m.Context.Done()
}

// Test_L3BModule_ListSessionsThroughGateway reads the published table across a VS replacement.
func Test_L3BModule_ListSessionsThroughGateway(t *testing.T) {
	dataplane, client, publisher := sessionGatewayWithPublisher(t)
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
	service.MaxSessionSlots = new(uint32(1024))
	create := func() *pb.AcceptedVersion {
		t.Helper()
		created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
			Vs:                  service,
			Permit:              prepare(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
			InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		return created.GetAccepted()
	}
	version := create()
	snapshot, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
	require.NoError(t, err)
	_, _, states, err := pb.DecodeVirtualServiceExport(snapshot.GetPage().GetChunk())
	require.NoError(t, err)
	require.Len(t, states, 2)
	require.Nil(t, states[0].Real.Key.Port)
	require.Equal(t, new(uint32(0)), states[1].Real.Key.Port)

	now := func() uint64 {
		t.Helper()
		millis, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return millis
	}
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	withTable := func(visit func(*layout.L3bSessionTableObject)) {
		t.Helper()
		generation, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer generation.Release()
		for _, entry := range generation.Objects() {
			if entry.Type == "l3b_session_table" {
				table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
				require.NotNil(t, table)
				front := table.Table.Head.Load()
				require.NotNil(t, front)
				require.EqualValues(t, unsafe.Sizeof(layout.L3sValue{}), front.ValueSize)
				visit(table)
				return
			}
		}
		t.Fatal("no published session table")
	}
	withFront := func(visit func(*layout.Fwmap)) {
		withTable(func(table *layout.L3bSessionTableObject) { visit(table.Table.Head.Load()) })
	}
	expired := now()
	deadline := expired + 60_000
	populate := func(front *layout.Fwmap) {
		// No packets run while the fixture populates these slots.
		write := func(idx uint32, transport, ports byte, real *pb.RealRef, expires uint64) {
			key := layout.L3sKey{Family: 4, Transport: transport, PortsPresent: ports, SrcAddr: [16]byte{10, 0, 0, byte(idx + 1)}}
			copy(key.DstAddr[:], service.Key.Vip)
			value := layout.L3sValue{Family: 4, ExpiresAt: expires, Sequence: 2}
			if real.Key.Port != nil {
				value.PortPresent = 1
				value.Port = uint16(real.Key.GetPort())
			}
			copy(value.Destination[:], real.Key.DestinationAddress)
			copy(value.Incarnation[:], real.Incarnation)
			*(*layout.L3sKey)(statemap.Key(front, idx)) = key
			*(*layout.L3sValue)(statemap.Value(front, idx)) = value
		}
		write(0, 17, 0, states[0].Real, deadline)
		write(1, 6, 1, states[1].Real, expired)
		*(*layout.L3sValue)(statemap.Value(front, 2)) = layout.L3sValue{}
		write(3, 6, 1, states[1].Real, deadline+1)
		front.KeyCursor = 4
	}
	withFront(populate)
	read := func(cursor []byte, limit uint32) *pb.SessionPage {
		t.Helper()
		before := now()
		response, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name, Cursor: cursor, Limit: limit})
		require.NoError(t, err)
		page := response.GetPage()
		require.NoError(t, page.Validate())
		require.Equal(t, version.GetIncarnation(), page.GetVs().GetIncarnation())
		require.GreaterOrEqual(t, page.GetNowMs(), before)
		require.LessOrEqual(t, page.GetNowMs(), now())
		return page
	}
	first := read(nil, 1)
	require.Equal(t, []byte(domain), first.GetClockDomain())
	require.False(t, first.GetComplete())
	require.Len(t, first.Records, 1)
	layer := first.Records[0].GetLayerId()
	checkRow := func(record *pb.SessionRecord, expected *pb.SessionKey, real *pb.RealRef, expires uint64) {
		t.Helper()
		require.True(t, proto.Equal(expected, record.GetKey()), "unexpected flow: %v", record.GetKey())
		require.True(t, proto.Equal(real, record.GetReal()), "unexpected stored real: %v", record.GetReal())
		require.Equal(t, expires, record.GetExpiresAtMs())
		require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, record.GetLayerRole())
		require.Equal(t, layer, record.GetLayerId())
	}
	checkRow(first.Records[0], &pb.SessionKey{
		Protocol: pb.Transport_TRANSPORT_UDP, Client: []byte{10, 0, 0, 1}, Vip: service.Key.Vip,
	}, states[0].Real, deadline)
	service.Metadata = new("updated")
	replaced, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: version.GetToken()})
	require.NoError(t, err)
	require.NotEqual(t, version.GetToken(), replaced.GetAccepted().GetToken())
	require.Equal(t, version.GetIncarnation(), replaced.GetAccepted().GetIncarnation())
	page := first
	var remaining []*pb.SessionRecord
	for steps := 0; !page.GetComplete(); steps++ {
		require.Less(t, steps, 4, "traversal did not finish")
		previous := page.GetNextCursor()
		page = read(previous, 2)
		require.NotEqual(t, previous, page.GetNextCursor())
		require.Equal(t, first.GetChainId(), page.GetChainId())
		require.Equal(t, first.GetClockDomain(), page.GetClockDomain())
		remaining = append(remaining, page.Records...)
	}
	require.Empty(t, page.GetNextCursor())
	require.Len(t, remaining, 1)
	checkRow(remaining[0], &pb.SessionKey{
		Protocol: pb.Transport_TRANSPORT_TCP, Client: []byte{10, 0, 0, 4}, Vip: service.Key.Vip,
		ClientPort: new(uint32(0)), VipPort: new(uint32(0)),
	}, states[1].Real, deadline+1)
	withFront(func(front *layout.Fwmap) {
		require.Equal(t, deadline, (*layout.L3sValue)(statemap.Value(front, 0)).ExpiresAt)
		require.Equal(t, deadline+1, (*layout.L3sValue)(statemap.Value(front, 3)).ExpiresAt)
	})

	// An old pin remains observable even when its real is no longer configured.
	service.Reals = &pb.RealList{}
	empty, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: replaced.GetAccepted().GetToken()})
	require.NoError(t, err)
	repeated := read(nil, 0)
	require.True(t, repeated.GetComplete())
	require.Len(t, repeated.Records, 2)
	require.True(t, proto.Equal(first.Records[0], repeated.Records[0]))
	require.True(t, proto.Equal(remaining[0], repeated.Records[1]))
	refused := func(t *testing.T, cursor []byte, want codes.Code) {
		t.Helper()
		result, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name, Cursor: cursor})
		require.Equal(t, want, status.Code(err), "%v", err)
		require.Nil(t, result)
	}
	t.Run("malformed_cursor", func(t *testing.T) {
		refused(t, []byte{1}, codes.InvalidArgument)
	})
	t.Run("damaged_cursor", func(t *testing.T) {
		for idx := range first.NextCursor {
			cursor := append([]byte(nil), first.NextCursor...)
			cursor[idx] ^= 1
			refused(t, cursor, codes.InvalidArgument)
		}
	})

	// An unfinished write after a valid record must fail the whole page.
	withFront(func(front *layout.Fwmap) {
		atomic.StoreUint64(&(*layout.L3sValue)(statemap.Value(front, 3)).Sequence, 3)
	})
	refused(t, nil, codes.Unavailable)
	refused(t, first.GetNextCursor(), codes.Unavailable)
	withFront(func(front *layout.Fwmap) {
		sequence := &(*layout.L3sValue)(statemap.Value(front, 3)).Sequence
		request := &pb.ListSessionsRequest{Name: service.Name}
		cancelled, stop := context.WithCancel(ctx)
		defer stop()
		key, value, err := objectshm.ReadStableSlot(slotRetryContext{cancelled, stop}, front, 3)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, key)
		require.Zero(t, value)
		scanning, cancelScan := context.WithCancel(ctx)
		defer cancelScan()
		result, err := publisher.ListSessions(slotRetryContext{scanning, cancelScan}, request)
		require.ErrorIs(t, scanning.Err(), context.Canceled)
		require.Equal(t, codes.Canceled, status.Code(err))
		require.Nil(t, result)

		commit := func() { atomic.StoreUint64(sequence, 4) }
		_, value, err = objectshm.ReadStableSlot(slotRetryContext{ctx, commit}, front, 3)
		require.NoError(t, err)
		require.EqualValues(t, 4, value.Sequence)
		result, err = publisher.ListSessions(ctx, request)
		require.NoError(t, err)
		require.True(t, result.Page.Complete)
		require.Len(t, result.Page.Records, 2)
		require.True(t, proto.Equal(first.Records[0], result.Page.Records[0]))
		require.True(t, proto.Equal(remaining[0], result.Page.Records[1]))
		noRetry := slotRetryContext{ctx, func() {
			t.Fatal("invalid geometry must not retry")
		}}
		_, _, err = objectshm.ReadStableSlot(noRetry, front, front.IndexSize)
		require.Error(t, err)
	})
	retried := read(first.GetNextCursor(), 2)
	require.True(t, retried.GetComplete())
	require.Len(t, retried.Records, 1)
	require.True(t, proto.Equal(remaining[0], retried.Records[0]))
	t.Log("odd sequence refused both reads without partial results, same cursor resumed after commit")

	retiredempty, err := client.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequest{Name: service.Name, ExpectedToken: empty.GetAccepted().GetToken()})
	require.NoError(t, err)
	_, err = client.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: service.Name, ExpectedToken: retiredempty.Accepted.Token})
	require.NoError(t, err)
	refused(t, nil, codes.NotFound)
	refused(t, first.GetNextCursor(), codes.Aborted)
	recreated := create()
	require.NotEqual(t, version.GetIncarnation(), recreated.GetIncarnation())
	refused(t, first.GetNextCursor(), codes.Aborted)
	version = recreated
	fresh := read(nil, 1)
	require.True(t, fresh.GetComplete())
	require.Empty(t, fresh.GetRecords())
	t.Log("stale continuation aborted after deletion and recreation, new table empty")

	// Build the physical topology directly to exercise inspection independently of resize admission.
	withFront(populate)
	single := read(nil, 1)
	require.Len(t, single.Records, 1)
	require.NotEmpty(t, single.NextCursor)
	withTable(func(table *layout.L3bSessionTableObject) {
		back := table.Table.Head.Load()
		require.NoError(t, statemap.InsertLayer(&table.Table, &table.CpObject.Entity.MemoryContext, statemap.Config{
			KeySize: back.KeySize, ValueSize: back.ValueSize, WorkerCount: back.WorkerCount,
			IndexSize: 2 * back.IndexSize, ExtraBucketCount: 8, HashSeed: 1,
		}))
		populate(table.Table.Head.Load())
	})
	refused(t, single.NextCursor, codes.Aborted)
	front := read(nil, 2)
	require.NotEqual(t, single.ChainId, front.ChainId)
	require.Len(t, front.Records, 2)
	require.NotEmpty(t, front.NextCursor)
	back := read(front.NextCursor, 2)
	require.True(t, back.Complete)
	require.Len(t, back.Records, 2)
	require.Equal(t, front.ChainId, back.ChainId)
	for _, page := range []*pb.SessionPage{front, back} {
		require.Nil(t, page.Records[0].Key.ClientPort)
		require.NotNil(t, page.Records[1].Key.ClientPort)
		require.Zero(t, *page.Records[1].Key.ClientPort)
	}
	for idx, row := range front.Records {
		require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, row.LayerRole)
		require.NotEqual(t, single.Records[0].LayerId, row.LayerId)
		copyOnBack := proto.CloneOf(row)
		copyOnBack.LayerRole = pb.LayerRole_LAYER_ROLE_BACK
		copyOnBack.LayerId = single.Records[0].LayerId
		require.True(t, proto.Equal(copyOnBack, back.Records[idx]))
	}
	withTable(func(table *layout.L3bSessionTableObject) {
		older := table.Table.Head.Load().Next.Load()
		for _, idx := range []uint32{0, 3} {
			(*layout.L3sValue)(statemap.Value(older, idx)).ExpiresAt = expired
		}
		statemap.UnlinkStale(&table.Table, now())
		require.Nil(t, table.Table.Head.Load().Next.Load())
	})
	refused(t, front.NextCursor, codes.Aborted)
	detached := read(nil, 2)
	require.True(t, detached.Complete)
	require.NotEqual(t, front.ChainId, detached.ChainId)
	require.Len(t, detached.Records, 2)
	for idx, row := range front.Records {
		require.True(t, proto.Equal(row, detached.Records[idx]))
	}
	t.Log("both copies retained, demotion preserved layer ID, growth and back detachment invalidated cursors")
}
