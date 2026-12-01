package authority

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

const (
	// WorkerAssignmentManifestDigestBytes fixes the trailer width.
	WorkerAssignmentManifestDigestBytes = 32
	// WorkerAssignmentManifestMaxBytes bounds every launch handoff.
	WorkerAssignmentManifestMaxBytes = 64 << 20

	workerAssignmentManifestHeaderBytes = 24
	workerAssignmentManifestWorkerBytes = 12
	workerAssignmentManifestEntryBytes  = 12
)

var workerAssignmentManifestTag = [8]byte{'L', '3', 'B', 'W', 'D', 'A', '1', 0}

// WorkerDeviceAssignment is one effective queue polled by a worker.
type WorkerDeviceAssignment struct {
	DeviceID uint32
	QueueID  uint32
	Weight   uint8
}

// WorkerAssignment is one effective dataplane worker in array order.
type WorkerAssignment struct {
	CoreID      uint16
	InstanceID  uint16
	Assignments []WorkerDeviceAssignment
}

// WorkerAssignmentManifest is the sealed launch identity proved by the dataplane.
type WorkerAssignmentManifest struct {
	Digest  [WorkerAssignmentManifestDigestBytes]byte
	Workers []WorkerAssignment
}

// ParseWorkerAssignmentManifestPrefix validates canonical preflight bytes.
func ParseWorkerAssignmentManifestPrefix(prefix []byte, expectedWorkers uint32) (WorkerAssignmentManifest, error) {
	var manifest WorkerAssignmentManifest
	if expectedWorkers == 0 || len(prefix) < workerAssignmentManifestHeaderBytes ||
		len(prefix) > WorkerAssignmentManifestMaxBytes-WorkerAssignmentManifestDigestBytes {
		return manifest, errors.New("invalid worker assignment manifest size")
	}
	if !bytes.Equal(prefix[:len(workerAssignmentManifestTag)], workerAssignmentManifestTag[:]) {
		return manifest, errors.New("invalid worker assignment manifest tag")
	}
	if total := binary.BigEndian.Uint32(prefix[8:12]); uint64(total) != uint64(len(prefix))+WorkerAssignmentManifestDigestBytes {
		return manifest, errors.New("invalid worker assignment manifest total")
	}
	workers := binary.BigEndian.Uint32(prefix[12:16])
	assignments := binary.BigEndian.Uint32(prefix[16:20])
	if workers != expectedWorkers || assignments == 0 || binary.BigEndian.Uint32(prefix[20:24]) != 0 {
		return manifest, errors.New("invalid worker assignment manifest header")
	}

	manifest.Workers = make([]WorkerAssignment, workers)
	cursor := workerAssignmentManifestHeaderBytes
	var parsedAssignments uint64
	for workerIndex := range workers {
		if len(prefix)-cursor < workerAssignmentManifestWorkerBytes {
			return WorkerAssignmentManifest{}, errors.New("truncated worker assignment row")
		}
		row := prefix[cursor : cursor+workerAssignmentManifestWorkerBytes]
		if binary.BigEndian.Uint32(row[:4]) != workerIndex {
			return WorkerAssignmentManifest{}, errors.New("invalid worker assignment index")
		}
		assignmentCount := binary.BigEndian.Uint32(row[8:12])
		if assignmentCount == 0 || uint64(assignmentCount) > uint64(len(prefix)-cursor-workerAssignmentManifestWorkerBytes)/workerAssignmentManifestEntryBytes {
			return WorkerAssignmentManifest{}, errors.New("invalid worker assignment count")
		}
		worker := &manifest.Workers[workerIndex]
		worker.CoreID = binary.BigEndian.Uint16(row[4:6])
		worker.InstanceID = binary.BigEndian.Uint16(row[6:8])
		worker.Assignments = make([]WorkerDeviceAssignment, assignmentCount)
		cursor += workerAssignmentManifestWorkerBytes
		for assignmentIndex := range assignmentCount {
			row := prefix[cursor : cursor+workerAssignmentManifestEntryBytes]
			if row[9] != 0 || row[10] != 0 || row[11] != 0 {
				return WorkerAssignmentManifest{}, errors.New("invalid worker assignment reserved bytes")
			}
			worker.Assignments[assignmentIndex] = WorkerDeviceAssignment{
				DeviceID: binary.BigEndian.Uint32(row[:4]),
				QueueID:  binary.BigEndian.Uint32(row[4:8]),
				Weight:   row[8],
			}
			cursor += workerAssignmentManifestEntryBytes
		}
		parsedAssignments += uint64(assignmentCount)
	}
	if cursor != len(prefix) || parsedAssignments != uint64(assignments) {
		return WorkerAssignmentManifest{}, errors.New("invalid worker assignment manifest rows")
	}
	return manifest, nil
}

// ReadWorkerAssignmentManifest validates one complete write-sealed manifest.
func ReadWorkerAssignmentManifest(file *os.File, expectedWorkers uint32) (WorkerAssignmentManifest, error) {
	var manifest WorkerAssignmentManifest
	if file == nil {
		return manifest, errors.New("worker assignment manifest is missing")
	}
	seals, err := unix.FcntlInt(file.Fd(), unix.F_GET_SEALS, 0)
	requiredSeals := unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_WRITE | unix.F_SEAL_SEAL
	if err != nil || seals&requiredSeals != requiredSeals {
		return manifest, errors.New("worker assignment manifest is not write-sealed")
	}
	info, err := file.Stat()
	if err != nil {
		return manifest, fmt.Errorf("stat worker assignment manifest: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() < workerAssignmentManifestHeaderBytes+WorkerAssignmentManifestDigestBytes || info.Size() > WorkerAssignmentManifestMaxBytes {
		return manifest, errors.New("invalid worker assignment manifest size")
	}
	data := make([]byte, int(info.Size()))
	if _, err := io.ReadFull(io.NewSectionReader(file, 0, info.Size()), data); err != nil {
		return manifest, fmt.Errorf("read worker assignment manifest: %w", err)
	}
	prefix := data[:len(data)-WorkerAssignmentManifestDigestBytes]
	manifest, err = ParseWorkerAssignmentManifestPrefix(prefix, expectedWorkers)
	if err != nil {
		return manifest, err
	}
	digest := sha256.Sum256(prefix)
	if !bytes.Equal(digest[:], data[len(prefix):]) {
		return WorkerAssignmentManifest{}, errors.New("invalid worker assignment manifest digest")
	}
	manifest.Digest = digest
	return manifest, nil
}
