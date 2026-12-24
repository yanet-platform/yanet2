//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math"
	"os"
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
	seed := op.NewProcess(config, nil)
	release, err := seed.Claim()
	require.NoError(t, err)
	seed.Checkpoint().Version, seed.Checkpoint().Digest = stamp.Version(), stamp.Digest()
	worst := *seed.Checkpoint()
	worst.Owner = math.MaxUint64
	for idx := range worst.Previous {
		worst.Previous[idx] = 255
	}
	worst.CreatePending = &op.PendingCreation{Kind: pb.Kind_KIND_SERVICE, Name: "parent", Incarnation: planned}
	worst.Modules = map[string][]byte{"": {}}
	body, err := json.Marshal(worst)
	require.NoError(t, err)
	length := (4 << 20) - sha256.Size - len(body)
	// Base64 fills whole four-byte groups; the name fills the remaining bytes.
	padding := make([]byte, (length/4-1)*3)
	state := seed.Checkpoint()
	state.CreatePending = &op.PendingCreation{Kind: pb.Kind_KIND_SERVICE, Name: strings.Repeat("s", 255), Incarnation: planned}
	require.NoError(t, seed.SaveCheckpoint())
	state.CreatePending = nil
	old := inventoryBytes(t, path+".state")
	name := strings.Repeat("a", 80)
	state.Modules = map[string][]byte{name: {1}}
	require.ErrorIs(t, seed.SaveCheckpoint(), op.ErrIncomplete)
	require.Equal(t, old, inventoryBytes(t, path+".state"))
	delete(state.Modules, name)
	state.CreatePending = &op.PendingCreation{Kind: pb.Kind_KIND_MODULE_CONFIG, Name: name, Incarnation: planned}
	require.ErrorIs(t, seed.SaveCheckpoint(), op.ErrIncomplete)
	require.Equal(t, old, inventoryBytes(t, path+".state"))
	state.CreatePending = nil
	state.DeletePending = &op.PendingDeletion{Kind: pb.Kind_KIND_MODULE_CONFIG, Name: name, Incarnation: planned}
	require.ErrorIs(t, seed.SaveCheckpoint(), op.ErrIncomplete)
	require.Equal(t, old, inventoryBytes(t, path+".state"))

	restart := *config
	restart.Owner++
	restart.Services = filepath.Join(t.TempDir(), "services.yaml")
	copy(state.Previous[:], old[:sha256.Size])
	body, err = json.Marshal(state)
	require.NoError(t, err)
	digest := sha256.Sum256(body)
	require.NoError(t, os.WriteFile(restart.Services+".state", append(digest[:], body...), 0600))
	require.NoError(t, os.WriteFile(restart.Services+".owner", nil, 0600))
	require.NoError(t, os.WriteFile(restart.Services+".lock", old[:sha256.Size], 0600))
	_, err = op.NewProcess(&restart, nil).Claim()
	require.ErrorIs(t, err, op.ErrIncomplete)
	require.Equal(t, old[:sha256.Size], inventoryBytes(t, restart.Services+".lock"))
	state.DeletePending = nil

	for _, extra := range []int{1, 0} {
		seed.Checkpoint().Modules = map[string][]byte{strings.Repeat("a", 4+length%4+extra): padding}
		require.NoError(t, seed.SaveCheckpoint())
		require.NoError(t, release())
		config.Owner++
		err := runInventoryFixture(t.Context(), config, client)
		if extra == 0 {
			require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
			require.True(t, client.exists)
			break
		}
		require.ErrorIs(t, err, op.ErrCheckpointFull)
		require.False(t, client.exists)
		config.Owner++
		seed = op.NewProcess(config, nil)
		release, err = seed.Claim()
		require.NoError(t, err)
		require.Nil(t, seed.Checkpoint().CreatePending)
	}
	config.Owner++
	require.NoError(t, runInventoryFixture(t.Context(), config, client))
	var saved op.Checkpoint
	require.NoError(t, json.Unmarshal(inventoryBytes(t, path+".state")[sha256.Size:], &saved))
	require.Nil(t, saved.CreatePending)
	require.Equal(t, planned, saved.Parents["parent"])
}
