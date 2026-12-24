package l3boperator_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

func publishInventory(t *testing.T, path string, previous, version uint64, parents string) error {
	t.Helper()
	if parents != "" {
		parents = "{name: " + parents + ", policy_ref: {source: test, key: allow}}"
	}
	body := fmt.Appendf(nil, "version: %d\nparents: [%s]\nservices: []\n", version, parents)
	source := path + ".source"
	require.NoError(t, os.WriteFile(source, body, 0600))
	return op.PublishServicesSnapshot(path, source, previous, version, sha256.Sum256(body))
}

func inventoryBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// TestAdapterReplay rejects changed predecessors and equivalent YAML with different bytes.
func TestAdapterReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	require.NoError(t, publishInventory(t, path, 0, 3, ""))
	require.NoError(t, publishInventory(t, path, 3, 9, "parent"))
	original, err := os.Stat(path)
	require.NoError(t, err)
	data := inventoryBytes(t, path)
	require.Error(t, publishInventory(t, path, 4, 9, "parent"))
	require.Error(t, publishInventory(t, path, 3, 9, " parent "))
	require.Error(t, publishInventory(t, path, 3, 10, ""))
	require.NoError(t, publishInventory(t, path, 3, 9, "parent"))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(original, after))
	require.Equal(t, data, inventoryBytes(t, path))
	require.NoError(t, publishInventory(t, path, 9, 10, ""))
	require.Error(t, publishInventory(t, path, 3, 9, "parent"))
}

// TestAdapterRecovery checks the parent RPC boundary across successive operator runs.
func TestAdapterRecovery(t *testing.T) {
	for _, scenario := range []string{
		"snapshot rollback", "missing snapshot", "missing lock", "missing state", "missing owner", "damaged state",
		"valid old state", "rolled back pair", "lost owner and state", "lost snapshot bootstrap", "replaced lock",
	} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "services.yaml")
				client := &parentClient{parentRemovalClient: &parentRemovalClient{t: t, version: &pb.AcceptedVersion{Incarnation: bytes.Repeat([]byte{1}, 32), Token: []byte("owned-token")}}}
				run := func(owner uint64) error {
					t.Helper()
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
					defer cancel()
					operator := op.NewProcess(&op.Config{
						Services: path, Owner: owner, ManageParents: true, Timeout: time.Second, Interval: 10 * time.Millisecond,
					}, client)
					return operator.Run(ctx)
				}
				require.NoError(t, publishInventory(t, path, 0, 3, ""))
				oldSnapshot := inventoryBytes(t, path)
				require.NoError(t, publishInventory(t, path, 3, 5, "parent"))
				require.NoError(t, run(7))
				require.True(t, client.exists)
				oldState := inventoryBytes(t, path+".state")
				require.NoError(t, publishInventory(t, path, 5, 7, ""))
				exclusion := inventoryBytes(t, path)
				require.NoError(t, publishInventory(t, path, 7, 9, "parent"))
				before := client.reads.Load()
				require.NoError(t, run(8))
				require.Greater(t, client.reads.Load(), before)
				require.Error(t, run(8))
				before = client.reads.Load()
				switch scenario {
				case "snapshot rollback":
					require.NoError(t, os.WriteFile(path, oldSnapshot, 0600))
				case "rolled back pair":
					require.NoError(t, os.WriteFile(path, exclusion, 0600))
					require.NoError(t, os.WriteFile(path+".state", oldState, 0600))
					_ = run(9)
					require.Zero(t, client.deletes, "stale exclusion removed a parent required by the latest snapshot")
					require.True(t, client.exists)
					return
				case "missing snapshot":
					require.NoError(t, os.Remove(path))
				case "missing lock":
					require.NoError(t, os.Remove(path+".lock"))
				case "missing state":
					require.NoError(t, os.Remove(path+".state"))
				case "missing owner":
					require.NoError(t, os.Remove(path+".owner"))
				case "damaged state":
					damaged := inventoryBytes(t, path+".state")
					damaged[0] ^= 1
					require.NoError(t, os.WriteFile(path+".state", damaged, 0600))
				case "valid old state", "lost owner and state":
					if scenario == "valid old state" {
						require.NoError(t, os.WriteFile(path+".state", oldState, 0600))
					} else {
						require.NoError(t, os.Remove(path+".state"))
						require.NoError(t, os.Remove(path+".owner"))
					}
					err := run(8)
					require.Equal(t, before, client.reads.Load(), "a previously consumed owner issued a parent RPC: %v", err)
					require.Error(t, err)
					return
				case "lost snapshot bootstrap":
					require.NoError(t, os.Remove(path))
					require.Error(t, publishInventory(t, path, 9, 10, ""))
					require.Error(t, publishInventory(t, path, 0, 3, ""), "loss is not a new deployment")
					return
				case "replaced lock":
					reader, err := os.Open(path + ".lock")
					require.NoError(t, err)
					defer reader.Close()
					require.NoError(t, unix.Flock(int(reader.Fd()), unix.LOCK_SH))
					require.NoError(t, os.Remove(path+".lock"))
					require.Error(t, publishInventory(t, path, 9, 10, ""), "another inode must not bypass a pending reader")
					return
				}
				err := run(9)
				if scenario != "snapshot rollback" && scenario != "missing snapshot" && scenario != "missing lock" {
					require.Error(t, err)
				}
				require.Equal(t, before, client.reads.Load())
				require.Zero(t, client.deletes)
				require.True(t, client.exists)
			})
		})
	}
}
