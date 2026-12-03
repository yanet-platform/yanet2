//go:build linux && (amd64 || arm64)

package ringshm_test

import (
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// ringDataplane is a dataplane of two workers that loads the ring, with
// the agent "ring" attached.
type ringDataplane struct {
	*nativetest.Dataplane
	owner *agent.Agent
}

// newRingDataplane returns a dataplane of two workers with the ring
// loaded and the agent "ring" attached, nothing published.
func newRingDataplane(t *testing.T) *ringDataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		ObjectTypes: []string{ringshm.ObjectType},
	})
	owner, err := agent.Attach(dataplane.Instance(), "ring", uint64(8*datasize.MB))
	require.NoError(t, err)
	return &ringDataplane{Dataplane: dataplane, owner: owner}
}

// deliver returns the option that hands a publication to the workers.
func (m *ringDataplane) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// publish builds a ring of the name and publishes it; the ring is deleted
// and freed when the test ends.
func (m *ringDataplane) publish(t *testing.T, name string) *ringshm.Ring {
	t.Helper()
	ring, err := ringshm.NewRing(m.owner, name, 64, ringshm.DefaultPublishBatch)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(m.Instance(), []*layout.CpObject{ring.Object()}, m.deliver()))
	t.Cleanup(func() {
		require.NoError(t, cpconfig.DeleteObject(m.Instance(), ringshm.ObjectType, name, m.deliver()))
		require.NoError(t, ring.Free())
	})
	return ring
}

// exists reports whether the published generation holds the ring.
func (m *ringDataplane) exists(t *testing.T, name string) bool {
	t.Helper()
	found, err := ringshm.Exists(m.Instance(), name)
	require.NoError(t, err)
	return found
}

// Test_Ring_Free_RefusedWhileReferenced verifies that the free of a
// published ring, and then of a deleted one a pinned generation still
// holds, is refused as still referenced, and that once the generation is
// released the free gives the agent back every byte.
func Test_Ring_Free_RefusedWhileReferenced(t *testing.T) {
	dataplane := newRingDataplane(t)
	instance := dataplane.Instance()
	free := shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator)
	ring, err := ringshm.NewRing(dataplane.owner, "held", 64, ringshm.DefaultPublishBatch)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{ring.Object()}, dataplane.deliver()))

	require.ErrorIs(t, ring.Free(), cpconfig.ErrStillReferenced, "a published ring")

	generation, err := instance.Pin()
	require.NoError(t, err)
	require.NoError(t, cpconfig.DeleteObject(instance, ringshm.ObjectType, "held", dataplane.deliver()))
	require.ErrorIs(t, ring.Free(), cpconfig.ErrStillReferenced, "a ring a pinned generation holds")
	require.Equal(t, uint32(64), ring.Capacity(), "a refused free keeps the ring")

	generation.Release()
	require.NoError(t, ring.Free())
	require.Equal(t, free, shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator))
}

// Test_Exists_TracksPublishAndDelete verifies that a ring is found only
// between its publication and its delete.
func Test_Exists_TracksPublishAndDelete(t *testing.T) {
	dataplane := newRingDataplane(t)
	instance := dataplane.Instance()
	require.False(t, dataplane.exists(t, "maybe"))
	ring, err := ringshm.NewRing(dataplane.owner, "maybe", 64, ringshm.DefaultPublishBatch)
	require.NoError(t, err)
	require.False(t, dataplane.exists(t, "maybe"), "a built ring is not published")

	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{ring.Object()}, dataplane.deliver()))
	require.True(t, dataplane.exists(t, "maybe"))

	require.NoError(t, cpconfig.DeleteObject(instance, ringshm.ObjectType, "maybe", dataplane.deliver()))
	require.False(t, dataplane.exists(t, "maybe"))
	require.NoError(t, ring.Free())
}

// Test_Exists_MalformedNameNeverFindsAnotherRing verifies that a name its
// field would cut or end early neither finds nor deletes the ring named by
// its prefix.
func Test_Exists_MalformedNameNeverFindsAnotherRing(t *testing.T) {
	dataplane := newRingDataplane(t)
	prefix := strings.Repeat("r", ringshm.MaxNameLen-1)
	for _, name := range []string{"capture", prefix} {
		dataplane.publish(t, name)
	}

	for _, name := range []string{"", "capture\x00other", prefix + "x"} {
		require.False(t, dataplane.exists(t, name), "%q", name)
	}
	for _, name := range []string{"capture\x00other", prefix + "x"} {
		err := cpconfig.DeleteObject(dataplane.Instance(), ringshm.ObjectType, name, dataplane.deliver())
		require.ErrorIs(t, err, cpconfig.ErrInvalidName, "%q", name)
	}
	require.True(t, dataplane.exists(t, "capture"))
	require.True(t, dataplane.exists(t, prefix))
}
