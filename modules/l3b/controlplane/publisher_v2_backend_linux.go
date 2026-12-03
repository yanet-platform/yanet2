package l3b

import (
	"errors"
	"fmt"
	"os"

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

// PublisherBackendV2 is the recovered owner of one block-12 epoch.
//
// It carries the admission the write circuit already gates on: nothing is
// admitted until recovery, the assignment and the protected block-12 geometry
// all agreed.
type PublisherBackendV2 struct {
	assignment PublisherV2Assignment
	geometry   authority.Block12Geometry
	epoch      uint64
	writer     *authority.InstanceParticipant
}

// AttachFreshPublisherBackendV2 starts closed on a fresh protected backing.
//
// The caller verifies the descriptor handoff and the assigned worker roster.
// Any attachment or initialization failure requires discarding this backing.
func AttachFreshPublisherBackendV2(
	configuration *Config, backing *os.File, profile *authority.InstanceProfile,
	geometry authority.Block12Geometry, epoch, incarnation uint64,
) (*PublisherBackendV2, error) {
	if configuration == nil || configuration.PublisherV2 == nil {
		return nil, errors.New("publisher_v2 assignment is required")
	}
	assignment := configuration.PublisherV2
	if err := assignment.CheckProtectedHandoff(profile, geometry); err != nil {
		return nil, err
	}
	writer, err := authority.AttachParticipant(backing, profile)
	if err != nil {
		return nil, err
	}
	if err := writer.Enter(authority.PublisherControlPlaneSlot, epoch, incarnation); err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	if err := writer.InitPublisherWriter(epoch, incarnation, geometry.Capacity); err != nil {
		return nil, errors.Join(err, writer.Close())
	}
	return &PublisherBackendV2{assignment: *assignment, geometry: geometry, epoch: epoch, writer: writer}, nil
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
	if cfg == nil || cfg.PublisherV2 == nil {
		return nil, errors.New("publisher_v2 assignment is required")
	}
	if err := cfg.PublisherV2.CheckProtectedHandoff(profile, geometry); err != nil {
		return nil, err
	}
	return &PublisherBackendV2{
		assignment: *cfg.PublisherV2,
		geometry:   geometry,
		epoch:      recovery.Epoch,
	}, nil
}

// Epoch reports the epoch this backend owns.
func (m *PublisherBackendV2) Epoch() uint64 {
	return m.epoch
}

// Admitted reports whether the write circuit may change block 12.
func (m *PublisherBackendV2) Admitted() bool {
	return m != nil && m.writer != nil && m.writer.PublisherWriterAdmitted()
}

// Admit opens the mapped writer domain.
func (m *PublisherBackendV2) Admit() bool {
	return m != nil && m.writer != nil && m.writer.AdmitPublisherWriter()
}

// CloseAdmission closes the writer domain and reports whether it was open.
func (m *PublisherBackendV2) CloseAdmission() bool {
	return m != nil && m.writer != nil && m.writer.ClosePublisherWriter()
}

// Close ends admission and releases the writer's enrollment and mapping.
func (m *PublisherBackendV2) Close() error {
	if m == nil || m.writer == nil {
		return nil
	}
	return m.writer.Close()
}

// Geometry reports the block-12 geometry this backend accepted.
func (m *PublisherBackendV2) Geometry() authority.Block12Geometry {
	return m.geometry
}
