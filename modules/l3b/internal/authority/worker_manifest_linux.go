package authority

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// WorkerAssignmentManifest is the canonical worker-assignment manifest of a
// sealed dataplane configuration (Design 3.1).
//
// The prefix is produced by the single C encoder after the ordinary dataplane
// parser; this package parses it, validates its bounds and computes the only
// authoritative digest. It does not re-encode rows: the Go side never parses
// dataplane YAML and never reconstructs device IDs.
const (
	// WorkerAssignmentTag names the format. It is exactly eight bytes, so there
	// is no separate version field.
	WorkerAssignmentTag = "L3BWDA1\x00"

	workerManifestTagBytes    = 8
	workerManifestHeaderBytes = 16
	workerManifestRowBytes    = 12
	workerManifestEntryBytes  = 12

	// WorkerManifestTrailerBytes is the SHA-256 trailer over every preceding
	// byte, stored in its original order without hex.
	WorkerManifestTrailerBytes = sha256.Size

	// WorkerManifestPrefixBytes is the tag plus the four-word header.
	WorkerManifestPrefixBytes = workerManifestTagBytes + workerManifestHeaderBytes
)

// WorkerAssignment is one effective assignment of one worker.
type WorkerAssignment struct {
	DeviceID uint32
	QueueID  uint32
	Weight   uint8
}

// WorkerAssignmentRow is one effective dataplane worker, in worker-array order.
type WorkerAssignmentRow struct {
	Worker      uint32
	CoreID      uint16
	InstanceID  uint16
	Assignments []WorkerAssignment
}

// WorkerAssignmentManifest is the parsed prefix: the counts and the rows.
type WorkerAssignmentManifest struct {
	TotalBytes  uint32
	Assignments uint32
	Workers     []WorkerAssignmentRow
}

// ParseWorkerAssignmentPrefix validates and parses the manifest prefix.
//
// Counts and total bytes are checked with widening arithmetic against the exact
// record widths: an implicit padding, a truncated row, a foreign tag or a total
// that disagrees with its own fields is a refusal, not a partial read.
func ParseWorkerAssignmentPrefix(prefix []byte) (*WorkerAssignmentManifest, error) {
	if len(prefix) < WorkerManifestPrefixBytes {
		return nil, errors.New("worker assignment manifest prefix is truncated")
	}
	if string(prefix[:workerManifestTagBytes]) != WorkerAssignmentTag {
		return nil, errors.New("worker assignment manifest tag does not match")
	}
	total := binary.BigEndian.Uint32(prefix[8:12])
	workers := binary.BigEndian.Uint32(prefix[12:16])
	assignments := binary.BigEndian.Uint32(prefix[16:20])
	reserved := binary.BigEndian.Uint32(prefix[20:24])
	if reserved != 0 {
		return nil, errors.New("worker assignment manifest reserved word is set")
	}
	if workers == 0 {
		return nil, errors.New("worker assignment manifest declares no workers")
	}
	expected := uint64(WorkerManifestPrefixBytes) +
		uint64(workers)*workerManifestRowBytes +
		uint64(assignments)*workerManifestEntryBytes +
		WorkerManifestTrailerBytes
	if uint64(total) != expected {
		return nil, fmt.Errorf(
			"worker assignment manifest total is %d bytes, its fields describe %d",
			total, expected,
		)
	}
	if uint64(len(prefix))+WorkerManifestTrailerBytes != expected {
		return nil, fmt.Errorf(
			"worker assignment manifest prefix is %d bytes, want %d",
			len(prefix), uint64(expected)-WorkerManifestTrailerBytes,
		)
	}
	// A count is checked against the bytes that are actually present before
	// anything is allocated: a declared count cannot size an allocation on its
	// own.
	remaining := uint64(len(prefix) - WorkerManifestPrefixBytes)
	if uint64(workers)*workerManifestRowBytes > remaining {
		return nil, fmt.Errorf(
			"worker assignment manifest declares %d workers in %d bytes",
			workers, remaining,
		)
	}
	manifest := &WorkerAssignmentManifest{
		TotalBytes:  total,
		Assignments: assignments,
		Workers:     make([]WorkerAssignmentRow, 0, workers),
	}
	at := WorkerManifestPrefixBytes
	declared := uint64(0)
	for worker := uint32(0); worker < workers; worker++ {
		if at+workerManifestRowBytes > len(prefix) {
			return nil, fmt.Errorf(
				"worker assignment manifest row %d is truncated", worker,
			)
		}
		row := prefix[at : at+workerManifestRowBytes]
		index := binary.BigEndian.Uint32(row[0:4])
		core := binary.BigEndian.Uint16(row[4:6])
		instance := binary.BigEndian.Uint16(row[6:8])
		count := binary.BigEndian.Uint32(row[8:12])
		if index != worker {
			return nil, fmt.Errorf(
				"worker assignment manifest row %d names worker %d", worker, index,
			)
		}
		at += workerManifestRowBytes
		declared += uint64(count)
		if uint64(count)*workerManifestEntryBytes >
			uint64(len(prefix)-at) {
			return nil, fmt.Errorf(
				"worker assignment manifest worker %d declares %d assignments in %d bytes",
				worker, count, len(prefix)-at,
			)
		}
		entries := make([]WorkerAssignment, 0, count)
		for position := uint32(0); position < count; position++ {
			if at+workerManifestEntryBytes > len(prefix) {
				return nil, fmt.Errorf(
					"worker assignment manifest worker %d assignment %d is truncated",
					worker, position,
				)
			}
			entry := prefix[at : at+workerManifestEntryBytes]
			if entry[9] != 0 || entry[10] != 0 || entry[11] != 0 {
				return nil, fmt.Errorf(
					"worker assignment manifest worker %d assignment %d reserved bytes are set",
					worker, position,
				)
			}
			entries = append(entries, WorkerAssignment{
				DeviceID: binary.BigEndian.Uint32(entry[0:4]),
				QueueID:  binary.BigEndian.Uint32(entry[4:8]),
				Weight:   entry[8],
			})
			at += workerManifestEntryBytes
		}
		manifest.Workers = append(manifest.Workers, WorkerAssignmentRow{
			Worker:      index,
			CoreID:      core,
			InstanceID:  instance,
			Assignments: entries,
		})
	}
	if declared != uint64(assignments) {
		return nil, fmt.Errorf(
			"worker assignment manifest declares %d assignments, its rows carry %d",
			assignments, declared,
		)
	}
	if at != len(prefix) {
		return nil, errors.New("worker assignment manifest has trailing bytes")
	}

	return manifest, nil
}

// SealedWorkerAssignmentManifest is the sealed bytes with the record and digest
// they prove, so a caller never parses or hashes the same bytes twice.
type SealedWorkerAssignmentManifest struct {
	Bytes  []byte
	Parsed *WorkerAssignmentManifest
	Digest []byte
}

// SealWorkerAssignmentManifest parses a prefix once, appends the SHA-256 trailer
// and answers with the bytes, the record and the digest.
//
// This is the supervisor's step: it is the only place the authoritative digest is
// produced. Bytes does not alias the input.
func SealWorkerAssignmentManifest(prefix []byte) (*SealedWorkerAssignmentManifest, error) {
	parsed, err := ParseWorkerAssignmentPrefix(prefix)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(prefix)
	sealed := make([]byte, 0, len(prefix)+WorkerManifestTrailerBytes)
	sealed = append(sealed, prefix...)
	sealed = append(sealed, digest[:]...)

	return &SealedWorkerAssignmentManifest{
		Bytes:  sealed,
		Parsed: parsed,
		Digest: sealed[len(prefix):],
	}, nil
}

// VerifyWorkerAssignmentManifest checks the sealed trailer over the prefix and
// returns the parsed manifest.
//
// The digest is compared in its original order; a manifest whose bytes do not
// match its own trailer is refused, never repaired.
func VerifyWorkerAssignmentManifest(manifest []byte) (*WorkerAssignmentManifest, error) {
	if len(manifest) <= WorkerManifestTrailerBytes {
		return nil, errors.New("worker assignment manifest is truncated")
	}
	prefix := manifest[:len(manifest)-WorkerManifestTrailerBytes]
	parsed, err := ParseWorkerAssignmentPrefix(prefix)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(prefix)
	for index := range digest {
		if digest[index] != manifest[len(prefix)+index] {
			return nil, errors.New("worker assignment manifest trailer does not match its prefix")
		}
	}

	return parsed, nil
}

// WorkerManifestMaxBytes bounds the manifest this process will allocate.
//
// A sealed manifest has to be the exact size its own header declares, so this is
// the second limit: a descriptor that claims a multi-gigabyte total is refused
// before the allocation, not after it.
const WorkerManifestMaxBytes = 16 << 20

// PublisherV2ManifestDescriptor is the inherited descriptor the control plane
// reads the sealed assignment manifest from.
//
// It follows the same convention as ReceiveBacking(3): the supervisor passes the
// descriptor, the child reads it by number, and the entry point takes no new
// flag. This module's launch parameters travel as environment names, but the
// protected bytes travel as a descriptor, like the backing itself.
const PublisherV2ManifestDescriptor = 4

// ReadInheritedWorkerManifest reads and verifies the assignment manifest from an
// inherited descriptor, and answers with the record it proved.
//
// The proof happens once: the seam that owns the descriptor also owns the digest
// comparison, so a caller cannot verify the same bytes a second time and cannot
// use bytes that were never proved. A descriptor that is not a sealed manifest is
// a refusal: the control plane never infers the composition from a roster that is
// still forming.
func ReadInheritedWorkerManifest(descriptor uintptr) (*WorkerAssignmentManifest, error) {
	file := os.NewFile(descriptor, "l3b-assignment-manifest")
	if file == nil {
		return nil, errors.New("worker assignment manifest descriptor is missing")
	}
	defer file.Close()

	// A descriptor is not trusted because the supervisor passed it: the type,
	// the access mode and the seals are checked before a byte is read.
	var status unix.Stat_t
	if err := unix.Fstat(int(descriptor), &status); err != nil {
		return nil, fmt.Errorf("worker assignment manifest descriptor: %w", err)
	}
	if status.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, errors.New("worker assignment manifest descriptor is not a regular file")
	}
	flags, err := unix.FcntlInt(descriptor, unix.F_GETFL, 0)
	if err != nil {
		return nil, fmt.Errorf("worker assignment manifest descriptor flags: %w", err)
	}
	if flags&unix.O_ACCMODE != unix.O_RDONLY {
		return nil, errors.New("worker assignment manifest descriptor is not read-only")
	}
	const required = unix.F_SEAL_SEAL | unix.F_SEAL_SHRINK |
		unix.F_SEAL_GROW | unix.F_SEAL_WRITE
	seals, err := unix.FcntlInt(descriptor, unix.F_GET_SEALS, 0)
	if err != nil {
		return nil, fmt.Errorf("worker assignment manifest descriptor seals: %w", err)
	}
	if seals&required != required {
		return nil, errors.New("worker assignment manifest descriptor is not sealed")
	}

	// Read the fixed prefix first, then the exact remainder its own total
	// declares: neither the read nor the allocation is unbounded.
	header := make([]byte, WorkerManifestPrefixBytes)
	if _, err := io.ReadFull(file, header); err != nil {
		return nil, fmt.Errorf("read worker assignment manifest prefix: %w", err)
	}
	total := binary.BigEndian.Uint32(header[8:12])
	if total > WorkerManifestMaxBytes {
		return nil, fmt.Errorf(
			"worker assignment manifest declares %d bytes, more than this process accepts",
			total,
		)
	}
	if int64(total) != status.Size {
		return nil, fmt.Errorf(
			"worker assignment manifest descriptor holds %d bytes, its header declares %d",
			status.Size, total,
		)
	}
	payload := make([]byte, total)
	copy(payload, header)
	if _, err := io.ReadFull(file, payload[WorkerManifestPrefixBytes:]); err != nil {
		return nil, fmt.Errorf("read worker assignment manifest: %w", err)
	}
	if extra, err := file.Read(make([]byte, 1)); err != io.EOF || extra != 0 {
		return nil, errors.New("worker assignment manifest descriptor holds trailing bytes")
	}
	return VerifyWorkerAssignmentManifest(payload)
}

// WorkerAssignmentAckPrefix is the fixed line prefix the dataplane writes once it
// proved its own rows match the sealed manifest.
const WorkerAssignmentAckPrefix = "YANET_L3B_ASSIGNMENT_MANIFEST "

// FormatWorkerAssignmentAck is the one acknowledgement line for a digest.
func FormatWorkerAssignmentAck(digest []byte) string {
	return WorkerAssignmentAckPrefix + hex.EncodeToString(digest) + "\n"
}

// ParseWorkerAssignmentAck compares an acknowledgement line with the digest the
// supervisor sealed.
//
// A missing line, another prefix or another digest is a refusal: the dataplane
// transports the identity it proved, and the supervisor checks that identity
// rather than assuming the child read the same bytes.
func ParseWorkerAssignmentAck(line string, digest []byte) error {
	line = strings.TrimSuffix(line, "\n")
	value, ok := strings.CutPrefix(line, WorkerAssignmentAckPrefix)
	if !ok {
		return errors.New("worker assignment acknowledgement has no prefix")
	}
	acknowledged, err := hex.DecodeString(value)
	if err != nil {
		return fmt.Errorf("worker assignment acknowledgement: %w", err)
	}
	if len(acknowledged) != len(digest) {
		return errors.New("worker assignment acknowledgement digest has another length")
	}
	for index := range digest {
		if acknowledged[index] != digest[index] {
			return errors.New("worker assignment acknowledgement names another digest")
		}
	}

	return nil
}
