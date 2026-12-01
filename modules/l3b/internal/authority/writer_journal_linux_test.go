package authority_test

import (
	authority "github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"testing"

	"github.com/stretchr/testify/require"
)

// ref names one exact record.
func ref(location, identity uint64) authority.AllocationRef {
	return authority.AllocationRef{Location: location, Identity: identity}
}

// journalRequest returns one complete reservation request.
func journalRequest(operation uint64) authority.JournalRequest {
	return authority.JournalRequest{
		Operation:   operation,
		Publisher:   21,
		Cohort:      5,
		RequestKind: 3,
		Target:      33,
		Predecessor: ref(512, 9),
		Candidate:   ref(1024, 17),
		Reserved:    []authority.AllocationRef{ref(1024, 17), ref(1088, 18)},
		Dependency:  []authority.AllocationRef{ref(512, 9), ref(576, 10)},
	}
}

// appendJournal reserves one operation and returns its record.
func appendJournal(t *testing.T, arena *authority.WriterArena, request authority.JournalRequest) *authority.Mutation {
	t.Helper()
	index, err := arena.JournalAppend(request)
	require.NoError(t, err)
	record, err := arena.MutationSlot(index)
	require.NoError(t, err)

	return record
}

// TestWriterArena_Journal verifies that every required field is recorded and
// that the phase edges are the explicit ones.
func TestWriterArena_Journal(t *testing.T) {
	arena := writerArena(t, 2, 2)
	request := journalRequest(101)
	record := appendJournal(t, arena, request)

	require.Equal(t, uint64(101), record.Operation())
	require.Equal(t, uint64(1), record.State())

	snapshot := record.Snapshot()
	require.Equal(t, uint64(0), snapshot.Sequence)
	require.Equal(t, request.Publisher, snapshot.Publisher)
	require.Equal(t, request.Cohort, snapshot.Cohort)
	require.Equal(t, request.RequestKind, snapshot.RequestKind)
	require.Equal(t, request.Target, snapshot.Target)
	require.Equal(t, request.Predecessor, snapshot.Predecessor)
	require.Equal(t, request.Candidate, snapshot.Candidate)
	require.Equal(t, request.Reserved, snapshot.Reserved)
	require.Equal(t, request.Dependency, snapshot.Dependency)
	require.Equal(t, uint64(0), snapshot.AcceptedResultKind)
	require.Zero(t, snapshot.D1Receipt)
	require.Zero(t, snapshot.CPDropReceipt)

	second := appendJournal(t, arena, journalRequest(102))
	require.Equal(t, uint64(1), second.Snapshot().Sequence)

	// A full journal keeps its live records: the next operation is refused.
	_, err := arena.JournalAppend(journalRequest(103))
	require.ErrorIs(t, err, authority.ErrWriterArena)

	// The fixed order. Acceptance has its own primitive and is not reachable
	// from the seal steps.
	require.True(t, record.Seal())
	require.True(t, record.Seal(), "a repeated seal is idempotent")
	require.False(t, record.Accept(), "acceptance needs D1 adoption")

	receipt := ref(2048, 41)
	require.True(t, record.AdoptD1(receipt))
	require.True(t, record.AdoptD1(receipt), "a repeated adoption is idempotent")
	require.False(t, record.AdoptD1(ref(2112, 42)), "another receipt is refused")
	require.False(t, record.Seal(), "the seal phase cannot go backwards")

	require.NoError(t, arena.SetAcceptedRoot(request.Predecessor))
	require.True(t, record.Accept())
	require.Equal(t, uint64(4), record.State())
	require.True(t, record.Accept(), "a repeated acceptance is idempotent")

	snapshot = record.Snapshot()
	require.Equal(t, request.Candidate, snapshot.AcceptedResult)
	require.Equal(t, uint64(1), snapshot.AcceptedResultKind)
	root, err := arena.AcceptedRoot()
	require.NoError(t, err)
	require.Equal(t, request.Candidate, root)

	// An accepted operation cannot be abandoned.
	require.False(t, record.Abandon())

	drop := ref(3072, 61)
	require.False(t, record.RecordCPDrop(102, drop), "another operation")
	require.True(t, record.RecordCPDrop(101, drop))
	require.Equal(t, uint64(5), record.State())
	require.Equal(t, drop, record.Snapshot().CPDropReceipt)
	require.True(t, record.RecordCPDrop(101, drop), "a repeated drop is idempotent")
}

// TestWriterArena_JournalAbandon covers the crash/phase matrix of a
// never-published operation: every pre-acceptance phase settles only with the
// predecessor proof, and any uncertainty retains the evidence.
func TestWriterArena_JournalAbandon(t *testing.T) {
	phases := []struct {
		name    string
		advance func(t *testing.T, record *authority.Mutation)
	}{
		{"reserved", func(t *testing.T, record *authority.Mutation) {}},
		{"sealed", func(t *testing.T, record *authority.Mutation) {
			require.True(t, record.Seal())
		}},
		{"d1 adopted", func(t *testing.T, record *authority.Mutation) {
			require.True(t, record.Seal())
			require.True(t, record.AdoptD1(ref(2048, 41)))
		}},
	}
	for _, phase := range phases {
		t.Run(phase.name, func(t *testing.T) {
			arena := writerArena(t, 2, 1)
			request := journalRequest(201)
			record := appendJournal(t, arena, request)
			phase.advance(t, record)
			require.NoError(t, arena.SetAcceptedRoot(request.Predecessor))

			require.True(t, record.Abandon())
			require.Equal(t, uint64(5), record.State())

			snapshot := record.Snapshot()
			require.Equal(t, request.Predecessor, snapshot.AcceptedResult)
			require.Equal(t, uint64(2), snapshot.AcceptedResultKind)
			require.True(t, record.Abandon(), "abandon is idempotent")
		})
	}

	t.Run("wrong root", func(t *testing.T) {
		arena := writerArena(t, 2, 1)
		record := appendJournal(t, arena, journalRequest(202))
		require.NoError(t, arena.SetAcceptedRoot(ref(4096, 71)))

		require.False(t, record.Abandon())
		require.Equal(t, uint64(1), record.State())
		require.Equal(t, uint64(0), record.Snapshot().AcceptedResultKind)
	})

	t.Run("unset root", func(t *testing.T) {
		arena := writerArena(t, 2, 1)
		record := appendJournal(t, arena, journalRequest(203))

		require.False(t, record.Abandon(), "uncertainty retains the evidence")
		require.Equal(t, uint64(1), record.State())
	})

	t.Run("accepted", func(t *testing.T) {
		arena := writerArena(t, 2, 1)
		request := journalRequest(204)
		record := appendJournal(t, arena, request)
		require.True(t, record.Seal())
		require.True(t, record.AdoptD1(ref(2048, 41)))
		require.NoError(t, arena.SetAcceptedRoot(request.Predecessor))
		require.True(t, record.Accept())

		require.False(t, record.Abandon())
		require.Equal(t, uint64(4), record.State())
	})
}

// TestWriterArena_JournalAccept verifies that acceptance runs only from
// D1_ADOPTED and only when the accepted root is the exact predecessor.
func TestWriterArena_JournalAccept(t *testing.T) {
	arena := writerArena(t, 2, 3)
	request := journalRequest(301)
	record := appendJournal(t, arena, request)
	require.NoError(t, arena.SetAcceptedRoot(request.Predecessor))

	require.False(t, record.Accept(), "RESERVED does not accept")
	require.True(t, record.Seal())
	require.False(t, record.Accept(), "SEALED does not accept")

	require.True(t, record.AdoptD1(ref(2048, 41)))
	require.NoError(t, arena.SetAcceptedRoot(ref(4096, 71)))
	require.False(t, record.Accept(), "a different root refuses")
	require.Equal(t, uint64(3), record.State())
	root, err := arena.AcceptedRoot()
	require.NoError(t, err)
	require.Equal(t, ref(4096, 71), root)

	require.NoError(t, arena.SetAcceptedRoot(request.Predecessor))
	require.True(t, record.Accept())
	require.Equal(t, uint64(4), record.State())

	// The next operation records the published candidate as its predecessor.
	next := appendJournal(t, arena, authority.JournalRequest{
		Operation:   302,
		Publisher:   21,
		RequestKind: 3,
		Predecessor: request.Candidate,
		Candidate:   ref(1536, 25),
	})
	require.True(t, next.Seal())
	require.True(t, next.AdoptD1(ref(2176, 43)))
	require.True(t, next.Accept())
	root, err = arena.AcceptedRoot()
	require.NoError(t, err)
	require.Equal(t, ref(1536, 25), root)

	// A stale predecessor is refused.
	stale := appendJournal(t, arena, authority.JournalRequest{
		Operation:   303,
		Publisher:   21,
		RequestKind: 3,
		Predecessor: request.Predecessor,
		Candidate:   ref(1600, 26),
	})
	require.True(t, stale.Seal())
	require.True(t, stale.AdoptD1(ref(2240, 44)))
	require.False(t, stale.Accept())
	require.Equal(t, uint64(3), stale.State())
}

// TestWriterArena_JournalCPDrop verifies the exact-operation, exact-phase CP
// drop and its idempotency.
func TestWriterArena_JournalCPDrop(t *testing.T) {
	arena := writerArena(t, 2, 1)
	request := journalRequest(401)
	record := appendJournal(t, arena, request)
	drop := ref(3072, 61)

	require.False(t, record.RecordCPDrop(401, drop), "RESERVED has not accepted")
	require.True(t, record.Seal())
	require.False(t, record.RecordCPDrop(401, drop), "SEALED has not accepted")
	require.True(t, record.AdoptD1(ref(2048, 41)))
	require.False(t, record.RecordCPDrop(401, drop), "D1_ADOPTED has not accepted")

	require.NoError(t, arena.SetAcceptedRoot(request.Predecessor))
	require.True(t, record.Accept())

	require.False(t, record.RecordCPDrop(402, drop), "another operation")
	require.Equal(t, uint64(4), record.State())
	require.Zero(t, record.Snapshot().CPDropReceipt)
	require.False(t, record.RecordCPDrop(401, authority.AllocationRef{}), "a zero receipt")

	require.True(t, record.RecordCPDrop(401, drop))
	require.Equal(t, uint64(5), record.State())
	require.Equal(t, drop, record.Snapshot().CPDropReceipt)
}

// TestWriterArena_JournalRefs verifies that a request is refused rather than
// recorded partially, and that a refusal does not consume a slot.
func TestWriterArena_JournalRefs(t *testing.T) {
	arena := writerArena(t, 2, 1)

	tooMany := journalRequest(501)
	tooMany.Reserved = make([]authority.AllocationRef, 17)
	for index := range tooMany.Reserved {
		tooMany.Reserved[index] = ref(uint64(1024+index*64), uint64(17+index))
	}
	_, err := arena.JournalAppend(tooMany)
	require.ErrorIs(t, err, authority.ErrWriterArena)

	missing := journalRequest(502)
	missing.Reserved[0] = authority.AllocationRef{}
	_, err = arena.JournalAppend(missing)
	require.ErrorIs(t, err, authority.ErrWriterArena)

	same := journalRequest(503)
	same.Candidate = same.Predecessor
	_, err = arena.JournalAppend(same)
	require.ErrorIs(t, err, authority.ErrWriterArena)

	zeroOperation := journalRequest(0)
	_, err = arena.JournalAppend(zeroOperation)
	require.ErrorIs(t, err, authority.ErrWriterArena)

	zeroPublisher := journalRequest(504)
	zeroPublisher.Publisher = 0
	_, err = arena.JournalAppend(zeroPublisher)
	require.ErrorIs(t, err, authority.ErrWriterArena)

	// None of the refusals consumed a slot.
	record := appendJournal(t, arena, journalRequest(505))
	require.Equal(t, uint64(0), record.Snapshot().Sequence)
}

// TestWriterArena_JournalExhaustion verifies that a settled slot is still not
// reused inside an open epoch.
func TestWriterArena_JournalExhaustion(t *testing.T) {
	arena := writerArena(t, 2, 1)
	request := journalRequest(601)
	record := appendJournal(t, arena, request)
	require.True(t, record.Seal())
	require.True(t, record.AdoptD1(ref(2048, 41)))
	require.NoError(t, arena.SetAcceptedRoot(request.Predecessor))
	require.True(t, record.Accept())
	require.True(t, record.RecordCPDrop(601, ref(3072, 61)))
	require.Equal(t, uint64(5), record.State())

	_, err := arena.JournalAppend(journalRequest(602))
	require.ErrorIs(t, err, authority.ErrWriterArena, "slots are not recycled in an epoch")
}
