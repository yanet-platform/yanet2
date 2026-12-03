package authority_test

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// The three canonical vectors of the draft (revision 4). The bytes are written
// here so the encoder is compared with the document, not with itself.
const (
	manifestVectorV1 = "4c33424f4d4631000000009c000000000000000a0000000000000003000000000000000b" +
		"0000000000000002000000000000002a0000000000000064000000000000000700000000000000c8" +
		"0000000000000008000000000000012c0000000000000009000102030405060708090a0b0c0d0e0f" +
		"101112131415161718191a1b1c1d1e1f000000010000000000000000000003e80000000000000001"
	manifestVectorV2 = "4c33424f4d463100000000ac000000000000000a0000000000000003000000000000000b" +
		"0000000000000002000000000000002a0000000000000064000000000000000700000000000000c8" +
		"0000000000000008000000000000012c0000000000000009000102030405060708090a0b0c0d0e0f" +
		"101112131415161718191a1b1c1d1e1f000000010000000100000000000003e80000000000000001" +
		"00000000000003e90000000000000002"
)

func manifestVectorRequestDigest() [32]byte {
	var digest [32]byte
	for index := range digest {
		digest[index] = byte(index)
	}

	return digest
}

// Test_OperationManifest_EncodesTheDraftVector verifies the canonical bytes of
// the documented vector: the fixed part, the counters and the entries.
func Test_OperationManifest_EncodesTheDraftVector(t *testing.T) {
	manifest := authority.OperationManifest{
		Operation:     10,
		Epoch:         3,
		Publisher:     11,
		RequestKind:   2,
		Target:        42,
		Predecessor:   authority.AllocationRef{Location: 100, Identity: 7},
		Candidate:     authority.AllocationRef{Location: 200, Identity: 8},
		Cohort:        authority.AllocationRef{Location: 300, Identity: 9},
		RequestDigest: manifestVectorRequestDigest(),
		Reserved:      []authority.AllocationRef{{Location: 1000, Identity: 1}},
	}
	payload, err := authority.EncodeOperationManifest(manifest)
	require.NoError(t, err)
	require.Len(t, payload, 156)
	require.Equal(t, manifestVectorV1, hex.EncodeToString(payload))
	digest := authority.OperationManifestDigest(payload)
	require.Equal(t, "202f16400e0dd49fcba03ee79e83b6fe71f0c2ce665138133a967b4df708cb3d",
		hex.EncodeToString(digest[:]))

	parsed, err := authority.ParseOperationManifest(payload)
	require.NoError(t, err)
	require.Equal(t, manifest.Operation, parsed.Operation)
	require.Equal(t, manifest.Reserved, parsed.Reserved)
	require.Equal(t, manifest.Dependency, parsed.Dependency)
	require.Equal(t, manifest.RequestDigest, parsed.RequestDigest)

	// The same operation with one dependency is another canonical value.
	manifest.Dependency = []authority.AllocationRef{{Location: 1001, Identity: 2}}
	payload, err = authority.EncodeOperationManifest(manifest)
	require.NoError(t, err)
	require.Len(t, payload, 172)
	require.Equal(t, manifestVectorV2, hex.EncodeToString(payload))
}

// Test_OperationManifest_MaximumIsTheFrozenCapacity verifies the largest value:
// one entry per reference of the journal, no more.
func Test_OperationManifest_MaximumIsTheFrozenCapacity(t *testing.T) {
	manifest := authority.OperationManifest{
		Operation:     1,
		Epoch:         1,
		Publisher:     1,
		RequestKind:   1,
		RequestDigest: manifestVectorRequestDigest(),
	}
	for index := 0; index < authority.OperationManifestMaxEntries; index++ {
		manifest.Reserved = append(manifest.Reserved,
			authority.AllocationRef{Location: uint64(0x1000 + index), Identity: uint64(index + 1)})
	}
	payload, err := authority.EncodeOperationManifest(manifest)
	require.NoError(t, err)
	require.Len(t, payload, authority.OperationManifestMaxBytes)
	require.Equal(t, uint32(140+32*16), uint32(len(payload)))

	// One reference more is not this format.
	manifest.Reserved = append(manifest.Reserved, authority.AllocationRef{Location: 1, Identity: 1})
	_, err = authority.EncodeOperationManifest(manifest)
	require.Error(t, err)
}

// Test_OperationManifest_RefusesForeignPayloads verifies that a reader refuses
// what this format does not describe instead of reinterpreting it.
func Test_OperationManifest_RefusesForeignPayloads(t *testing.T) {
	manifest := authority.OperationManifest{
		Operation:     10,
		Epoch:         3,
		Publisher:     11,
		RequestKind:   2,
		RequestDigest: manifestVectorRequestDigest(),
		Reserved:      []authority.AllocationRef{{Location: 1000, Identity: 1}},
	}
	payload, err := authority.EncodeOperationManifest(manifest)
	require.NoError(t, err)

	foreign := append([]byte(nil), payload...)
	foreign[0] ^= 0xff
	_, err = authority.ParseOperationManifest(foreign)
	require.Error(t, err)

	short := append([]byte(nil), payload[:len(payload)-1]...)
	_, err = authority.ParseOperationManifest(short)
	require.Error(t, err)

	trailing := append(append([]byte(nil), payload...), 0)
	_, err = authority.ParseOperationManifest(trailing)
	require.Error(t, err)

	// The counters are not the entry count.
	counters := append([]byte(nil), payload...)
	counters[132] = 0
	counters[133] = 0
	counters[134] = 0
	counters[135] = 2
	_, err = authority.ParseOperationManifest(counters)
	require.Error(t, err)

	// Too short for the fixed part.
	_, err = authority.ParseOperationManifest(payload[:40])
	require.Error(t, err)
}

// Test_OperationManifest_RequiresTheIdentityWords verifies that a manifest
// without an operation, an epoch or a publisher is not encodable: those three
// are what the entry binds.
func Test_OperationManifest_RequiresTheIdentityWords(t *testing.T) {
	base := authority.OperationManifest{Epoch: 1, Publisher: 1, RequestKind: 1}
	_, err := authority.EncodeOperationManifest(base)
	require.Error(t, err)

	base.Operation = 1
	base.Epoch = 0
	_, err = authority.EncodeOperationManifest(base)
	require.Error(t, err)

	base.Epoch = 1
	base.Publisher = 0
	_, err = authority.EncodeOperationManifest(base)
	require.Error(t, err)
}
