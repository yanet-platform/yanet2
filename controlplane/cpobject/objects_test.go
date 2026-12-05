package cpobject_test

import (
	"errors"
	"fmt"
	"testing"

	"golang.org/x/sync/errgroup"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/controlplane/cpobject"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
)

const objectType = "test_object"

// fakeItem counts completed frees and can refuse release with an injected error.
type fakeItem struct {
	freeErr  error
	attempts int
	freed    int
}

func (m *fakeItem) Free() error {
	m.attempts++
	if m.freeErr != nil {
		return m.freeErr
	}
	m.freed++
	return nil
}

// fakeAgent records deletions and returns its configured deletion error.
type fakeAgent struct {
	deleteErr       error
	moduleDeleteErr error
	moduleErrors    map[string]error
	objectDeletes   []string
	moduleDeletes   []string
	objectTypeSeen  string
}

func (m *fakeAgent) DeleteObject(objectType, objectName string) error {
	m.objectTypeSeen = objectType
	m.objectDeletes = append(m.objectDeletes, objectName)
	return m.deleteErr
}

func (m *fakeAgent) DeleteModuleConfig(moduleType, configName string) error {
	m.moduleDeletes = append(m.moduleDeletes, moduleType+":"+configName)
	if m.moduleErrors != nil {
		return m.moduleErrors[moduleType]
	}
	return m.moduleDeleteErr
}

// Test_Objects_Retire_RetriesRefusedModuleDeletion verifies that a refused
// module deletion keeps retirement pending even when the object is absent.
func Test_Objects_Retire_RetriesRefusedModuleDeletion(t *testing.T) {
	agent := &fakeAgent{
		moduleDeleteErr: fmt.Errorf("referenced module: %w", cpconfig.ErrObjectLinked),
		deleteErr:       fmt.Errorf("absent object: %w", cpconfig.ErrNotFound),
	}
	objects := cpobject.NewObjects(agent, objectType)
	item := &fakeItem{}
	objects.Retire("cfg", item, "module")
	objects.Reclaim()
	require.True(t, objects.Pending("cfg"))
	require.Zero(t, item.freed)
	require.Empty(t, agent.objectDeletes)
	require.Len(t, agent.moduleDeletes, 2)

	agent.moduleDeleteErr = fmt.Errorf("absent module: %w", cpconfig.ErrNotFound)
	objects.Reclaim()
	require.False(t, objects.Pending("cfg"))
	require.Equal(t, 1, item.freed)
	require.Len(t, agent.objectDeletes, 1)
	objects.Reclaim()
	require.Len(t, agent.moduleDeletes, 3)
	require.Equal(t, 1, item.freed)
}

// Test_Objects_ParkOrFree_RetriesRefusedFree verifies that every failed free
// retains ownership until a later retry succeeds, and is then forgotten.
func Test_Objects_ParkOrFree_RetriesRefusedFree(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"referenced", cpconfig.ErrStillReferenced},
		{"other release failure", errors.New("release unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := cpobject.NewObjects(&fakeAgent{}, objectType)
			item := &fakeItem{freeErr: tc.err}
			objects.ParkOrFree(item)
			objects.Reclaim()
			require.Zero(t, item.freed)
			item.freeErr = nil
			objects.Reclaim()
			objects.Reclaim()
			require.Equal(t, 1, item.freed)
		})
	}
}

// Test_Objects_Retire_DeletesThenFrees verifies that a retirement deletes the
// object of its name and type, frees it, and deletes the named module config
// first when asked to.
func Test_Objects_Retire_DeletesThenFrees(t *testing.T) {
	agent := &fakeAgent{}
	objects := cpobject.NewObjects(agent, objectType)
	item := &fakeItem{}

	objects.Retire("cfg", item, "module")

	require.Equal(t, []string{"module:cfg"}, agent.moduleDeletes)
	require.Equal(t, []string{"cfg"}, agent.objectDeletes)
	require.Equal(t, objectType, agent.objectTypeSeen)
	require.Equal(t, 1, item.freed)
	require.False(t, objects.Pending("cfg"))
}

// Test_Objects_Retire_RetriesRefusedDeletion verifies that a refused object
// deletion keeps the retirement pending, without freeing, until Reclaim gets
// the deletion through.
func Test_Objects_Retire_RetriesRefusedDeletion(t *testing.T) {
	agent := &fakeAgent{deleteErr: fmt.Errorf("refused: %w", cpconfig.ErrObjectLinked)}
	objects := cpobject.NewObjects(agent, objectType)
	item := &fakeItem{}

	objects.Retire("cfg", item, "")
	require.True(t, objects.Pending("cfg"))
	require.Zero(t, item.freed)

	agent.deleteErr = nil
	objects.Reclaim()
	require.False(t, objects.Pending("cfg"))
	require.Equal(t, 1, item.freed)
}

// Test_Objects_Retire_MissingObjectCountsAsDeleted verifies that an object the
// configuration no longer carries is freed rather than retried forever.
func Test_Objects_Retire_MissingObjectCountsAsDeleted(t *testing.T) {
	agent := &fakeAgent{deleteErr: fmt.Errorf("gone: %w", cpconfig.ErrNotFound)}
	objects := cpobject.NewObjects(agent, objectType)
	item := &fakeItem{}

	objects.Retire("cfg", item, "")

	require.False(t, objects.Pending("cfg"))
	require.Equal(t, 1, item.freed)
}

// Test_Objects_Displace_DropsPendingRetirement verifies that displacing a
// pending retirement frees the displaced object and stops a later Reclaim
// from deleting the fresh object published under the same name.
func Test_Objects_Displace_DropsPendingRetirement(t *testing.T) {
	agent := &fakeAgent{deleteErr: fmt.Errorf("refused: %w", cpconfig.ErrObjectLinked)}
	objects := cpobject.NewObjects(agent, objectType)
	displaced := &fakeItem{}

	objects.Retire("cfg", displaced, "")
	require.True(t, objects.Pending("cfg"))

	objects.Displace("cfg")
	require.False(t, objects.Pending("cfg"))
	require.Equal(t, 1, displaced.freed)

	agent.deleteErr = nil
	deletesBefore := len(agent.objectDeletes)
	objects.Reclaim()
	require.Len(
		t, agent.objectDeletes, deletesBefore,
		"a displaced retirement must not delete the fresh object of its name",
	)
}

// Test_Objects_Retire_RemembersModuleDeletion verifies that an object retry
// never deletes a module whose deletion already completed.
func Test_Objects_Retire_RemembersModuleDeletion(t *testing.T) {
	cases := []struct {
		name        string
		moduleError error
	}{
		{name: "module deletion succeeds"},
		{name: "module is already absent", moduleError: fmt.Errorf("absent: %w", cpconfig.ErrNotFound)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := &fakeAgent{moduleDeleteErr: tc.moduleError, deleteErr: cpconfig.ErrObjectLinked}
			objects := cpobject.NewObjects(agent, objectType)
			item := &fakeItem{}
			objects.Retire("cfg", item, "module")
			require.True(t, objects.Pending("cfg"))
			agent.moduleDeleteErr = errors.New("replacement module must survive")
			agent.deleteErr = nil
			objects.Reclaim()
			require.False(t, objects.Pending("cfg"))
			require.Equal(t, []string{"module:cfg"}, agent.moduleDeletes)
			require.Equal(t, 1, item.freed)
		})
	}
}

// Test_Objects_Retire_CoalescesNames verifies that successful retirement of a
// replacement leaves no older name deletion to remove a later replacement.
func Test_Objects_Retire_CoalescesNames(t *testing.T) {
	agent := &fakeAgent{deleteErr: cpconfig.ErrObjectLinked}
	objects := cpobject.NewObjects(agent, objectType)
	first, second := &fakeItem{}, &fakeItem{}
	objects.Retire("cfg", first, "")
	agent.deleteErr = nil
	objects.Retire("cfg", second, "")
	require.False(t, objects.Pending("cfg"))
	require.Equal(t, 1, first.freed)
	require.Equal(t, 1, second.freed)
	objects.Reclaim()
	require.Len(t, agent.objectDeletes, 2)
}

// Test_Objects_Retire_PreservesPendingModules verifies that repeated names
// retain distinct unfinished module deletions and delete the object once.
func Test_Objects_Retire_PreservesPendingModules(t *testing.T) {
	cases := []struct {
		name        string
		moduleType  string
		wantModules []string
	}{
		{name: "untyped replacement keeps the pending module", wantModules: []string{"first:cfg"}},
		{name: "same module type is deleted once", moduleType: "first", wantModules: []string{"first:cfg"}},
		{
			name:        "distinct module types are both deleted",
			moduleType:  "second",
			wantModules: []string{"first:cfg", "second:cfg"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := &fakeAgent{moduleDeleteErr: cpconfig.ErrObjectLinked}
			objects := cpobject.NewObjects(agent, objectType)
			first, second := &fakeItem{freeErr: cpconfig.ErrObjectLinked}, &fakeItem{}
			objects.Retire("cfg", first, "first")
			objects.Retire("cfg", second, tc.moduleType)
			agent.moduleDeletes = nil
			agent.moduleDeleteErr = nil
			first.freeErr = nil
			objects.Reclaim()
			require.Equal(t, tc.wantModules, agent.moduleDeletes)
			require.Equal(t, []string{"cfg"}, agent.objectDeletes)
			require.Equal(t, 1, first.freed)
			require.Equal(t, 1, second.freed)
			require.False(t, objects.Pending("cfg"))
		})
	}
}

// Test_Objects_Reclaim_AttemptsEachFreeOnce verifies that a newly retired
// pinned handle waits until the next sweep before retrying its failed free.
func Test_Objects_Reclaim_AttemptsEachFreeOnce(t *testing.T) {
	agent := &fakeAgent{deleteErr: cpconfig.ErrObjectLinked}
	objects := cpobject.NewObjects(agent, objectType)
	item := &fakeItem{freeErr: cpconfig.ErrStillReferenced}
	objects.Retire("cfg", item, "")
	agent.deleteErr = nil
	objects.Reclaim()
	require.Equal(t, 1, item.attempts)
	item.freeErr = nil
	objects.Reclaim()
	require.Equal(t, 2, item.attempts)
	require.Equal(t, 1, item.freed)
}

// Test_Objects_ConcurrentIndependentNames verifies that concurrent tracker
// calls release each transferred handle exactly once without publishing.
func Test_Objects_ConcurrentIndependentNames(t *testing.T) {
	const count = 16
	agent := &fakeAgent{}
	objects := cpobject.NewObjects(agent, objectType)
	items := make([]fakeItem, count)
	var group errgroup.Group
	for idx := range count {
		group.Go(func() error {
			name := fmt.Sprintf("object-%d", idx)
			objects.Retire(name, &items[idx], "")
			objects.Reclaim()
			objects.Displace(name)
			if objects.Pending(name) {
				return fmt.Errorf("retirement %q remained pending", name)
			}
			return nil
		})
	}
	require.NoError(t, group.Wait())
	require.Len(t, agent.objectDeletes, count)
	for idx := range items {
		require.Equal(t, 1, items[idx].freed)
	}
}

// Test_Objects_Retire_RetainsPartialModuleProgress verifies that coalesced
// module deletions retry only stages that have not completed.
func Test_Objects_Retire_RetainsPartialModuleProgress(t *testing.T) {
	agent := &fakeAgent{moduleDeleteErr: cpconfig.ErrObjectLinked}
	objects := cpobject.NewObjects(agent, objectType)
	first, second := &fakeItem{}, &fakeItem{}
	objects.Retire("cfg", first, "first")
	objects.Retire("cfg", second, "second")
	agent.moduleDeletes = nil
	agent.moduleErrors = map[string]error{"second": cpconfig.ErrObjectLinked}
	objects.Reclaim()
	require.True(t, objects.Pending("cfg"))
	require.Empty(t, agent.objectDeletes)
	agent.moduleErrors["second"] = nil
	objects.Reclaim()
	require.Equal(t, []string{"first:cfg", "second:cfg", "second:cfg"}, agent.moduleDeletes)
	require.Equal(t, []string{"cfg"}, agent.objectDeletes)
	require.False(t, objects.Pending("cfg"))
	require.Equal(t, 1, first.freed)
	require.Equal(t, 1, second.freed)
}

// Test_Objects_NoOwnedHandle verifies that foreign objects can finish or
// cancel retirement without a handle to release.
func Test_Objects_NoOwnedHandle(t *testing.T) {
	cases := []struct {
		name        string
		finish      func(*cpobject.Objects)
		wantDeletes int
	}{
		{
			name:        "retry completes deletion",
			finish:      func(objects *cpobject.Objects) { objects.Reclaim() },
			wantDeletes: 2,
		},
		{
			name:        "replacement cancels deletion",
			finish:      func(objects *cpobject.Objects) { objects.Displace("cfg") },
			wantDeletes: 1,
		},
		{
			name:        "repeated retirement completes deletion",
			finish:      func(objects *cpobject.Objects) { objects.Retire("cfg", nil, "") },
			wantDeletes: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := &fakeAgent{deleteErr: cpconfig.ErrObjectLinked}
			objects := cpobject.NewObjects(agent, objectType)
			objects.Retire("cfg", nil, "module")
			require.True(t, objects.Pending("cfg"))
			agent.deleteErr = nil
			tc.finish(objects)
			objects.Reclaim()
			require.False(t, objects.Pending("cfg"))
			require.Len(t, agent.objectDeletes, tc.wantDeletes)
			require.Equal(t, []string{"module:cfg"}, agent.moduleDeletes)
		})
	}
}

// Test_Objects_ParkOrFree_NoOwnedHandle verifies that an absent handle needs
// no immediate or deferred release.
func Test_Objects_ParkOrFree_NoOwnedHandle(t *testing.T) {
	objects := cpobject.NewObjects(&fakeAgent{}, objectType)
	objects.ParkOrFree(nil)
	objects.Reclaim()
}

// Test_Objects_Retire_IndependentModuleProgress verifies that a refused
// module deletion does not hold up another module type of the same name.
func Test_Objects_Retire_IndependentModuleProgress(t *testing.T) {
	cases := []struct {
		name        string
		secondError error
	}{
		{name: "later module deletion succeeds"},
		{name: "later module is absent", secondError: fmt.Errorf("absent: %w", cpconfig.ErrNotFound)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := &fakeAgent{moduleErrors: map[string]error{"first": cpconfig.ErrObjectLinked, "second": tc.secondError}}
			objects := cpobject.NewObjects(agent, objectType)
			first, second := &fakeItem{}, &fakeItem{}
			objects.Retire("cfg", first, "first")
			agent.moduleDeletes = nil
			objects.Retire("cfg", second, "second")
			require.Equal(t, []string{"first:cfg", "second:cfg"}, agent.moduleDeletes)
			require.True(t, objects.Pending("cfg"))
			require.Empty(t, agent.objectDeletes)
			agent.moduleErrors["first"] = nil
			agent.moduleDeletes = nil
			objects.Reclaim()
			require.Equal(t, []string{"first:cfg"}, agent.moduleDeletes)
			require.Equal(t, []string{"cfg"}, agent.objectDeletes)
			require.False(t, objects.Pending("cfg"))
			require.Equal(t, 1, first.freed)
			require.Equal(t, 1, second.freed)
		})
	}
}
