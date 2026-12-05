//go:build linux && (amd64 || arm64)

package cpobject_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/cpobject"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// Test_NativeAgent_RetiresObjects verifies that retirement removes the module
// and its object, then releases the handle.
//
// An object absent from the published configuration also counts as deleted.
func Test_NativeAgent_RetiresObjects(t *testing.T) {
	cases := []struct {
		name      string
		published bool
	}{
		{name: "published module and object", published: true},
		{name: "object the configuration does not hold"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newDataplane(t)
			owner := fixture.attach(t, "owner")
			if tc.published {
				fixture.publishObject(t, owner, "cfg0")
				fixture.publishModule(t, owner, "cfg0", "cfg0")
			}
			objects := cpobject.NewObjects(cpobject.NewNativeAgent(fixture.Instance(), fixture.deliver()), ringType)
			item := &fakeItem{}

			objects.Retire("cfg0", item, "blackhole")

			require.Equal(t, 1, item.freed, "the frees of the handle")
			require.False(t, objects.Pending("cfg0"), "the retirement pending")
			generation, err := fixture.Instance().Pin()
			require.NoError(t, err)
			defer generation.Release()
			require.Nil(t, generation.LookupModule("blackhole", "cfg0"), "the published module")
			require.Nil(t, generation.LookupObject(ringType, "cfg0"), "the published object")
		})
	}
}

// Test_NativeAgent_RetainsPinnedHandles verifies native refused frees retain
// ownership through both parking and retirement until generation pins drain.
func Test_NativeAgent_RetainsPinnedHandles(t *testing.T) {
	cases := []struct {
		name   string
		retire bool
	}{
		{name: "park until the generation drains"},
		{name: "retire until the generation drains", retire: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newDataplane(t)
			owner := fixture.attach(t, "owner")
			before := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			ring := newRing(t, owner, "ring")
			require.NoError(t, cpconfig.UpdateObjects(fixture.Instance(), []*layout.CpObject{ring.Object()}, fixture.deliver()))
			generation, err := fixture.Instance().Pin()
			require.NoError(t, err)
			defer generation.Release()
			objects := cpobject.NewObjects(cpobject.NewNativeAgent(fixture.Instance(), fixture.deliver()), ringshm.ObjectType)
			if tc.retire {
				objects.Retire("ring", ring, "")
			} else {
				objects.ParkOrFree(ring)
				require.NoError(t, cpconfig.DeleteObject(fixture.Instance(), ringshm.ObjectType, "ring", fixture.deliver()))
			}
			objects.Reclaim()
			require.NotNil(t, ring.Object())
			generation.Release()
			objects.Reclaim()
			require.Nil(t, ring.Object())
			require.Equal(t, before, shmalloc.FreeSize(&owner.Agent.BlockAllocator))
		})
	}
}

// refusingAgent leaves named retirements pending until deletion is enabled.
type refusingAgent struct {
	cpobject.Agent
	Refuse  bool
	Deletes int
}

func (m *refusingAgent) DeleteObject(objectType, name string) error {
	m.Deletes++
	if m.Refuse {
		return cerrors.Busy
	}
	return m.Agent.DeleteObject(objectType, name)
}

// newRing allocates an unpublished ring with 4096 bytes per worker and
// transfers ownership to the caller.
func newRing(t *testing.T, owner *agent.Agent, name string) *ringshm.Ring {
	t.Helper()
	ring, err := ringshm.NewRing(owner, name, 4096, 1)
	require.NoError(t, err)
	return ring
}

// Test_NativeAgent_DisplacesEveryOldHandle verifies repeated names cannot
// leave a retirement that later deletes the replacement allocation.
func Test_NativeAgent_DisplacesEveryOldHandle(t *testing.T) {
	fixture := newDataplane(t)
	owner := fixture.attach(t, "owner")
	deletions := &refusingAgent{
		Agent:  cpobject.NewNativeAgent(fixture.Instance(), fixture.deliver()),
		Refuse: true,
	}
	objects := cpobject.NewObjects(deletions, ringshm.ObjectType)
	first := newRing(t, owner, "ring")
	require.NoError(t, cpconfig.UpdateObjects(fixture.Instance(), []*layout.CpObject{first.Object()}, fixture.deliver()))
	firstPin, err := fixture.Instance().Pin()
	require.NoError(t, err)
	defer firstPin.Release()
	objects.Retire("ring", first, "")
	second := newRing(t, owner, "ring")
	require.NoError(t, cpconfig.UpdateObjects(fixture.Instance(), []*layout.CpObject{second.Object()}, fixture.deliver()))
	secondPin, err := fixture.Instance().Pin()
	require.NoError(t, err)
	defer secondPin.Release()
	objects.Retire("ring", second, "")
	replacement := newRing(t, owner, "ring")
	require.NoError(t, cpconfig.UpdateObjects(fixture.Instance(), []*layout.CpObject{replacement.Object()}, fixture.deliver()))
	objects.Displace("ring")
	require.False(t, objects.Pending("ring"))
	require.NotNil(t, first.Object())
	require.NotNil(t, second.Object())
	firstPin.Release()
	secondPin.Release()
	deletions.Refuse = false
	objects.Reclaim()
	require.Nil(t, first.Object())
	require.Nil(t, second.Object())
	require.Equal(t, 2, deletions.Deletes)
	generation, err := fixture.Instance().Pin()
	require.NoError(t, err)
	require.Same(t, replacement.Object(), generation.LookupObject(ringshm.ObjectType, "ring"))
	generation.Release()
	require.NoError(t, cpconfig.DeleteObject(fixture.Instance(), ringshm.ObjectType, "ring", fixture.deliver()))
	require.NoError(t, replacement.Free())
}

// Test_NativeAgent_RetainsLinkedObject verifies that a real native deletion
// refusal retains the handle until a published module releases its link.
func Test_NativeAgent_RetainsLinkedObject(t *testing.T) {
	fixture := newDataplane(t)
	owner := fixture.attach(t, "owner")
	ring := newRing(t, owner, "ring")
	require.NoError(t, cpconfig.UpdateObjects(fixture.Instance(), []*layout.CpObject{ring.Object()}, fixture.deliver()))
	fixture.publishModule(t, owner, "blocker", "ring")
	deletions := cpobject.NewNativeAgent(fixture.Instance(), fixture.deliver())
	require.ErrorIs(t, deletions.DeleteObject(ringType, "ring"), cpconfig.ErrObjectLinked)
	objects := cpobject.NewObjects(deletions, ringType)
	objects.Retire("ring", ring, "")
	objects.Reclaim()
	require.True(t, objects.Pending("ring"))
	require.NotNil(t, ring.Object())
	require.NoError(t, deletions.DeleteModuleConfig("blackhole", "blocker"))
	objects.Reclaim()
	require.False(t, objects.Pending("ring"))
	require.Nil(t, ring.Object())
}

// Test_NativeAgent_MissingKinds verifies that absent native entries preserve
// both the native and tracker not-found identities.
func Test_NativeAgent_MissingKinds(t *testing.T) {
	fixture := newDataplane(t)
	deletions := cpobject.NewNativeAgent(fixture.Instance(), fixture.deliver())
	cases := []struct {
		name   string
		remove func() error
	}{
		{name: "absent module", remove: func() error { return deletions.DeleteModuleConfig("blackhole", "missing") }},
		{name: "absent object", remove: func() error { return deletions.DeleteObject(ringType, "missing") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.remove()
			require.ErrorIs(t, err, cpconfig.ErrNotFound)
			require.ErrorIs(t, err, cerrors.NotFound)
		})
	}
}
