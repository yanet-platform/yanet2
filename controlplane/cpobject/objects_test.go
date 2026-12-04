package cpobject_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/cpobject"
)

const objectType = "test_object"

// fakeItem counts completed frees and can refuse release with an injected error.
type fakeItem struct {
	freeErr error
	freed   int
}

func (m *fakeItem) Free() error {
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
	return m.moduleDeleteErr
}

// Test_Objects_Retire_RetriesRefusedModuleDeletion verifies that a refused
// module deletion keeps retirement pending even when the object is absent.
func Test_Objects_Retire_RetriesRefusedModuleDeletion(t *testing.T) {
	agent := &fakeAgent{
		moduleDeleteErr: fmt.Errorf("referenced module: %w", cerrors.Busy),
		deleteErr:       fmt.Errorf("absent object: %w", cerrors.NotFound),
	}
	objects := cpobject.NewObjects(agent, objectType)
	item := &fakeItem{}
	objects.Retire("cfg", item, "module")
	objects.Reclaim()
	require.True(t, objects.Pending("cfg"))
	require.Zero(t, item.freed)
	require.Empty(t, agent.objectDeletes)
	require.Len(t, agent.moduleDeletes, 2)

	agent.moduleDeleteErr = fmt.Errorf("absent module: %w", cerrors.NotFound)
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
		{"referenced", cerrors.ErrStillReferenced},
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

	assert.Equal(t, []string{"module:cfg"}, agent.moduleDeletes)
	assert.Equal(t, []string{"cfg"}, agent.objectDeletes)
	assert.Equal(t, objectType, agent.objectTypeSeen)
	assert.Equal(t, 1, item.freed)
	assert.False(t, objects.Pending("cfg"))
}

// Test_Objects_Retire_RetriesRefusedDeletion verifies that a refused object
// deletion keeps the retirement pending, without freeing, until Reclaim gets
// the deletion through.
func Test_Objects_Retire_RetriesRefusedDeletion(t *testing.T) {
	agent := &fakeAgent{deleteErr: fmt.Errorf("refused: %w", cerrors.Busy)}
	objects := cpobject.NewObjects(agent, objectType)
	item := &fakeItem{}

	objects.Retire("cfg", item, "")
	require.True(t, objects.Pending("cfg"))
	require.Zero(t, item.freed)

	agent.deleteErr = nil
	objects.Reclaim()
	assert.False(t, objects.Pending("cfg"))
	assert.Equal(t, 1, item.freed)
}

// Test_Objects_Retire_MissingObjectCountsAsDeleted verifies that an object the
// configuration no longer carries is freed rather than retried forever.
func Test_Objects_Retire_MissingObjectCountsAsDeleted(t *testing.T) {
	agent := &fakeAgent{deleteErr: fmt.Errorf("gone: %w", cerrors.NotFound)}
	objects := cpobject.NewObjects(agent, objectType)
	item := &fakeItem{}

	objects.Retire("cfg", item, "")

	assert.False(t, objects.Pending("cfg"))
	assert.Equal(t, 1, item.freed)
}

// Test_Objects_Displace_DropsPendingRetirement verifies that displacing a
// pending retirement frees the displaced object and stops a later Reclaim
// from deleting the fresh object published under the same name.
func Test_Objects_Displace_DropsPendingRetirement(t *testing.T) {
	agent := &fakeAgent{deleteErr: fmt.Errorf("refused: %w", cerrors.Busy)}
	objects := cpobject.NewObjects(agent, objectType)
	displaced := &fakeItem{}

	objects.Retire("cfg", displaced, "")
	require.True(t, objects.Pending("cfg"))

	objects.Displace("cfg")
	assert.False(t, objects.Pending("cfg"))
	assert.Equal(t, 1, displaced.freed)

	agent.deleteErr = nil
	deletesBefore := len(agent.objectDeletes)
	objects.Reclaim()
	assert.Len(t, agent.objectDeletes, deletesBefore,
		"a displaced retirement must not delete the fresh object of its name")
}
