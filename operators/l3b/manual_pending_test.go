package l3boperator

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_Process_ManualPending verifies that a manual owner cannot accept a
// new snapshot while a mutation from the automatic owner can still commit.
func Test_Process_ManualPending(t *testing.T) {
	for _, operation := range []string{"create", "delete", "cancel before delete RPC"} {
		t.Run(operation, func(t *testing.T) { checkManualPending(t, operation) })
	}
}

func checkManualPending(t *testing.T, operation string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "services.yaml")
	publish := func(version uint64, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path+".source", []byte(body), 0600))
		require.NoError(t, PublishServicesSnapshot(path, path+".source", version-1, version, sha256.Sum256([]byte(body))))
	}
	publish(1, "version: 1\nparents: []\nservices: []\nbinding_order: {}\nmodules: {}\nvirtual_services: {}\n")
	first := &process{config: &Config{Owner: 1, Services: path, ManageInventory: true, ManageParents: true}}
	lock, err := first.claim()
	require.NoError(t, err)
	_, stamp, err := first.config.snapshot()
	require.NoError(t, err)
	require.NoError(t, first.accept(stamp))
	if operation == "create" {
		require.NoError(t, first.stageCreation(&pendingCreation{Kind: pb.Kind_KIND_MODULE_CONFIG, Name: "module", Incarnation: sha256.New().Sum(nil)}))
	} else {
		first.state.Modules["module"] = []byte("module")
		pending := &pendingDeletion{Kind: pb.Kind_KIND_MODULE_CONFIG, Name: "module", Incarnation: []byte("module"), Token: []byte("prior")}
		if operation == "delete" {
			require.NoError(t, first.stageDeletion(pending))
		} else {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			version := &pb.AcceptedVersion{Incarnation: pending.Incarnation, Token: pending.Token}
			// A nil client makes any attempted RPC fail the test.
			err := first.deleteOwned(ctx, pending.Kind, pending.Name, version, func() bool {
				require.NotNil(t, first.state.DeletePending)
				cancel()
				return true
			})
			require.ErrorIs(t, err, errIncomplete)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.Nil(t, first.state.DeletePending)
		}
	}
	require.NoError(t, lock.Close())
	require.NoError(t, first.witnessFile.Close())
	publish(2, "version: 2\nservices: [{vip: 192.0.2.7, module: module, virtual_services: [vs]}]\n")
	next := &process{config: &Config{Owner: 2, Services: path,
		Managed:  map[string]string{"192.0.2.7": "module"},
		Bindings: map[string]BindingIdentity{"192.0.2.7": {Module: "6d6f64756c65", Services: map[string]string{"vs": "7673"}}},
	}}
	lock, err = next.claim()
	require.NoError(t, err)
	defer lock.Close()
	defer next.witnessFile.Close()
	_, stamp, err = next.config.snapshot()
	require.NoError(t, err)
	if operation == "cancel before delete RPC" {
		require.Nil(t, next.state.DeletePending)
		require.Equal(t, []byte("module"), next.state.Modules["module"])
		require.NoError(t, next.accept(stamp))
		return
	}
	require.ErrorIs(t, next.accept(stamp), errIncomplete)
	require.Equal(t, first.state.DeletePending, next.state.DeletePending)
	require.Equal(t, first.state.CreatePending, next.state.CreatePending)
	require.EqualValues(t, 1, next.state.Version)
}
