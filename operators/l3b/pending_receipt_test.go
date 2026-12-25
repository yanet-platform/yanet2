package l3boperator_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// TestAdapterSelectedHeaderRollback preserves the committed version when only the selected checksum rolls back with YAML.
func TestAdapterSelectedHeaderRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	require.NoError(t, publishInventory(t, path, 0, 3, ""))
	old, prior := inventoryBytes(t, path), inventoryBytes(t, path+".lock")
	require.NoError(t, publishInventory(t, path, 3, 9, "parent"))
	mixed := inventoryBytes(t, path+".lock")
	const readyOffset = sha256.Size + 8 + sha256.Size
	copy(mixed[readyOffset+1:], prior[readyOffset+1:])
	require.NoError(t, os.WriteFile(path+".lock", mixed, 0600))
	require.NoError(t, os.WriteFile(path, old, 0600))
	require.Error(t, publishInventory(t, path, 0, 3, ""))
	require.Equal(t, mixed, inventoryBytes(t, path+".lock"))
}

// Test_Adapter_PendingRollback verifies that recovery accepts only the
// header selected before the ready byte was cleared, even after YAML rollback.
func Test_Adapter_PendingRollback(t *testing.T) {
	for _, count := range []int{0, 7, 8, 17, 39, 40} {
		t.Run(fmt.Sprintf("%d bytes written", count), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			lock := path + ".lock"
			read := func(name string) []byte {
				t.Helper()
				data, err := os.ReadFile(name)
				require.NoError(t, err)
				return data
			}
			publish := func(previous, version uint64, body []byte) error {
				t.Helper()
				require.NoError(t, os.WriteFile(path+".source", body, 0600))
				return op.PublishServicesSnapshot(path, path+".source", previous, version, sha256.Sum256(body))
			}
			old := []byte("version: 3\nparents: [{name: parent, policy_ref: {source: test, key: allow}}]\nservices: []\n")
			next := []byte("version: 265\nparents: []\nservices: []\n")
			require.NoError(t, publish(0, 3, old))
			oldFile, prior := read(path), read(lock)
			require.NoError(t, publish(3, 265, next))
			newFile, committed := read(path), read(lock)
			require.Contains(t, []int{73, 105}, len(committed))
			require.Equal(t, byte(1), committed[72])
			if len(committed) == 105 {
				header, _, ok := bytes.Cut(newFile, []byte("\n"))
				require.True(t, ok)
				expected := sha256.Sum256(header)
				require.Equal(t, expected[:], committed[73:])
			}
			// Reconstruct each possible prefix with the old suffix still on disk.
			partial := bytes.Clone(committed)
			partial[72] = 0
			copy(partial[32+count:72], prior[32+count:72])
			require.NoError(t, os.WriteFile(lock, partial, 0600))
			reject := func(file []byte, previous, version uint64, body []byte) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, file, 0600))
				require.Error(t, publish(previous, version, body))
				require.Equal(t, file, read(path))
				require.Equal(t, partial, read(lock))
			}
			reject(oldFile, 0, 3, old)
			// Both alternatives have a valid header and independent source digest.
			other := append(bytes.Clone(next), '\n')
			frame := func(previous uint64, body []byte) []byte {
				return fmt.Appendf(nil, "# l3b %d 265 %x\n%s", previous, sha256.Sum256(body), body)
			}
			reject(frame(3, other), 3, 265, other)
			reject(frame(4, next), 4, 265, next)
			reject(newFile, 265, 266, []byte("version: 266\nparents: []\nservices: []\n"))
			require.NoError(t, publish(3, 265, next))
			require.Equal(t, committed, read(lock))
			require.Equal(t, newFile, read(path))
			require.NoError(t, publish(3, 265, next))
			require.Error(t, publish(0, 3, old))
			require.Equal(t, committed, read(lock))
		})
	}
}
