//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"encoding/binary"
	"maps"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

// Test_Unrdup_HistoryCapacity verifies that neither allocation pressure nor
// the history limit can discard a retired identity or reset a live budget.
func Test_Unrdup_HistoryCapacity(t *testing.T) {
	const historyBytes = 4 << 20
	const limit = historyBytes / 32
	var checks int
	var failure error
	ids := make(map[[32]byte]unrdup.SavedBalance, limit)
	service, owner, old := publishWithHistory(t, false, ids, cpconfig.WithInstallCheck(func() error {
		checks++
		return failure
	}))
	checks = 0
	// Seed a valid, nearly full history without replaying 131071 publications.
	require.Empty(t, ids)
	for idx := range limit - 1 {
		var id [32]byte
		binary.BigEndian.PutUint64(id[24:], uint64(idx+1))
		ids[id] = unrdup.SavedBalance{Rate: 1, Capacity: 4000, Last: ^uint64(0)}
	}
	want := maps.Clone(ids)
	buckets := unsafe.Slice(old.Services.Get(), 2)
	buckets[0].Credit, buckets[1].Credit = 113, 1973
	type balance struct {
		Incarnation [32]byte
		Credit      uint64
		LastMs      uint64
		Active      uint32
		Locked      uint32
	}
	snapshot := func() [2]balance {
		var result [2]balance
		for idx := range buckets {
			bucket := &buckets[idx]
			result[idx] = balance{bucket.Incarnation, bucket.Credit, bucket.LastMs, bucket.Active, bucket.Locked}
		}
		return result
	}
	before := snapshot()
	revision := old.Revision
	instance := owner.Instance
	generation := instance.Cp.CpConfigGen.Load()
	allocator := &owner.Agent.BlockAllocator
	request := &pb.UpdateConfigRequestT{
		Name:             "reverse",
		ExpectedRevision: revision[:],
		Config:           budgetConfig(2),
	}
	request.Config.Services[0].FanoutRate = 11
	request.Config.Services[0].FanoutBurst = 8
	refuse := func(candidate *pb.UpdateConfigRequestT, code codes.Code, message string) {
		t.Helper()
		free := shmalloc.FreeSize(allocator)
		zoneFree := shmalloc.FreeSize(&instance.Cp.BlockAllocator)
		response, err := updateConfig(service, t.Context(), candidate)
		require.Equal(t, code, status.Code(err), "%v", err)
		require.Nil(t, response)
		require.Equal(t, message, status.Convert(err).Message())
		require.Same(t, generation, instance.Cp.CpConfigGen.Load())
		require.Equal(t, free, shmalloc.FreeSize(allocator))
		require.Equal(t, zoneFree, shmalloc.FreeSize(&instance.Cp.BlockAllocator))
		require.Equal(t, revision, old.Revision)
		require.Equal(t, before, snapshot())
		require.True(t, maps.Equal(want, ids))
	}
	func() {
		// Drain large pools first: freeing split blocks cannot coalesce them.
		type allocation struct {
			block unsafe.Pointer
			size  uintptr
		}
		var held []allocation
		defer func() {
			for _, b := range held {
				shmalloc.Free(allocator, b.block, b.size)
			}
		}()
		for size := uintptr(shmalloc.MaxSize); size >= unsafe.Sizeof(*old); size >>= 1 {
			for block := shmalloc.Alloc(allocator, size); block != nil; block = shmalloc.Alloc(allocator, size) {
				held = append(held, allocation{block, size})
			}
		}
		require.NotEmpty(t, held)
		for range 2 {
			refuse(request, codes.ResourceExhausted, "failed to update config \"reverse\": allocate unrdup module \"reverse\": "+shmalloc.ErrNoMemory.Error())
		}
	}()
	overflow := &pb.UpdateConfigRequestT{Name: request.Name, ExpectedRevision: request.ExpectedRevision}
	overflow.Config = &pb.ConfigT{}
	refuse(overflow, codes.ResourceExhausted, "retirement history full")
	require.Equal(t, 1, checks)
	checks = 0

	// The history now fits. Refuse after the generation has been built.
	failure = status.Error(codes.Unavailable, "installation refused")
	refuse(request, codes.Unavailable, "installation refused")
	require.Equal(t, 1, checks)
	failure = nil
	accepted, err := updateConfig(service, t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 2, checks)
	reader, err := instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	next := (*layout.UnrdupModuleConfig)(unsafe.Pointer(reader.LookupModule("unrdup", "reverse")))
	require.NotNil(t, next)
	require.Equal(t, accepted.Revision, next.Revision[:])
	require.NotEqual(t, revision, next.Revision)
	require.Contains(t, ids, before[0].Incarnation)
	want[before[0].Incarnation] = ids[before[0].Incarnation]
	require.Len(t, ids, limit)
	require.True(t, maps.Equal(want, ids))
	for idx := range buckets {
		require.Zero(t, buckets[idx].Locked)
		require.Zero(t, buckets[idx].Active)
		require.Equal(t, before[idx].Credit, buckets[idx].Credit)
		require.Equal(t, before[idx].LastMs, buckets[idx].LastMs)
	}
	carried := next.Services.Get()
	require.NotNil(t, carried)
	require.Equal(t, before[1].Incarnation, carried.Incarnation)
	require.EqualValues(t, 1, carried.Active)
	require.Zero(t, carried.Locked)
	require.GreaterOrEqual(t, carried.LastMs, before[1].LastMs)
	require.Equal(t, min(uint64(4000), 1973+3*(carried.LastMs-before[1].LastMs)), carried.Credit)

	// A full bucket needs no history slot, even at the limit.
	carried.Credit = 8000
	_, err = deleteConfig(service, t.Context(), &pb.DeleteConfigRequestT{Name: "reverse", ExpectedRevision: accepted.Revision})
	require.NoError(t, err)
	require.True(t, maps.Equal(want, ids))
	request.ExpectedRevision = nil
	request.Config.Services[0].FanoutBurst = 100
	_, err = updateConfig(service, t.Context(), request)
	require.NoError(t, err)
	shown, err := showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "reverse"})
	require.NoError(t, err)
	require.EqualValues(t, 100000, *shown.Observed.Budgets[0].CreditMilli)
	inventory, err := showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "reverse", ConfigOnly: true})
	require.NoError(t, err)
	shown.Observed = nil
	require.Equal(t, shown, inventory)
}

// Test_Unrdup_HistoryRecreation verifies that an unsuccessful same-name
// creation leaves the archive intact and the next creation inherits it.
func Test_Unrdup_HistoryRecreation(t *testing.T) {
	var failure error
	ids := map[[32]byte]unrdup.SavedBalance{}
	service, owner, original := publishWithHistory(t, false, ids, cpconfig.WithInstallCheck(func() error { return failure }))
	last := original.Services.Get().LastMs
	for idx := range unsafe.Slice(original.Services.Get(), 2) {
		unsafe.Slice(original.Services.Get(), 2)[idx].Credit = 0
	}
	_, err := deleteConfig(service, t.Context(), &pb.DeleteConfigRequestT{
		Name:             "reverse",
		ExpectedRevision: original.Revision[:],
	})
	require.NoError(t, err)
	reader, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	require.Nil(t, reader.LookupModule("unrdup", "reverse"))
	inspect := builtin.NewInspect(owner.Instance)
	deleted, err := inspect.Inspect(t.Context(), fbtest.Receive(ynfb.NewInspectRequest()))
	require.NoError(t, err)
	require.Empty(t, fbtest.Receive(deleted).UnPack().InstanceInfo.CpConfigs)
	want := maps.Clone(ids)
	require.Len(t, want, 2)
	fresh := budgetConfig(1)
	fresh.Services[0].Endpoints[0].VsIncarnation[31] = 1
	create := &pb.UpdateConfigRequestT{Name: "reverse", Config: fresh}
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	failure = status.Error(codes.Unavailable, "installation refused")
	_, err = updateConfig(service, t.Context(), create)
	require.ErrorIs(t, err, failure)
	require.Same(t, reader.Gen, owner.Instance.Cp.CpConfigGen.Load())
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
	require.Equal(t, want, ids)
	_, err = showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "reverse"})
	require.Equal(t, codes.NotFound, status.Code(err))
	failure = nil
	accepted, err := updateConfig(service, t.Context(), create)
	require.NoError(t, err)
	require.Equal(t, last, original.Services.Get().LastMs)
	require.Zero(t, original.Services.Get().Credit)
	reader.Release()
	require.Len(t, ids, 1)
	visible, err := showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "reverse"})
	require.NoError(t, err)
	require.Equal(t, accepted.Revision, visible.Revision)
	budget := visible.Observed.Budgets[0]
	require.True(t, budget.Available)
	require.Equal(t, min(uint64(4000), 3*(*budget.LastMs-last)), *budget.CreditMilli)
	recreated, err := inspect.Inspect(t.Context(), fbtest.Receive(ynfb.NewInspectRequest()))
	require.NoError(t, err)
	configs := fbtest.Receive(recreated).UnPack().InstanceInfo.CpConfigs
	require.Len(t, configs, 1)
	require.Equal(t, "reverse", configs[0].Name)
	require.Equal(t, fresh, visible.Config)

	// Age the remaining retired VIP past refill before increasing its burst.
	for id, saved := range ids {
		saved.Last = 0
		ids[id] = saved
	}
	both := budgetConfig(1, 2)
	both.Services[0] = fresh.Services[0]
	both.Services[1].FanoutBurst = 8
	_, err = updateConfig(service, t.Context(), &pb.UpdateConfigRequestT{
		Name: "reverse", Config: both, ExpectedRevision: accepted.Revision,
	})
	require.NoError(t, err)
	reattached, err := showConfig(service, t.Context(), &pb.ShowConfigRequestT{Name: "reverse"})
	require.NoError(t, err)
	require.Empty(t, ids)
	require.Len(t, reattached.Observed.Budgets, 2)
	recovered := reattached.Observed.Budgets[1]
	require.Equal(t, both.Services[1].Vip, recovered.Vip)
	require.True(t, recovered.Available)
	require.EqualValues(t, 8000, *recovered.CreditMilli)
}
