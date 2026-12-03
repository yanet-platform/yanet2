package l3b

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// BootstrapGuestAuthority publishes the initial catalogue, if requested.
//
// The director starts with no bootstrap enrollment or mapping. An explicit
// request fails closed rather than falling back when bootstrap fails.
func BootstrapGuestAuthority() (bool, error) {
	if _, v2 := os.LookupEnv(authority.PublisherV2LaunchEnv); v2 {
		return false, errors.New("l3b guest bootstrap and publisher_v2 launch are mutually exclusive")
	}
	value, requested := os.LookupEnv(authority.GuestInstanceEnv)
	if !requested {
		return false, nil
	}
	instance, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return false, fmt.Errorf("invalid l3b guest instance: %w", err)
	}
	profile, err := authority.NewGuestProfile(instance)
	if err != nil {
		return false, err
	}
	incarnation, err := authority.ParticipantIncarnation()
	if err != nil {
		return false, err
	}
	backing, err := authority.ReceiveBacking(3)
	if err != nil {
		return false, err
	}
	participant, attachError := authority.AttachParticipant(backing, profile)
	if err := errors.Join(attachError, backing.Close()); err != nil {
		if participant != nil {
			err = errors.Join(err, participant.Close())
		}
		return false, err
	}
	if err := participant.Enter(authority.GuestControlplaneSlot, authority.GuestEpoch, incarnation); err != nil {
		return false, errors.Join(err, participant.Close())
	}
	publishError := participant.PublishGuestCatalogue()
	err = errors.Join(publishError, participant.Close())
	return err == nil, err
}
