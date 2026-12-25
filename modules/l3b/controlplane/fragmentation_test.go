package l3b_test

import (
	"encoding/binary"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_ModulePublisher_SelectorBlock verifies that a 64 MiB reservation
// boundary is distinct from exhausting a small agent arena.
func Test_ModulePublisher_SelectorBlock(t *testing.T) {
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 8<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	ctx := t.Context()
	prepare := func(kind pb.Kind) []byte {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: "block"})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "block", Permit: prepare(pb.Kind_KIND_SERVICE)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_WLC)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Name = "block"
	service.Parent = &pb.ObjectRef{Name: "block", Incarnation: parent.Accepted.Incarnation}
	service.MaxSessionSlots = new(uint32(64))
	service.Reals = &pb.RealList{}
	for idx := range 10486 {
		address := binary.BigEndian.AppendUint32(nil, 0x0a000001+uint32(idx))
		service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: address}})
	}
	request := &pb.CreateVirtualServiceRequest{Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE), InitialSessionSlots: new(uint32(64))}
	before := instance.Cp.CpConfigGen.Load()
	free := owner.FreeSize()
	for _, count := range []int{10486, 10485} {
		service.Reals = &pb.RealList{Members: service.Reals.GetMembers()[:count]}
		_, err := publisher.CreateVirtualService(ctx, request)
		require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
		require.Equal(t, count == 10486, status.Convert(err).Message() == "selector exceeds maximum shared block")
		require.Same(t, before, instance.Cp.CpConfigGen.Load())
		require.Equal(t, free, owner.FreeSize())
		t.Logf("%d reals: %v", count, err)
	}
}

// Test_ModulePublisher_FragmentedArena verifies that a failed WLC replacement
// can be retried with the same token and free byte count once a block fits.
func Test_ModulePublisher_FragmentedArena(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reals int
		slots uint32
	}{
		{name: "selector indexes", reals: 48, slots: 64},
		{name: "seen session keys", reals: 2, slots: 8192},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := nativeDataplane(t)
			instance := dataplane.Instance()
			delivery := cpconfig.WithDelivery(dataplane.Deliver)
			require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
			owner, err := agent.Attach(instance, "l3b", 16<<20)
			require.NoError(t, err)
			publisher := l3b.NewModulePublisher(owner, delivery)
			ctx := t.Context()
			const name = "fragmentation"
			prepare := func(kind pb.Kind) []byte {
				t.Helper()
				grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
				require.NoError(t, err)
				return grant.GetPermit()
			}
			parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"},
				Name:   name,
				Permit: prepare(pb.Kind_KIND_SERVICE),
			})
			require.NoError(t, err)
			fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_WLC)
			service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
			require.NoError(t, err)
			service.Name = name
			service.Parent = &pb.ObjectRef{Name: name, Incarnation: parent.GetAccepted().GetIncarnation()}
			service.MaxSessionSlots = &tc.slots
			for idx := len(service.Reals.GetMembers()); idx < tc.reals; idx++ {
				service.Reals = &pb.RealList{Members: append(service.Reals.GetMembers(), &pb.Real{
					Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, byte(idx)}},
				})}
			}
			_, err = publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
				Vs:                  service,
				Permit:              prepare(pb.Kind_KIND_VIRTUAL_SERVICE),
				InitialSessionSlots: &tc.slots,
			})
			require.NoError(t, err)
			read := func() *pb.SnapshotPage {
				t.Helper()
				response, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
				require.NoError(t, err)
				return response.GetPage()
			}
			before := read()
			generation, err := instance.Pin()
			require.NoError(t, err)
			defer generation.Release()
			service.Metadata = new("updated")
			request := &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: before.GetAccepted().GetToken()}

			// Reserve one intact block for the retry and leave alternating holes.
			const small, large = 256 << 10, 512 << 10
			allocator := &owner.Agent.BlockAllocator
			reserve := shmalloc.Alloc(allocator, large)
			require.NotNil(t, reserve)
			var held []unsafe.Pointer
			defer func() {
				if reserve != nil {
					shmalloc.Free(allocator, reserve, large)
				}
				for _, block := range held {
					shmalloc.Free(allocator, block, small)
				}
			}()
			for {
				block := shmalloc.Alloc(allocator, small)
				if block == nil {
					break
				}
				held = append(held, block)
			}
			kept := held[:0]
			for idx, block := range held {
				if idx%2 == 0 {
					shmalloc.Free(allocator, block, small)
				} else {
					kept = append(kept, block)
				}
			}
			held = kept
			free := owner.FreeSize()
			indexes := uintptr(tc.reals) * 1600 * unsafe.Sizeof(uint32(0))
			seen := uintptr(tc.slots) * unsafe.Sizeof(layout.L3sKey{})
			require.Greater(t, free, uint64(large+small))
			require.LessOrEqual(t, min(indexes, seen), uintptr(small))
			require.Greater(t, max(indexes, seen), uintptr(small))
			require.LessOrEqual(t, max(indexes, seen), uintptr(large))
			require.Nil(t, shmalloc.Alloc(allocator, max(indexes, seen)))

			_, err = publisher.UpdateVirtualService(ctx, request)
			require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
			require.Equal(t, free, owner.FreeSize())
			require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
			require.True(t, proto.Equal(before, read()))
			t.Logf("ABI %d: free=%d indexes=%d seen=%d rejection=%v", layout.ModuleABIVersion, free, indexes, seen, err)

			// Exchange two small holes for one large block at constant free space.
			for range 2 {
				block := shmalloc.Alloc(allocator, small)
				require.NotNil(t, block)
				held = append(held, block)
			}
			shmalloc.Free(allocator, reserve, large)
			reserve = nil
			require.Equal(t, free, owner.FreeSize())
			updated, err := publisher.UpdateVirtualService(ctx, request)
			require.NoError(t, err)
			require.Equal(t, generation.Gen.Gen+1, instance.Cp.CpConfigGen.Load().Gen)
			after := read()
			require.True(t, proto.Equal(updated.GetAccepted(), after.GetAccepted()))
			require.Equal(t, before.GetAccepted().GetIncarnation(), after.GetAccepted().GetIncarnation())
			require.NotEqual(t, before.GetAccepted().GetToken(), after.GetAccepted().GetToken())
			accepted, slots, states, err := pb.DecodeVirtualServiceExport(after.GetChunk())
			require.NoError(t, err)
			require.Equal(t, "updated", accepted.GetMetadata())
			require.Equal(t, tc.slots, slots)
			require.Len(t, states, tc.reals)
			t.Logf("retry with %d free bytes and one %d KiB block published once", free, large>>10)
		})
	}
}
