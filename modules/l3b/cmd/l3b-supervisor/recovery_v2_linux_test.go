package main

import (
	"errors"
	"testing"
)

// fakeEpochRecovery is the whole surface the branch can reach: it has no method
// that closes the write domain, stops a child, writes a drop or records a pointer
// release, because none of those exists in this slice.
type fakeEpochRecovery struct {
	admissionErr error
	closed       bool
}

func (m *fakeEpochRecovery) CloseAdmissionForEpoch(uint64) error {
	m.closed = true
	return m.admissionErr
}

func Test_RecoverClosedEpoch_StopsBeforeTheWriteDomain(t *testing.T) {
	tests := []struct {
		name       string
		owner      *fakeEpochRecovery
		wantErr    error
		wantAbsent []error
	}{
		{
			name:  "a closed gate still stops at the unproved write domain",
			owner: &fakeEpochRecovery{},
			// The domain proof comes before the stop, so an unproved domain is
			// reported together with the other missing producers.
			wantErr: errRecoveryDomain,
		},
		{
			name:       "an unconfirmed closure stops before the domain question",
			owner:      &fakeEpochRecovery{admissionErr: errors.New("gate is open at another epoch")},
			wantErr:    errRecoveryAdmission,
			wantAbsent: []error{errRecoveryDomain, errRecoveryRelease, errRecoveryDrop},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := recoverClosedEpoch(test.owner, 7)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
			for _, absent := range test.wantAbsent {
				if errors.Is(err, absent) {
					t.Fatalf("error unexpectedly wraps %v: %v", absent, err)
				}
			}
			if !test.owner.closed && test.wantErr != errRecoveryAdmission {
				t.Fatal("the gate step was not attempted")
			}
		})
	}
}

func Test_RecoverClosedEpoch_RefusesMissingInputs(t *testing.T) {
	if err := recoverClosedEpoch(nil, 7); err == nil {
		t.Fatal("a missing owner must be refused")
	}
	if err := recoverClosedEpoch(&fakeEpochRecovery{}, 0); err == nil {
		t.Fatal("a zero epoch must be refused")
	}
}
