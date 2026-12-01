package authority_test

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// assignmentManifestPrefix returns the canonical two-worker golden prefix.
func assignmentManifestPrefix() []byte {
	prefix := []byte{
		'L', '3', 'B', 'W', 'D', 'A', '1', 0,
		0, 0, 0, 104, 0, 0, 0, 2, 0, 0, 0, 2, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 3, 0, 1, 0, 0, 0, 1,
		0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0,
		0, 0, 0, 1, 0, 4, 0, 0, 0, 0, 0, 1,
		0, 0, 0, 0, 0, 0, 0, 1, 1, 0, 0, 0,
	}
	return prefix
}

// sealedAssignmentManifest returns one immutable descriptor with a valid digest.
func sealedAssignmentManifest(t *testing.T, prefix []byte) *os.File {
	t.Helper()
	digest := sha256.Sum256(prefix)
	descriptor, err := unix.MemfdCreate(
		"l3b-worker-assignment-manifest",
		unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING,
	)
	require.NoError(t, err)
	file := os.NewFile(uintptr(descriptor), "l3b-worker-assignment-manifest")
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	_, err = file.Write(append(prefix, digest[:]...))
	require.NoError(t, err)
	_, err = unix.FcntlInt(
		file.Fd(),
		unix.F_ADD_SEALS,
		unix.F_SEAL_GROW|unix.F_SEAL_SHRINK|unix.F_SEAL_WRITE|unix.F_SEAL_SEAL,
	)
	require.NoError(t, err)
	return file
}

// Test_WorkerAssignmentManifest_Valid verifies that canonical rows and their
// digest survive the sealed descriptor handoff without host-endian conversion.
func Test_WorkerAssignmentManifest_Valid(t *testing.T) {
	prefix := assignmentManifestPrefix()
	manifest, err := authority.ReadWorkerAssignmentManifest(
		sealedAssignmentManifest(t, prefix),
		2,
	)
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256(prefix), manifest.Digest)
	require.Len(t, manifest.Workers, 2)
	require.Equal(t, uint16(3), manifest.Workers[0].CoreID)
	require.Equal(t, uint16(1), manifest.Workers[0].InstanceID)
	require.Equal(t, uint32(1), manifest.Workers[1].Assignments[0].QueueID)
	require.Equal(t, uint8(1), manifest.Workers[1].Assignments[0].Weight)
}

// Test_WorkerAssignmentManifest_RejectsMalformedPrefix verifies that each
// canonical header or row mismatch is rejected before authority construction.
func Test_WorkerAssignmentManifest_RejectsMalformedPrefix(t *testing.T) {
	for _, tc := range []struct {
		name            string
		mutate          func([]byte)
		expectedWorkers uint32
	}{
		{
			name:            "worker count mismatch",
			expectedWorkers: 1,
		},
		{
			name: "nonzero header reserved word",
			mutate: func(prefix []byte) {
				prefix[23] = 1
			},
			expectedWorkers: 2,
		},
		{
			name: "nonzero assignment reserved byte",
			mutate: func(prefix []byte) {
				prefix[45] = 1
			},
			expectedWorkers: 2,
		},
		{
			name: "inexact total",
			mutate: func(prefix []byte) {
				binary.BigEndian.PutUint32(prefix[8:12], 105)
			},
			expectedWorkers: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := assignmentManifestPrefix()
			if tc.mutate != nil {
				tc.mutate(prefix)
			}
			_, err := authority.ParseWorkerAssignmentManifestPrefix(
				prefix,
				tc.expectedWorkers,
			)
			require.Error(t, err)
		})
	}
}
