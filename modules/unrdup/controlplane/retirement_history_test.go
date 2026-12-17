//go:build linux && (amd64 || arm64)

package unrdup_test

import (
	"bytes"
	"encoding/binary"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
)

// Test_Unrdup_HistoryCapacity verifies that neither allocation pressure nor
// the history limit can discard a retired identity or reset a live budget.
func Test_Unrdup_HistoryCapacity(t *testing.T) {
	const historyBytes = 4 << 20
	const limit = historyBytes / 32
	var checks int
	var failure error
	service, owner, old := publishBudgets(t, false, cpconfig.WithInstallCheck(func() error {
		checks++
		return failure
	}))
	checks = 0
	// Seed a valid, nearly full history without replaying 131071 publications.
	require.Zero(t, old.RetiredCount)
	seed, ok := shmalloc.AllocArray[byte](&old.CpModule.Entity.MemoryContext, historyBytes-32)
	require.True(t, ok)
	clear(seed)
	for idx := range limit - 1 {
		binary.BigEndian.PutUint64(seed[32*idx+24:], uint64(idx+1))
	}
	old.RetiredIds.Set(&seed[0])
	old.RetiredCount = limit - 1
	want := bytes.Clone(seed)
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
	request := &pb.UpdateConfigRequest{
		Name:             "reverse",
		ExpectedRevision: revision[:],
		Config:           budgetConfig(2),
		Retire:           [][]byte{before[0].Incarnation[:]},
	}
	request.Config.Services[0].FanoutRate = 11
	request.Config.Services[0].FanoutBurst = 8
	refuse := func(candidate *pb.UpdateConfigRequest, code codes.Code, message string) {
		t.Helper()
		free := shmalloc.FreeSize(allocator)
		zoneFree := shmalloc.FreeSize(&instance.Cp.BlockAllocator)
		response, err := service.UpdateConfig(t.Context(), candidate)
		require.Equal(t, code, status.Code(err), "%v", err)
		require.Nil(t, response)
		require.Equal(t, message, status.Convert(err).Message())
		require.Same(t, generation, instance.Cp.CpConfigGen.Load())
		require.Equal(t, free, shmalloc.FreeSize(allocator))
		require.Equal(t, zoneFree, shmalloc.FreeSize(&instance.Cp.BlockAllocator))
		require.Equal(t, revision, old.Revision)
		require.Equal(t, before, snapshot())
		require.EqualValues(t, limit-1, old.RetiredCount)
		require.Same(t, &seed[0], old.RetiredIds.Get())
		require.True(t, bytes.Equal(want, seed))
	}

	// Leave the smaller pools available for exactly the same module and export.
	func() {
		var held []unsafe.Pointer
		defer func() {
			for _, block := range held {
				shmalloc.Free(allocator, block, historyBytes)
			}
		}()
		for block := shmalloc.Alloc(allocator, historyBytes); block != nil; block = shmalloc.Alloc(allocator, historyBytes) {
			held = append(held, block)
		}
		require.NotEmpty(t, held)
		control := proto.CloneOf(request)
		control.Retire = nil
		refuse(control, codes.FailedPrecondition, "retire must exactly identify removed services")
		for range 2 {
			refuse(request, codes.ResourceExhausted, shmalloc.ErrNoMemory.Error())
		}
	}()
	overflow := proto.CloneOf(request)
	overflow.Config = &pb.Config{}
	overflow.Retire = append(overflow.Retire, before[1].Incarnation[:])
	refuse(overflow, codes.ResourceExhausted, "retirement history full")
	require.Zero(t, checks)

	// The history now fits. Refuse after the generation has been built.
	failure = status.Error(codes.Unavailable, "installation refused")
	refuse(request, codes.Unavailable, "installation refused")
	require.Equal(t, 1, checks)
	failure = nil
	accepted, err := service.UpdateConfig(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 2, checks)
	reader, err := instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	next := (*layout.UnrdupModuleConfig)(unsafe.Pointer(reader.LookupModule("unrdup", "reverse")))
	require.NotNil(t, next)
	require.Equal(t, accepted.Revision, next.Revision[:])
	require.NotEqual(t, revision, next.Revision)
	require.EqualValues(t, limit, next.RetiredCount)
	require.NotNil(t, next.RetiredIds.Get())
	require.NotSame(t, old.RetiredIds.Get(), next.RetiredIds.Get())
	stored := unsafe.Slice(next.RetiredIds.Get(), historyBytes)
	require.True(t, bytes.Equal(want, stored[:len(seed)]))
	require.Equal(t, before[0].Incarnation[:], stored[len(seed):])
	require.True(t, bytes.Equal(want, seed))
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
}

// Test_Unrdup_HistoryRecreation verifies that an unsuccessful same-name
// creation leaves the archive intact and the next creation inherits it.
func Test_Unrdup_HistoryRecreation(t *testing.T) {
	var failure error
	service, owner, original := publishBudgets(t, false, cpconfig.WithInstallCheck(func() error { return failure }))
	policy := budgetConfig(1, 2)
	_, err := service.DeleteConfig(t.Context(), &pb.DeleteConfigRequest{
		Name:             "reverse",
		ExpectedRevision: original.Revision[:],
		Retire:           [][]byte{policy.Services[0].Incarnation, policy.Services[1].Incarnation},
	})
	require.NoError(t, err)
	reader, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	archive := (*layout.UnrdupModuleConfig)(unsafe.Pointer(reader.LookupModule("unrdup", "reverse")))
	require.NotNil(t, archive)
	require.EqualValues(t, 1, archive.CpModule.Retired)
	inspect := builtin.NewInspect(owner.Instance)
	deleted, err := inspect.Inspect(t.Context(), &ynpb.InspectRequest{})
	require.NoError(t, err)
	require.Empty(t, deleted.InstanceInfo.CpConfigs)
	require.EqualValues(t, 2, archive.RetiredCount)
	require.NotNil(t, archive.RetiredIds.Get())
	want := bytes.Join([][]byte{policy.Services[0].Incarnation, policy.Services[1].Incarnation}, nil)
	fresh := budgetConfig(1)
	fresh.Services[0].Incarnation[31] = 1
	create := &pb.UpdateConfigRequest{Name: "reverse", Config: fresh}
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	failure = status.Error(codes.Unavailable, "installation refused")
	_, err = service.UpdateConfig(t.Context(), create)
	require.ErrorIs(t, err, failure)
	require.Same(t, reader.Gen, owner.Instance.Cp.CpConfigGen.Load())
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
	require.True(t, bytes.Equal(want, unsafe.Slice(archive.RetiredIds.Get(), len(want))))
	_, err = service.ShowConfig(t.Context(), &pb.ShowConfigRequest{Name: "reverse"})
	require.Equal(t, codes.NotFound, status.Code(err))
	failure = nil
	accepted, err := service.UpdateConfig(t.Context(), create)
	require.NoError(t, err)
	reader.Release()
	for _, identity := range []byte{1, 2} {
		_, err := service.UpdateConfig(t.Context(), &pb.UpdateConfigRequest{
			Name:             "reverse",
			Config:           budgetConfig(identity),
			ExpectedRevision: accepted.Revision,
			Retire:           [][]byte{fresh.Services[0].Incarnation},
		})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	}
	visible, err := service.ShowConfig(t.Context(), &pb.ShowConfigRequest{Name: "reverse"})
	require.NoError(t, err)
	require.Equal(t, accepted.Revision, visible.Revision)
	recreated, err := inspect.Inspect(t.Context(), &ynpb.InspectRequest{})
	require.NoError(t, err)
	require.Len(t, recreated.InstanceInfo.CpConfigs, 1)
	require.Equal(t, "reverse", recreated.InstanceInfo.CpConfigs[0].Name)
	require.True(t, proto.Equal(fresh, visible.Config))
}
