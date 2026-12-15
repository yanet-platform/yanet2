//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Process_CreationLimit checks the last byte of a pending creation and a lost reply across restart.
func Test_Process_CreationLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	require.NoError(t, publishInventory(t, path, 0, 1, "parent"))
	config := &op.Config{Owner: 9, Services: path, ManageParents: true, Timeout: 10 * time.Second}
	planned := bytes.Repeat([]byte{7}, 32)
	client := &parentClient{parentRemovalClient: &parentRemovalClient{t: t, version: &pb.AcceptedVersion{Incarnation: planned, Token: []byte("owned-token")}}}
	client.fault = "creation response lost"
	_, stamp, err := config.Snapshot()
	require.NoError(t, err)
	seed := op.ProcessFixture{Config: config}.New()
	lock, err := seed.Claim()
	require.NoError(t, err)
	seed.Checkpoint().Version, seed.Checkpoint().Digest = stamp.Version(), stamp.Digest()
	worst := *seed.Checkpoint()
	worst.Owner = math.MaxUint64
	for idx := range worst.Previous {
		worst.Previous[idx] = 255
	}
	worst.CreatePending = &op.PendingCreation{Kind: pb.Kind_KIND_SERVICE, Name: "parent", Incarnation: planned}
	worst.Modules = map[string][]byte{"": {1}}
	body, err := json.Marshal(worst)
	require.NoError(t, err)
	length := (4 << 20) - sha256.Size - len(body)
	for _, extra := range []int{1, 0} {
		seed.Checkpoint().Modules = map[string][]byte{strings.Repeat("a", length+extra): {1}}
		require.NoError(t, seed.SaveCheckpoint())
		require.NoError(t, seed.CloseWitness())
		require.NoError(t, lock.Close())
		config.Owner++
		err := RunInventoryFixture(t.Context(), config, client)
		if extra == 0 {
			require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
			require.True(t, client.exists)
			break
		}
		require.ErrorIs(t, err, op.ErrCheckpointFull)
		require.False(t, client.exists)
		config.Owner++
		seed = op.ProcessFixture{Config: config}.New()
		lock, err = seed.Claim()
		require.NoError(t, err)
		require.Nil(t, seed.Checkpoint().CreatePending)
	}
	config.Owner++
	require.NoError(t, RunInventoryFixture(t.Context(), config, client))
	var saved op.Checkpoint
	require.NoError(t, json.Unmarshal(inventoryBytes(t, path+".state")[sha256.Size:], &saved))
	require.Nil(t, saved.CreatePending)
	require.Equal(t, planned, saved.Parents["parent"])
}
