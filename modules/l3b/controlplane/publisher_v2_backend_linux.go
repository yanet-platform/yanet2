package l3b

import (
	"errors"
	"fmt"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// PublisherV2Recovery is the settled handoff the retaining supervisor gives a
// replacement cohort.
//
// The backend does not fence or reopen an epoch: recovery finishes first, in
// the supervisor, and this receipt is the caller's assertion that it did.
// Construction checks the receipt before it reads any configuration, so an
// unsettled handoff is reported as a recovery failure and never as a
// configuration error.
//
// Nothing verifies the receipt against retained state yet, and no status code is
// attached: an unregistered backend has no transport to map onto.
type PublisherV2Recovery struct {
	// PreviousEpoch is the epoch recovery closed.
	PreviousEpoch uint64
	// Epoch is the epoch this cohort owns.
	Epoch uint64
	// Settled is the caller's assertion that every journal record and retained
	// receipt of the previous epoch reached a terminal classification. This
	// package does not verify it; the supervisor owns recovery.
	Settled bool
}

// Validate refuses a handoff that is not a settled epoch advance.
func (m *PublisherV2Recovery) Validate() error {
	if m == nil {
		return errors.New("publisher_v2 recovery receipt is missing")
	}
	if !m.Settled {
		return errors.New("publisher_v2 recovery did not settle the previous epoch")
	}
	if m.PreviousEpoch == 0 || m.Epoch <= m.PreviousEpoch {
		return fmt.Errorf(
			"publisher_v2 recovery epoch %d does not advance %d",
			m.Epoch, m.PreviousEpoch,
		)
	}
	return nil
}

// PublisherV2Start is a first launch: there is no retained epoch to settle.
//
// It is deliberately not a PublisherV2Recovery with a substitute previous epoch
// and a set Settled flag: a fresh start has no predecessor, and claiming one would
// make the retained-handoff receipt meaningless for the path that actually needs
// it.
type PublisherV2Start struct {
	// Epoch is the epoch this cohort opens.
	Epoch uint64
}

// Validate refuses a first launch without an epoch to open.
func (m *PublisherV2Start) Validate() error {
	if m == nil {
		return errors.New("publisher_v2 start is missing")
	}
	if m.Epoch == 0 {
		return errors.New("publisher_v2 start needs an epoch to open")
	}
	return nil
}

// PublisherBackendV2 is the recovered owner of one block-12 epoch.
//
// It carries the admission the write circuit already gates on: nothing is
// admitted until recovery, the assignment and the protected block-12 geometry
// all agreed, and the backend bound block 12 to its own participant assignment.
// The admission is the shared word of the writer domain, not a local flag: a
// local bool would say "admitted" while the domain still refused every write.
type PublisherBackendV2 struct {
	assignment  PublisherV2Assignment
	geometry    authority.Block12Geometry
	epoch       uint64
	participant *authority.InstanceParticipant
}

// NewPublisherBackendV2 opens the backend for a settled epoch.
//
// The order is the contract: recovery, then the assignment, then the protected
// handoff. Recovery is checked first so an unsettled epoch cannot be reported
// as a configuration failure.
func NewPublisherBackendV2(
	recovery *PublisherV2Recovery, cfg *Config,
	profile *authority.InstanceProfile, geometry authority.Block12Geometry,
) (*PublisherBackendV2, error) {
	if err := recovery.Validate(); err != nil {
		return nil, err
	}

	return newPublisherBackendV2(recovery.Epoch, cfg, profile, geometry)
}

// NewPublisherBackendV2Fresh opens the backend of a first launch.
//
// The order is the same contract as the retained handoff - the start, then the
// assignment, then the protected block-12 geometry - and there is no previous
// epoch to name: a fresh run opens its own.
func NewPublisherBackendV2Fresh(
	start *PublisherV2Start, cfg *Config,
	profile *authority.InstanceProfile, geometry authority.Block12Geometry,
) (*PublisherBackendV2, error) {
	if err := start.Validate(); err != nil {
		return nil, err
	}

	return newPublisherBackendV2(start.Epoch, cfg, profile, geometry)
}

func newPublisherBackendV2(
	epoch uint64, cfg *Config, profile *authority.InstanceProfile,
	geometry authority.Block12Geometry,
) (*PublisherBackendV2, error) {
	if cfg == nil || cfg.PublisherV2 == nil {
		return nil, errors.New("publisher_v2 assignment is required")
	}
	if err := cfg.PublisherV2.CheckProtectedHandoff(profile, geometry); err != nil {
		return nil, err
	}

	return &PublisherBackendV2{
		assignment: *cfg.PublisherV2,
		geometry:   geometry,
		epoch:      epoch,
	}, nil
}

// Epoch reports the epoch this backend owns.
func (m *PublisherBackendV2) Epoch() uint64 {
	return m.epoch
}

// BindWriterDomain binds block 12 to the participant's own assignment.
//
// The backend cannot admit anything before this call: the domain is created here,
// for this backend's epoch and the participant's own incarnation, and the block-12
// claim is taken for the participant's slot. Binding twice, or binding a backend
// that already holds a participant, is refused.
func (m *PublisherBackendV2) BindWriterDomain(
	participant *authority.InstanceParticipant,
) error {
	if m == nil {
		return errors.New("publisher_v2 backend is missing")
	}
	if participant == nil {
		return errors.New("publisher_v2 backend requires the enrolled participant")
	}
	if m.participant != nil {
		return errors.New("publisher_v2 backend already bound its writer domain")
	}
	if err := participant.BindWriterDomain(m.epoch, m.geometry.Capacity); err != nil {
		return err
	}
	m.participant = participant

	return nil
}

// Admitted reports whether the write circuit may change block 12.
//
// It reads the shared domain word, so an unbound backend is never admitted and a
// failed read is not reported as an open admission.
func (m *PublisherBackendV2) Admitted() bool {
	if m == nil || m.participant == nil {
		return false
	}
	admitted, err := m.participant.WriterAdmitted(m.epoch)
	if err != nil {
		return false
	}

	return admitted
}

// Admit opens the admission of this backend's writer domain.
func (m *PublisherBackendV2) Admit() bool {
	if m == nil || m.participant == nil {
		return false
	}

	return m.participant.AdmitWriter(m.epoch) == nil
}

// CloseAdmission closes the admission of this backend's writer domain.
//
// The writer closes its own domain; an already closed domain reports false rather
// than pretending to close twice.
func (m *PublisherBackendV2) CloseAdmission() bool {
	if m == nil || m.participant == nil {
		return false
	}

	return m.participant.CloseWriterAdmission(m.epoch) == nil
}

// Geometry reports the block-12 geometry this backend accepted.
func (m *PublisherBackendV2) Geometry() authority.Block12Geometry {
	return m.geometry
}
