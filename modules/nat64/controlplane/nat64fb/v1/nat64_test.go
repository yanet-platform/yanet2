package nat64fb_test

import (
	"math"
	"net/netip"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64config"
	nat64fb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64fb/v1"
)

// Test_NAT64Requests_Name verifies that each selector needs a nonempty
// UTF-8 name that fits the native buffer with its terminator.
func Test_NAT64Requests_Name(t *testing.T) {
	for _, tc := range []struct {
		name, value, message string
	}{
		{"empty name", "", "name is required"},
		{"embedded NUL", "a\x00b", "name must not contain NUL"},
		{"invalid UTF-8", "\xff", "name must be valid UTF-8"},
		{"last usable byte", strings.Repeat("a", 79), ""},
		{"no room for NUL", strings.Repeat("é", 40), "name must be shorter than 80 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			show := fbtest.Receive(nat64fb.NewShowConfigRequest(tc.value))
			request, err := nat64fb.NewUpdateConfigRequest(tc.value, nat64config.Config{})
			require.NoError(t, err)
			update := fbtest.Receive(request)
			remove := fbtest.Receive(nat64fb.NewDeleteConfigRequest(tc.value))
			for _, err := range []error{show.Validate(), update.Validate(), remove.Validate()} {
				if tc.message == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.message)
				}
			}
		})
	}
	require.EqualError(t, (*nat64fb.ShowConfigRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*nat64fb.UpdateConfigRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*nat64fb.DeleteConfigRequest)(nil).Validate(), "name is required")
}

// Test_UpdateConfigRequest_Validate verifies that MTUs retain their full
// wire width until both have been checked against the dataplane limit.
func Test_UpdateConfigRequest_Validate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		config  *nat64fb.ConfigT
		message string
	}{
		{"missing config", nil, "config is required"},
		{"absent MTU", &nat64fb.ConfigT{}, ""},
		{"zero MTUs", &nat64fb.ConfigT{Mtu: &nat64fb.MTUConfigT{}}, ""},
		{"maximum MTUs", &nat64fb.ConfigT{Mtu: &nat64fb.MTUConfigT{Ipv4Mtu: math.MaxUint16, Ipv6Mtu: math.MaxUint16}}, ""},
		{
			"IPv4 checked first", &nat64fb.ConfigT{Mtu: &nat64fb.MTUConfigT{Ipv4Mtu: 65536, Ipv6Mtu: 65536}},
			"config: mtu: ipv4_mtu 65536 must be in range 0..65535",
		},
		{
			"IPv6 overflow", &nat64fb.ConfigT{Mtu: &nat64fb.MTUConfigT{Ipv6Mtu: math.MaxUint32}},
			"config: mtu: ipv6_mtu 4294967295 must be in range 0..65535",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			builder.Finish((&nat64fb.UpdateConfigRequestT{Name: "edge", Config: tc.config}).Pack(builder))
			request := fbtest.Receive(xgrpc.TakeFlatBuffer[nat64fb.UpdateConfigRequest](builder))
			err := request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_NewUpdateConfigRequest_RoundTrip verifies that both halves of each
// IPv6 address and the nonzero prefix index survive a binary round trip.
func Test_NewUpdateConfigRequest_RoundTrip(t *testing.T) {
	config := nat64config.Config{
		Prefixes: [][12]byte{{0x20, 1, 0x0d, 0xb8, 8: 0x12, 11: 0xff}, {0, 0x64, 0xff, 0x9b}},
		Mappings: []nat64config.Mapping{
			{IPv4: netip.MustParseAddr("192.0.2.1"), IPv6: netip.MustParseAddr("2001:db8:1:2:3:4:5:6"), PrefixIndex: 1},
			{IPv4: netip.MustParseAddr("198.51.100.1"), IPv6: netip.MustParseAddr("2001:db8::1")},
		},
		IPv4MTU: 0, IPv6MTU: 1300, DropUnknownPrefix: true, DropUnknownMapping: true,
	}
	message, err := nat64fb.NewUpdateConfigRequest("edge", config)
	require.NoError(t, err)
	request := fbtest.Receive(message)
	require.Equal(t, "edge", string(request.Name()))
	require.NoError(t, request.Validate())
	got, err := nat64fb.ReadConfig(request.Config(nil))
	require.NoError(t, err)
	require.Equal(t, config, got)
	clear(request.Table().Bytes)
	require.Equal(t, config, got)
}

// Test_NewUpdateConfigRequest_InvalidAddress verifies that an address of
// the wrong family or a zone cannot be silently converted for the wire.
func Test_NewUpdateConfigRequest_InvalidAddress(t *testing.T) {
	for _, tc := range []struct {
		name, ipv4, ipv6 string
	}{
		{"wrong IPv4 family", "::ffff:192.0.2.1", "2001:db8::1"},
		{"wrong IPv6 family", "192.0.2.1", "198.51.100.1"},
		{"scoped address", "192.0.2.1", "fe80::1%eth0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := nat64fb.NewUpdateConfigRequest("edge", nat64config.Config{
				Prefixes: [][12]byte{{}},
				Mappings: []nat64config.Mapping{{
					IPv4: netip.MustParseAddr(tc.ipv4), IPv6: netip.MustParseAddr(tc.ipv6),
				}},
			})
			require.ErrorContains(t, err, "mappings[0]")
		})
	}
}
