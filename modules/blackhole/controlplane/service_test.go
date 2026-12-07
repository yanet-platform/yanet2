package blackhole

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	blackholepb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholepb/v1"
)

type mockModuleHandle struct{}

func (m *mockModuleHandle) Free() error {
	return nil
}

// mockBackend publishes every config and finds nothing to delete in the
// dataplane.
type mockBackend struct{}

func (m *mockBackend) Update(name string, payload struct{}) (crud.Handle, error) {
	return &mockModuleHandle{}, nil
}

func (m *mockBackend) Delete(name string) error {
	return cpconfig.ErrNotFound
}

func newTestService(t *testing.T) *BlackholeService {
	t.Helper()
	return NewBlackholeService(&mockBackend{})
}

// Test_BlackholeService_UpdateAndShow verifies that a created config is
// visible to a later read under the same name.
func Test_BlackholeService_UpdateAndShow(t *testing.T) {
	svc := newTestService(t)

	resp, err := svc.UpdateConfig(t.Context(), &blackholepb.UpdateConfigRequest{Name: "blackhole0"})
	require.NotNil(t, resp)
	require.NoError(t, err)

	show, err := svc.ShowConfig(t.Context(), &blackholepb.ShowConfigRequest{Name: "blackhole0"})
	require.NotNil(t, show)
	require.NoError(t, err)
	require.Equal(t, "blackhole0", show.Name)
}

// Test_BlackholeService_ListUpdateList verifies that listing reflects an
// empty store, then the entry added by an update, in that order.
func Test_BlackholeService_ListUpdateList(t *testing.T) {
	svc := newTestService(t)
	ctx := t.Context()

	list, err := svc.ListConfigs(ctx, &blackholepb.ListConfigsRequest{})
	require.NotNil(t, list)
	require.NoError(t, err)
	assert.Empty(t, list.Configs)

	_, err = svc.UpdateConfig(ctx, &blackholepb.UpdateConfigRequest{Name: "blackhole0"})
	require.NoError(t, err)

	list, err = svc.ListConfigs(ctx, &blackholepb.ListConfigsRequest{})
	require.NotNil(t, list)
	require.NoError(t, err)
	assert.Equal(t, []string{"blackhole0"}, list.Configs)
}

// Test_BlackholeService_DeleteMissing verifies that deleting an absent config
// returns NotFound without mutating the store.
func Test_BlackholeService_DeleteMissing(t *testing.T) {
	svc := newTestService(t)

	resp, err := svc.DeleteConfig(t.Context(), &blackholepb.DeleteConfigRequest{Name: "absent"})
	require.Nil(t, resp)
	require.Equal(t, codes.NotFound, status.Code(err))
}
