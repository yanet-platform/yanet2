package authority

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// OperationManifest is the full composition one mutation binds before its D1
// receipt is sealed.
//
// It is not the dataplane assignment manifest: it names the exact normalized
// request, the operation with its kind and target, the epoch and publisher
// incarnation, the predecessor and candidate roots, the cohort of the launch,
// the reservation and the dependencies. The candidate snapshot alone does not
// replace it, and neither does any other single record.
type OperationManifest struct {
	Operation     uint64
	Epoch         uint64
	Publisher     uint64
	RequestKind   uint64
	Target        uint64
	Predecessor   AllocationRef
	Candidate     AllocationRef
	Cohort        AllocationRef
	RequestDigest [32]byte
	Reserved      []AllocationRef
	Dependency    []AllocationRef
}

// The canonical layout this package writes and reads.
const (
	// OperationManifestTag is the eight-byte format tag; the version is the tag,
	// so there is no separate version field.
	OperationManifestTag = "L3BOMF1\x00"

	// OperationManifestHeaderBytes is the fixed part before the entries: the
	// tag, the total, five words, three references, the request digest and the
	// two counters.
	OperationManifestHeaderBytes = 140

	// OperationManifestEntryBytes is one {location, identity} entry.
	OperationManifestEntryBytes = 16

	// OperationManifestMaxEntries is the frozen reference capacity of block 12:
	// a manifest cannot enumerate more than the record it describes.
	OperationManifestMaxEntries = 32

	// OperationManifestMaxBytes is the largest canonical payload.
	OperationManifestMaxBytes = OperationManifestHeaderBytes +
		OperationManifestMaxEntries*OperationManifestEntryBytes
)

// RequestDigest is the digest of the canonical bytes of a normalized request.
//
// The producer computes it from the value it validated and normalized; a digest
// supplied by a caller is never proof of anything.
func RequestDigest(canonical []byte) [32]byte {
	return sha256.Sum256(canonical)
}

// EncodeOperationManifest returns the canonical immutable bytes of the manifest.
//
// Every number is big-endian, there is no padding and the total is exactly the
// header plus one entry per reference, so two encoders cannot disagree about
// the bytes that D1 will name.
func EncodeOperationManifest(manifest OperationManifest) ([]byte, error) {
	reserved := len(manifest.Reserved)
	dependency := len(manifest.Dependency)
	if reserved+dependency > OperationManifestMaxEntries {
		return nil, fmt.Errorf(
			"operation manifest names %d references, the frozen capacity is %d",
			reserved+dependency, OperationManifestMaxEntries,
		)
	}
	if manifest.Operation == 0 || manifest.Epoch == 0 ||
		manifest.Publisher == 0 {
		return nil, errors.New(
			"operation manifest requires a nonzero operation, epoch and publisher",
		)
	}
	total := OperationManifestHeaderBytes +
		(reserved+dependency)*OperationManifestEntryBytes
	payload := make([]byte, total)
	copy(payload[0:8], OperationManifestTag)
	binary.BigEndian.PutUint32(payload[8:12], uint32(total))
	binary.BigEndian.PutUint64(payload[12:20], manifest.Operation)
	binary.BigEndian.PutUint64(payload[20:28], manifest.Epoch)
	binary.BigEndian.PutUint64(payload[28:36], manifest.Publisher)
	binary.BigEndian.PutUint64(payload[36:44], manifest.RequestKind)
	binary.BigEndian.PutUint64(payload[44:52], manifest.Target)
	putRef := func(at int, ref AllocationRef) {
		binary.BigEndian.PutUint64(payload[at:at+8], ref.Location)
		binary.BigEndian.PutUint64(payload[at+8:at+16], ref.Identity)
	}
	putRef(52, manifest.Predecessor)
	putRef(68, manifest.Candidate)
	putRef(84, manifest.Cohort)
	copy(payload[100:132], manifest.RequestDigest[:])
	binary.BigEndian.PutUint32(payload[132:136], uint32(reserved))
	binary.BigEndian.PutUint32(payload[136:140], uint32(dependency))
	at := OperationManifestHeaderBytes
	for _, ref := range manifest.Reserved {
		putRef(at, ref)
		at += OperationManifestEntryBytes
	}
	for _, ref := range manifest.Dependency {
		putRef(at, ref)
		at += OperationManifestEntryBytes
	}

	return payload, nil
}

// ParseOperationManifest reads exactly one canonical payload.
//
// A payload that is not the length its own total declares, names more
// references than the frozen capacity, or carries another tag is refused rather
// than reinterpreted.
func ParseOperationManifest(payload []byte) (OperationManifest, error) {
	var manifest OperationManifest
	if len(payload) < OperationManifestHeaderBytes {
		return manifest, fmt.Errorf(
			"operation manifest holds %d bytes, the fixed part alone is %d",
			len(payload), OperationManifestHeaderBytes,
		)
	}
	if string(payload[0:8]) != OperationManifestTag {
		return manifest, errors.New("operation manifest does not carry the L3BOMF1 tag")
	}
	total := int(binary.BigEndian.Uint32(payload[8:12]))
	if total != len(payload) {
		return manifest, fmt.Errorf(
			"operation manifest declares %d bytes and holds %d", total, len(payload),
		)
	}
	if total > OperationManifestMaxBytes {
		return manifest, fmt.Errorf(
			"operation manifest declares %d bytes, more than %d",
			total, OperationManifestMaxBytes,
		)
	}
	entries := total - OperationManifestHeaderBytes
	if entries%OperationManifestEntryBytes != 0 {
		return manifest, fmt.Errorf(
			"operation manifest holds %d trailing bytes after the fixed part", entries,
		)
	}
	reserved := int(binary.BigEndian.Uint32(payload[132:136]))
	dependency := int(binary.BigEndian.Uint32(payload[136:140]))
	if reserved+dependency != entries/OperationManifestEntryBytes {
		return manifest, fmt.Errorf(
			"operation manifest declares %d reserved and %d dependency references in %d entries",
			reserved, dependency, entries/OperationManifestEntryBytes,
		)
	}
	if reserved+dependency > OperationManifestMaxEntries {
		return manifest, fmt.Errorf(
			"operation manifest names %d references, the frozen capacity is %d",
			reserved+dependency, OperationManifestMaxEntries,
		)
	}
	getRef := func(at int) AllocationRef {
		return AllocationRef{
			Location: binary.BigEndian.Uint64(payload[at : at+8]),
			Identity: binary.BigEndian.Uint64(payload[at+8 : at+16]),
		}
	}
	manifest.Operation = binary.BigEndian.Uint64(payload[12:20])
	manifest.Epoch = binary.BigEndian.Uint64(payload[20:28])
	manifest.Publisher = binary.BigEndian.Uint64(payload[28:36])
	manifest.RequestKind = binary.BigEndian.Uint64(payload[36:44])
	manifest.Target = binary.BigEndian.Uint64(payload[44:52])
	manifest.Predecessor = getRef(52)
	manifest.Candidate = getRef(68)
	manifest.Cohort = getRef(84)
	copy(manifest.RequestDigest[:], payload[100:132])
	// A zero-length array is left nil so the zero value round-trips exactly:
	// the encoding cannot tell nil from empty, so the parse must not invent a
	// distinction the format does not carry.
	if reserved > 0 {
		manifest.Reserved = make([]AllocationRef, 0, reserved)
	}
	if dependency > 0 {
		manifest.Dependency = make([]AllocationRef, 0, dependency)
	}
	at := OperationManifestHeaderBytes
	for index := 0; index < reserved; index++ {
		manifest.Reserved = append(manifest.Reserved, getRef(at))
		at += OperationManifestEntryBytes
	}
	for index := 0; index < dependency; index++ {
		manifest.Dependency = append(manifest.Dependency, getRef(at))
		at += OperationManifestEntryBytes
	}

	return manifest, nil
}

// OperationManifestDigest is the SHA-256 of the canonical payload.
//
// This is the value D1 carries in manifest_digest. The arena record header is
// not part of the payload, because its state word changes when the cell is
// sealed.
func OperationManifestDigest(payload []byte) [32]byte {
	return sha256.Sum256(payload)
}
