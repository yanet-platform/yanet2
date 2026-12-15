//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_DrainBackSuccessor keeps a pre-detachment reader across takeover.
func Test_ModulePublisher_DrainBackSuccessor(t *testing.T) {
	for _, phase := range []string{"before_detach", "during_prepare", "after_detach", "two_chains", "before_publication", "during_free"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			dataplane := nativeDataplane(t)
			instance := dataplane.Instance()
			delivery := cpconfig.WithDelivery(dataplane.Deliver)
			require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
			owner, err := agent.Attach(instance, "l3b", 16<<20)
			require.NoError(t, err)
			var successor *agent.Agent
			takeover := func() error {
				var err error
				successor, err = agent.Attach(instance, "l3b", 16<<20)
				return err
			}
			armed := false
			previous := l3b.NewModulePublisher(owner, delivery, cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
				if armed {
					armed = false
					return takeover()
				}
				return nil
			}))
			const name = "drain"
			prepare := func(kind pb.Kind) []byte {
				t.Helper()
				grant, err := previous.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
				require.NoError(t, err)
				return grant.Permit
			}
			parent, err := previous.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: prepare(pb.Kind_KIND_SERVICE)})
			require.NoError(t, err)
			fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
			service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
			require.NoError(t, err)
			service.Name = name
			service.Parent = &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}
			service.MaxSessionSlots = new(uint32(1024))
			created, err := previous.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE), InitialSessionSlots: new(uint32(64))})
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
			request := &pb.ResizeVirtualServiceSessionsRequest{Name: name, ExpectedToken: created.Accepted.Token, NewSlots: new(uint32(128))}
			grown, err := previous.ResizeVirtualServiceSessions(ctx, request)
			require.NoError(t, err)
			second, err := instance.Pin()
			require.NoError(t, err)
			defer second.Release()
			front := table.Table.Head.Load()
			require.Same(t, back, front.Next.Load())
			read := func(publisher *l3b.ModulePublisher) *pb.SnapshotPage {
				t.Helper()
				result, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
				require.NoError(t, err)
				return result.GetPage()
			}
			original := read(previous)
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
				require.NoError(t, takeover())
				current := l3b.NewModulePublisher(successor, delivery)
				require.Equal(t, codes.Unavailable, status.Code(current.ReclaimSessions(ctx)))
				require.Same(t, back, table.Table.Stale.Load())
				return
			case "during_prepare":
				armed = true
				require.Equal(t, codes.Unavailable, status.Code(previous.ReclaimSessions(ctx)))
				require.NotNil(t, successor)
				require.Same(t, back, front.Next.Load())
				require.Nil(t, table.Table.Stale.Load())
			case "before_detach":
				require.NoError(t, takeover())
			case "after_detach":
				require.NoError(t, previous.ReclaimSessions(ctx))
				require.Same(t, back, table.Table.Stale.Load())
				require.NoError(t, takeover())
			}
			current := l3b.NewModulePublisher(successor, delivery)
			accepted := read(current)
			require.Equal(t, original.Chunk, accepted.Chunk)
			require.Equal(t, grown.Accepted.Incarnation, accepted.Accepted.Incarnation)
			require.NotEqual(t, grown.Accepted.Token, accepted.Accepted.Token)
			require.NoError(t, current.ReclaimSessions(ctx))
			require.Nil(t, front.Next.Load())
			require.Equal(t, objectshm.LayerDetached, table.Retirement)
			require.Same(t, back, table.Table.Stale.Load())
			first.Release()
			require.NoError(t, current.ReclaimSessions(ctx))
			require.Same(t, back, table.Table.Stale.Load())
			request.NewSlots = new(uint32(256))
			request.ExpectedToken = grown.Accepted.Token
			_, err = current.ResizeVirtualServiceSessions(ctx, request)
			require.Equal(t, codes.Aborted, status.Code(err))
			request.ExpectedToken = accepted.Accepted.Token
			_, err = current.ResizeVirtualServiceSessions(ctx, request)
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			second.Release()
			// A pin acquired after detachment cannot observe the old chain.
			reader, err := instance.Pin()
			require.NoError(t, err)
			defer reader.Release()
			before, other := owner.FreeSize(), successor.FreeSize()
			require.Equal(t, codes.Unavailable, status.Code(previous.ReclaimSessions(ctx)))
			require.Same(t, back, table.Table.Stale.Load())
			require.Equal(t, before, owner.FreeSize())
			require.NoError(t, current.ReclaimSessions(ctx))
			require.Nil(t, table.Table.Stale.Load())
			require.Equal(t, objectshm.LayerLive, table.Retirement)
			after := owner.FreeSize()
			require.Greater(t, after, before)
			require.Equal(t, other, successor.FreeSize())
			require.NoError(t, current.ReclaimSessions(ctx))
			require.Equal(t, after, owner.FreeSize())
			require.True(t, proto.Equal(accepted, read(current)))
			_, err = current.ResizeVirtualServiceSessions(ctx, request)
			require.NoError(t, err)
			require.EqualValues(t, 256, table.Table.Head.Load().IndexSize)
			t.Logf("successor returned %d bytes to the original arena once, then grew to 256", after-before)
		})
	}
}
