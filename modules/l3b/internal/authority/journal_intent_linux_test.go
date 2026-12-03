package authority_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// The stored outcome words, in the order the fixture exposes them.
const (
	outcomeOperation = iota
	outcomeClass
	outcomeEpoch
	outcomeIdentity
	outcomeIncarnation
	outcomeDropSequence
	outcomeProofLocation
	outcomeProofIdentity
	outcomeTakeoverIncarnation
	outcomeTakeoverOperation
	outcomeChecksum
	outcomeState
)

// The intent cell words, in the order the fixture exposes them.
const (
	intentEpoch = iota
	intentOperation
	intentIncarnation
	intentKind
	intentArea
	intentCursor
	intentLocation
	intentIdentity
	intentState
)

// The owner triple of the reservation traced below.
const (
	o06Epoch       = uint64(3)
	o06Operation   = uint64(7001)
	o06Incarnation = uint64(17)
)

// The reservations one CreateModuleConfig admission makes, in order: the stable
// target-head slot, the module-config record, its index entry, the block-8
// extent and one outgoing-link projection.
const (
	o06HeadPublish = iota
	o06ModuleConfig
	o06IndexEntry
	o06BlockEight
	o06Projection
)

// Test_JournalIntent_PublishesBeforeTheFirstChange verifies the reservation
// intent: it names kind, area and cursor, is published by its state word, and a
// completed reservation keeps both the cursor and the reference it returned.
func Test_JournalIntent_PublishesBeforeTheFirstChange(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(2, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	layout, ok := authority.Block11LayoutOf(authority.Block11Capacity{
		MutationSlots:   2,
		EpochRecoveries: 1,
	})
	require.True(t, ok)
	require.Equal(t, uint64(40), layout.IntentOffset, "the intent array starts the extent")
	require.Equal(t, layout.IntentOffset+2*32*72, layout.D1Offset,
		"one cell per reservation precedes the receipts")

	require.Equal(t, uint64(testutils.IntentFree), fixture.IntentField(o06ModuleConfig, intentState))
	require.True(t, fixture.IntentPublish(o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation, testutils.KindAppend, 8, 4096))
	require.Equal(t, testutils.KindAppend, fixture.IntentField(o06ModuleConfig, intentKind))
	require.Equal(t, uint64(8), fixture.IntentField(o06ModuleConfig, intentArea))
	require.Equal(t, uint64(4096), fixture.IntentField(o06ModuleConfig, intentCursor),
		"the cursor is the range start")
	require.Equal(t, uint64(0), fixture.IntentField(o06ModuleConfig, intentLocation),
		"an open intent has no reference")
	require.Equal(t, testutils.IntentOpen, fixture.IntentField(o06ModuleConfig, intentState))

	require.False(t, fixture.IntentPublish(o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation, testutils.KindAppend, 8, 8192),
		"a published cell is not republished")
	require.True(t, fixture.IntentComplete(o06ModuleConfig, 4104, 501))
	require.Equal(t, uint64(4096), fixture.IntentField(o06ModuleConfig, intentCursor),
		"the cursor of the stage survives completion")
	require.Equal(t, uint64(4104), fixture.IntentField(o06ModuleConfig, intentLocation))
	require.Equal(t, uint64(501), fixture.IntentField(o06ModuleConfig, intentIdentity))
	require.Equal(t, testutils.IntentDone, fixture.IntentField(o06ModuleConfig, intentState))
	require.False(t, fixture.IntentComplete(o06ModuleConfig, 8208, 502), "a done cell is final")
}

// Test_JournalIntent_StageStoresNeverMix verifies that a stop between the stores
// of a transition leaves the evidence of exactly one stage: the cursor is never
// overwritten by the completion, and the reference is never overwritten by a new
// reservation.
func Test_JournalIntent_StageStoresNeverMix(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	// An interrupted first reservation: OPEN with the cursor, no reference.
	require.True(t, fixture.IntentPublish(o06BlockEight, o06Epoch, o06Operation, o06Incarnation, testutils.KindAppend, 8, 16384))
	require.Equal(t, uint64(16384), fixture.IntentField(o06BlockEight, intentCursor))
	require.Equal(t, uint64(0), fixture.IntentField(o06BlockEight, intentLocation))
	require.Equal(t, uint64(0), fixture.IntentField(o06BlockEight, intentIdentity))

	// The next reservation of the same admission has its own cell, so the
	// interrupted one is still readable next to it.
	require.True(t, fixture.IntentPublish(o06Projection, o06Epoch, o06Operation, o06Incarnation, testutils.KindAppend, 8, 20480))
	require.Equal(t, uint64(16384), fixture.IntentField(o06BlockEight, intentCursor),
		"a later reservation does not touch an earlier cell")
	require.Equal(t, testutils.IntentOpen, fixture.IntentField(o06BlockEight, intentState))

	// Completing the second reservation leaves the first untouched as well.
	require.True(t, fixture.IntentComplete(o06Projection, 20488, 601))
	require.Equal(t, uint64(16384), fixture.IntentField(o06BlockEight, intentCursor))
	require.Equal(t, testutils.IntentOpen, fixture.IntentField(o06BlockEight, intentState))
	require.Equal(t, uint64(20480), fixture.IntentField(o06Projection, intentCursor),
		"the completed cell keeps the range it started")
	require.Equal(t, uint64(20488), fixture.IntentField(o06Projection, intentLocation))
}

// Test_JournalIntent_RefusesIncompleteIntent verifies that a zero cursor and an
// unknown kind are refused, so a cell never opens without a range and a kind.
func Test_JournalIntent_RefusesIncompleteIntent(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		kind   uint64
		cursor uint64
	}{
		{name: "zero cursor", kind: 1, cursor: 0},
		{name: "unknown kind", kind: 9, cursor: 4096},
		{name: "no kind", kind: 0, cursor: 4096},
		{name: "zero cursor and kind", kind: 0, cursor: 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := testutils.NewBlock11Fixture(1, 1)
			require.NotNil(t, fixture)
			t.Cleanup(fixture.Close)

			require.False(t, fixture.IntentPublish(o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation, testCase.kind, 8, testCase.cursor))
			require.Equal(t, uint64(testutils.IntentFree),
				fixture.IntentField(o06ModuleConfig, intentState), "a refused intent opens nothing")
		})
	}

	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)
	require.False(t, fixture.IntentPublish(32, o06Epoch, o06Operation, o06Incarnation, testutils.KindAppend, 8, 4096),
		"the reference index is bounded")
	require.True(t, fixture.IntentPublish(o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation, testutils.KindAppend, 8, 4096))
	require.False(t, fixture.IntentComplete(o06ModuleConfig, 0, 5), "a zero location is not a reference")
	require.False(t, fixture.IntentComplete(o06ModuleConfig, 4104, 0), "a zero identity is not a reference")
}

// Test_JournalIntent_TracesOneO06Admission walks a whole CreateModuleConfig
// admission: every reservation in its own cell, in its own arena and of its own
// kind, with the target-head slot claimed before any payload and an interrupted
// head detected by an odd sequence.
func Test_JournalIntent_TracesOneO06Admission(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	type reservation struct {
		reference uint32
		kind      uint64
		area      uint64
		cursor    uint64
		location  uint64
		identity  uint64
	}
	reservations := []reservation{
		{reference: o06HeadPublish, kind: testutils.KindHeadPublish, area: 12, cursor: 3,
			location: 3, identity: 700},
		{reference: o06ModuleConfig, kind: testutils.KindAppend, area: 8,
			cursor: 4096, location: 4104, identity: 501},
		{reference: o06IndexEntry, kind: testutils.KindAppend, area: 9,
			cursor: 512, location: 520, identity: 502},
		{reference: o06BlockEight, kind: testutils.KindAppend, area: 8,
			cursor: 16384, location: 16392, identity: 503},
		{reference: o06Projection, kind: testutils.KindAppend, area: 10,
			cursor: 2048, location: 2152, identity: 504},
	}

	// Publish every intent before any payload, then complete in order: this is
	// the order the reservation step uses, and every cell is independent.
	for _, item := range reservations {
		require.True(t, fixture.IntentPublish(item.reference, o06Epoch, o06Operation, o06Incarnation, item.kind, item.area, item.cursor))
	}
	for _, item := range reservations {
		require.True(t, fixture.IntentComplete(item.reference, item.location, item.identity))
	}
	for _, item := range reservations {
		require.Equal(t, item.kind, fixture.IntentField(item.reference, intentKind))
		require.Equal(t, item.area, fixture.IntentField(item.reference, intentArea),
			"the arena of every reservation is recorded, not assumed")
		require.Equal(t, item.cursor, fixture.IntentField(item.reference, intentCursor))
		require.Equal(t, item.location, fixture.IntentField(item.reference, intentLocation))
		require.Equal(t, item.identity, fixture.IntentField(item.reference, intentIdentity))
		require.Equal(t, testutils.IntentDone, fixture.IntentField(item.reference, intentState))
	}

	// The interrupted-head discriminator: publication stores an odd sequence
	// first, so only an odd sequence proves the publish never completed.
	require.True(t, testutils.HeadInterrupted(2*3+1))
	require.False(t, testutils.HeadInterrupted(2*3+2))
}

// Test_JournalIntent_HeadPublishIsNotAReservation verifies the interrupted-head
// discriminator: parity of the sequence, never the format word.
func Test_JournalIntent_HeadPublishIsNotAReservation(t *testing.T) {
	for _, testCase := range []struct {
		sequence    uint64
		interrupted bool
	}{
		{sequence: 0, interrupted: false},
		{sequence: 1, interrupted: true},
		{sequence: 2, interrupted: false},
		{sequence: 3, interrupted: true},
		{sequence: 4, interrupted: false},
	} {
		require.Equal(t, testCase.interrupted, testutils.HeadInterrupted(testCase.sequence),
			"sequence %d", testCase.sequence)
	}
}

// normalDropWords is a well-formed normal drop: no takeover proof at all.
func normalDropWords() testutils.OutcomeWords {
	return testutils.OutcomeWords{
		Operation:    7001,
		Class:        testutils.OutcomeNormalDrop,
		Epoch:        3,
		Identity:     9001,
		Incarnation:  9002,
		DropSequence: 11,
	}
}

// takeoverWords is a well-formed accepted takeover: proof present in all three
// halves.
func takeoverWords() testutils.OutcomeWords {
	words := normalDropWords()
	words.Class = testutils.OutcomeAcceptedTakeover
	words.ProofLocation = 2
	words.ProofIdentity = 19
	words.TakeoverIncarnation = 19
	words.TakeoverOperation = 7001

	return words
}

// Test_Outcome_RefusesMismatchedClassAndProof verifies that a class and its
// takeover proof must belong together and are never corrected by the writer.
func Test_Outcome_RefusesMismatchedClassAndProof(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		words testutils.OutcomeWords
	}{
		{
			name: "normal drop carrying a proof",
			words: func() testutils.OutcomeWords {
				words := normalDropWords()
				words.ProofLocation = 2
				words.ProofIdentity = 19
				words.TakeoverIncarnation = 19
				words.TakeoverOperation = 7001

				return words
			}(),
		},
		{
			name: "takeover without a proof location",
			words: func() testutils.OutcomeWords {
				words := takeoverWords()
				words.ProofLocation = 0

				return words
			}(),
		},
		{
			name: "takeover without a proof identity",
			words: func() testutils.OutcomeWords {
				words := takeoverWords()
				words.ProofIdentity = 0

				return words
			}(),
		},
		{
			name: "takeover without a takeover incarnation",
			words: func() testutils.OutcomeWords {
				words := takeoverWords()
				words.TakeoverIncarnation = 0

				return words
			}(),
		},
		{
			name: "takeover without the proof operation",
			words: func() testutils.OutcomeWords {
				words := takeoverWords()
				words.TakeoverOperation = 0

				return words
			}(),
		},
		{
			name: "unknown class",
			words: func() testutils.OutcomeWords {
				words := normalDropWords()
				words.Class = 9

				return words
			}(),
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := testutils.NewBlock11Fixture(1, 1)
			require.NotNil(t, fixture)
			t.Cleanup(fixture.Close)

			require.False(t, fixture.SealOutcomeExplicit(testCase.words),
				"a mismatched class and proof is refused")
			require.Equal(t, testutils.ReceiptUnsealed,
				fixture.OutcomeField(outcomeState), "a refused seal leaves the record unsealed")
			require.False(t, fixture.Valid(2), "an unsealed outcome is not valid")
		})
	}
}

// Test_Outcome_ExactRepeatReturnsTheStoredRecord verifies that a repeat with the
// same confirmation returns the stored receipt and leaves every word of it
// unchanged; a single differing word is a conflict, not a repeat.
func Test_Outcome_ExactRepeatReturnsTheStoredRecord(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	words := takeoverWords()
	require.True(t, fixture.SealOutcomeExplicit(words))
	before := fixture.OutcomeSnapshot()

	// The repeat is the same confirmation word for word.
	require.True(t, fixture.OutcomeAgreesExplicit(words), "the stored receipt answers this confirmation")
	require.Equal(t, before, fixture.OutcomeSnapshot(),
		"the repeat writes nothing: every word including the checksum is unchanged")

	// One differing word at a time is a conflict, and never rewrites the record.
	conflicts := map[string]func(*testutils.OutcomeWords){
		"operation":            func(w *testutils.OutcomeWords) { w.Operation = 7002 },
		"class":                func(w *testutils.OutcomeWords) { w.Class = testutils.OutcomeUnacceptedTakeover },
		"epoch":                func(w *testutils.OutcomeWords) { w.Epoch = 4 },
		"identity":             func(w *testutils.OutcomeWords) { w.Identity = 9003 },
		"incarnation":          func(w *testutils.OutcomeWords) { w.Incarnation = 9004 },
		"drop sequence":        func(w *testutils.OutcomeWords) { w.DropSequence = 12 },
		"proof location":       func(w *testutils.OutcomeWords) { w.ProofLocation = 3 },
		"proof identity":       func(w *testutils.OutcomeWords) { w.ProofIdentity = 20 },
		"takeover incarnation": func(w *testutils.OutcomeWords) { w.TakeoverIncarnation = 20 },
		"takeover operation":   func(w *testutils.OutcomeWords) { w.TakeoverOperation = 7002 },
	}
	for name, mutate := range conflicts {
		t.Run(name, func(t *testing.T) {
			conflict := words
			mutate(&conflict)
			if conflict.Operation == 7001 && conflict.Class == words.Class {
				require.NotEqual(t, words, conflict)
			}
			require.False(t, fixture.OutcomeAgreesExplicit(conflict),
				"a differing word is a conflict")
			require.Equal(t, before, fixture.OutcomeSnapshot(),
				"a conflict never rewrites the stored confirmation")
		})
	}
}

// Test_Outcome_NormalDropAndTakeoverBothSeal verifies that the two well-formed
// shapes are accepted, so the refusals above are about the pair and not about the
// class alone.
func Test_Outcome_NormalDropAndTakeoverBothSeal(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		words testutils.OutcomeWords
	}{
		{name: "normal drop", words: normalDropWords()},
		{name: "accepted takeover", words: takeoverWords()},
		{name: "unaccepted takeover", words: func() testutils.OutcomeWords {
			words := takeoverWords()
			words.Class = testutils.OutcomeUnacceptedTakeover

			return words
		}()},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := testutils.NewBlock11Fixture(1, 1)
			require.NotNil(t, fixture)
			t.Cleanup(fixture.Close)

			require.True(t, fixture.SealOutcomeExplicit(testCase.words))
			require.Equal(t, testutils.ReceiptSealed, fixture.OutcomeField(outcomeState))
			require.Equal(t, testCase.words.Class, fixture.OutcomeField(outcomeClass))
			require.Equal(t, testCase.words.ProofLocation, fixture.OutcomeField(outcomeProofLocation))
			require.Equal(t, testCase.words.ProofIdentity, fixture.OutcomeField(outcomeProofIdentity))
			require.Equal(t, testCase.words.TakeoverIncarnation,
				fixture.OutcomeField(outcomeTakeoverIncarnation))
			require.Equal(t, testCase.words.TakeoverOperation,
				fixture.OutcomeField(outcomeTakeoverOperation))
			require.True(t, fixture.Valid(2), "the sealed receipt passes the canonical checksum")
			require.True(t, fixture.OutcomeAgreesExplicit(testCase.words))
		})
	}
}

// Test_JournalIntent_CellIsBoundToItsOwner verifies that the cell proves which
// operation wrote it, so a later occupant of the same journal slot cannot take
// the earlier evidence for its own.
func Test_JournalIntent_CellIsBoundToItsOwner(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	require.True(t, fixture.IntentPublish(
		o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation,
		testutils.KindAppend, 8, 4096,
	))
	require.Equal(t, o06Epoch, fixture.IntentField(o06ModuleConfig, intentEpoch))
	require.Equal(t, o06Operation, fixture.IntentField(o06ModuleConfig, intentOperation))
	require.Equal(t, o06Incarnation, fixture.IntentField(o06ModuleConfig, intentIncarnation))

	// The owner triple follows the cell through DONE, so a closed reservation is
	// still attributable.
	require.True(t, fixture.IntentComplete(o06ModuleConfig, 4104, 501))
	require.Equal(t, o06Epoch, fixture.IntentField(o06ModuleConfig, intentEpoch))
	require.Equal(t, o06Operation, fixture.IntentField(o06ModuleConfig, intentOperation))
	require.Equal(t, o06Incarnation, fixture.IntentField(o06ModuleConfig, intentIncarnation))

	require.True(t, fixture.IntentOwnedBy(o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation))
	// A later operation that reuses the slot index does not own this cell.
	require.False(t, fixture.IntentOwnedBy(o06ModuleConfig, o06Epoch, 7002, o06Incarnation),
		"another operation does not own the cell")
	require.False(t, fixture.IntentOwnedBy(o06ModuleConfig, o06Epoch, o06Operation, 18),
		"another publisher incarnation does not own the cell")
	require.False(t, fixture.IntentOwnedBy(o06ModuleConfig, o06Epoch+1, o06Operation, o06Incarnation),
		"another epoch does not own the cell")
	// A free cell belongs to nobody.
	require.False(t, fixture.IntentOwnedBy(o06HeadPublish, o06Epoch, o06Operation, o06Incarnation))
}

// Test_JournalIntent_PublishRequiresTheOwnerTriple verifies that a reservation
// cannot be published without naming its operation.
func Test_JournalIntent_PublishRequiresTheOwnerTriple(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		epoch       uint64
		operation   uint64
		incarnation uint64
	}{
		{name: "no epoch", operation: 7001, incarnation: 17},
		{name: "no operation", epoch: 3, incarnation: 17},
		{name: "no incarnation", epoch: 3, operation: 7001},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := testutils.NewBlock11Fixture(1, 1)
			require.NotNil(t, fixture)
			t.Cleanup(fixture.Close)

			require.False(t, fixture.IntentPublish(
				o06ModuleConfig, testCase.epoch, testCase.operation,
				testCase.incarnation, testutils.KindAppend, 8, 4096,
			))
			require.Equal(t, uint64(testutils.IntentFree),
				fixture.IntentField(o06ModuleConfig, intentState))
		})
	}
}

// Test_ReceiptRetained_BlocksReleaseWhileHeld verifies the retention rule: while
// a held settlement names a receipt, that receipt cannot be released.
func Test_ReceiptRetained_BlocksReleaseWhileHeld(t *testing.T) {
	require.False(t, testutils.ReceiptRetained(0, 1000, 10), "no held receipt retains anything")
	require.False(t, testutils.ReceiptRetained(3, 0, 0), "a zero reference is never retained")

	for index := uint32(0); index < 3; index++ {
		location := testutils.SettlementEvidence(index, 0)
		identity := testutils.SettlementEvidence(index, 1)
		require.True(t, testutils.ReceiptRetained(3, location, identity),
			"held entry %d retains its receipt", index)
	}

	require.False(t, testutils.ReceiptRetained(1, 1008, 11),
		"a receipt of a later entry is not retained by a shorter array")
	require.False(t, testutils.ReceiptRetained(3, 1000, 11),
		"the identity must match too")
}

// Test_Outcome_TakeoverRequiresTheRosterExit verifies that a takeover is proved
// by the old roster's exit, which exists before the drop, and not by the epoch
// recovery, which is written after it.
func Test_Outcome_TakeoverRequiresTheRosterExit(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	words := takeoverWords()
	require.True(t, fixture.SealOutcomeExplicit(words))

	closedAt3 := testutils.GateState{Epoch: 3, Closed: true}
	require.True(t, fixture.TakeoverProved(closedAt3, 3, 4, true),
		"the closed gate with every slot having left proves the exit")
	require.False(t, fixture.TakeoverProved(closedAt3, 3, 4, false),
		"a slot still holding the old epoch is not an exit")

	// The gate epoch and the claimed epoch are separate: a gate that stands at
	// another epoch does not prove this one, even when it is closed.
	require.False(t, fixture.TakeoverProved(closedAt3, 4, 4, true),
		"a gate closed at another epoch proves nothing")
	require.False(t, fixture.TakeoverProved(testutils.GateState{Epoch: 4, Closed: true}, 3, 4, true),
		"the same mismatch from the other side")
	require.False(t, fixture.TakeoverProved(testutils.GateState{Epoch: 3}, 3, 4, true),
		"an open gate is not a closed admission")

	require.False(t, fixture.TakeoverProved(closedAt3, 3, 0, true),
		"an empty roster proves nothing")
	require.False(t, fixture.TakeoverProved(closedAt3, 3, 2, true),
		"a roster too short to hold the named slot proves nothing")

	// A gate closed at 4 with the claimed epoch also 4 and a drained roster is
	// accepted: nothing in this predicate ties old_epoch to the epoch in which the
	// former owner actually held the slot, because the drained roster no longer
	// records it and the receipt has no epoch word. Binding them is open and
	// belongs to the working path, where the journal slot's epoch is the carrier.
	// This case is recorded as an accepted limit, not as a correct one.
	require.True(t, fixture.TakeoverProved(testutils.GateState{Epoch: 4, Closed: true}, 4, 4, true),
		"the predicate cannot tell this gate from the one that closed the old epoch")
	require.True(t, fixture.Valid(2), "the sealed receipt survives the gate moving on")
	require.True(t, fixture.OutcomeAgreesExplicit(words),
		"and the repeat still returns it unchanged")

	// A normal drop never has a takeover to prove.
	normal := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, normal)
	t.Cleanup(normal.Close)
	require.True(t, normal.SealOutcomeExplicit(normalDropWords()))
	require.False(t, normal.TakeoverProved(closedAt3, 3, 4, true),
		"a normal drop cannot be proved as a takeover")
}

// Test_Outcome_NormalDropRefusesAnyProofWord verifies that a normal drop must
// carry no proof at all: a single nonzero proof word is enough to refuse it, so
// an incomplete takeover proof cannot ride on the normal-drop class.
func Test_Outcome_NormalDropRefusesAnyProofWord(t *testing.T) {
	for name, mutate := range map[string]func(*testutils.OutcomeWords){
		"proof location":       func(w *testutils.OutcomeWords) { w.ProofLocation = 2 },
		"proof identity":       func(w *testutils.OutcomeWords) { w.ProofIdentity = 19 },
		"takeover incarnation": func(w *testutils.OutcomeWords) { w.TakeoverIncarnation = 19 },
		"takeover operation":   func(w *testutils.OutcomeWords) { w.TakeoverOperation = 7001 },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := testutils.NewBlock11Fixture(1, 1)
			require.NotNil(t, fixture)
			t.Cleanup(fixture.Close)

			words := normalDropWords()
			mutate(&words)
			require.False(t, fixture.SealOutcomeExplicit(words),
				"a normal drop with a proof word is refused")
			require.Equal(t, testutils.ReceiptUnsealed, fixture.OutcomeField(outcomeState))
		})
	}
}

// Test_Outcome_RepeatRequiresACanonicalReceipt verifies that the repeat path runs
// the canonical checksum: a receipt whose checksum was touched is not a repeat,
// even when every other word matches.
func Test_Outcome_RepeatRequiresACanonicalReceipt(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	words := takeoverWords()
	require.True(t, fixture.SealOutcomeExplicit(words))
	require.True(t, fixture.OutcomeAgreesExplicit(words))

	fixture.CorruptOutcomeChecksum()
	require.False(t, fixture.OutcomeAgreesExplicit(words),
		"a touched checksum is not an exact repeat")
	require.False(t, fixture.Valid(2), "and the receipt is not valid")
}

// Test_JournalIntent_CoversTheAppendCursorWindow verifies the gap the arena
// leaves open: the append moves the cursor before the header is written, so a
// stop in that window is covered by the intent published before the append and
// not by any record header.
func Test_JournalIntent_CoversTheAppendCursorWindow(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	// Cursor read before the append, then the append moved the cursor but the
	// header was never written.
	require.True(t, fixture.IntentPublish(
		o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation,
		testutils.KindAppend, 8, 4096,
	))
	start, end, ok := fixture.IntentTailRange(o06ModuleConfig, 4104)
	require.True(t, ok, "the open intent names the unsealed range")
	require.Equal(t, uint64(4096), start)
	require.Equal(t, uint64(4104), end)

	// A completed reservation has no tail: its reference is exact.
	require.True(t, fixture.IntentComplete(o06ModuleConfig, 4104, 501))
	_, _, ok = fixture.IntentTailRange(o06ModuleConfig, 4104)
	require.False(t, ok, "a completed reservation leaves no unsealed range")

	// A cursor ahead of the append offset is not a range this cell describes.
	require.True(t, fixture.IntentPublish(
		o06BlockEight, o06Epoch, o06Operation, o06Incarnation,
		testutils.KindAppend, 8, 8192,
	))
	_, _, ok = fixture.IntentTailRange(o06BlockEight, 4096)
	require.False(t, ok, "a cursor beyond the append offset proves nothing")
	_, _, ok = fixture.IntentTailRange(o06BlockEight, 0)
	require.False(t, ok, "a zero append offset proves nothing")
}

// Test_JournalIntent_HeadBindingSurvivesO06 verifies that the head index and the
// incarnation that claimed it are recorded before the first head byte changes, so
// O07 can find the head without deriving it from the journal slot.
func Test_JournalIntent_HeadBindingSurvivesO06(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	// The head index is 3, which is not the journal slot, so it has to be stored.
	require.True(t, fixture.IntentPublish(
		o06HeadPublish, o06Epoch, o06Operation, o06Incarnation,
		testutils.KindHeadPublish, 12, 3,
	))
	index, incarnation, ok := fixture.IntentHeadBinding(o06HeadPublish)
	require.True(t, ok)
	require.Equal(t, uint64(3), index, "the head index is recorded, not derived")
	require.Equal(t, o06Incarnation, incarnation, "the claiming incarnation is recorded")

	// It survives the rest of the admission: other reservations and a completed
	// payload do not disturb it.
	require.True(t, fixture.IntentPublish(
		o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation,
		testutils.KindAppend, 8, 4096,
	))
	require.True(t, fixture.IntentComplete(o06ModuleConfig, 4104, 501))
	index, incarnation, ok = fixture.IntentHeadBinding(o06HeadPublish)
	require.True(t, ok)
	require.Equal(t, uint64(3), index)
	require.Equal(t, o06Incarnation, incarnation)

	// A non-head reservation has no head binding, and a free cell has none.
	_, _, ok = fixture.IntentHeadBinding(o06ModuleConfig)
	require.False(t, ok, "an append reservation is not a head binding")
	_, _, ok = fixture.IntentHeadBinding(o06Projection)
	require.False(t, ok, "a free cell binds no head")
}

// Test_ReceiptRelease_FollowsTheRecoveryHold verifies the release order: a
// receipt named by a held recovery settlement is not releasable, and it becomes
// releasable only once that row no longer names it.
func Test_ReceiptRelease_FollowsTheRecoveryHold(t *testing.T) {
	location := testutils.SettlementEvidence(1, 0)
	identity := testutils.SettlementEvidence(1, 1)

	require.False(t, testutils.ReceiptReleasable(2, location, identity),
		"a named receipt is not releasable while the recovery holds it")
	require.True(t, testutils.ReceiptReleasable(1, location, identity),
		"once the naming row is gone the receipt may be released")
	require.True(t, testutils.ReceiptReleasable(2, 12345, 678),
		"an unnamed receipt is not retained at all")
	require.True(t, testutils.ReceiptReleasable(0, location, identity),
		"an empty settlement retains nothing")
}

// Test_Settlement_AtMostOneRowPerSlot verifies the M <= N bound for a single
// closure: never more rows than slots, and never two rows for one slot.
func Test_Settlement_AtMostOneRowPerSlot(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		entries   uint64
		slotCount uint64
		duplicate bool
		valid     bool
	}{
		{name: "no settled rows", entries: 0, slotCount: 4, valid: true},
		{name: "fewer rows than slots", entries: 3, slotCount: 4, valid: true},
		{name: "one row per slot", entries: 4, slotCount: 4, valid: true},
		{name: "more rows than slots", entries: 5, slotCount: 4, valid: false},
		{name: "two rows for one slot", entries: 3, slotCount: 4, duplicate: true, valid: false},
		{name: "no slots", entries: 1, slotCount: 0, valid: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.valid,
				testutils.SettlementRowsValid(testCase.entries, testCase.slotCount, testCase.duplicate))
		})
	}
}

// The stages l3b_intent_stage reports.
const (
	stageInvalid = iota
	stageFree
	stageOpen
	stagePartial
	stageDone
)

// Test_JournalIntent_StopLeavesOneUnambiguousStage verifies that a stop at any
// store leaves exactly one stage, and that a completion interrupted between its
// two stores is neither a finished reservation nor a clean open range.
func Test_JournalIntent_StopLeavesOneUnambiguousStage(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	require.Equal(t, uint64(stageFree), fixture.IntentStage(o06ModuleConfig))
	require.True(t, fixture.IntentPublish(
		o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation,
		testutils.KindAppend, 8, 4096,
	))
	require.Equal(t, uint64(stageOpen), fixture.IntentStage(o06ModuleConfig))

	// A stop after the first store of the completion.
	require.True(t, fixture.IntentPoke(o06ModuleConfig, intentLocation, 4104))
	require.Equal(t, uint64(stagePartial), fixture.IntentStage(o06ModuleConfig),
		"a half-written reference is its own stage")
	_, _, tail := fixture.IntentTailRange(o06ModuleConfig, 4104)
	require.False(t, tail, "a partial reference is not a clean open range")

	// The second store completes it, and only then is the reservation done. The
	// state word is the completion: both reference words without it are still a
	// partial cell, so the completion is asked of the helper that stores it.
	require.True(t, fixture.IntentComplete(o06ModuleConfig, 4104, 501))
	require.Equal(t, uint64(stageDone), fixture.IntentStage(o06ModuleConfig))

	// A reference outside the array belongs to no cell at all.
	require.Equal(t, uint64(stageInvalid), fixture.IntentStage(32),
		"an out-of-range index is not a stage")
}

// The results of resolving an interrupted completion.
const (
	partialInvalid = iota
	partialCompleted
	partialUnfinished
	partialUnresolved
)

// The resolver's findings.
const (
	recordUnresolved = iota
	recordAbsent
	recordPresent
)

// Test_JournalIntent_PartialReferenceIsResolved verifies that an interrupted
// completion is parsed, not ignored, and that a resolver that failed is not read
// as a proved absence.
func Test_JournalIntent_PartialReferenceIsResolved(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	// A clean open cell is not a partial completion.
	require.True(t, fixture.IntentPublish(
		o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation,
		testutils.KindAppend, 8, 4096,
	))
	require.Equal(t, uint64(partialInvalid), fixture.IntentResolvePartial(
		o06ModuleConfig,
		testutils.PartialResolution{Area: 8, ArenaBytes: 8192, State: recordAbsent},
	), "a clean open cell has no written reference to resolve")

	require.True(t, fixture.IntentPoke(o06ModuleConfig, intentLocation, 4104))
	base := testutils.PartialResolution{
		Area: 8, ArenaBytes: 8192, State: recordPresent,
		Sealed: true, Operation: o06Operation, Identity: 501,
	}

	require.Equal(t, uint64(partialCompleted), fixture.IntentResolvePartial(o06ModuleConfig, base),
		"a sealed record of this operation means the reservation finished")

	unsealed := base
	unsealed.Sealed = false
	require.Equal(t, uint64(partialUnfinished), fixture.IntentResolvePartial(o06ModuleConfig, unsealed),
		"an unsealed record there is the unsealed tail")

	absent := base
	absent.State = recordAbsent
	require.Equal(t, uint64(partialUnfinished), fixture.IntentResolvePartial(o06ModuleConfig, absent),
		"absence proved in that area is the unsealed tail")

	unresolved := base
	unresolved.State = recordUnresolved
	require.Equal(t, uint64(partialUnresolved), fixture.IntentResolvePartial(o06ModuleConfig, unresolved),
		"a resolver that failed is not proof of absence")

	otherArea := base
	otherArea.Area = 9
	require.Equal(t, uint64(partialInvalid), fixture.IntentResolvePartial(o06ModuleConfig, otherArea),
		"another area is not the area the cell names")

	otherOperation := base
	otherOperation.Operation = 7002
	require.Equal(t, uint64(partialInvalid), fixture.IntentResolvePartial(o06ModuleConfig, otherOperation),
		"a sealed record of another operation cannot be interpreted")

	// The identity can only disagree once the cell carries one: a partial cell
	// that has written only its location has nothing to compare against.
	require.True(t, fixture.IntentPoke(o06ModuleConfig, intentIdentity, 501))
	otherIdentity := base
	otherIdentity.Identity = 999
	require.Equal(t, uint64(partialInvalid), fixture.IntentResolvePartial(o06ModuleConfig, otherIdentity),
		"an identity that disagrees with the cell cannot be interpreted")

	tooSmall := base
	tooSmall.ArenaBytes = 4112
	require.Equal(t, uint64(partialUnresolved), fixture.IntentResolvePartial(o06ModuleConfig, tooSmall),
		"a record that does not fit the area is not resolved")

	// A reported absence is only a tail when the cell's own position lies in the
	// area that was searched; otherwise nothing about this reservation is proved.
	outsidePosition := absent
	outsidePosition.ArenaBytes = 4103
	require.Equal(t, uint64(partialUnresolved),
		fixture.IntentResolvePartial(o06ModuleConfig, outsidePosition),
		"an absence in an area that does not hold the position proves nothing")

	// One past the last byte is not a start: an append reserves a non-zero size
	// and returns the record start, so the start is always inside the area.
	lastByte := absent
	lastByte.ArenaBytes = 4104
	require.Equal(t, uint64(partialUnresolved),
		fixture.IntentResolvePartial(o06ModuleConfig, lastByte),
		"a position at the end of the area is not a reservation start")

	// A result the predicate does not recognise cannot stand in for PRESENT, even
	// when a sealed record is handed over with it.
	unrecognised := base
	unrecognised.State = 7
	require.Equal(t, uint64(partialInvalid),
		fixture.IntentResolvePartial(o06ModuleConfig, unrecognised),
		"an unrecognised resolver result is refused")

	// A finished reservation is not a partial completion either.
	require.True(t, fixture.IntentComplete(o06ModuleConfig, 4104, 501))
	require.Equal(t, uint64(stageDone), fixture.IntentStage(o06ModuleConfig))
	require.Equal(t, uint64(partialInvalid), fixture.IntentResolvePartial(o06ModuleConfig, base))
}

// Test_JournalIntent_ReadsRefuseAnotherOwner verifies that the read helpers
// themselves check the owner, so a caller cannot take an earlier reservation for
// its own even if it skips the explicit ownership gate.
func Test_JournalIntent_ReadsRefuseAnotherOwner(t *testing.T) {
	fixture := testutils.NewBlock11Fixture(1, 1)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	require.True(t, fixture.IntentPublish(
		o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation,
		testutils.KindAppend, 8, 4096,
	))

	_, ok := fixture.IntentOpenBy(o06ModuleConfig, o06Epoch, 7002, o06Incarnation)
	require.False(t, ok, "another operation reads nothing")
	_, ok = fixture.IntentOpenBy(o06ModuleConfig, o06Epoch+1, o06Operation, o06Incarnation)
	require.False(t, ok, "another epoch reads nothing")
	_, ok = fixture.IntentOpenBy(o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation+1)
	require.False(t, ok, "another incarnation reads nothing")
	cursor, ok := fixture.IntentOpenBy(o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation)
	require.True(t, ok)
	require.Equal(t, uint64(4096), cursor)

	require.True(t, fixture.IntentComplete(o06ModuleConfig, 4104, 501))
	_, _, ok = fixture.IntentDoneBy(o06ModuleConfig, o06Epoch, 7002, o06Incarnation)
	require.False(t, ok, "another operation reads no reference")
	location, identity, ok := fixture.IntentDoneBy(
		o06ModuleConfig, o06Epoch, o06Operation, o06Incarnation,
	)
	require.True(t, ok)
	require.Equal(t, uint64(4104), location)
	require.Equal(t, uint64(501), identity)
}

// The retention answers.
const (
	retentionUnknown  = iota // 0
	retentionRetained        // 1
	retentionFree            // 2
)

// Test_ReceiptRetention_UsesTheRecordRowCount verifies that the held rows come
// from the sealed recovery record, and that an absent or unreadable record is not
// read as "nothing is held".
func Test_ReceiptRetention_UsesTheRecordRowCount(t *testing.T) {
	location := testutils.SettlementEvidence(1, 0)
	identity := testutils.SettlementEvidence(1, 1)

	require.Equal(t, uint64(retentionRetained),
		testutils.ReceiptRetentionInEpoch(true, true, 2, location, identity),
		"the row is inside the recorded count")
	require.Equal(t, uint64(retentionFree),
		testutils.ReceiptRetentionInEpoch(true, true, 1, location, identity),
		"a count that does not reach the row holds nothing")
	require.Equal(t, uint64(retentionFree),
		testutils.ReceiptRetentionInEpoch(true, true, 0, location, identity),
		"a sealed record with no rows proves emptiness")

	require.Equal(t, uint64(retentionUnknown),
		testutils.ReceiptRetentionInEpoch(false, true, 2, location, identity),
		"an absent record is not proof of emptiness")
	require.Equal(t, uint64(retentionUnknown),
		testutils.ReceiptRetentionInEpoch(true, false, 2, location, identity),
		"an unsealed record is not proof of anything")
	require.Equal(t, uint64(retentionUnknown),
		testutils.ReceiptRetentionInEpoch(true, true, 2, 0, 0),
		"a zero receipt references nothing")
}
