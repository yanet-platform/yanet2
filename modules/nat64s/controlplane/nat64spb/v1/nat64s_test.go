package nat64spb_test

import (
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	nat64spb "github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64spb/v1"
)

// Test_Config_Validate_RefusesTooManyPrefixes verifies that the request
// boundary refuses more prefixes than a config holds, and keeps the
// largest set it holds.
func Test_Config_Validate_RefusesTooManyPrefixes(t *testing.T) {
	prefixes := make([]*commonpb.IPv6Prefix, 0, nat64spb.MaxPrefixes+1)
	for idx := range nat64spb.MaxPrefixes + 1 {
		var address [16]byte
		address[0], address[1], address[2], address[3] = 0x20, 0x01, 0x0d, 0xb8
		address[4] = byte(idx + 1)
		prefix, err := commonpb.NewIPv6PrefixFromPrefix(
			netip.PrefixFrom(netip.AddrFrom16(address), 96),
		)
		require.NoError(t, err)
		prefixes = append(prefixes, prefix)
	}

	atMost := &nat64spb.Config{
		Prefixes: prefixes[:nat64spb.MaxPrefixes],
		Map:      "sessions",
	}
	require.NoError(t, atMost.Validate())

	oneMore := &nat64spb.Config{Prefixes: prefixes, Map: "sessions"}
	require.EqualError(
		t,
		oneMore.Validate(),
		"prefixes: at most 16, got 17",
	)
}

// Test_Config_Validate_JudgesEachTimeoutOnItsOwnRange verifies that the
// request boundary holds each timeout to the range of its own lifetime
// alone: a value below a lifetime's minimum is refused for that lifetime
// and named, the minimum itself is kept, and a value between two minima
// belongs to the lifetime with the lower one.
func Test_Config_Validate_JudgesEachTimeoutOnItsOwnRange(t *testing.T) {
	knobs := []struct {
		field string
		min   uint32
		set   func(*nat64spb.Config, uint32)
	}{
		{"udp_timeout", nat64spb.MinUDPTimeout, func(c *nat64spb.Config, v uint32) {
			c.UdpTimeout = v
		}},
		{"tcp_transitory_timeout", nat64spb.MinTCPTransitoryTimeout, func(c *nat64spb.Config, v uint32) {
			c.TcpTransitoryTimeout = v
		}},
		{"tcp_established_timeout", nat64spb.MinTCPEstablishedTimeout, func(c *nat64spb.Config, v uint32) {
			c.TcpEstablishedTimeout = v
		}},
	}
	// The minima differ, so a knob held to another lifetime's minimum
	// would refuse a value of its own that it must keep.
	require.Less(t, nat64spb.MinUDPTimeout, nat64spb.MinTCPTransitoryTimeout)
	require.Less(
		t,
		nat64spb.MinTCPTransitoryTimeout,
		nat64spb.MinTCPEstablishedTimeout,
	)

	for _, knob := range knobs {
		t.Run(knob.field, func(t *testing.T) {
			// Below its minimum, every other knob unset: refused, and
			// named.
			config := &nat64spb.Config{Map: "sessions"}
			knob.set(config, knob.min-1)
			require.EqualError(
				t,
				config.Validate(),
				fmt.Sprintf(
					"%s %d is below the minimum of %d seconds",
					knob.field, knob.min-1, knob.min,
				),
			)

			// The minimum itself: kept.
			knob.set(config, knob.min)
			require.NoError(t, config.Validate())

			// Past the largest value the knob holds: refused.
			knob.set(config, nat64spb.MaxTimeout+1)
			require.EqualError(
				t,
				config.Validate(),
				fmt.Sprintf(
					"%s %d exceeds the maximum of %d seconds",
					knob.field, nat64spb.MaxTimeout+1, nat64spb.MaxTimeout,
				),
			)
		})
	}

	// A value between two minima is the UDP lifetime's to keep and the
	// transitory one's to refuse.
	config := &nat64spb.Config{
		Map:                  "sessions",
		UdpTimeout:           nat64spb.MinTCPTransitoryTimeout - 1,
		TcpTransitoryTimeout: nat64spb.MinTCPTransitoryTimeout - 1,
	}
	err := config.Validate()
	require.EqualError(
		t,
		err,
		fmt.Sprintf(
			"tcp_transitory_timeout %d is below the minimum of %d seconds",
			nat64spb.MinTCPTransitoryTimeout-1,
			nat64spb.MinTCPTransitoryTimeout,
		),
	)

	// An ICMP session's lifetime has no minimum: one second is kept.
	config = &nat64spb.Config{Map: "sessions", IcmpTimeout: 1}
	require.NoError(t, config.Validate())
}
