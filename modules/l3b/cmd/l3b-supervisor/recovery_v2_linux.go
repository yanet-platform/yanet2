package main

import (
	"errors"
	"fmt"
)

// Refusals of the closed-epoch branch. Each one names the link that failed, so a
// caller can tell a failed proof from a missing producer.
var (
	errRecoveryAdmission = errors.New("publisher-v2 recovery: admission is not confirmed closed for the exact epoch")
	errRecoveryDomain    = errors.New("publisher-v2 recovery: the v2 write domain is not proved closed for the assignment of the old control plane")
	errRecoveryRelease   = errors.New("publisher-v2 recovery: nothing records that the control plane released its preparation pointers")
	errRecoveryDrop      = errors.New("publisher-v2 recovery: no writer seals the exact CP drop")
)

// epochRecovery is the owner surface the recovery slice needs.
//
// It carries the one step this branch can prove. The later steps - stop, exit
// proof, fenced close, root pre-check - remain implemented on the owner but are
// not part of the chain while the branch refuses before them.
type epochRecovery interface {
	CloseAdmissionForEpoch(epoch uint64) error
}

// recoverClosedEpoch runs Design §4.1 as far as this slice can prove it.
//
// The closed branch order is fixed:
//
//  1. admission closes for the exact epoch and the closure is confirmed from the
//     gate state word;
//  2. the v2 write domain is proved closed for the exact identity the old control
//     plane was assigned - before the composition is stopped, because a domain
//     that can still accept a write after the fence is not a closed one;
//  3. the supervisor stops and reaps the old composition;
//  4. the exit is proved over the launch pidfds;
//  5. the fenced close clears the dead enrolment;
//  6. every slot's root is proved against the single CAS;
//  7. the control plane's preparation pointers are released;
//  8. the exact CP drop is written and its receipt sealed.
//
// Only step 1 is performed. The branch stops before step 2, because that step
// cannot be proved and is not replaced by the shared gate: the gate says admission
// is closed, not that the writer domain stopped writing. The missing producers are
// reported together:
//
//   - the binding of the domain to the identity the old control plane was
//     assigned. l3b_writer_domain_v1.owner_incarnation exists and
//     l3b_writer_domain_init writes it, but its only caller is the test fixture
//     (modules/l3b/internal/testutils/block12_linux.go:36, with constants), no
//     launch initialises block 12, and the owner holds no incarnation of its own
//     that the value could be compared against;
//   - the owner's right to close that domain, which no object records;
//   - the CP pointer release and the writer that seals the exact drop.
//
// Nothing here writes to the mapping: on refusal the epoch stays closed and the
// journal is unchanged.
func recoverClosedEpoch(owner epochRecovery, epoch uint64) error {
	if owner == nil || epoch == 0 {
		return errors.New("publisher-v2 recovery: missing owner or epoch")
	}
	if err := owner.CloseAdmissionForEpoch(epoch); err != nil {
		return fmt.Errorf("%w: %w", errRecoveryAdmission, err)
	}

	return errors.Join(errRecoveryDomain, errRecoveryRelease, errRecoveryDrop)
}
