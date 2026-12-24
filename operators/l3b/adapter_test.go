package l3boperator_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Config_SharedModule verifies that readmission has an explicit order
// even when the operator does not own the inventory.
func Test_Config_SharedModule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	config := op.Config{
		Services: path,
		Managed:  map[string]string{"192.0.2.1": "m", "192.0.2.2": "m"},
		Bindings: map[string]op.BindingIdentity{
			"192.0.2.1": {Module: "01", Services: map[string]string{"a": "02"}},
			"192.0.2.2": {Module: "01", Services: map[string]string{"b": "03"}},
		},
	}
	for idx, order := range []string{"", "binding_order: {m: [b, a]}\n"} {
		body := fmt.Appendf(nil, `version: %d
services:
  - {vip: 192.0.2.1, module: m, virtual_services: [a]}
  - {vip: 192.0.2.2, module: m, virtual_services: [b]}
%s`, idx+1, order)
		require.NoError(t, os.WriteFile(path+".source", body, 0600))
		require.NoError(t, op.PublishServicesSnapshot(path, path+".source", uint64(idx), uint64(idx+1), sha256.Sum256(body)))
		snapshot, _, err := config.Snapshot()
		if order == "" {
			require.ErrorIs(t, err, op.ErrIncomplete)
			require.Nil(t, snapshot)
		} else {
			require.NoError(t, err)
			require.Equal(t, []string{"b", "a"}, snapshot.Services[0].BindingOrder)
		}
	}
}

// TestPublishServicesSnapshot races two writers with the same predecessor.
func TestPublishServicesSnapshot(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "services.yaml")
	config := op.Config{Services: path, ManageParents: true}
	file := func(name string, data []byte) string {
		t.Helper()
		name = filepath.Join(directory, name)
		require.NoError(t, os.WriteFile(name, data, 0600))
		return name
	}
	info := func(path string) os.FileInfo {
		t.Helper()
		result, err := os.Stat(path)
		require.NoError(t, err)
		return result
	}
	first := []byte("version: 1\nparents: [{name: a, policy_ref: {source: test, key: allow}}]\nservices: []\n")
	digest := sha256.Sum256(first)
	source := file("source", first)
	fifo := filepath.Join(directory, "fifo")
	require.NoError(t, unix.Mkfifo(fifo, 0600))
	require.Error(t, op.PublishServicesSnapshot(path, fifo, 0, 1, digest))
	require.Error(t, op.PublishServicesSnapshot(path, source, 0, 1, [32]byte{}))
	require.NoFileExists(t, path)
	require.NoError(t, op.PublishServicesSnapshot(path, source, 0, 1, digest))
	original, lock := info(path), info(path+".lock")
	require.NoError(t, op.PublishServicesSnapshot(path, source, 0, 1, digest))
	require.True(t, os.SameFile(original, info(path)))
	for _, data := range [][]byte{
		[]byte("version: 2\nparents: []"),
		[]byte("version: 2\nservices: []\nparents: [{name: a, policy_ref: {source: test, key: allow}}, {name: a, policy_ref: {source: test, key: allow}}]"),
		[]byte("version: 2\nservices: []\n---\nparents: []"),
		[]byte("# l3b 2 invalid\nversion: 2\nparents: []\nservices: []"),
		first,
	} {
		require.Error(t, op.PublishServicesSnapshot(path, file("invalid", data), 1, 2, sha256.Sum256(data)))
		require.True(t, os.SameFile(original, info(path)))
	}
	// An interrupted staging write cannot revoke the current intent.
	file(".l3b-orphan", []byte("version: 2\nservices: []"))
	file("services.yaml.version", []byte("5 stale"))
	_, stamp, err := config.Snapshot()
	require.NoError(t, err)
	require.Equal(t, op.NewIntent(0, 1, digest), stamp)
	reader, err := op.LockIntent(path)
	require.NoError(t, err)
	defer reader.Close()
	results := make(chan error, 2)
	for _, parent := range []string{"b", "c"} {
		body := fmt.Appendf(nil, "version: 2\nparents: [{name: %s, policy_ref: {source: test, key: allow}}]\nservices: []\n", parent)
		candidate := file(parent, body)
		go func() { results <- op.PublishServicesSnapshot(path, candidate, 1, 2, sha256.Sum256(body)) }()
	}
	require.NoError(t, reader.Close())
	require.NotEqual(t, <-results == nil, <-results == nil)
	require.True(t, os.SameFile(lock, info(path+".lock")))
	snapshot, stamp, err := config.Snapshot()
	require.NoError(t, err)
	require.EqualValues(t, 2, stamp.Version())
	require.NotEqual(t, snapshot.Parents["b"], snapshot.Parents["c"])
	for name := range snapshot.Parents {
		require.Error(t, op.PublishServicesSnapshot(path, filepath.Join(directory, name), 0, 2, stamp.Digest()))
		require.NoError(t, op.PublishServicesSnapshot(path, filepath.Join(directory, name), 1, 2, stamp.Digest()))
	}
	require.Error(t, op.PublishServicesSnapshot(path, source, 0, 1, digest))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, broken := range [][]byte{data[:len(data)-1], bytes.Replace(data, []byte("parents: "), []byte("parents:  "), 1), first} {
		file("services.yaml", broken)
		_, _, err := config.Snapshot()
		require.Error(t, err)
		require.Error(t, op.PublishServicesSnapshot(path, source, 0, 1, digest))
	}
}

// Test_PublishServicesSnapshot_WaitingWriter verifies that overlapping readers
// cannot keep a pending publication out indefinitely.
func Test_PublishServicesSnapshot_WaitingWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	require.NoError(t, publishInventory(t, path, 0, 1, "a"))
	previous := inventoryBytes(t, path)
	reader, err := op.LockIntent(path)
	require.NoError(t, err)
	body := []byte("version: 2\nparents: [{name: b, policy_ref: {source: test, key: allow}}]\nservices: []\n")
	source := path + ".source"
	require.NoError(t, os.WriteFile(source, body, 0600))
	result := make(chan error, 1)
	go func() { result <- op.PublishServicesSnapshot(path, source, 1, 2, sha256.Sum256(body)) }()
	defer func() {
		require.NoError(t, reader.Close())
		require.NoError(t, <-result)
		require.NotEqual(t, previous, inventoryBytes(t, path))
	}()
	require.Eventually(t, func() bool {
		later, err := op.LockIntent(path)
		if err != nil {
			return err == unix.EWOULDBLOCK
		}
		later.Close()
		return false
	}, 2*time.Second, time.Millisecond)
	require.Equal(t, previous, inventoryBytes(t, path))
}

func TestPublishServicesSnapshot_Size(t *testing.T) {
	directory := t.TempDir()
	path, source := filepath.Join(directory, "published"), filepath.Join(directory, "source")
	body := []byte("version: 1\nservices: []\n#")
	const snapshotLimit = 4 << 20
	body = append(body, bytes.Repeat([]byte("x"), snapshotLimit-len(body)+1)...)
	require.NoError(t, os.WriteFile(source, body, 0600))
	require.Error(t, op.PublishServicesSnapshot(path, source, 0, 1, sha256.Sum256(body)))
	require.NoError(t, os.Truncate(source, snapshotLimit))
	require.NoError(t, op.PublishServicesSnapshot(path, source, 0, 1, sha256.Sum256(body[:snapshotLimit])))
	_, _, err := (&op.Config{Services: path}).Snapshot()
	require.NoError(t, err)
}
