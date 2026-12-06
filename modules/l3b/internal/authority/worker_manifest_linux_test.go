package authority_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// workerManifestPrefix encodes a prefix in the canonical layout: the tag, the
// four-word header, one 12-byte row per worker and 12 bytes per assignment.
func workerManifestPrefix(t *testing.T, workers []authority.WorkerAssignmentRow) []byte {
	t.Helper()
	assignments := 0
	for _, row := range workers {
		assignments += len(row.Assignments)
	}
	total := authority.WorkerManifestPrefixBytes + len(workers)*12 + assignments*12 +
		authority.WorkerManifestTrailerBytes
	var buffer bytes.Buffer
	buffer.WriteString(authority.WorkerAssignmentTag)
	put := func(value uint32) {
		var word [4]byte
		binary.BigEndian.PutUint32(word[:], value)
		buffer.Write(word[:])
	}
	put(uint32(total))
	put(uint32(len(workers)))
	put(uint32(assignments))
	put(0)
	for _, row := range workers {
		put(row.Worker)
		var half [2]byte
		binary.BigEndian.PutUint16(half[:], row.CoreID)
		buffer.Write(half[:])
		binary.BigEndian.PutUint16(half[:], row.InstanceID)
		buffer.Write(half[:])
		put(uint32(len(row.Assignments)))
		for _, assignment := range row.Assignments {
			put(assignment.DeviceID)
			put(assignment.QueueID)
			buffer.WriteByte(assignment.Weight)
			buffer.Write([]byte{0, 0, 0})
		}
	}

	return buffer.Bytes()
}

func workerManifestRows(device uint32) []authority.WorkerAssignmentRow {
	return []authority.WorkerAssignmentRow{
		{
			Worker: 0, CoreID: 1, InstanceID: 2,
			Assignments: []authority.WorkerAssignment{
				{DeviceID: device, QueueID: 3, Weight: 1},
				{DeviceID: device, QueueID: 4, Weight: 2},
			},
		},
		{
			Worker: 1, CoreID: 5, InstanceID: 6,
			Assignments: []authority.WorkerAssignment{{DeviceID: device, QueueID: 7, Weight: 1}},
		},
	}
}

// Test_WorkerAssignmentManifest_RoundTrip verifies that a sealed manifest is
// parsed back to the exact rows and counts the encoder wrote.
func Test_WorkerAssignmentManifest_RoundTrip(t *testing.T) {
	prefix := workerManifestPrefix(t, workerManifestRows(11))
	sealed, err := authority.SealWorkerAssignmentManifest(prefix)
	require.NoError(t, err)
	manifest := sealed.Bytes
	require.Len(t, manifest, len(prefix)+authority.WorkerManifestTrailerBytes)

	parsed, err := authority.VerifyWorkerAssignmentManifest(manifest)
	require.NoError(t, err)
	require.Equal(t, uint32(3), parsed.Assignments)
	require.Len(t, parsed.Workers, 2)
	require.Equal(t, authority.WorkerAssignment{DeviceID: 11, QueueID: 3, Weight: 1},
		parsed.Workers[0].Assignments[0])
	require.Equal(t, authority.WorkerAssignment{DeviceID: 11, QueueID: 7, Weight: 1},
		parsed.Workers[1].Assignments[0])
}

// Test_WorkerAssignmentManifest_RefusesAnotherManifestWithTheSameWorkers
// verifies that the same worker count with different assignments is refused: the
// digest is over the rows, so it cannot be reused for another composition.
func Test_WorkerAssignmentManifest_RefusesAnotherManifestWithTheSameWorkers(t *testing.T) {
	firstSealed, err := authority.SealWorkerAssignmentManifest(
		workerManifestPrefix(t, workerManifestRows(11)),
	)
	require.NoError(t, err)
	secondSealed, err := authority.SealWorkerAssignmentManifest(
		workerManifestPrefix(t, workerManifestRows(12)),
	)
	require.NoError(t, err)
	first, second := firstSealed.Bytes, secondSealed.Bytes
	require.NotEqual(t, first, second)

	// The first prefix carrying the second trailer is not this manifest.
	swapped := append([]byte{}, first[:len(first)-authority.WorkerManifestTrailerBytes]...)
	swapped = append(swapped, second[len(second)-authority.WorkerManifestTrailerBytes:]...)
	_, err = authority.VerifyWorkerAssignmentManifest(swapped)
	require.Error(t, err)
}

// Test_WorkerAssignmentManifest_RefusesMalformed verifies that a truncated, a
// foreign or a tampered manifest is a refusal rather than a partial read.
func Test_WorkerAssignmentManifest_RefusesMalformed(t *testing.T) {
	sealedManifest, err := authority.SealWorkerAssignmentManifest(
		workerManifestPrefix(t, workerManifestRows(11)),
	)
	require.NoError(t, err)
	manifest := sealedManifest.Bytes

	for name, value := range map[string][]byte{
		"empty":       nil,
		"short":       manifest[:len(manifest)-1],
		"prefix only": manifest[:len(manifest)-authority.WorkerManifestTrailerBytes],
		"foreign tag": append([]byte("L3BWDA2\x00"), manifest[8:]...),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := authority.VerifyWorkerAssignmentManifest(value)
			require.Error(t, err)
		})
	}

	t.Run("tampered payload", func(t *testing.T) {
		tampered := append([]byte{}, manifest...)
		tampered[authority.WorkerManifestPrefixBytes] ^= 0xff
		_, err := authority.VerifyWorkerAssignmentManifest(tampered)
		require.Error(t, err)
	})

	t.Run("trailing byte", func(t *testing.T) {
		_, err := authority.ParseWorkerAssignmentPrefix(append(
			append([]byte{}, workerManifestPrefix(t, workerManifestRows(11))...), 0,
		))
		require.Error(t, err)
	})
}

// Test_WorkerAssignmentAck verifies that only the exact digest line is accepted.
func Test_WorkerAssignmentAck(t *testing.T) {
	digest := make([]byte, authority.WorkerManifestTrailerBytes)
	for index := range digest {
		digest[index] = byte(index)
	}
	line := authority.FormatWorkerAssignmentAck(digest)
	require.NoError(t, authority.ParseWorkerAssignmentAck(line, digest))

	require.Error(t, authority.ParseWorkerAssignmentAck("", digest))
	require.Error(t, authority.ParseWorkerAssignmentAck(
		authority.WorkerAssignmentAckPrefix+"00\n", digest,
	))
	require.Error(t, authority.ParseWorkerAssignmentAck(
		authority.FormatWorkerAssignmentAck(make([]byte, len(digest))), digest,
	))
}
