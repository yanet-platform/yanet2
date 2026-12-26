package aclpb

import (
	"errors"
	"fmt"
	"strings"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/internal/acllayers"
)

// MaxActions mirrors the C per-rule action storage capacity.
const MaxActions = 8

func (m *Rule) Validate() error {
	for idx, device := range m.GetDevices() {
		if err := device.Validate(); err != nil {
			return fmt.Errorf("devices[%d]: %w", idx, err)
		}
	}

	counter := m.GetCounter()
	if strings.IndexByte(counter, 0) != -1 {
		return errors.New("counter must not contain NUL")
	}
	if len(counter) >= commonpb.MaxCounterNameLen {
		return fmt.Errorf("counter must be shorter than %d bytes", commonpb.MaxCounterNameLen)
	}
	if len(m.GetActions()) > MaxActions {
		return fmt.Errorf("actions must contain at most %d actions", MaxActions)
	}
	for idx, action := range m.GetActions() {
		if err := action.Validate(); err != nil {
			return fmt.Errorf("actions[%d]: %w", idx, err)
		}
	}

	return m.ValidateConditions()
}

// ValidateConditions checks the match fields before publishing a rule.
func (m *Rule) ValidateConditions() error {
	if err := ValidateTransports(m.GetTransports()); err != nil {
		return err
	}
	for idx, span := range m.GetProtoRanges() {
		if span == nil || span.From > span.To || span.To > 255 {
			return fmt.Errorf("proto_ranges[%d]: expected an inclusive range in 0..255", idx)
		}
	}
	if fragment := m.GetFragment().GetKind(); fragment < filterpb.FragmentKind_Any || fragment > filterpb.FragmentKind_Frag {
		return errors.New("unknown fragment kind")
	}
	return m.GetKind().ValidateLayers(
		len(m.GetSources4())+len(m.GetDestinations4())+len(m.GetSources6())+len(m.GetDestinations6()) != 0,
		len(m.GetProtoRanges()) != 0 || m.GetFragment() != nil,
		len(m.GetTransports())+len(m.GetSrcPortRanges())+len(m.GetDstPortRanges()) != 0,
	)
}

// ValidateLayers keeps IP selectors separate from transport header conditions.
func (m RuleKind) ValidateLayers(networks, ip, transport bool) error {
	return acllayers.Kind(m).ValidateLayers(networks, ip, transport)
}

func (m *Action) Validate() error {
	if _, ok := ActionKind_name[int32(m.GetKind())]; !ok {
		return fmt.Errorf("kind unknown value %d", m.GetKind())
	}

	return nil
}
