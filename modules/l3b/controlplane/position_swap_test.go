//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

func Test_ModulePublisher_PositionSwap(t *testing.T) {
	instance, owner, delivery, _ := moduleStorageFixture(t)
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
	require.Len(t, roots, 2)
	positions, known := cpconfig.ModulePositions(generation, "l3b", storageTarget)
	require.True(t, known)
	require.Len(t, positions, 2)
	require.True(t, cpconfig.CheckModulePositions(generation, "l3b"))
	for worker := range roots {
		func() {
			root := roots[worker].Get()
			a := cpconfig.LookupModuleStorage(root, positions[0])
			b := cpconfig.LookupModuleStorage(root, positions[1])
			require.NotNil(t, a)
			require.NotNil(t, b)
			// Keep each context paired with its own storage so only the path is wrong.
			swap := func() {
				context, storage := a.PositionContext.Get(), a.Storage.Get()
				a.PositionContext.Set(b.PositionContext.Get())
				a.Storage.Set(b.Storage.Get())
				b.PositionContext.Set(context)
				b.Storage.Set(storage)
			}
			swap()
			defer swap()
			require.False(t, cpconfig.CheckModulePositions(generation, "l3b"), "worker %d", worker)
			recovered := l3b.NewModulePublisher(owner, delivery)
			page, err := recovered.GetModuleConfigStatus(t.Context(), &pb.GetModuleConfigStatusRequest{Name: storageTarget})
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Nil(t, page)
		}()
		require.True(t, cpconfig.CheckModulePositions(generation, "l3b"))
	}
}
