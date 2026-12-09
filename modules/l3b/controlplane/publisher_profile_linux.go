package l3b

/*
#include "../../../modules/l3b/dataplane/l3b_guest_profile.h"
*/
import "C"

import (
	"errors"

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
