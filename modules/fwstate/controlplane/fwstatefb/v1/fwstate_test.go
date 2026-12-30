package fwstatefb_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
)

// updateRequest passes a partial update through the wire codec.
func updateRequest(name string, mapV4, mapV6 *string, syncConfig *fwstatefb.SyncConfigT) *fwstatefb.UpdateConfigRequest {
	return fbtest.Receive(fwstatefb.NewUpdateConfigRequest(name, mapV4, mapV6, syncConfig))
}

// settings applies a partial sync update to the default settings.
func settings(config *fwstatefb.SyncConfigT) *fwstatefb.SyncConfig {
	return updateRequest("fw", nil, nil, config).Merge(nil).SyncConfig(nil)
}

// Test_ShowConfigRequest_Validate verifies that a show request must name a
// configuration, including when the receiver is nil.
func Test_ShowConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *fwstatefb.ShowConfigRequest
		message string
	}{
		{name: "empty name", request: fbtest.Receive(fwstatefb.NewShowConfigRequest("", false)), message: "name is required"},
		{name: "named request", request: fbtest.Receive(fwstatefb.NewShowConfigRequest("fwstate0", false))},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.message)
		})
	}
}

// Test_DeleteConfigRequest_Validate verifies that a delete request must name a
// configuration, including when the receiver is nil.
func Test_DeleteConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *fwstatefb.DeleteConfigRequest
		message string
	}{
		{name: "empty name", request: fbtest.Receive(fwstatefb.NewDeleteConfigRequest("")), message: "name is required"},
		{name: "named request", request: fbtest.Receive(fwstatefb.NewDeleteConfigRequest("fwstate0"))},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.message)
		})
	}
}

// Test_UpdateConfigRequest_Validate verifies that request-local FWState rules
// run without applying state-dependent merged configuration checks.
func Test_UpdateConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *fwstatefb.UpdateConfigRequest
		message string
	}{
		{name: "empty name", request: updateRequest("", nil, nil, nil), message: "name is required"},
		{name: "nil request", request: nil, message: "name is required"},
		{
			name:    "named request without optional fields",
			request: updateRequest("fwstate0", nil, nil, nil),
		},
		{
			name:    "empty map name unlinks",
			request: updateRequest("fwstate0", new(""), nil, nil),
		},
		{
			name:    "map name contains NUL",
			request: updateRequest("fwstate0", new("map\x00name"), nil, nil),
			message: "map_name_v4 must not contain NUL",
		},
		{
			name:    "map name reaches byte limit",
			request: updateRequest("fwstate0", nil, new(strings.Repeat("a", 80)), nil),
			message: "map_name_v6 must be shorter than 80 bytes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.message)
		})
	}
}

// Test_SyncConfig_ValidateTimeouts verifies that the effective timeouts
// include the suppression window and fit the 48-bit fields.
func Test_SyncConfig_ValidateTimeouts(t *testing.T) {
	cases := []struct {
		name          string
		config        *fwstatefb.SyncConfigT
		mergedMessage string
	}{
		{
			name: "all timeouts fit",
			config: &fwstatefb.SyncConfigT{
				TcpSynAck: new(uint64(120e9)),
				TcpSyn:    new(uint64(120e9)),
				TcpFin:    new(uint64(120e9)),
				Tcp:       new(uint64(120e9)),
				Udp:       new(uint64(30e9)),
				Default:   new(uint64(16e9)),
			},
		},
		{
			name: "all overflowing timeouts are reported",
			config: &fwstatefb.SyncConfigT{
				TcpSyn: new(uint64(1 << 48)),
				Udp:    new(uint64(1 << 48)),
			},
			mergedMessage: "timeout values exceed 48-bit limit: [tcp_syn+sync_suppress_timeout udp+sync_suppress_timeout]",
		},
		{
			name: "effective timeout includes suppression",
			config: &fwstatefb.SyncConfigT{
				Tcp:                 new(fwstatefb.TTL48Max),
				SyncSuppressTimeout: new(uint64(1)),
			},
			mergedMessage: "timeout values exceed 48-bit limit: [tcp+sync_suppress_timeout]",
		},
		{
			name:          "suppression timeout overflow",
			config:        &fwstatefb.SyncConfigT{SyncSuppressTimeout: new(uint64(1 << 48))},
			mergedMessage: "sync_suppress_timeout 281474976710656 exceeds maximum allowed value 281474976710655",
		},
		{
			name:   "maximum timeout without suppression fits",
			config: &fwstatefb.SyncConfigT{Tcp: new(fwstatefb.TTL48Max)},
		},
		{
			name: "timeout with fitting suppression fits",
			config: &fwstatefb.SyncConfigT{
				Tcp:                 new(uint64(120e9)),
				SyncSuppressTimeout: new(uint64(8e9)),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mergedError := settings(tc.config).ValidateMerged()
			if tc.mergedMessage == "" {
				require.NoError(t, mergedError)
				return
			}
			require.EqualError(t, mergedError, tc.mergedMessage)
		})
	}
}

// Test_SyncConfig_ValidateMerged_RejectsUnusableValues verifies that values
// outside the stored representation and incomplete or conflicting endpoint
// lists are rejected.
func Test_SyncConfig_ValidateMerged_RejectsUnusableValues(t *testing.T) {
	addr := func() *commonfb.IPv6AddressT {
		return commonfb.NewIPv6Address([16]byte{
			1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16,
		})
	}

	cases := []struct {
		name    string
		config  *fwstatefb.SyncConfigT
		message string
	}{
		{name: "nothing set", config: &fwstatefb.SyncConfigT{}},
		{
			name: "boundary port",
			config: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
				{SrcAddr: addr(), DstAddr: addr(), Port: 65535},
			}},
		},
		{
			name: "port above the boundary",
			config: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
				{SrcAddr: addr(), DstAddr: addr(), Port: 65536},
			}},
			message: "endpoints[0].port must be in 1..65535, got 65536",
		},
		{
			name: "zero port",
			config: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
				{SrcAddr: addr(), DstAddr: addr(), Port: 0},
			}},
			message: "endpoints[0].port must be in 1..65535, got 0",
		},
		{
			name: "unspecified source address",
			config: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
				{SrcAddr: &commonfb.IPv6AddressT{}, DstAddr: addr(), Port: 1},
			}},
			message: "endpoints[0].src_addr must not be an unspecified address",
		},
		{
			name: "unspecified destination address",
			config: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
				{SrcAddr: addr(), DstAddr: &commonfb.IPv6AddressT{}, Port: 1},
			}},
			message: "endpoints[0].dst_addr must not be an unspecified address",
		},
		{
			name: "IPv4-mapped source address",
			config: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
				{
					SrcAddr: commonfb.NewIPv6Address(
						netip.MustParseAddr("::ffff:10.0.0.1").As16(),
					),
					DstAddr: addr(),
					Port:    1,
				},
			}},
			message: "endpoints[0].src_addr must not be an IPv4-mapped IPv6 address",
		},
		{
			name: "IPv4-mapped listener address",
			config: &fwstatefb.SyncConfigT{Listeners: []*fwstatefb.SyncListenEndpointT{
				{
					DstAddr: commonfb.NewIPv6Address(
						netip.MustParseAddr("::ffff:192.0.2.1").As16(),
					),
					Port: 1,
				},
			}},
			message: "listeners[0].dst_addr must not be an IPv4-mapped IPv6 address",
		},
		{
			name:   "empty endpoint list",
			config: &fwstatefb.SyncConfigT{},
		},
		{
			name: "endpoint multicast source",
			config: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
				{
					SrcAddr: commonfb.NewIPv6Address(
						netip.MustParseAddr("ff02::1").As16(),
					),
					DstAddr: addr(),
					Port:    9999,
				},
			}},
			message: "endpoints[0].src_addr must not be a multicast address",
		},
		{
			name: "listener port above the boundary",
			config: &fwstatefb.SyncConfigT{Listeners: []*fwstatefb.SyncListenEndpointT{
				{DstAddr: addr(), Port: 65536},
			}},
			message: "listeners[0].port must be in 1..65535, got 65536",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := settings(tc.config).ValidateMerged()
			if tc.message == "" {
				require.NoError(t, err)
				return
			}

			require.EqualError(t, err, tc.message)
		})
	}
}

// Test_SyncConfig_ValidateMerged_EndpointsAreAllOrNothing verifies that a
// merged config naming part of an endpoint is rejected.
//
// Endpoints naming everything, or an empty list, are accepted.
func Test_SyncConfig_ValidateMerged_EndpointsAreAllOrNothing(t *testing.T) {
	addr := func() *commonfb.IPv6AddressT {
		return commonfb.NewIPv6Address([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
	}
	t.Run("IPv4-mapped endpoint address", func(t *testing.T) {
		config := &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{
			{
				SrcAddr: addr(),
				DstAddr: commonfb.NewIPv6Address(
					netip.MustParseAddr("::ffff:10.0.0.1").As16(),
				),
				Port: 1,
			},
		}}

		require.ErrorContains(
			t,
			settings(config).ValidateMerged(),
			"endpoints[0].dst_addr must not be an IPv4-mapped",
		)
	})

	t.Run("complete multicast endpoint", func(t *testing.T) {
		require.NoError(t, settings(&fwstatefb.SyncConfigT{
			Endpoints: []*fwstatefb.SyncEndpointT{
				{
					SrcAddr: addr(),
					DstAddr: commonfb.NewIPv6Address([16]byte{0xff, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}),
					Port:    1,
				},
			},
		}).ValidateMerged())
	})

	t.Run("several complete endpoints", func(t *testing.T) {
		require.NoError(t, settings(&fwstatefb.SyncConfigT{
			Endpoints: []*fwstatefb.SyncEndpointT{
				{SrcAddr: addr(), DstAddr: addr(), Port: 1},
				{SrcAddr: addr(), DstAddr: addr(), Port: 2},
			},
		}).ValidateMerged())
	})

	t.Run("listener with an unspecified destination", func(t *testing.T) {
		config := &fwstatefb.SyncConfigT{Listeners: []*fwstatefb.SyncListenEndpointT{{DstAddr: &commonfb.IPv6AddressT{}, Port: 9999}}}

		require.ErrorContains(t, settings(config).ValidateMerged(), "listeners[0].dst_addr")
	})

	t.Run("complete listener", func(t *testing.T) {
		require.NoError(t, settings(&fwstatefb.SyncConfigT{
			Listeners: []*fwstatefb.SyncListenEndpointT{
				{DstAddr: addr(), Port: 9999},
			},
		}).ValidateMerged())
	})

	t.Run("second endpoint incomplete", func(t *testing.T) {
		config := &fwstatefb.SyncConfigT{
			Endpoints: []*fwstatefb.SyncEndpointT{
				{SrcAddr: addr(), DstAddr: addr(), Port: 1},
				{SrcAddr: addr(), DstAddr: &commonfb.IPv6AddressT{}, Port: 2},
			},
		}

		require.ErrorContains(t, settings(config).ValidateMerged(), "endpoints[1].dst_addr")
	})
}

// Test_SyncConfig_ValidateMerged_SyncMTU verifies that request MTU values
// accept zero and any value holding one frame that fits 16 bits.
func Test_SyncConfig_ValidateMerged_SyncMTU(t *testing.T) {
	cases := []struct {
		name    string
		mtu     uint32
		message string
	}{
		{name: "zero selects the default", mtu: 0},
		{name: "one frame", mtu: 104},
		{name: "boundary", mtu: 65535},
		{name: "below one frame", mtu: 103, message: "sync_mtu 103 is below the minimum 104"},
		{name: "above the boundary", mtu: 65536, message: "sync_mtu 65536 exceeds maximum allowed value 65535"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := settings(&fwstatefb.SyncConfigT{SyncMtu: new(tc.mtu)}).ValidateMerged()
			if tc.message == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.message)
		})
	}
}

// Test_DefaultSyncConfig_ReturnsIndependentConfigs verifies that changing one
// returned config leaves later ones at the defaults.
func Test_DefaultSyncConfig_ReturnsIndependentConfigs(t *testing.T) {
	want := fwstatefb.DefaultSyncConfig()
	changed := fwstatefb.DefaultSyncConfig()
	*changed.Tcp = 1
	got := fwstatefb.DefaultSyncConfig()

	require.Equal(t, want, got)
}

// Test_SyncConfig_ValidateMerged_EndpointTargets verifies that targets match
// the endpoint count and only directed modes require a device.
func Test_SyncConfig_ValidateMerged_EndpointTargets(t *testing.T) {
	cfg := &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{{
		SrcAddr: commonfb.NewIPv6Address(netip.MustParseAddr("2001:db8::1").As16()),
		DstAddr: commonfb.NewIPv6Address(netip.MustParseAddr("ff02::1").As16()), Port: 9999,
	}}}
	require.NoError(t, settings(cfg).ValidateMerged())
	for _, targets := range [][]*fwstatefb.SyncTargetT{
		{{}, {}}, {{Mode: fwstatefb.SyncModeIN}}, {{Device: "ring0"}}, {{Mode: 99}},
	} {
		cfg.EndpointTargets = targets
		require.ErrorContains(t, settings(cfg).ValidateMerged(), "endpoint_targets")
	}
}
