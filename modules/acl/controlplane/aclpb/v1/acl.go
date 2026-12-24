package aclpb

import (
	"errors"
	"fmt"
	"strings"

	"go.uber.org/zap/zapcore"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
)

// MaxActions mirrors the C per-rule action storage capacity.
const MaxActions = 8

func (m *ShowConfigRequest) Validate() error {
	return commonpb.ValidateModuleName("name", m.GetName())
}

func (m *UpdateConfigRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	if len(m.GetRules()) == 0 {
		return errors.New("rules must contain at least one rule")
	}
	if err := validateOptionalMapName(
		"fwtable_name_v4",
		m.GetFwtableNameV4(),
	); err != nil {
		return err
	}
	if err := validateOptionalMapName(
		"fwtable_name_v6",
		m.GetFwtableNameV6(),
	); err != nil {
		return err
	}
	for idx, rule := range m.GetRules() {
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("rules[%d]: %w", idx, err)
		}
	}

	return nil
}

func (m *Rule) Validate() error {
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
	for idx, device := range m.GetDevices() {
		if device.GetName() == "" {
			return fmt.Errorf("devices[%d]: name must not be empty, use * for all devices", idx)
		}
		if err := device.Validate(); err != nil {
			return fmt.Errorf("devices[%d]: %w", idx, err)
		}
	}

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
	switch m {
	case RuleKind_RULE_KIND_L2:
		if networks {
			return errors.New("an l2 rule carries no network condition")
		}
	case RuleKind_RULE_KIND_L3, RuleKind_RULE_KIND_L4:
	case RuleKind_RULE_KIND_UNSPECIFIED:
		return errors.New("rule kind is required")
	default:
		return fmt.Errorf("unknown rule kind %d", m)
	}
	if ip && m != RuleKind_RULE_KIND_L3 {
		return errors.New("protocol ranges and fragment conditions require an l3 rule")
	}
	if transport && m != RuleKind_RULE_KIND_L4 {
		return errors.New("transport and port conditions require an l4 rule")
	}
	return nil
}

func (m *Action) Validate() error {
	if _, ok := ActionKind_name[int32(m.GetKind())]; !ok {
		return fmt.Errorf("kind unknown value %d", m.GetKind())
	}

	return nil
}

func (m *DeleteConfigRequest) Validate() error {
	return commonpb.ValidateModuleName("name", m.GetName())
}

// Validate accepts an empty name, which asks for the counters of every config.
func (m *GetRulesCountersRequest) Validate() error {
	if m.GetName() == "" {
		return nil
	}

	return commonpb.ValidateModuleName("name", m.GetName())
}

func (m *GetMetricsRulesRequest) Validate() error {
	selectors := [][2]string{
		{"config", m.GetConfig()},
		{"device", m.GetDevice()},
		{"pipeline", m.GetPipeline()},
		{"function", m.GetFunction()},
		{"chain", m.GetChain()},
	}

	for _, selector := range selectors {
		field, value := selector[0], selector[1]
		if value == "" || value == "*" {
			continue
		}
		if strings.IndexByte(value, 0) != -1 {
			return fmt.Errorf("%s must not contain NUL", field)
		}
		if len(value) >= ynpb.MaxCounterTagValueLen {
			return fmt.Errorf(
				"%s must be shorter than %d bytes",
				field,
				ynpb.MaxCounterTagValueLen,
			)
		}
	}

	return nil
}

func validateOptionalMapName(field, name string) error {
	if name == "" {
		return nil
	}

	return fwstatemappb.ValidateMapNameField(field, name)
}

// AsLogValue implements xgrpc.ProtoLogValue for compact logging.
func (m *UpdateConfigRequest) AsLogValue() any {
	return zapcore.ObjectMarshalerFunc(func(enc zapcore.ObjectEncoder) error {
		enc.AddString("name", m.Name)
		enc.AddString("rules", "<redacted>")
		enc.AddInt("rules_count", len(m.Rules))
		return nil
	})
}
