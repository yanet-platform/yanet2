package l3bfb

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"strconv"
	"strings"
	"unicode/utf8"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
)

// maxNameLength bounds the public name in a v2 catalogue row.
const maxNameLength = 255

// maxIdentityLength bounds tokens, incarnations and other
// opaque identities at the published 256-byte width.
const maxIdentityLength = 256

// maxMetadataLength bounds an operator metadata string in decoded bytes.
const maxMetadataLength = 256

// maxPort is the inclusive upper bound of a decoded port.
const maxPort = 65535

// maxRealWeight is the inclusive upper bound of a configured weight.
const maxRealWeight = 16777215

// maxCursorLength is the published cursor budget.
const maxCursorLength = 1024

// ValidateObjectName checks a name before a direct call to the authority.
func ValidateObjectName(name string) error {
	return validateName("name", name)
}

// ValidateModuleName checks F01 syntax and reserves the native trailing NUL.
func ValidateModuleName(name string) error {
	if len(name) >= commonfb.MaxModuleNameLen {
		return fmt.Errorf("name must be at most %d bytes", commonfb.MaxModuleNameLen-1)
	}
	return ValidateObjectName(name)
}

// validateName checks the v2 public name grammar.
func validateName(field, name string) error {
	if name == "" {
		return errors.New(field + " is required")
	}
	if len(name) > maxNameLength {
		return fmt.Errorf("%s must be at most %d bytes", field, maxNameLength)
	}
	for idx := range len(name) {
		character := name[idx]
		switch {
		case character >= 'a' && character <= 'z':
		case character >= 'A' && character <= 'Z':
		case character >= '0' && character <= '9':
		case character == '_', character == '.', character == '-':
		default:
			return fmt.Errorf(
				"%s must match [A-Za-z0-9_.-], got %q",
				field, character,
			)
		}
	}
	return nil
}

// validateIdentity checks a bounded opaque identity.
func validateIdentity(field string, value []byte) error {
	if len(value) == 0 {
		return errors.New(field + " is required")
	}
	if len(value) > maxIdentityLength {
		return fmt.Errorf(
			"%s must be at most %d bytes",
			field, maxIdentityLength,
		)
	}
	return nil
}

// validateOptionalIdentity checks an identity that may be omitted but must be
// non-empty and within the published bound when present.
func validateOptionalIdentity(field string, value []byte) error {
	if value == nil {
		return nil
	}
	return validateIdentity(field, value)
}

// validateMetadata checks an operator metadata string.
//
// Omission and empty stay empty; the bound is on decoded UTF-8 bytes and a NUL
// is refused because it cannot survive the C hand-off.
func validateMetadata(field, value string) error {
	if value == "" {
		return nil
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s must be valid UTF-8", field)
	}
	if len(value) > maxMetadataLength {
		return fmt.Errorf(
			"%s must be at most %d bytes",
			field, maxMetadataLength,
		)
	}
	for idx := range len(value) {
		if value[idx] == 0 {
			return fmt.Errorf("%s must not contain NUL", field)
		}
	}
	return nil
}

// validateAddress checks an address whose length encodes the family.
func validateAddress(field string, address []byte) error {
	switch len(address) {
	case 4, 16:
		return nil
	default:
		return fmt.Errorf("%s must be 4 or 16 bytes, got %d", field, len(address))
	}
}

// isMappedIPv6 reports an IPv4-mapped IPv6 endpoint.
func isMappedIPv6(address []byte) bool {
	return len(address) == 16 &&
		binary.BigEndian.Uint64(address[:8]) == 0 &&
		binary.BigEndian.Uint32(address[8:12]) == 0x0000ffff
}

// validateVipAddress refuses a mapped IPv6 endpoint in a concrete VIP field.
func validateVipAddress(field string, address []byte) error {
	if err := validateAddress(field, address); err != nil {
		return err
	}
	if isMappedIPv6(address) {
		return fmt.Errorf("%s must not be a mapped IPv6 endpoint", field)
	}
	return nil
}

// validateRealDestination refuses a real endpoint outside DestSet.
//
// DestSet forbids IPv4 0.0.0.0/8, the all-zero IPv6 address and IPv4-mapped
// IPv6 endpoints; loopback and ::1 stay allowed because the published set does
// not exclude them.
func validateRealDestination(field string, address []byte) error {
	if err := validateAddress(field, address); err != nil {
		return err
	}
	if len(address) == 4 {
		if address[0] == 0 {
			return fmt.Errorf("%s must not be inside 0.0.0.0/8", field)
		}
		return nil
	}
	allZero := true
	for _, octet := range address {
		if octet != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return fmt.Errorf("%s must not be the all-zero IPv6 address", field)
	}
	if isMappedIPv6(address) {
		return fmt.Errorf("%s must not be a mapped IPv6 endpoint", field)
	}
	return nil
}

// validatePort checks an optional port domain.
func validatePort(field string, port *uint32) error {
	if port == nil {
		return nil
	}
	if *port > maxPort {
		return fmt.Errorf("%s must be at most %d", field, maxPort)
	}
	return nil
}

// validateWeight checks an optional configured weight domain.
func validateWeight(field string, weight *uint32) error {
	if weight == nil {
		return nil
	}
	if *weight > maxRealWeight {
		return fmt.Errorf("%s must be at most %d", field, maxRealWeight)
	}
	return nil
}

// validateCursor checks the cursor budget; an empty cursor starts a listing.
func validateCursor(cursor []byte) error {
	if len(cursor) > maxCursorLength {
		return fmt.Errorf("cursor must be at most %d bytes", maxCursorLength)
	}
	return nil
}

// maxSessionSlots is the published session-size domain ceiling (2^30).
//
// The publisher rounds a smaller accepted target upward; a value above this
// domain can never be accepted, so the transport rejects it.
const maxSessionSlots = 1 << 30

// validateCreateSessionSlots checks the creation size domain.
//
// An omitted or zero size resolves the profile default and a positive size
// 1..2^30 rounds upward in the publisher, so both zero and a non-power-of-two
// value are valid inputs here.
func validateCreateSessionSlots(field string, slots uint32) error {
	if slots > maxSessionSlots {
		return fmt.Errorf("%s must be at most %d", field, maxSessionSlots)
	}
	return nil
}

// validateResizeSessionSlots checks the resize target domain.
//
// Resize takes a positive target in the same domain; zero rejects, and the
// publisher rounds a larger target upward after comparing the raw value.
func validateResizeSessionSlots(field string, slots uint32) error {
	if slots == 0 {
		return fmt.Errorf("%s must be non-zero", field)
	}
	return validateCreateSessionSlots(field, slots)
}

// validateSessionCeiling checks the per-VS capacity ceiling.
//
// The ceiling is a power of two from 16 to 2^30; zero rejects. It bounds the
// rounded capacity, and a smaller non-power-of-two capacity is still valid.
func validateSessionCeiling(field string, slots uint32) error {
	if slots < 16 || slots&(slots-1) != 0 || slots > maxSessionSlots {
		return fmt.Errorf(
			"%s must be a power of two between 16 and %d",
			field, maxSessionSlots,
		)
	}
	return nil
}

// realKeyIdentity returns the normalized key used to detect duplicate targets.
func realKeyIdentity(key *RealKeyT) string {
	identity := string(key.DestinationAddress)
	if key.Port != nil {
		var encoded [4]byte
		binary.BigEndian.PutUint32(encoded[:], Value(key.Port))
		return identity + "\x00" + string(encoded[:])
	}
	return identity + "\x00"
}

// Validate checks the object reference fields.
func (m *ObjectRefT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	return validateIdentity("incarnation", m.Incarnation)
}

// Validate checks the accepted version fields.
func (m *AcceptedVersionT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateIdentity("incarnation", m.Incarnation); err != nil {
		return err
	}
	return validateIdentity("token", m.Token)
}

// Validate checks the virtual service key.
func (m *VsKeyT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateVipAddress("vip", m.Vip); err != nil {
		return err
	}
	if m.Protocol != nil {
		switch Value(m.Protocol) {
		case TransportTcp, TransportUdp:
		default:
			return errors.New("protocol must be tcp or udp")
		}
	}
	return validatePort("port", m.Port)
}

// Validate checks the real server key.
func (m *RealKeyT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateRealDestination(
		"destination_address",
		m.DestinationAddress,
	); err != nil {
		return err
	}
	return validatePort("port", m.Port)
}

// Validate checks the real server reference.
func (m *RealRefT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m.Key == nil {
		return errors.New("key is required")
	}
	if err := m.Key.Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	return validateIdentity("incarnation", m.Incarnation)
}

// Validate checks the IPv6 source template.
func (m *Ipv6SourceTemplateT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateAddress("address", m.Address); err != nil {
		return err
	}
	if len(m.Address) != 16 {
		return errors.New("address must be 16 bytes")
	}
	if m.PrefixLength != nil && Value(m.PrefixLength) > 128 {
		return fmt.Errorf("prefix_length must be at most %d", 128)
	}
	return nil
}

// IPv6Source resolves the fixed bytes and the first client byte for an
// already structurally valid policy. The splice can end at the address edge.
func IPv6Source(base []byte, template *Ipv6SourceTemplateT) ([16]byte, int) {
	var address [16]byte
	copy(address[:], base)
	// The default splice starts at byte eight. A template moves the splice
	// past its prefix and keeps the base suffix through prefix length 80.
	start := 8
	if template != nil {
		prefix := uint32(128)
		if template.PrefixLength != nil {
			prefix = Value(template.PrefixLength)
		}
		start = int((prefix + 7) / 8)
		if prefix <= 80 {
			copy(address[:14], template.Address)
		} else {
			copy(address[:], template.Address)
		}
	}
	return address, start
}

// validateIPv6Source checks every possible four-byte client contribution.
func validateIPv6Source(base []byte, template *Ipv6SourceTemplateT) error {
	address, start := IPv6Source(base, template)
	if start == 0 || address[0] == 0xff {
		return errors.New("ipv6 tunnel source can be multicast")
	}
	// Each spliced byte is independent. A forbidden prefix is reachable
	// exactly when every fixed byte in that prefix matches.
	end := min(start+4, len(address))
	clear(address[start:end])
	if address == [16]byte{} {
		return errors.New("ipv6 tunnel source can be unspecified")
	}
	for _, idx := range []int{10, 11} {
		if start <= idx && idx < end {
			address[idx] = 0xff
		}
	}
	if isMappedIPv6(address[:]) {
		return errors.New("ipv6 tunnel source can be IPv4-mapped")
	}
	return nil
}

// Validate checks the writable real server.
func (m *RealT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m.Key == nil {
		return errors.New("key is required")
	}
	if err := m.Key.Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	if len(m.AssignmentId) != 0 && len(m.AssignmentId) != 32 {
		return errors.New("assignment_id must be 32 bytes")
	}
	if err := validateWeight("initial_weight", m.InitialWeight); err != nil {
		return err
	}
	if err := validateMetadata("metadata", m.Metadata); err != nil {
		return err
	}
	return nil
}

// Validate checks that the wrapper and each member are present and unique.
func (m *RealListT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m == nil {
		return errors.New("reals is required")
	}
	keys := map[string]bool{}
	for idx, member := range m.Members {
		if member == nil {
			return fmt.Errorf("members[%d] is required", idx)
		}
		if err := member.Validate(); err != nil {
			return fmt.Errorf("members[%d]: %w", idx, err)
		}
		if (len(member.AssignmentId) == 0) != (len(m.Members[0].AssignmentId) == 0) {
			return errors.New("mixed real assignment sources")
		}
		identity := realKeyIdentity(member.Key)
		if keys[identity] {
			return fmt.Errorf("members[%d] duplicates an earlier key", idx)
		}
		keys[identity] = true
	}
	return nil
}

// Validate checks that each binding member is present and unique.
func (m *BindingListT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	identities := map[string]bool{}
	for idx, member := range m.Members {
		if member == nil {
			return fmt.Errorf("members[%d] is required", idx)
		}
		if err := member.Validate(); err != nil {
			return fmt.Errorf("members[%d]: %w", idx, err)
		}
		identity := member.Name + "\x00" + string(member.Incarnation)
		if identities[identity] {
			return fmt.Errorf("members[%d] duplicates an earlier binding", idx)
		}
		identities[identity] = true
	}
	return nil
}

// Validate checks the timeout container for unknown fields.
//
// Every child is optional: absence inherits and an explicit zero is retained,
// so only a field this version does not know is rejected.
func (m *SessionTimeoutsT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	return nil
}

// Validate checks the virtual service writable block.
//
// Dormant sources still require valid structure. With IPv6 members, every
// possible client contribution must produce an admissible IPv6 source.
func (m *VirtualServiceT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	if m.Key == nil {
		return errors.New("key is required")
	}
	if err := m.Key.Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	if m.Parent == nil {
		return errors.New("parent is required")
	}
	if err := m.Parent.Validate(); err != nil {
		return fmt.Errorf("parent: %w", err)
	}
	if m.Reals == nil {
		return errors.New("reals is required")
	}
	if err := m.Reals.Validate(); err != nil {
		return fmt.Errorf("reals: %w", err)
	}
	if timeouts := m.SessionTimeouts; timeouts != nil {
		if err := timeouts.Validate(); err != nil {
			return fmt.Errorf("session_timeouts: %w", err)
		}
	}
	// Create and full replacement select a scheduler explicitly; absence is
	// not a request for a default.
	if m.Scheduler == nil {
		return errors.New("scheduler is required")
	}
	switch Value(m.Scheduler) {
	case SchedulerWrr,
		SchedulerHash,
		SchedulerWlc:
	default:
		return errors.New("scheduler must be wrr, hash or wlc")
	}
	if m.WlcPower != nil && Value(m.WlcPower) > 100 {
		return errors.New("wlc_power must be at most 100")
	}
	// OPS acts on actual UDP sessions only, so a TCP-only service cannot
	// enable it.
	if Value(m.Ops) && m.Key.Protocol != nil &&
		Value(m.Key.Protocol) == TransportTcp {
		return errors.New("ops requires UDP traffic; a tcp-only service rejects it")
	}
	if m.Encapsulation != nil {
		switch Value(m.Encapsulation) {
		case EncapsulationIpip,
			EncapsulationGre:
		default:
			return errors.New("encapsulation must be ipip or gre")
		}
	}
	if m.SourceBaseIpv4 != nil && len(m.SourceBaseIpv4) != 4 {
		return errors.New("source_base_ipv4 must be 4 bytes")
	}
	if m.SourceBaseIpv6 != nil && len(m.SourceBaseIpv6) != 16 {
		return errors.New("source_base_ipv6 must be 16 bytes")
	}
	if m.SourceOverrideIpv4 != nil && len(m.SourceOverrideIpv4) != 4 {
		return errors.New("source_override_ipv4 must be 4 bytes")
	}
	for _, member := range m.Reals.Members {
		if len(member.Key.DestinationAddress) != 4 {
			continue
		}
		field, source := "source_base_ipv4", m.SourceBaseIpv4
		if m.SourceOverrideIpv4 != nil {
			field, source = "source_override_ipv4", m.SourceOverrideIpv4
		}
		// An omitted base selects 0.0.0.0.
		if source == nil || source[0] == 0 || (source[0] >= 224 && source[0] <= 239) ||
			bytes.Equal(source, []byte{255, 255, 255, 255}) {
			return fmt.Errorf("%s must not be in 0.0.0.0/8 or 224.0.0.0/4 or equal 255.255.255.255", field)
		}
		break
	}
	if m.SourceTemplateIpv6 != nil {
		if err := m.SourceTemplateIpv6.Validate(); err != nil {
			return fmt.Errorf("source_template_ipv6: %w", err)
		}
	}
	for _, member := range m.Reals.Members {
		if len(member.Key.DestinationAddress) != 16 {
			continue
		}
		if err := validateIPv6Source(m.SourceBaseIpv6, m.SourceTemplateIpv6); err != nil {
			if m.SourceTemplateIpv6 != nil {
				return fmt.Errorf("source_template_ipv6: %w", err)
			}
			return fmt.Errorf("source_base_ipv6: %w", err)
		}
		break
	}
	if m.MaxSessionSlots != nil {
		if err := validateSessionCeiling(
			"max_session_slots",
			Value(m.MaxSessionSlots),
		); err != nil {
			return err
		}
	}
	return validateMetadata("metadata", m.Metadata)
}

// Validate checks the module configuration writable block.
func (m *ModuleConfigT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := ValidateModuleName(m.Name); err != nil {
		return err
	}
	if m.Services == nil {
		return errors.New("services is required")
	}
	seen := map[string]bool{}
	for idx, binding := range m.Services.Members {
		if binding == nil {
			return fmt.Errorf("members[%d] is required", idx)
		}
		if err := binding.Service.Validate(); err != nil {
			return fmt.Errorf("members[%d]: %w", idx, err)
		}
		if err := validateIdentity("membership_revision", binding.MembershipRevision); err != nil {
			return err
		}
		if seen[binding.Service.Name] {
			return errors.New("duplicate service")
		}
		seen[binding.Service.Name] = true
	}
	if m.Confirmed != nil {
		if err := m.Confirmed.Validate(); err != nil {
			return err
		}
	}
	excluded := map[netip.Addr]bool{}
	for _, raw := range m.ExcludedVips {
		if raw == nil {
			return errors.New("missing excluded VIP")
		}
		addr, ok := netip.AddrFromSlice(raw.Address)
		if !ok || addr.Is4In6() || excluded[addr] {
			return errors.New("invalid or duplicate excluded vip")
		}
		excluded[addr] = true
	}
	return validateMetadata("metadata", m.Metadata)
}

// Validate checks the real server state change and its operation value.
func (m *SetStateT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m.Real == nil {
		return errors.New("real is required")
	}
	if err := m.Real.Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if m.Enabled == nil {
		return errors.New("enabled is required")
	}
	return nil
}

// Validate checks the session key family, transport and port pairing.
func (m *SessionKeyT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	switch m.Protocol {
	case TransportTcp, TransportUdp:
	default:
		return errors.New("protocol must be TCP or UDP")
	}
	if err := validateAddress("client", m.Client); err != nil {
		return err
	}
	if err := validateVipAddress("vip", m.Vip); err != nil {
		return err
	}
	if len(m.Client) != len(m.Vip) {
		return errors.New("client and vip must share one address family")
	}
	if (m.ClientPort == nil) != (m.VipPort == nil) {
		return errors.New("client_port and vip_port are both present or both absent")
	}
	if err := validatePort("client_port", m.ClientPort); err != nil {
		return err
	}
	return validatePort("vip_port", m.VipPort)
}

// Validate checks the session record identity and its real.
func (m *SessionRecordT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m.Key == nil {
		return errors.New("key is required")
	}
	if err := m.Key.Validate(); err != nil {
		return fmt.Errorf("key: %w", err)
	}
	if m.Real == nil {
		return errors.New("real is required")
	}
	if err := m.Real.Validate(); err != nil {
		return fmt.Errorf("real: %w", err)
	}
	if err := validateIdentity("layer_id", m.LayerId); err != nil {
		return err
	}
	switch m.LayerRole {
	case LayerRoleFront, LayerRoleBack:
		return nil
	default:
		return errors.New("layer_role must be front or back")
	}
}

// Validate checks the complete readback page without modifying its rows or cursor.
func (m *SessionPageT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m == nil {
		return errors.New("session page is required")
	}
	if err := m.Vs.Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if err := validateIdentity("chain_id", m.ChainId); err != nil {
		return err
	}
	if err := validateIdentity("clock_domain", m.ClockDomain); err != nil {
		return err
	}
	if m.Complete != (len(m.NextCursor) == 0) {
		return errors.New("complete must match absence of next_cursor")
	}
	if err := validateCursor(m.NextCursor); err != nil {
		return err
	}
	var front, back []byte
	for idx, record := range m.Records {
		if err := record.Validate(); err != nil {
			return fmt.Errorf("records[%d]: %w", idx, err)
		}
		if record.ExpiresAtMs <= m.NowMs {
			return fmt.Errorf("records[%d]: session has expired at page time", idx)
		}
		layer := &front
		if record.LayerRole == LayerRoleBack {
			layer = &back
		}
		if *layer != nil && !bytes.Equal(*layer, record.LayerId) {
			return fmt.Errorf("records[%d]: conflicting identity for the same layer role", idx)
		}
		*layer = record.LayerId
	}
	if front != nil && bytes.Equal(front, back) {
		return errors.New("front and back share one layer identity")
	}
	return nil
}

// Validate checks the create permit request.
func (m *PrepareCreateRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	checkName := ValidateObjectName
	if Value(m.Kind) == KindModuleConfig {
		checkName = ValidateModuleName
	}
	if err := checkName(m.Name); err != nil {
		return err
	}
	if m.Kind == nil {
		return errors.New("kind is required")
	}
	switch Value(m.Kind) {
	case KindService,
		KindVirtualService,
		KindModuleConfig:
	default:
		return errors.New("kind must name a creatable object class")
	}
	if m.ResolveIncarnation != nil && len(m.ResolveIncarnation) != 32 {
		return errors.New("resolve_incarnation must contain a planned identity of 32 bytes")
	}
	return nil
}

// Validate checks the create request and its permit.
func (m *CreateVirtualServiceRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m.Vs == nil {
		return errors.New("vs is required")
	}
	if m.Vs.Retiring {
		return errors.New("retiring is read-only")
	}
	if err := m.Vs.Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if err := validateIdentity("permit", m.Permit); err != nil {
		return err
	}
	if m.InitialSessionSlots != nil {
		initial := Value(m.InitialSessionSlots)
		if err := validateCreateSessionSlots(
			"initial_session_slots",
			initial,
		); err != nil {
			return err
		}
		// A zero initial size is resolved by the publisher using its profile.
		if ceiling := Value(m.Vs.MaxSessionSlots); initial != 0 && ceiling != 0 {
			rounded := max(uint32(16), uint32(1)<<bits.Len32(initial-1))
			if rounded > ceiling {
				return errors.New("rounded initial_session_slots exceeds max_session_slots")
			}
		}
	}
	return nil
}

// Validate checks the update request, its expected token and the capacity
// that every update has to restate.
func (m *UpdateVirtualServiceRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m.Vs == nil {
		return errors.New("vs is required")
	}
	if m.Vs.Retiring {
		return errors.New("retiring is read-only")
	}
	if err := m.Vs.Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	if m.Vs.MaxSessionSlots == nil {
		return errors.New("vs: max_session_slots is required on update")
	}
	return validateIdentity("expected_token", m.ExpectedToken)
}

// Validate checks the delete request and its expected token.
func (m *DeleteVirtualServiceRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.ExpectedToken)
}

// Validate checks the parent filter and paging bounds.
func (m *ListVirtualServicesRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if parent := m.Parent; parent != nil {
		if err := parent.Validate(); err != nil {
			return fmt.Errorf("parent: %w", err)
		}
	}
	return validateCursor(m.Cursor)
}

// Validate checks the create request and its permit.
func (m *CreateModuleConfigRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m.Config == nil {
		return errors.New("config is required")
	}
	if m.Config.Confirmed != nil {
		return errors.New("confirmed is read-only")
	}
	if err := m.Config.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return validateIdentity("permit", m.Permit)
}

// Validate checks the update request and its expected token.
func (m *UpdateModuleConfigRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if m.Config == nil {
		return errors.New("config is required")
	}
	if m.ExcludeOnly && (m.AdmitBeforeMs != nil || len(m.CompactExcludedVips) != 0 || len(m.Config.ExcludedVips) == 0) {
		return errors.New("exclusion requires blocked VIPs without admission or compaction")
	}
	if len(m.CompactExcludedVips) != 0 {
		if m.AdmitBeforeMs != nil {
			return errors.New("compaction cannot admit VIPs")
		}
		candidates := make(map[string]bool, len(m.Config.ExcludedVips))
		for _, vip := range m.Config.ExcludedVips {
			if vip == nil {
				return errors.New("missing excluded VIP")
			}
			candidates[string(vip.Address)] = true
		}
		for _, vip := range m.CompactExcludedVips {
			if vip == nil {
				return errors.New("missing compaction candidate")
			}
			if !candidates[string(vip.Address)] {
				return errors.New("unknown or duplicate compaction candidate")
			}
			delete(candidates, string(vip.Address))
		}
	}
	if m.ExpectedPublication != nil || m.AdmitBeforeMs != nil {
		if len(m.ExpectedPublication) != 32 || Value(m.AdmitBeforeMs) == 0 {
			return errors.New("admission requires publication and deadline")
		}
	}
	if m.Config == nil {
		return errors.New("config is required")
	}
	if m.Config.Confirmed != nil {
		return errors.New("confirmed is read-only")
	}
	if err := m.Config.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return validateIdentity("expected_token", m.ExpectedToken)
}

// Validate checks the listing cursor and limit.
func (m *ListModuleConfigsRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	return validateCursor(m.Cursor)
}

// Validate checks the state change request and its targets.
func (m *UpdateRealServerStateRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	if len(m.Targets) == 0 {
		return errors.New("targets must not be empty")
	}
	keys := map[string]bool{}
	for idx, target := range m.Targets {
		if target == nil {
			return fmt.Errorf("targets[%d] is required", idx)
		}
		if err := target.Validate(); err != nil {
			return fmt.Errorf("targets[%d]: %w", idx, err)
		}
		identity := realKeyIdentity(target.Real.Key)
		if keys[identity] {
			return fmt.Errorf("targets[%d] duplicates an earlier key", idx)
		}
		keys[identity] = true
	}
	return validateIdentity("expected_token", m.ExpectedToken)
}

// Validate checks the object name and the page cursor.
func (m *GetVirtualServiceRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	return validateCursor(m.Cursor)
}

// Validate checks the object name, cursor and record limit.
func (m *ListSessionsRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	return validateCursor(m.Cursor)
}

// Validate checks the object name and the page cursor.
func (m *GetModuleConfigRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := ValidateModuleName(m.Name); err != nil {
		return err
	}
	return validateCursor(m.Cursor)
}

// Validate checks the resize request and its requested capacity.
func (m *ResizeVirtualServiceSessionsRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	if err := validateIdentity("expected_token", m.ExpectedToken); err != nil {
		return err
	}
	if m.NewSlots == nil {
		return errors.New("new_slots is required")
	}
	return validateResizeSessionSlots("new_slots", Value(m.NewSlots))
}

// Validate checks the delete request and its expected token.
func (m *DeleteModuleConfigRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := ValidateModuleName(m.Name); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.ExpectedToken)
}

// Validate checks the status query and its cursor.
func (m *GetVirtualServiceStatusRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	if err := validateCursor(m.Cursor); err != nil {
		return err
	}
	return validateOptionalIdentity("incarnation", m.Incarnation)
}

// Validate checks the status query and its cursor.
func (m *GetModuleConfigStatusRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := ValidateModuleName(m.Name); err != nil {
		return err
	}
	return validateCursor(m.Cursor)
}

// Validate checks the create request and its permit.
func (m *CreateServiceRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := m.PolicyRef.Validate(); err != nil {
		return err
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	return validateIdentity("permit", m.Permit)
}

// Validate checks the delete request and its expected token.
func (m *DeleteServiceRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.ExpectedToken)
}

// Validate checks the listing cursor and limit.
func (m *ListServicesRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	return validateCursor(m.Cursor)
}

// Validate checks the object name and the page cursor.
func (m *GetServiceRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	return validateCursor(m.Cursor)
}

// Validate checks the requested Service names.
func (m *BatchGetServicePoliciesRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if len(m.Names) == 0 {
		return errors.New("names are required")
	}
	for _, name := range m.Names {
		if err := ValidateObjectName(name); err != nil {
			return err
		}
	}
	return nil
}

// Digest identifies a normalized policy, including its rules and revision.
func (m *PolicyBindingT) Digest() ([32]byte, error) {
	body := Pack(Clone(m, GetRootAsPolicyBinding))
	return sha256.Sum256(body), nil
}

// Validate checks the status query and its cursor.
func (m *GetServiceStatusRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	return validateCursor(m.Cursor)
}

func (m *PolicyRefT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("source", m.Source); err != nil {
		return err
	}
	return validatePolicyText("key", m.Key)
}

func validatePolicyText(field, value string) error {
	if len(value) == 0 || len(value) > maxNameLength || !utf8.ValidString(value) || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\x00\r\n") {
		return fmt.Errorf("invalid %s", field)
	}
	return nil
}

// Normalize removes explicit default fragment matches before comparison.
func (m *PolicyBindingT) Normalize() {
	for _, rule := range m.Rules {
		if rule.Fragment != nil && rule.Fragment.Kind == filterfb.FragmentKindAny {
			rule.Fragment = nil
		}
	}
}

func (m *PolicyBindingT) Protective() bool {
	return m != nil && strings.HasPrefix(m.Revision, "missing:")
}

func (m *PolicyBindingT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := m.PolicyRef.Validate(); err != nil {
		return err
	}
	if err := validatePolicyText("revision", m.Revision); err != nil {
		return err
	}
	deny := Value(m.DenyAll)
	if m.Protective() {
		generation := strings.TrimPrefix(m.Revision, "missing:")
		n, err := strconv.ParseUint(generation, 10, 64)
		if !deny || err != nil || n == 0 || strconv.FormatUint(n, 10) != generation {
			return errors.New("reserved protective policy revision")
		}
	}
	if m.DenyAll != nil && !deny || (len(m.Rules) == 0) != deny {
		return errors.New("choose nonempty rules or deny_all: true")
	}
	for idx, rule := range m.Rules {
		if rule == nil || len(rule.Actions) == 0 || len(rule.Devices) != 0 {
			return fmt.Errorf("invalid embedded rule %d", idx)
		}
		// Networkless rules use the device-only L2 lookup.
		if len(rule.Sources4)+len(rule.Destinations4)+len(rule.Sources6)+len(rule.Destinations6) == 0 &&
			(len(rule.SrcPortRanges)+len(rule.DstPortRanges)+len(rule.ProtoRanges) != 0 || rule.Fragment != nil && rule.Fragment.Kind != filterfb.FragmentKindAny) {
			return fmt.Errorf("rules[%d]: packet constraints require an IP network", idx)
		}
		for _, a := range rule.Actions {
			if a == nil {
				return errors.New("invalid policy action")
			}
			switch a.Kind {
			case aclfb.ActionKindCount, aclfb.ActionKindPass, aclfb.ActionKindDeny:
			default:
				return errors.New("unsupported policy action")
			}
		}
	}
	return nil
}

func (m *UpdateServiceRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	if err := validateIdentity("expected_token", m.ExpectedToken); err != nil {
		return err
	}
	return m.PolicyRef.Validate()
}

func (m *ApplyServicePolicyRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := m.Service.Validate(); err != nil {
		return err
	}
	if err := validateIdentity("expected_token", m.ExpectedToken); err != nil {
		return err
	}
	if len(m.ExpectedPolicyToken) > maxIdentityLength {
		return errors.New("invalid policy token")
	}
	return m.Policy.Validate()
}

func (m *RetireVirtualServiceRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := validateName("name", m.Name); err != nil {
		return err
	}
	return validateIdentity("expected_token", m.ExpectedToken)
}

// Validate checks a single-service read and its continuation.
func (m *ListRealServerStatesRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := m.Vs.Validate(); err != nil {
		return fmt.Errorf("vs: %w", err)
	}
	return validateCursor(m.Cursor)
}

// MaxRealTargets bounds all real groups combined, including failed groups.
const MaxRealTargets = 1000

// Only the envelope can fail the whole RPC. Group data is checked by the
// publisher so a malformed address cannot block an independent service.
func (m *BatchUpdateRealServerStateRequestT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	groups := m.Groups
	if len(groups) == 0 {
		return errors.New("groups must not be empty")
	}
	names := map[string]bool{}
	count := 0
	for idx, group := range groups {
		if group == nil {
			return errors.New("missing group")
		}
		count += max(1, len(group.Targets))
		if count > MaxRealTargets {
			return errors.New("too many real targets")
		}
		if group.Vs == nil {
			continue
		}
		name := group.Vs.Name
		if name != "" && names[name] {
			return fmt.Errorf("groups[%d] duplicates an earlier virtual service", idx)
		}
		names[name] = true
	}
	return nil
}

// Validate checks the group envelope, leaving each target to the publisher.
func (m *BatchUpdateRealServerStateGroupT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := m.Vs.Validate(); err != nil {
		return err
	}
	if len(m.Targets) == 0 {
		return errors.New("targets must not be empty")
	}
	return nil
}

// Validate checks the complete operational input, including a zero weight.
func (m *SetOperationalStateT) Validate() error {
	if m == nil {
		return errors.New("missing value")
	}
	if err := m.Real.Validate(); err != nil {
		return err
	}
	if len(m.AssignmentId) != 32 || m.Sequence == 0 || len(m.ExpectedToken) != 32 || m.Enabled == nil || m.ValidUntilMs == nil || m.Weight == nil || Value(m.Enabled) != (Value(m.ValidUntilMs) != 0) {
		return errors.New("invalid operational input")
	}
	return validateWeight("weight", m.Weight)
}

func (m *SnapshotPage) Validate() error {
	accepted := m.Accepted(nil)
	if accepted == nil {
		return errors.New("accepted is required")
	}
	if err := accepted.Validate(); err != nil {
		return fmt.Errorf("accepted: %w", err)
	}
	if m.EncodingVersion() != SnapshotEncodingVersion {
		return fmt.Errorf("unsupported snapshot encoding version %d", m.EncodingVersion())
	}
	if m.Offset() > m.TotalBytes() || uint64(m.ChunkLength()) > m.TotalBytes()-m.Offset() {
		return errors.New("snapshot page exceeds declared size")
	}
	if m.Complete() != (uint64(m.ChunkLength()) == m.TotalBytes()-m.Offset()) ||
		m.Complete() != (m.NextCursorLength() == 0) {
		return errors.New("inconsistent snapshot completion")
	}
	if !m.Complete() && m.ChunkLength() == 0 {
		return errors.New("incomplete snapshot page makes no progress")
	}
	return validateCursor(m.NextCursorBytes())
}

func (m *ObjectRef) Validate() error { return m.UnPack().Validate() }

func (m *AcceptedVersion) Validate() error { return m.UnPack().Validate() }

func (m *VsKey) Validate() error { return m.UnPack().Validate() }

func (m *RealKey) Validate() error { return m.UnPack().Validate() }

func (m *RealRef) Validate() error { return m.UnPack().Validate() }

func (m *Ipv6SourceTemplate) Validate() error { return m.UnPack().Validate() }

func (m *Real) Validate() error { return m.UnPack().Validate() }

func (m *RealList) Validate() error { return m.UnPack().Validate() }

func (m *BindingList) Validate() error { return m.UnPack().Validate() }

func (m *SessionTimeouts) Validate() error { return m.UnPack().Validate() }

func (m *VirtualService) Validate() error { return m.UnPack().Validate() }

func (m *ModuleConfig) Validate() error { return m.UnPack().Validate() }

func (m *SetState) Validate() error { return m.UnPack().Validate() }

func (m *SessionKey) Validate() error { return m.UnPack().Validate() }

func (m *SessionRecord) Validate() error { return m.UnPack().Validate() }

func (m *SessionPage) Validate() error { return m.UnPack().Validate() }

func (m *PrepareCreateRequest) Validate() error { return m.UnPack().Validate() }

func (m *CreateVirtualServiceRequest) Validate() error { return m.UnPack().Validate() }

func (m *UpdateVirtualServiceRequest) Validate() error { return m.UnPack().Validate() }

func (m *DeleteVirtualServiceRequest) Validate() error { return m.UnPack().Validate() }

func (m *ListVirtualServicesRequest) Validate() error { return m.UnPack().Validate() }

func (m *CreateModuleConfigRequest) Validate() error { return m.UnPack().Validate() }

func (m *UpdateModuleConfigRequest) Validate() error { return m.UnPack().Validate() }

func (m *ListModuleConfigsRequest) Validate() error { return m.UnPack().Validate() }

func (m *UpdateRealServerStateRequest) Validate() error { return m.UnPack().Validate() }

func (m *GetVirtualServiceRequest) Validate() error { return m.UnPack().Validate() }

func (m *ListSessionsRequest) Validate() error { return m.UnPack().Validate() }

func (m *GetModuleConfigRequest) Validate() error { return m.UnPack().Validate() }

func (m *ResizeVirtualServiceSessionsRequest) Validate() error { return m.UnPack().Validate() }

func (m *DeleteModuleConfigRequest) Validate() error { return m.UnPack().Validate() }

func (m *GetVirtualServiceStatusRequest) Validate() error { return m.UnPack().Validate() }

func (m *GetModuleConfigStatusRequest) Validate() error { return m.UnPack().Validate() }

func (m *CreateServiceRequest) Validate() error { return m.UnPack().Validate() }

func (m *DeleteServiceRequest) Validate() error { return m.UnPack().Validate() }

func (m *ListServicesRequest) Validate() error { return m.UnPack().Validate() }

func (m *GetServiceRequest) Validate() error { return m.UnPack().Validate() }

func (m *BatchGetServicePoliciesRequest) Validate() error { return m.UnPack().Validate() }

func (m *GetServiceStatusRequest) Validate() error { return m.UnPack().Validate() }

func (m *PolicyRef) Validate() error { return m.UnPack().Validate() }

func (m *PolicyBinding) Validate() error { return m.UnPack().Validate() }

func (m *UpdateServiceRequest) Validate() error { return m.UnPack().Validate() }

func (m *ApplyServicePolicyRequest) Validate() error { return m.UnPack().Validate() }

func (m *RetireVirtualServiceRequest) Validate() error { return m.UnPack().Validate() }

func (m *ListRealServerStatesRequest) Validate() error { return m.UnPack().Validate() }

func (m *BatchUpdateRealServerStateRequest) Validate() error { return m.UnPack().Validate() }

func (m *BatchUpdateRealServerStateGroup) Validate() error { return m.UnPack().Validate() }

func (m *SetOperationalState) Validate() error { return m.UnPack().Validate() }
