package l3b

import (
	"errors"
	"fmt"
	"os"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// PublisherV2Authority is the live v2 writer of one process.
//
// It owns the enrolled participant and the backend that bound block 12 to that
// participant's own assignment. The start binds the domain and then admits it:
// the domain word is the only admission the write circuit gates on, and a bound
// domain nobody opened would refuse every effect while looking ready.
type PublisherV2Authority struct {
	backend     *PublisherBackendV2
	participant *authority.InstanceParticipant
	incarnation uint64
	// instance is the instance number the launch fixed. A create permit is bound
	// to it, so a grant cannot be spent by another instance of the same epoch.
	instance uint64
	// observations is what this publisher observed when it issued a permit: the
	// name, the kind and the interval of that exact pair the grant is bound to. A
	// create is only accepted against the observation it was issued for, so the
	// interval is never re-derived from the acceptance time.
	observations map[string]permitObservation
	// intervals is the current interval of each name and kind: accepting a create
	// invalidates every earlier grant of that pair and nothing else. The grants
	// themselves live in the writer domain and expire; a restart empties both maps,
	// and a permit that outlived its publisher is refused rather than guessed at.
	intervals map[permitPair]uint64
	// mutation guards attachment lifetime and serializes journal reservations.
	mutation sync.Mutex
}

var errPublisherV2Detached = status.Error(codes.Unavailable, "publisher v2 is not attached")

// Admitted reports writer admission without lending out the bound backend.
func (m *PublisherV2Authority) Admitted() bool {
	if m == nil {
		return false
	}
	m.mutation.Lock()
	defer m.mutation.Unlock()
	return m.participant != nil && m.backend != nil && m.backend.Admitted()
}

// Stop closes admission, confirms the exact closed word, and only then leaves
// the enrollment and unmaps.
//
// The order is the shutdown contract: no new write may start between the moment
// the process decides to stop and the moment its slot is released. The word is
// read exactly: one closes and must become zero, zero is already closed, and
// anything else is an unknown value that is reported and never overwritten.
// Reading, closing and leaving happen under one participant lock, so this
// process cannot reopen admission between the confirmation and the leave.
//
// A failed or unknown close is not a normal stop. The slot and the mapping are
// retained then, so the supervisor's drained check fails and the backing is
// discarded without reuse; releasing the slot anyway would hide the failure.
func (m *PublisherV2Authority) Stop() error {
	if m == nil {
		return nil
	}
	m.mutation.Lock()
	defer m.mutation.Unlock()
	if m.participant == nil {
		return nil
	}
	participant := m.participant
	backend := m.backend
	if backend != nil {
		report, err := participant.CloseWriterAdmissionAndLeave(backend.Epoch())
		if err != nil {
			return err
		}
		// The contract is a zero confirmed while the slot was still held; a
		// report that does not show both is not a normal stop.
		if report.Word != 0 || !report.EnrollmentHeld {
			return fmt.Errorf(
				"l3b writer domain closed without the slot held: word %d, held %t",
				report.Word, report.EnrollmentHeld,
			)
		}
		// The drop was proved inside the close, before the slot was released:
		// reading it here would run after Leave and see nothing.
	} else {
		participant.Leave()
	}
	m.participant = nil
	m.backend = nil

	return participant.Close()
}

// BootstrapPublisherV2Authority attaches the v2 writer when the launch requests
// it.
//
// An absent launch variable is not an error: the process is a v1 cohort member
// and nothing changes. A present launch must name a profile the configured
// assignment accepts, and the order is the contract: the launch envelope, then
// the assignment, then the protected handoff, and only then the received
// descriptor. Failing before the descriptor is received matters because the
// supervisor is waiting to hand it over.
//
// Once attached, the participant enrolls in the exact epoch and slot of the
// launch, the backend is opened as a first launch (no retained epoch, no Settled
// assertion), block 12 is bound to this participant's own assignment, and the
// domain is admitted. The caller keeps the result for the process lifetime and
// stops it on shutdown.
func BootstrapPublisherV2Authority(cfg *Config) (*PublisherV2Authority, error) {
	launch, requested, err := authority.LoadPublisherV2Launch()
	if err != nil {
		return nil, err
	}
	if !requested {
		return nil, nil
	}
	if _, guest := os.LookupEnv(authority.GuestInstanceEnv); guest {
		return nil, errors.New("publisher_v2 launch and l3b guest bootstrap are mutually exclusive")
	}
	// The protected composition comes from the sealed manifest the supervisor
	// passed on the inherited descriptor, not from the envelope: the envelope's
	// number and the assignment's count are expectations compared against those
	// bytes. The roster is never consulted for it, and nothing is attached before
	// the bytes are proved.
	parsed, err := authority.ReadInheritedWorkerManifest(
		authority.PublisherV2ManifestDescriptor,
	)
	if err != nil {
		return nil, err
	}
	workers := uint32(len(parsed.Workers))
	if workers == 0 {
		return nil, errors.New("publisher_v2 sealed manifest declares no workers")
	}
	if launch.Workers != workers {
		return nil, fmt.Errorf(
			"publisher_v2 launch names %d workers, the sealed manifest declares %d",
			launch.Workers, workers,
		)
	}
	if cfg == nil || cfg.PublisherV2 == nil {
		return nil, errors.New("publisher_v2 launch requires the configured assignment")
	}
	// The assignment's count is an independent expectation, so it is compared
	// with the protected number before the protected handoff.
	if err := cfg.PublisherV2.CheckLaunchComposition(launch); err != nil {
		return nil, err
	}
	// The expectations above are checks; the working profile is a separate value
	// built from the number the manifest proved, so a later edit cannot turn an
	// expectation into the source.
	working := launch
	working.Workers = workers
	profile, err := working.Profile()
	if err != nil {
		return nil, err
	}
	geometry, ok := authority.Block12LayoutOf(launch.Writer)
	if !ok {
		return nil, errors.New("publisher_v2 launch has no canonical block-12 layout")
	}
	backend, err := NewPublisherBackendV2Fresh(
		&PublisherV2Start{Epoch: launch.Epoch}, cfg, profile, geometry,
	)
	if err != nil {
		return nil, err
	}
	incarnation, err := authority.ParticipantIncarnation()
	if err != nil {
		return nil, err
	}
	backing, err := authority.ReceiveBacking(3)
	if err != nil {
		return nil, err
	}
	participant, attachError := authority.AttachParticipant(backing, profile)
	if err := errors.Join(attachError, backing.Close()); err != nil {
		if participant != nil {
			err = errors.Join(err, participant.Close())
		}
		return nil, err
	}
	return backend.AttachAuthority(participant, launch.Receipts, incarnation)
}

// AttachAuthority initializes the enrolled writer and admits it only after the
// dataplane participant is ready.
//
// The backend already holds the verified assignment and epoch. Ownership of the
// supplied attachment transfers after the backend is proved unbound; an
// initialization failure closes it.
// Binding and arena claims are one-shot, so this cannot wrap an existing writer.
func (m *PublisherBackendV2) AttachAuthority(
	participant *authority.InstanceParticipant,
	receipts authority.Block11Capacity,
	incarnation uint64,
) (*PublisherV2Authority, error) {
	if participant == nil {
		return nil, errors.New("publisher_v2 authority requires an attachment")
	}
	if m == nil || m.epoch == 0 {
		return nil, errors.Join(errPublisherV2Detached, participant.Close())
	}
	if m.participant != nil {
		return nil, errors.New("publisher_v2 backend already bound its writer domain")
	}
	epoch := m.epoch
	// The block-11 capacity is a property of the verified launch, so it is pinned
	// at the attach and before the participant enters any slot: a receipt check
	// can never address a different layout for the same mapping, and nothing can
	// use the slot before the capacity it is checked against is fixed.
	if err := participant.PinBlock11Capacity(receipts); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	if err := participant.Enter(authority.PublisherV2ControlplaneSlot, epoch, incarnation); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	// The receipt arena is claimed before any cell exists, so the first prepared
	// operation and the normal drop of the last one address the same sealed
	// layout.
	if err := participant.ClaimReceiptArena(epoch); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	// Both snapshot blocks are claimed by this control plane before admission and
	// the initial snapshot is published as the root in the same step, so read
	// paths never see a claimed arena without a root.
	for _, block := range []uint32{
		authority.AcceptedSnapshotBlockA,
		authority.AcceptedSnapshotBlockB,
	} {
		if err := participant.ClaimSnapshotArena(epoch, block); err != nil {
			return nil, errors.Join(err, participant.Close())
		}
	}
	if _, err := participant.BootstrapAcceptedSnapshotRoot(epoch); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	// Both object arenas are claimed by this control plane before admission, so
	// the first mutation of the launch addresses the same sealed layout as every
	// later one. A launch whose blocks cannot host an object record refuses here
	// rather than accepting a mutation it cannot place.
	if err := participant.ClaimServiceArena(epoch); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	if err := participant.ClaimVirtualServiceArena(epoch); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	if err := participant.ClaimVirtualServicePayloadArena(epoch); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	if err := participant.ClaimSessionFrontArena(epoch); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	if err := participant.ClaimModuleConfigArena(epoch); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	// The Service policy pair is claimed here as well: a create reserves both
	// records, and a launch that cannot place them refuses before any operation
	// exists rather than after a reservation.
	if err := participant.ClaimServicePolicyArena(epoch); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	if err := participant.ClaimPolicyCountersArena(epoch); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	if err := m.BindWriterDomain(participant); err != nil {
		return nil, errors.Join(err, participant.Close())
	}
	// The cohort has to be complete before the writer opens its domain: an
	// admitted domain with no enrolled reader of the same epoch is a state no
	// launch may produce. Enrollment alone is not enough: the dataplane has to
	// have published that its own worker path started, so a participant that
	// failed its init/start never lets the writer admit.
	if !participant.ParticipantEnrolled(authority.PublisherV2DataplaneSlot, epoch) {
		return nil, errors.Join(
			errors.New("publisher_v2 launch has no enrolled dataplane participant in this epoch"),
			participant.Close(),
		)
	}
	if !participant.ParticipantReady(authority.PublisherV2DataplaneSlot, epoch) {
		return nil, errors.Join(
			errors.New("publisher_v2 launch has no ready dataplane participant in this epoch"),
			participant.Close(),
		)
	}
	if !m.Admit() {
		return nil, errors.Join(
			errors.New("publisher_v2 launch could not admit its writer domain"),
			participant.Close(),
		)
	}

	return &PublisherV2Authority{
		backend:     m,
		participant: participant,
		incarnation: incarnation,
		instance:    m.assignment.ExpectedInstance,
	}, nil
}
