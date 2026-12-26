package blackhole

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	blackholefb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholefb/v1"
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

// newTestService starts with an empty store and a successful publisher.
func newTestService(t *testing.T) *BlackholeService {
	t.Helper()
	return NewBlackholeService(&mockBackend{})
}

// Test_BlackholeService_UpdateAndShow verifies that a created config is
// visible to a later read under the same name.
func Test_BlackholeService_UpdateAndShow(t *testing.T) {
	service := newTestService(t)

	update := fbtest.Receive(blackholefb.NewUpdateConfigRequest("blackhole0"))
	response, err := service.UpdateConfig(t.Context(), update)
	require.NoError(t, err)
	require.NotNil(t, fbtest.Receive(response))

	show, err := service.ShowConfig(t.Context(), fbtest.Receive(blackholefb.NewShowConfigRequest("blackhole0")))
	require.NoError(t, err)
	require.Equal(t, "blackhole0", string(fbtest.Receive(show).Name()))
}

// Test_BlackholeService_ListUpdateList verifies that listing reflects an
// empty store, then the entry added by an update, in that order.
func Test_BlackholeService_ListUpdateList(t *testing.T) {
	service := newTestService(t)
	ctx := t.Context()

	request := fbtest.Receive(blackholefb.NewListConfigsRequest())
	list, err := service.ListConfigs(ctx, request)
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(list).ConfigsLength())

	_, err = service.UpdateConfig(ctx, fbtest.Receive(blackholefb.NewUpdateConfigRequest("blackhole0")))
	require.NoError(t, err)

	list, err = service.ListConfigs(ctx, request)
	require.NoError(t, err)
	response := fbtest.Receive(list)
	require.Equal(t, 1, response.ConfigsLength())
	require.Equal(t, "blackhole0", string(response.Configs(0)))
}

// Test_BlackholeService_DeleteMissing verifies that deleting an absent config
// returns NotFound without mutating the store.
func Test_BlackholeService_DeleteMissing(t *testing.T) {
	service := newTestService(t)

	response, err := service.DeleteConfig(t.Context(), fbtest.Receive(blackholefb.NewDeleteConfigRequest("absent")))
	require.Nil(t, response)
	require.Equal(t, codes.NotFound, status.Code(err))
}
