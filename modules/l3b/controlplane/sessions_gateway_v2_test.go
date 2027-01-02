//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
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

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func sessionGateway(t *testing.T) (*nativetest.Dataplane, *pb.L3bServiceClient) {
	t.Helper()
	dataplane, client, _ := sessionGatewayWithPublisher(t)
	return dataplane, client
}

// sessionGatewayWithPublisher exposes the same owner for scans with a controlled cancellation point.
func sessionGatewayWithPublisher(t *testing.T) (*nativetest.Dataplane, *pb.L3bServiceClient, *l3b.ModulePublisher) {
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
	return dataplane, pb.NewL3bServiceClient(connection), publisher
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
	service.MaxSessionSlots = new(uint32(1024))
	create := func() *pb.AcceptedVersionT {
		t.Helper()
		created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
			Vs:                  service,
			Permit:              prepare(pb.KindVirtualService, service.Name),
			InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		return created.Accepted
	}
	version := create()
	snapshot, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: service.Name})
	require.NoError(t, err)
	_, _, states, err := pb.DecodeVirtualState(snapshot.Page.Chunk)
	require.NoError(t, err)
	require.Len(t, states, 2)
	require.Nil(t, states[0].Real.Key.Port)
	require.Equal(t, new(uint32(0)), states[1].Real.Key.Port)

	now := func() uint64 {
		t.Helper()
		millis, err := objectshm.WorkerMillis(dataplane.Instance())
		require.NoError(t, err)
		return millis
	}
	domain, err := objectshm.SessionClockDomain(dataplane.Instance())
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
		write := func(idx uint32, transport, ports byte, real *pb.RealRefT, expires uint64) {
			key := layout.L3sKey{Family: 4, Transport: transport, PortsPresent: ports, SrcAddr: [16]byte{10, 0, 0, byte(idx + 1)}}
			copy(key.DstAddr[:], service.Key.Vip)
			value := layout.L3sValue{Family: 4, ExpiresAt: expires, Sequence: 2}
			if real.Key.Port != nil {
				value.PortPresent = 1
				value.Port = uint16(pb.Value(real.Key.Port))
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
	read := func(cursor []byte, limit uint32) *pb.SessionPageT {
		t.Helper()
		before := now()
		response, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: service.Name, Cursor: cursor, Limit: limit})
		require.NoError(t, err)
		page := response.Page
		require.NoError(t, page.Validate())
		require.Equal(t, version.Incarnation, page.Vs.Incarnation)
		require.GreaterOrEqual(t, page.NowMs, before)
		require.LessOrEqual(t, page.NowMs, now())
		return page
	}
	require.Contains(t, domain, "YANET_WORKER:")
	first := read(nil, 1)
	require.Equal(t, []byte(domain), first.ClockDomain)
	require.False(t, first.Complete)
	require.Len(t, first.Records, 1)
	layer := first.Records[0].LayerId
	checkRow := func(record *pb.SessionRecordT, expected *pb.SessionKeyT, real *pb.RealRefT, expires uint64) {
		t.Helper()
		require.True(t, pb.Equal(expected, record.Key), "unexpected flow: %v", record.Key)
		require.True(t, pb.Equal(real, record.Real), "unexpected stored real: %v", record.Real)
		require.Equal(t, expires, record.ExpiresAtMs)
		require.Equal(t, pb.LayerRoleFront, record.LayerRole)
		require.Equal(t, layer, record.LayerId)
	}
	checkRow(first.Records[0], &pb.SessionKeyT{
		Protocol: pb.TransportUdp, Client: []byte{10, 0, 0, 1}, Vip: service.Key.Vip,
	}, states[0].Real, deadline)
	service.Metadata = "updated"
	replaced, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: version.Token})
	require.NoError(t, err)
	require.NotEqual(t, version.Token, replaced.Accepted.Token)
	require.Equal(t, version.Incarnation, replaced.Accepted.Incarnation)
	page := first
	var remaining []*pb.SessionRecordT
	for steps := 0; !page.Complete; steps++ {
		require.Less(t, steps, 4, "traversal did not finish")
		previous := page.NextCursor
		page = read(previous, 2)
		require.NotEqual(t, previous, page.NextCursor)
		require.Equal(t, first.ChainId, page.ChainId)
		require.Equal(t, first.ClockDomain, page.ClockDomain)
		remaining = append(remaining, page.Records...)
	}
	require.Empty(t, page.NextCursor)
	require.Len(t, remaining, 1)
	checkRow(remaining[0], &pb.SessionKeyT{
		Protocol: pb.TransportTcp, Client: []byte{10, 0, 0, 4}, Vip: service.Key.Vip,
		ClientPort: new(uint32(0)), VipPort: new(uint32(0)),
	}, states[1].Real, deadline+1)
	withFront(func(front *layout.Fwmap) {
		require.Equal(t, deadline, (*layout.L3sValue)(statemap.Value(front, 0)).ExpiresAt)
		require.Equal(t, deadline+1, (*layout.L3sValue)(statemap.Value(front, 3)).ExpiresAt)
	})

	// An old pin remains observable even when its real is no longer configured.
	service.Reals = &pb.RealListT{}
	empty, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: replaced.Accepted.Token})
	require.NoError(t, err)
	repeated := read(nil, 0)
	require.True(t, repeated.Complete)
	require.Len(t, repeated.Records, 2)
	require.True(t, pb.Equal(first.Records[0], repeated.Records[0]))
	require.True(t, pb.Equal(remaining[0], repeated.Records[1]))
	refused := func(t *testing.T, cursor []byte, want codes.Code) {
		t.Helper()
		result, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: service.Name, Cursor: cursor})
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
	refused(t, first.NextCursor, codes.Unavailable)
	withFront(func(front *layout.Fwmap) {
		sequence := &(*layout.L3sValue)(statemap.Value(front, 3)).Sequence
		request := &pb.ListSessionsRequestT{Name: service.Name}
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
		require.True(t, pb.Equal(first.Records[0], result.Page.Records[0]))
		require.True(t, pb.Equal(remaining[0], result.Page.Records[1]))
		noRetry := slotRetryContext{ctx, func() {
			t.Fatal("invalid geometry must not retry")
		}}
		_, _, err = objectshm.ReadStableSlot(noRetry, front, front.IndexSize)
		require.Error(t, err)
	})
	retried := read(first.NextCursor, 2)
	require.True(t, retried.Complete)
	require.Len(t, retried.Records, 1)
	require.True(t, pb.Equal(remaining[0], retried.Records[0]))
	t.Log("odd sequence refused both reads without partial results, same cursor resumed after commit")

	retiredempty, err := pb.Call(ctx, client.RetireVirtualService, &pb.RetireVirtualServiceRequestT{Name: service.Name, ExpectedToken: empty.Accepted.Token})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.DeleteVirtualService, &pb.DeleteVirtualServiceRequestT{Name: service.Name, ExpectedToken: retiredempty.Accepted.Token})
	require.NoError(t, err)
	refused(t, nil, codes.NotFound)
	refused(t, first.NextCursor, codes.Aborted)
	recreated := create()
	require.NotEqual(t, version.Incarnation, recreated.Incarnation)
	refused(t, first.NextCursor, codes.Aborted)
	version = recreated
	fresh := read(nil, 1)
	require.True(t, fresh.Complete)
	require.Empty(t, fresh.Records)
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
	for _, page := range []*pb.SessionPageT{front, back} {
		require.Nil(t, page.Records[0].Key.ClientPort)
		require.NotNil(t, page.Records[1].Key.ClientPort)
		require.Zero(t, *page.Records[1].Key.ClientPort)
	}
	for idx, row := range front.Records {
		require.Equal(t, pb.LayerRoleFront, row.LayerRole)
		require.NotEqual(t, single.Records[0].LayerId, row.LayerId)
		copyOnBack := pb.Clone(row, pb.GetRootAsSessionRecord)
		copyOnBack.LayerRole = pb.LayerRoleBack
		copyOnBack.LayerId = single.Records[0].LayerId
		require.True(t, pb.Equal(copyOnBack, back.Records[idx]))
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
		require.True(t, pb.Equal(row, detached.Records[idx]))
	}
	t.Log("both copies retained, demotion preserved layer ID, growth and back detachment invalidated cursors")
}
