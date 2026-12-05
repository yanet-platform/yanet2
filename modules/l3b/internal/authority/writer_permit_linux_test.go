package authority_test

import (
	"encoding/binary"
	authority "github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// Permit bindings used by every test below.
const (
	permitEpoch      = uint64(3)
	permitInstance   = uint64(7)
	permitOwner      = uint64(11)
	permitKind       = uint64(1)
	permitObjectName = "edge"
)

// permitEntropy returns 28 deterministic bytes for one issuance.
func permitEntropy(seed byte) []byte {
	entropy := make([]byte, 28)
	for index := range entropy {
		entropy[index] = seed + byte(index)
	}

	return entropy
}

// issuePermitAt issues one grant with an explicit clock and interval.
func issuePermitAt(
	t *testing.T,
	arena *authority.WriterArena,
	now, absenceStart, absenceEnd uint64,
	seed byte,
) []byte {
	t.Helper()
	token, issued := arena.PermitIssueAt(
		permitEpoch, permitInstance, permitOwner, permitKind,
		permitObjectName, absenceStart, absenceEnd, now, permitEntropy(seed),
	)
	require.True(t, issued)

	return token
}

// checkPermit classifies one request at an explicit clock.
func checkPermit(
	arena *authority.WriterArena,
	request []byte,
	now uint64,
) authority.PermitCheck {
	return arena.PermitCheckRequest(
		request, permitKind, permitObjectName,
		permitInstance, permitEpoch, 10, 20, now,
	)
}

// TestPermit_RequestLengths covers the frozen 1..256-byte request field and the
// issued 32-byte value, matching design :141 and :566.
func TestPermit_RequestLengths(t *testing.T) {
	arena := writerArena(t, 4, 2)
	issued := issuePermitAt(t, arena, 1000, 10, 20, 0xa0)

	testCases := []struct {
		name    string
		request []byte
		expect  authority.PermitCheck
	}{
		{"empty", []byte{}, authority.PermitInvalidArgument},
		{"one byte", []byte{0x01}, authority.PermitAborted},
		{"thirty one", make([]byte, 31), authority.PermitAborted},
		{"unknown thirty two", make([]byte, 32), authority.PermitAborted},
		{"thirty three", make([]byte, 33), authority.PermitAborted},
		{"two hundred fifty six", make([]byte, 256), authority.PermitAborted},
		{"two hundred fifty seven", make([]byte, 257), authority.PermitInvalidArgument},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expect, checkPermit(arena, tc.request, 1000))
		})
	}

	require.Equal(t, authority.PermitAccepted, checkPermit(arena, issued, 1000))

	// One changed byte of the issued value matches no grant.
	tampered := append([]byte(nil), issued...)
	tampered[20] ^= 0xff
	require.Equal(t, authority.PermitAborted, checkPermit(arena, tampered, 1000))

	// A well-shaped value naming a slot outside the capacity is Aborted.
	beyond := append([]byte(nil), issued...)
	beyond[0] = 0xff
	require.Equal(t, authority.PermitAborted, checkPermit(arena, beyond, 1000))
}

// TestPermit_TokenEncoding pins the native slot prefix and CSPRNG payload.
func TestPermit_TokenEncoding(t *testing.T) {
	arena := writerArena(t, 4, 2)
	firstEntropy := permitEntropy(0x40)
	first, issued := arena.PermitIssueAt(
		permitEpoch, permitInstance, permitOwner, permitKind,
		permitObjectName, 10, 20, 1000, firstEntropy,
	)
	require.True(t, issued)
	require.Equal(t, uint32(0), binary.NativeEndian.Uint32(first[:4]))
	require.Equal(t, firstEntropy, first[4:])

	secondEntropy := permitEntropy(0x60)
	second, issued := arena.PermitIssueAt(
		permitEpoch, permitInstance, permitOwner, permitKind,
		permitObjectName, 10, 20, 1000, secondEntropy,
	)
	require.True(t, issued)
	require.Equal(t, uint32(1), binary.NativeEndian.Uint32(second[:4]))
	require.Equal(t, secondEntropy, second[4:])
}

// TestPermit_Bindings verifies that every binding is rechecked: kind, name,
// instance, epoch and the absence interval.
func TestPermit_Bindings(t *testing.T) {
	arena := writerArena(t, 4, 2)
	issued := issuePermitAt(t, arena, 1000, 10, 20, 0xb0)
	_, wrongEpochIssued := arena.PermitIssueAt(
		permitEpoch+1, permitInstance, permitOwner, permitKind,
		permitObjectName, 10, 20, 1000, permitEntropy(0xb1),
	)
	require.False(t, wrongEpochIssued)

	require.Equal(t, authority.PermitAccepted, checkPermit(arena, issued, 1000))

	otherKind := arena.PermitCheckRequest(
		issued, permitKind+1, permitObjectName, permitInstance, permitEpoch, 10, 20, 1000,
	)
	require.Equal(t, authority.PermitAborted, otherKind)

	otherName := arena.PermitCheckRequest(
		issued, permitKind, "edge-internal", permitInstance, permitEpoch, 10, 20, 1000,
	)
	require.Equal(t, authority.PermitAborted, otherName)

	otherInstance := arena.PermitCheckRequest(
		issued, permitKind, permitObjectName, permitInstance+1, permitEpoch, 10, 20, 1000,
	)
	require.Equal(t, authority.PermitAborted, otherInstance)

	otherEpoch := arena.PermitCheckRequest(
		issued, permitKind, permitObjectName, permitInstance, permitEpoch+1, 10, 20, 1000,
	)
	require.Equal(t, authority.PermitAborted, otherEpoch)

	otherInterval := arena.PermitCheckRequest(
		issued, permitKind, permitObjectName, permitInstance, permitEpoch, 10, 21, 1000,
	)
	require.Equal(t, authority.PermitAborted, otherInterval)
}

// TestPermit_Lifetime verifies the exact 300000 ms lifetime and the readback.
func TestPermit_Lifetime(t *testing.T) {
	require.Equal(t, uint32(300000), authority.PermitLifetimeMS)

	arena := writerArena(t, 4, 2)
	issued := issuePermitAt(t, arena, 1000, 10, 20, 0xc0)

	require.Equal(t, authority.PermitAccepted, checkPermit(arena, issued, 1000+299999))
	require.Equal(t, authority.PermitAborted, checkPermit(arena, issued, 1000+300000))
}

// TestPermit_IssueClassifiesCapacity verifies that production issuance keeps a
// full registry distinct from an unavailable
func TestPermit_IssueClassifiesCapacity(t *testing.T) {
	arena := writerArena(t, 1, 1)

	token, err := arena.PermitIssue(
		permitEpoch,
		permitInstance,
		permitOwner,
		permitKind,
		permitObjectName,
		10,
		20,
	)
	require.NoError(t, err)
	require.Len(t, token, 32)
	require.Equal(t, uint64(1), arena.PermitIssued())

	_, err = arena.PermitIssue(
		permitEpoch,
		permitInstance,
		permitOwner,
		permitKind,
		permitObjectName,
		10,
		20,
	)
	require.ErrorIs(t, err, authority.ErrPermitCapacity)
}

// TestPermit_ExpiryOverflow verifies that an unrepresentable expiry issues
// nothing instead of wrapping into the past.
func TestPermit_ExpiryOverflow(t *testing.T) {
	arena := writerArena(t, 4, 2)
	before := arena.PermitIssued()

	_, issued := arena.PermitIssueAt(
		permitEpoch, permitInstance, permitOwner, permitKind,
		permitObjectName, 10, 20, math.MaxUint64-100, permitEntropy(0xd0),
	)
	require.False(t, issued)
	require.Equal(t, before, arena.PermitIssued(), "a refused issuance creates no grant")

	// The registry is still usable afterwards.
	issuePermitAt(t, arena, 1000, 10, 20, 0xd1)
	require.Equal(t, before+1, arena.PermitIssued())
}

// TestPermit_OwnerTransition verifies that a new owner invalidates the grants of
// the previous one.
func TestPermit_OwnerTransition(t *testing.T) {
	arena := writerArena(t, 2, 2)
	first := issuePermitAt(t, arena, 1000, 10, 20, 0xe0)
	second := issuePermitAt(t, arena, 1000, 10, 20, 0xe1)

	require.Equal(t, uint64(2), arena.PermitInvalidateOwner(permitOwner))
	require.Equal(t, authority.PermitAborted, checkPermit(arena, first, 1000))
	require.Equal(t, authority.PermitAborted, checkPermit(arena, second, 1000))

	// The next owner can issue again, and the old tokens stay dead.
	next, issued := arena.PermitIssueAt(
		permitEpoch, permitInstance, permitOwner+1, permitKind,
		permitObjectName, 10, 20, 1000, permitEntropy(0xe2),
	)
	require.True(t, issued)
	// The create request does not carry the owner; ownership is a grant property
	// that the transition already invalidated above.
	require.Equal(t, authority.PermitAccepted, arena.PermitCheckRequest(
		next, permitKind, permitObjectName, permitInstance, permitEpoch, 10, 20, 1000,
	))
}

// TestPermit_CapacityAndReuse verifies that a live grant is never evicted and
// that an expired slot is reused safely.
func TestPermit_CapacityAndReuse(t *testing.T) {
	arena := writerArena(t, 1, 1)
	first := issuePermitAt(t, arena, 1000, 10, 20, 0xf0)

	// The slot is live: no eviction, and the same request still works.
	_, issued := arena.PermitIssueAt(
		permitEpoch, permitInstance, permitOwner, permitKind,
		permitObjectName, 10, 20, 1000, permitEntropy(0xf1),
	)
	require.False(t, issued, "a live grant must not be evicted")
	require.Equal(t, authority.PermitAccepted, checkPermit(arena, first, 1000))

	// Once it expired the slot is reused, and the old token stays dead.
	later := uint64(1000) + 300000
	second := issuePermitAt(t, arena, later, 10, 20, 0xf2)
	require.NotEqual(t, first, second)
	require.Equal(t, authority.PermitAborted, checkPermit(arena, first, later))
	require.Equal(t, authority.PermitAccepted, checkPermit(arena, second, later))
}

// TestPermit_ConsumeFencesIntervals verifies atomic consumption and complete
// invalidation of the preceding absence interval.
func TestPermit_ConsumeFencesIntervals(t *testing.T) {
	arena := writerArena(t, 4, 2)
	earlier := issuePermitAt(t, arena, 1000, 10, 20, 0x10)
	accepted := issuePermitAt(t, arena, 1000, 30, 40, 0x20)
	sameInterval := issuePermitAt(t, arena, 1000, 30, 40, 0x30)

	consumed := arena.PermitConsume(
		accepted, permitKind, permitObjectName,
		permitInstance, permitEpoch, 30, 40, 1000,
	)
	require.True(t, consumed)

	// The consumed grant and every preceding interval are gone.
	require.Equal(t, authority.PermitAborted, checkPermit(arena, accepted, 1000))
	require.Equal(t, authority.PermitAborted, arena.PermitCheckRequest(
		earlier, permitKind, permitObjectName, permitInstance, permitEpoch, 10, 20, 1000,
	))

	// A grant of the same interval keeps its own validity.
	require.Equal(t, authority.PermitAccepted, arena.PermitCheckRequest(
		sameInterval, permitKind, permitObjectName, permitInstance, permitEpoch, 30, 40, 1000,
	))

	// A second consumption of the same value is refused.
	require.False(t, arena.PermitConsume(
		accepted, permitKind, permitObjectName,
		permitInstance, permitEpoch, 30, 40, 1000,
	))
}
