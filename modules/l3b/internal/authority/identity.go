package authority

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	incarnationBytes     = 8
	mutationTokenBytes   = 16
	runtimeIdentityBytes = 34

	runtimeIdentityVersion byte = 1
	publicationPurpose     byte = 1
	cohortPurpose          byte = 2
)

// ObjectName is one canonical F01 authority name.
type ObjectName string

// ParseObjectName accepts exactly the case-sensitive F01 wire domain.
func ParseObjectName(value string) (ObjectName, error) {
	if len(value) == 0 || len(value) > 79 {
		return "", errors.New("l3b object name must contain 1..79 bytes")
	}
	for idx := range len(value) {
		character := value[idx]
		if character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' ||
			character == '_' || character == '.' || character == '-' {
			continue
		}
		return "", fmt.Errorf("l3b object name contains invalid byte %q", character)
	}
	return ObjectName(value), nil
}

// MutationToken fences one accepted record by its management epoch.
type MutationToken struct {
	Epoch          uint64
	RecordIdentity uint64
}

// EncodeIncarnation returns the canonical nonzero big-endian wire identity.
func EncodeIncarnation(incarnation uint64) ([]byte, error) {
	if incarnation == 0 {
		return nil, errors.New("l3b incarnation must be nonzero")
	}
	encoded := make([]byte, incarnationBytes)
	binary.BigEndian.PutUint64(encoded, incarnation)
	return encoded, nil
}

// DecodeIncarnation reads one canonical nonzero big-endian wire identity.
func DecodeIncarnation(encoded []byte) (uint64, error) {
	if len(encoded) != incarnationBytes {
		return 0, fmt.Errorf("l3b incarnation must be %d bytes", incarnationBytes)
	}
	incarnation := binary.BigEndian.Uint64(encoded)
	if incarnation == 0 {
		return 0, errors.New("l3b incarnation must be nonzero")
	}
	return incarnation, nil
}

// EncodeMutationToken returns the canonical epoch and record identity pair.
func EncodeMutationToken(token MutationToken) ([]byte, error) {
	if token.Epoch == 0 || token.RecordIdentity == 0 {
		return nil, errors.New("l3b mutation token fields must be nonzero")
	}
	encoded := make([]byte, mutationTokenBytes)
	binary.BigEndian.PutUint64(encoded[:8], token.Epoch)
	binary.BigEndian.PutUint64(encoded[8:], token.RecordIdentity)
	return encoded, nil
}

// DecodeMutationToken reads one canonical epoch and record identity pair.
func DecodeMutationToken(encoded []byte) (MutationToken, error) {
	if len(encoded) != mutationTokenBytes {
		return MutationToken{}, fmt.Errorf("l3b mutation token must be %d bytes", mutationTokenBytes)
	}
	token := MutationToken{
		Epoch:          binary.BigEndian.Uint64(encoded[:8]),
		RecordIdentity: binary.BigEndian.Uint64(encoded[8:]),
	}
	if token.Epoch == 0 || token.RecordIdentity == 0 {
		return MutationToken{}, errors.New("l3b mutation token fields must be nonzero")
	}
	return token, nil
}

// RuntimeIdentity binds one publication or cohort to an exact authority target.
type RuntimeIdentity struct {
	Instance       uint64
	OwnerEpoch     uint64
	RosterIdentity uint64
	TargetIdentity uint64
}

// EncodePublicationIdentity returns an opaque versioned publication identity.
func EncodePublicationIdentity(identity RuntimeIdentity) ([]byte, error) {
	return encodeRuntimeIdentity(publicationPurpose, identity)
}

// DecodePublicationIdentity reads an identity created for publication use.
func DecodePublicationIdentity(encoded []byte) (RuntimeIdentity, error) {
	return decodeRuntimeIdentity(publicationPurpose, encoded)
}

// EncodeCohortIdentity returns an opaque versioned cohort identity.
func EncodeCohortIdentity(identity RuntimeIdentity) ([]byte, error) {
	return encodeRuntimeIdentity(cohortPurpose, identity)
}

// DecodeCohortIdentity reads an identity created for cohort use.
func DecodeCohortIdentity(encoded []byte) (RuntimeIdentity, error) {
	return decodeRuntimeIdentity(cohortPurpose, encoded)
}

func encodeRuntimeIdentity(purpose byte, identity RuntimeIdentity) ([]byte, error) {
	if identity.Instance == 0 || identity.OwnerEpoch == 0 || identity.RosterIdentity == 0 || identity.TargetIdentity == 0 {
		return nil, errors.New("l3b runtime identity fields must be nonzero")
	}
	encoded := make([]byte, runtimeIdentityBytes)
	encoded[0] = runtimeIdentityVersion
	encoded[1] = purpose
	binary.BigEndian.PutUint64(encoded[2:10], identity.Instance)
	binary.BigEndian.PutUint64(encoded[10:18], identity.OwnerEpoch)
	binary.BigEndian.PutUint64(encoded[18:26], identity.RosterIdentity)
	binary.BigEndian.PutUint64(encoded[26:34], identity.TargetIdentity)
	return encoded, nil
}

func decodeRuntimeIdentity(purpose byte, encoded []byte) (RuntimeIdentity, error) {
	if len(encoded) != runtimeIdentityBytes || encoded[0] != runtimeIdentityVersion || encoded[1] != purpose {
		return RuntimeIdentity{}, errors.New("invalid l3b runtime identity encoding")
	}
	identity := RuntimeIdentity{
		Instance:       binary.BigEndian.Uint64(encoded[2:10]),
		OwnerEpoch:     binary.BigEndian.Uint64(encoded[10:18]),
		RosterIdentity: binary.BigEndian.Uint64(encoded[18:26]),
		TargetIdentity: binary.BigEndian.Uint64(encoded[26:34]),
	}
	if identity.Instance == 0 || identity.OwnerEpoch == 0 || identity.RosterIdentity == 0 || identity.TargetIdentity == 0 {
		return RuntimeIdentity{}, errors.New("l3b runtime identity fields must be nonzero")
	}
	return identity, nil
}
