package nat64spb

import (
	"errors"
	"fmt"
	"math"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
)

// The smallest MTU limit the translator works with, in bytes: every IPv4
// link must take a 68-byte datagram (RFC 791) and every IPv6 link a
// 1280-byte packet (RFC 8200).
const (
	minIPv4MTU = 68
	minIPv6MTU = 1280
)

// MaxTimeout is the largest session timeout in seconds: the dataplane's
// knob is 16 bits wide.
const MaxTimeout = math.MaxUint16

// MaxPrefixes is the largest number of NAT64 prefixes one config holds:
// every packet scans them for its source and again for its destination,
// so their count bounds what a packet costs.
const MaxPrefixes = 16

// The smallest timeout in seconds three knobs accept, the minimum RFC 6146
// states for their lifetimes (section 4: UDP_MIN, TCP_TRANS and TCP_EST).
// The ICMP query lifetime has none.
const (
	MinUDPTimeout            = 120
	MinTCPTransitoryTimeout  = 240
	MinTCPEstablishedTimeout = 7200
)

// PortRangeHiMax is the largest exclusive upper bound of the translated
// source-port window: one past the last port a 16-bit field carries.
const PortRangeHiMax = 65536

// MaxIPv4MTU is the largest IPv4 MTU limit in bytes: what a 16-bit field
// carries.
const MaxIPv4MTU = math.MaxUint16

// MaxIPv6MTU is the largest IPv6 MTU limit in bytes the translation
// carries: it keeps the difference between the limit and a packet's
// length as a signed 16-bit number.
const MaxIPv6MTU = math.MaxInt16

// Validate checks that a show request names a configuration.
func (m *ShowConfigRequest) Validate() error {
	return commonpb.ValidateModuleName("name", m.GetName())
}

// Validate checks the values an update carries before anything is built
// from them.
func (m *UpdateConfigRequest) Validate() error {
	if err := commonpb.ValidateModuleName("name", m.GetName()); err != nil {
		return err
	}
	if m.GetConfig() == nil {
		return errors.New("config is required")
	}
	if err := m.GetConfig().Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	return nil
}

// Validate checks that a delete request names a configuration.
func (m *DeleteConfigRequest) Validate() error {
	return commonpb.ValidateModuleName("name", m.GetName())
}

// Validate checks that a sessions request names a configuration.
func (m *ShowSessionsRequest) Validate() error {
	return commonpb.ValidateModuleName("name", m.GetName())
}

// Validate checks the limits only the request can judge; the rest is
// judged when the config is decoded into its stored form.
func (m *Config) Validate() error {
	// The map name must survive its copy into the dataplane.
	//
	// It travels as a C string in a fixed-size buffer: one carrying a
	// NUL byte, or as long as the buffer, names another object there
	// than the one the module reserved for it.
	if err := fwstatemappb.ValidateMapNameField("map", m.GetMap()); err != nil {
		return err
	}
	if len(m.GetPrefixes()) > MaxPrefixes {
		return fmt.Errorf(
			"prefixes: at most %d, got %d",
			MaxPrefixes,
			len(m.GetPrefixes()),
		)
	}
	if err := m.GetMtu().Validate(); err != nil {
		return fmt.Errorf("mtu: %w", err)
	}
	knobs := []struct {
		Field string
		Value uint32
		Min   uint32
	}{
		{"udp_timeout", m.GetUdpTimeout(), MinUDPTimeout},
		{"tcp_transitory_timeout", m.GetTcpTransitoryTimeout(), MinTCPTransitoryTimeout},
		{"tcp_established_timeout", m.GetTcpEstablishedTimeout(), MinTCPEstablishedTimeout},
		{"icmp_timeout", m.GetIcmpTimeout(), 0},
	}
	for _, knob := range knobs {
		if err := ValidateTimeout(knob.Field, knob.Value, knob.Min); err != nil {
			return err
		}
	}

	return nil
}

// ValidateTimeout checks that one session timeout in seconds fits what
// the dataplane holds and is not below the minimum of its lifetime. Zero
// leaves the default, which is never below it.
func ValidateTimeout(field string, value, min uint32) error {
	if value > MaxTimeout {
		return fmt.Errorf(
			"%s %d exceeds the maximum of %d seconds",
			field,
			value,
			MaxTimeout,
		)
	}
	if value != 0 && value < min {
		return fmt.Errorf(
			"%s %d is below the minimum of %d seconds",
			field,
			value,
			min,
		)
	}

	return nil
}

// Validate checks that each MTU limit is zero, which leaves it unset, or
// lies within its protocol's minimum and largest limit.
//
// The largest IPv6 limit is the one the translation carries: a larger
// one would reach the dataplane, which keeps the difference between the
// limit and a packet's length in a signed 16-bit number.
func (m *MTUConfig) Validate() error {
	if mtu := m.GetIpv4Mtu(); mtu > MaxIPv4MTU {
		return fmt.Errorf(
			"ipv4_mtu %d exceeds the largest limit of %d",
			mtu,
			MaxIPv4MTU,
		)
	}
	if mtu := m.GetIpv6Mtu(); mtu > MaxIPv6MTU {
		return fmt.Errorf(
			"ipv6_mtu %d exceeds the largest limit of %d",
			mtu,
			MaxIPv6MTU,
		)
	}
	if mtu := m.GetIpv4Mtu(); mtu != 0 && mtu < minIPv4MTU {
		return fmt.Errorf(
			"ipv4_mtu %d is below the IPv4 minimum of %d",
			mtu,
			minIPv4MTU,
		)
	}
	if mtu := m.GetIpv6Mtu(); mtu != 0 && mtu < minIPv6MTU {
		return fmt.Errorf(
			"ipv6_mtu %d is below the IPv6 minimum of %d",
			mtu,
			minIPv6MTU,
		)
	}

	return nil
}
