package l3b_test

import (
	"encoding/binary"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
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
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: "block"})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "block", Permit: prepare(pb.KindService)})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerWlc)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Name = "block"
	service.Parent = &pb.ObjectRefT{Name: "block", Incarnation: parent.Accepted.Incarnation}
	service.MaxSessionSlots = new(uint32(64))
	service.Reals = &pb.RealListT{}
	for idx := range 10486 {
		address := binary.BigEndian.AppendUint32(nil, 0x0a000001+uint32(idx))
		service.Reals.Members = append(service.Reals.Members, &pb.RealT{Key: &pb.RealKeyT{DestinationAddress: address}})
	}
	request := &pb.CreateVirtualServiceRequestT{Vs: service, Permit: prepare(pb.KindVirtualService), InitialSessionSlots: new(uint32(64))}
	before := instance.Cp.CpConfigGen.Load()
	free := owner.FreeSize()
	for _, count := range []int{10486, 10485} {
		service.Reals = &pb.RealListT{Members: service.Reals.Members[:count]}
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
				grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
				require.NoError(t, err)
				return grant.Permit
			}
			parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"},
				Name:   name,
				Permit: prepare(pb.KindService),
			})
			require.NoError(t, err)
			fixture, _, _ := realUpdateFixture(t, pb.SchedulerWlc)
			service, _, _, err := pb.DecodeVirtualState(fixture.Export)
			require.NoError(t, err)
			service.Name = name
			service.Parent = &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation}
			service.MaxSessionSlots = &tc.slots
			for idx := len(service.Reals.Members); idx < tc.reals; idx++ {
				service.Reals = &pb.RealListT{Members: append(service.Reals.Members, &pb.RealT{
					Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, byte(idx)}},
				})}
			}
			_, err = publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
				Vs:                  service,
				Permit:              prepare(pb.KindVirtualService),
				InitialSessionSlots: &tc.slots,
			})
			require.NoError(t, err)
			read := func() *pb.SnapshotPageT {
				t.Helper()
				response, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
				require.NoError(t, err)
				return response.Page
			}
			before := read()
			generation, err := instance.Pin()
			require.NoError(t, err)
			defer generation.Release()
			service.Metadata = "updated"
			request := &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: before.Accepted.Token}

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
			require.True(t, pb.Equal(before, read()))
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
			require.True(t, pb.Equal(updated.Accepted, after.Accepted))
			require.Equal(t, before.Accepted.Incarnation, after.Accepted.Incarnation)
			require.NotEqual(t, before.Accepted.Token, after.Accepted.Token)
			accepted, slots, states, err := pb.DecodeVirtualState(after.Chunk)
			require.NoError(t, err)
			require.Equal(t, "updated", accepted.Metadata)
			require.Equal(t, tc.slots, slots)
			require.Len(t, states, tc.reals)
			t.Logf("retry with %d free bytes and one %d KiB block published once", free, large>>10)
		})
	}
}
