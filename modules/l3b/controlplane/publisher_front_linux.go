package l3b

import "github.com/yanet-platform/yanet2/modules/l3b/internal/authority"

// reserveFront uses the creation result; a ceiling does not preallocate future growth.
func (m *publisherRuntime) reserveFront(pair authority.PreparedPair, capacity SessionCapacity) (authority.SessionFront, error) {
	if err := capacity.ValidateAccepted(); err != nil {
		return authority.SessionFront{}, err
	}
	return m.participant.ReserveSessionFront(m.slot, m.epoch, m.incarnation, pair, capacity.Slots, capacity.Ceiling)
}

// ValidateAccepted checks the stored capacity before reserving a front.
func (m SessionCapacity) ValidateAccepted() error { return m.validateAccepted() }
