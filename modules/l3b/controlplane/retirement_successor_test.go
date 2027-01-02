//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_DrainBackReaders keeps a pre-detachment reader across retirement.
func Test_ModulePublisher_DrainBackReaders(t *testing.T) {
	for _, phase := range []string{"before_detach", "after_detach", "two_chains", "before_publication", "during_free"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			dataplane := nativeDataplane(t)
			instance := dataplane.Instance()
			delivery := cpconfig.WithDelivery(dataplane.Deliver)
			require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
			owner, err := agent.Attach(instance, "l3b", 16<<20)
			require.NoError(t, err)
			publisher := l3b.NewModulePublisher(owner, delivery)
			const name = "drain"
			prepare := func(kind pb.Kind) []byte {
				t.Helper()
				grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
				require.NoError(t, err)
				return grant.Permit
			}
			parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: prepare(pb.KindService)})
			require.NoError(t, err)
			fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
			service, _, _, err := pb.DecodeVirtualState(fixture.Export)
			require.NoError(t, err)
			service.Name = name
			service.Parent = &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation}
			service.MaxSessionSlots = new(uint32(1024))
			created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{Vs: service, Permit: prepare(pb.KindVirtualService), InitialSessionSlots: new(uint32(64))})
			require.NoError(t, err)
			first, err := instance.Pin()
			require.NoError(t, err)
			defer first.Release()
			var table *layout.L3bSessionTableObject
			for _, entry := range first.Objects() {
				if entry.Type == objectshm.SessionTableObjectType {
					table = (*layout.L3bSessionTableObject)(unsafe.Pointer(first.LookupObject(entry.Type, entry.Name)))
				}
			}
			require.NotNil(t, table)
			back := table.Table.Head.Load()
			request := &pb.ResizeVirtualServiceSessionsRequestT{Name: name, ExpectedToken: created.Accepted.Token, NewSlots: new(uint32(128))}
			grown, err := publisher.ResizeVirtualServiceSessions(ctx, request)
			require.NoError(t, err)
			second, err := instance.Pin()
			require.NoError(t, err)
			defer second.Release()
			front := table.Table.Head.Load()
			require.Same(t, back, front.Next.Load())
			read := func() *pb.SnapshotPageT {
				t.Helper()
				result, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
				require.NoError(t, err)
				return result.Page
			}
			original := read()
			switch phase {
			case "two_chains", "before_publication", "during_free":
				table.Retirement = objectshm.LayerUnlinking
				table.Table.Stale.Store(back)
				if phase != "two_chains" {
					front.Next.Store(nil)
				}
				if phase == "during_free" {
					table.Retirement = objectshm.LayerFreeing
				}
				require.Equal(t, codes.Unavailable, status.Code(publisher.ReclaimSessions(ctx)))
				require.Same(t, back, table.Table.Stale.Load())
				return
			case "after_detach":
				require.NoError(t, publisher.ReclaimSessions(ctx))
				require.Same(t, back, table.Table.Stale.Load())
			}
			accepted := read()
			require.Equal(t, original.Chunk, accepted.Chunk)
			require.Equal(t, grown.Accepted.Incarnation, accepted.Accepted.Incarnation)
			require.Equal(t, grown.Accepted.Token, accepted.Accepted.Token)
			require.NoError(t, publisher.ReclaimSessions(ctx))
			require.Nil(t, front.Next.Load())
			require.Equal(t, objectshm.LayerDetached, table.Retirement)
			require.Same(t, back, table.Table.Stale.Load())
			first.Release()
			require.NoError(t, publisher.ReclaimSessions(ctx))
			require.Same(t, back, table.Table.Stale.Load())
			request.NewSlots = new(uint32(256))
			request.ExpectedToken = created.Accepted.Token
			_, err = publisher.ResizeVirtualServiceSessions(ctx, request)
			require.Equal(t, codes.Aborted, status.Code(err))
			request.ExpectedToken = accepted.Accepted.Token
			_, err = publisher.ResizeVirtualServiceSessions(ctx, request)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			second.Release()
			// A pin acquired after detachment cannot observe the old chain.
			reader, err := instance.Pin()
			require.NoError(t, err)
			defer reader.Release()
			before := owner.FreeSize()
			require.NoError(t, publisher.ReclaimSessions(ctx))
			require.Nil(t, table.Table.Stale.Load())
			require.Equal(t, objectshm.LayerLive, table.Retirement)
			after := owner.FreeSize()
			require.Greater(t, after, before)
			require.NoError(t, publisher.ReclaimSessions(ctx))
			require.Equal(t, after, owner.FreeSize())
			require.True(t, pb.Equal(accepted, read()))
			_, err = publisher.ResizeVirtualServiceSessions(ctx, request)
			require.NoError(t, err)
			require.EqualValues(t, 256, table.Table.Head.Load().IndexSize)
			t.Logf("returned %d bytes to the original arena once, then grew to 256", after-before)
		})
	}
}
