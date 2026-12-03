package l3b

/*
#include "../../../objects/l3b/api/l3b_guest_profile.h"
*/
import "C"

import (
	"errors"
	"os"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// PublisherProfile describes the expected authority backing, independently of
// the received descriptor. Instance identifies the authority, not the v1 agent.
type PublisherProfile struct {
	Instance             uint64   `yaml:"instance"`
	Participants         uint32   `yaml:"participants"`
	Guards               uint32   `yaml:"guards"`
	ClaimsPerParticipant uint32   `yaml:"claims_per_participant"`
	BlockBytes           []uint64 `yaml:"block_bytes"`
}

// ReceivePublisherBacking consumes the runtime-only StartParticipant handoff.
// The bootstrap launch uses the same private channel number in a different process.
func ReceivePublisherBacking() (*os.File, uint64, error) {
	if _, guest := os.LookupEnv(authority.GuestInstanceEnv); guest {
		return nil, 0, errors.New("publisher launch conflicts with guest bootstrap")
	}
	incarnation, err := authority.ParticipantIncarnation()
	if err != nil {
		return nil, 0, err
	}
	file, err := authority.ReceiveBacking(3)
	return file, incarnation, err
}

func (m PublisherProfile) Checked() (*authority.InstanceProfile, error) {
	if m.Participants == C.L3B_GUEST_PARTICIPANTS && m.Guards == C.L3B_GUEST_GUARDS &&
		m.ClaimsPerParticipant == C.L3B_GUEST_CLAIMS_PER_PARTICIPANT && len(m.BlockBytes) == C.L3B_GUEST_BLOCKS {
		guest := true
		for _, size := range m.BlockBytes {
			guest = guest && size == C.L3B_GUEST_BLOCK_BYTES
		}
		if guest {
			return nil, errors.New("guest bootstrap profile is not a publisher runtime profile")
		}
	}
	return authority.NewInstanceProfile(m.Instance, m.Participants, m.Guards, m.ClaimsPerParticipant, m.BlockBytes)
}

type publisherRuntime struct {
	tuple              *authority.TupleReservation
	front              *authority.SessionFront
	policy             *pb.PolicyBinding
	published          bool
	initial            *PublisherCatalogueHeader
	participant        *authority.InstanceParticipant
	slot               uint32
	epoch, incarnation uint64
	log                *zap.Logger
}

const PublisherCreateRegistryExtent = authority.CreateRegistryExtent

func (m *publisherRuntime) enter() error {
	return m.participant.Enter(m.slot, m.epoch, m.incarnation)
}

func (m *publisherRuntime) Close() error {
	var result error
	if m.initial != nil {
		// Observe the accepted root only while admission still permits it. Neither
		// this read nor a closed gate transfers ownership of the allocation.
		_, err := m.participant.ReadCatalogue(m.slot, m.epoch, m.incarnation, m.initial)
		if errors.Is(err, authority.ErrCatalogueClosed) {
			m.log.Info("l3b publisher final catalogue read refused: epoch closed")
		} else if err != nil {
			result = err
		}
	}
	if m.tuple != nil {
		adopted, err := m.participant.RecordTupleCPDrop(
			m.epoch,
			m.incarnation,
			*m.tuple,
		)
		result = errors.Join(result, err)
		if err == nil && m.published && !adopted {
			result = errors.Join(result, authority.ErrTupleInventoryUnavailable)
		}
		if err == nil && !m.published && m.front != nil && m.policy != nil {
			err = m.participant.StageFirstPair(
				m.slot,
				m.epoch,
				m.incarnation,
				*m.front,
				m.policy,
				*m.tuple,
				false,
			)
			if !errors.Is(err, authority.ErrTupleSectionBusy) {
				result = errors.Join(result, err)
			}
		}
	}
	return errors.Join(result, m.participant.Close())
}

type PublisherCatalogueHeader = authority.CatalogueHeader

var ErrCatalogueUnpublished = authority.ErrCatalogueUnpublished

// ReadPublisherCatalogue observes metadata only; v1 services do not use this root.
func (m *L3BModule) ReadPublisherCatalogue(expected *PublisherCatalogueHeader) (PublisherCatalogueHeader, error) {
	p := m.publisher
	if p == nil {
		return PublisherCatalogueHeader{}, errors.New("no l3b publisher mapping")
	}
	return p.participant.ReadCatalogue(p.slot, p.epoch, p.incarnation, expected)
}

// NewL3BModuleWithPublisher borrows backing for this call. On success the module
// owns a checked, idle mapping. Startup enrollment checks the launch assignment;
// it does not grant future operations permission to skip enrollment. No v2 RPC
// is registered until a complete publisher exists.
func NewL3BModuleWithPublisher(cfg *Config, backing *os.File, profile PublisherProfile, slot uint32, epoch, incarnation uint64, options ...Option) (*L3BModule, error) {
	if cfg == nil || cfg.InstanceID.Validate() != nil {
		return nil, errors.New("missing l3b module instance")
	}
	if err := cfg.Policy.Validate(); err != nil {
		return nil, err
	}
	expected, err := profile.Checked()
	if err != nil {
		return nil, err
	}
	participant, err := authority.AttachParticipant(backing, expected)
	if err != nil {
		return nil, err
	}
	runtime := &publisherRuntime{participant: participant, slot: slot, epoch: epoch, incarnation: incarnation}
	if err := runtime.enter(); err != nil {
		return nil, errors.Join(err, runtime.Close())
	}
	participant.Leave()
	module, err := NewL3BModule(cfg, options...)
	if err != nil {
		return nil, errors.Join(err, runtime.Close())
	}
	module.publisher = runtime
	return module, nil
}
