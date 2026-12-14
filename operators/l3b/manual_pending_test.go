package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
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
		require.NoError(t, op.PublishServicesSnapshot(path, path+".source", version-1, version, sha256.Sum256([]byte(body))))
	}
	publish(1, "version: 1\nparents: []\nservices: []\nbinding_order: {}\nmodules: {}\nvirtual_services: {}\n")
	first := op.ProcessFixture{Config: &op.Config{Owner: 1, Services: path, ManageInventory: true, ManageParents: true}}.New()
	lock, err := first.Claim()
	require.NoError(t, err)
	_, stamp, err := first.Snapshot()
	require.NoError(t, err)
	require.NoError(t, first.Accept(stamp))
	if operation == "create" {
		require.NoError(t, first.StageCreation(&op.PendingCreation{Kind: pb.Kind_KIND_MODULE_CONFIG, Name: "module", Incarnation: sha256.New().Sum(nil)}))
	} else {
		first.Checkpoint().Modules["module"] = []byte("module")
		pending := &op.PendingDeletion{Kind: pb.Kind_KIND_MODULE_CONFIG, Name: "module", Incarnation: []byte("module"), Token: []byte("prior")}
		if operation == "delete" {
			require.NoError(t, first.StageDeletion(pending))
		} else {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			version := &pb.AcceptedVersion{Incarnation: pending.Incarnation, Token: pending.Token}
			// A nil client makes any attempted RPC fail the test.
			err := first.DeleteOwned(ctx, pending.Kind, pending.Name, version, func() bool {
				require.NotNil(t, first.Checkpoint().DeletePending)
				cancel()
				return true
			})
			require.ErrorIs(t, err, op.ErrIncomplete)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.Nil(t, first.Checkpoint().DeletePending)
		}
	}
	require.NoError(t, lock.Close())
	require.NoError(t, first.CloseWitness())
	publish(2, "version: 2\nservices: [{vip: 192.0.2.7, module: module, virtual_services: [vs]}]\n")
	next := op.ProcessFixture{Config: &op.Config{Owner: 2, Services: path,
		Managed:  map[string]string{"192.0.2.7": "module"},
		Bindings: map[string]op.BindingIdentity{"192.0.2.7": {Module: "6d6f64756c65", Services: map[string]string{"vs": "7673"}}},
	}}.New()
	lock, err = next.Claim()
	require.NoError(t, err)
	defer lock.Close()
	defer next.CloseWitness()
	_, stamp, err = next.Snapshot()
	require.NoError(t, err)
	if operation == "cancel before delete RPC" {
		require.Nil(t, next.Checkpoint().DeletePending)
		require.Equal(t, []byte("module"), next.Checkpoint().Modules["module"])
		require.NoError(t, next.Accept(stamp))
		return
	}
	require.ErrorIs(t, next.Accept(stamp), op.ErrIncomplete)
	require.Equal(t, first.Checkpoint().DeletePending, next.Checkpoint().DeletePending)
	require.Equal(t, first.Checkpoint().CreatePending, next.Checkpoint().CreatePending)
	require.EqualValues(t, 1, next.Checkpoint().Version)
}
