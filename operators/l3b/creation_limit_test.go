//go:build linux && (amd64 || arm64)

package l3boperator

import (
	"bytes"
	"context"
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
)

// Test_Process_CreationLimit checks the last byte of a pending creation and a lost reply across restart.
func Test_Process_CreationLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	require.NoError(t, publishInventory(t, path, 0, 1, "parent"))
	config := &Config{Owner: 9, Services: path, ManageParents: true, Timeout: 10 * time.Second}
	planned := bytes.Repeat([]byte{7}, 32)
	client := &parentClient{parentRemovalClient: &parentRemovalClient{t: t, version: &pb.AcceptedVersion{Incarnation: planned, Token: []byte("owned-token")}}}
	client.fault = "creation response lost"
	_, stamp, err := config.snapshot()
	require.NoError(t, err)
	seed := &process{config: config}
	lock, err := seed.claim()
	require.NoError(t, err)
	seed.state.Version, seed.state.Digest = stamp.version, stamp.digest
	worst := seed.state
	worst.Owner = math.MaxUint64
	for idx := range worst.Previous {
		worst.Previous[idx] = 255
	}
	worst.CreatePending = &pendingCreation{Kind: pb.Kind_KIND_SERVICE, Name: "parent", Incarnation: planned}
	worst.Modules = map[string][]byte{"": {1}}
	body, err := json.Marshal(worst)
	require.NoError(t, err)
	length := (4 << 20) - sha256.Size - len(body)
	for _, extra := range []int{1, 0} {
		seed.state.Modules = map[string][]byte{strings.Repeat("a", length+extra): {1}}
		require.NoError(t, seed.saveCheckpoint())
		require.NoError(t, seed.witnessFile.Close())
		require.NoError(t, lock.Close())
		config.Owner++
		err := RunInventoryFixture(t.Context(), config, client)
		if extra == 0 {
			require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
			require.True(t, client.exists)
			break
		}
		require.ErrorIs(t, err, errCheckpointFull)
		require.False(t, client.exists)
		config.Owner++
		seed = &process{config: config}
		lock, err = seed.claim()
		require.NoError(t, err)
		require.Nil(t, seed.state.CreatePending)
	}
	config.Owner++
	require.NoError(t, RunInventoryFixture(context.Background(), config, client))
	var saved checkpoint
	require.NoError(t, json.Unmarshal(inventoryBytes(t, path+".state")[sha256.Size:], &saved))
	require.Nil(t, saved.CreatePending)
	require.Equal(t, planned, saved.Parents["parent"])
}
