package l3b

/*
#include "../../../objects/l3b/api/l3b_guest_profile.h"
#include "../../../objects/l3b/api/l3b_policy_slot.h"
*/
import "C"

import (
	"errors"
	"os"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"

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

// PublisherAssignmentManifest is the validated worker cohort proved at launch.
type PublisherAssignmentManifest = authority.WorkerAssignmentManifest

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

// ReceivePublisherAssignmentManifest validates and consumes one sealed launch
// descriptor. It does not infer workers from a forming shared roster.
func ReceivePublisherAssignmentManifest(descriptor int, guards uint32) (authority.WorkerAssignmentManifest, error) {
	var manifest authority.WorkerAssignmentManifest
	if descriptor < 0 || guards <= C.L3B_POLICY_CONTROL_GUARDS ||
		(guards-C.L3B_POLICY_CONTROL_GUARDS)%C.L3B_POLICY_GUARDS_PER_WORKER != 0 {
		return manifest, errors.New("invalid publisher worker assignment")
	}
	file := os.NewFile(uintptr(descriptor), "l3b-worker-assignment-manifest")
	if file == nil {
		return manifest, errors.New("missing publisher worker assignment")
	}
	defer file.Close()
	workers := (guards - C.L3B_POLICY_CONTROL_GUARDS) /
		C.L3B_POLICY_GUARDS_PER_WORKER
	return authority.ReadWorkerAssignmentManifest(file, uint32(workers))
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
	if cfg.Publisher != nil && cfg.Publisher.PrepareFront != nil && (!cfg.Publisher.InitializeCatalogue || profile.Participants != 2) {
		return nil, errors.New("front preparation requires isolated CP/DP publisher mode")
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
	if cfg.Publisher != nil && cfg.Publisher.InitializeCatalogue {
		opts := newModuleOptions()
		for _, option := range options {
			option(opts)
		}
		runtime.log = opts.Log
		// No legacy agent, legacy service, or incomplete v2 surface in writer mode.
		ref, err := participant.PublishInitialCatalogue(slot, epoch, incarnation)
		if err != nil {
			return nil, errors.Join(err, runtime.Close())
		}
		header, err := participant.ReadCatalogue(slot, epoch, incarnation, &ref)
		if err != nil {
			return nil, errors.Join(err, runtime.Close())
		}
		// The published root is the proof that the empty catalogue exists; the
		// launch fixture asserts this exact header instead of trusting startup.
		runtime.log.Info(
			"read l3b publisher catalogue header",
			zap.Uint64("offset", header.Location),
			zap.Uint64("identity", header.Identity),
			zap.Uint32("entries", header.Count),
		)
		runtime.initial = &ref
		if spec := cfg.Publisher.PrepareFront; spec != nil {
			var policy pb.PolicyBinding
			if err := protojson.Unmarshal([]byte(spec.PolicyJSON), &policy); err != nil {
				return nil, errors.Join(err, runtime.Close())
			}
			ceiling := DefaultSessionCeiling
			cap, err := ResolveSessionCapacity(spec.Slots, nil, DefaultInitialSessionSlots, &ceiling)
			if err != nil {
				return nil, errors.Join(err, runtime.Close())
			}
			r, err := participant.ReservePolicy(slot, epoch, incarnation, &policy)
			if err != nil {
				return nil, errors.Join(err, runtime.Close())
			}
			if err := cap.validateAccepted(); err != nil {
				return nil, errors.Join(err, runtime.Close())
			}
			front, err := participant.PrepareInitialFront(slot, epoch, incarnation, r, ref, spec.Service, spec.VS, cap.Slots, cap.Ceiling)
			if err != nil {
				return nil, errors.Join(err, runtime.Close())
			}
			if err := participant.CheckSessionFront(slot, epoch, incarnation, front); err != nil {
				return nil, errors.Join(err, runtime.Close())
			}
			runtime.front = &front
			if len(profile.BlockBytes) > 11 {
				entry, err := participant.ReserveTuple(slot, epoch, incarnation, front, &policy)
				if err != nil {
					return nil, errors.Join(err, runtime.Close())
				}
				if err := participant.CheckTuple(slot, epoch, incarnation, front, &policy, entry); err != nil {
					return nil, errors.Join(err, runtime.Close())
				}
				runtime.tuple = &entry
				runtime.policy = &policy
				if len(profile.BlockBytes) == 14 {
					if profile.BlockBytes[12] >= authority.CreateRegistryExtent {
						issue := func(kind pb.Kind, name string) (*pb.PrepareCreateResponse, error) {
							return participant.PrepareCreate(epoch, incarnation, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
						}
						svc, e := issue(pb.Kind_KIND_SERVICE, spec.Service)
						if e != nil {
							return nil, errors.Join(e, runtime.Close())
						}
						vs, e := issue(pb.Kind_KIND_VIRTUAL_SERVICE, spec.VS)
						if e != nil {
							return nil, errors.Join(e, runtime.Close())
						}
						err = participant.PublishPermittedPair(epoch, incarnation, front, &policy, entry, svc.Permit, vs.Permit)
					} else {
						err = errors.New("insufficient publisher create-permit registry extent")
					}
					if err != nil {
						return nil, errors.Join(err, runtime.Close())
					}
					runtime.published = true
					head, err := participant.ReadPublishedPair(slot, epoch, incarnation, front)
					if err != nil {
						return nil, errors.Join(err, runtime.Close())
					}
					runtime.initial = &head
					runtime.log.Info("verified published Service and VS descriptors")
				}
			}
			runtime.log.Info("verified private VS descriptor and retained session front", zap.Uint64("instance", profile.Instance), zap.Uint32("slot", slot), zap.Uint64("incarnation", incarnation), zap.Uint32("slots", cap.Slots))
		}
		return &L3BModule{cfg: cfg, publisher: runtime}, nil
	}
	module, err := NewL3BModule(cfg, options...)
	if err != nil {
		return nil, errors.Join(err, runtime.Close())
	}
	module.publisher = runtime
	return module, nil
}
