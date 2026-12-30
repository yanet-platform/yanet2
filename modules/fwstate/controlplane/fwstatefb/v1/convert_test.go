package fwstatefb_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
)

// Test_UpdateConfigRequest_Merge verifies that an update overwrites only the settings
// it carries, and replaces all lists whenever it includes sync settings.
func Test_UpdateConfigRequest_Merge(t *testing.T) {
	multicast := func() *commonfb.IPv6AddressT {
		return commonfb.NewIPv6Address([16]byte{0xff, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})
	}
	source := func() *commonfb.IPv6AddressT {
		return commonfb.NewIPv6Address([16]byte{0x20, 1, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})
	}
	unicast := func() *commonfb.IPv6AddressT {
		return commonfb.NewIPv6Address([16]byte{0x20, 1, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2})
	}
	endpoint := func(dst *commonfb.IPv6AddressT, port uint32) *fwstatefb.SyncEndpointT {
		return &fwstatefb.SyncEndpointT{SrcAddr: source(), DstAddr: dst, Port: port}
	}
	listener := func(dst *commonfb.IPv6AddressT, port uint32) *fwstatefb.SyncListenEndpointT {
		return &fwstatefb.SyncListenEndpointT{DstAddr: dst, Port: port}
	}
	stored := func() *fwstatefb.SyncConfigT {
		return &fwstatefb.SyncConfigT{
			Endpoints: []*fwstatefb.SyncEndpointT{
				endpoint(multicast(), 9999),
				endpoint(unicast(), 10000),
			},
			EndpointTargets: []*fwstatefb.SyncTargetT{{Mode: fwstatefb.SyncModeOUT, Device: "ring0"}, {}},
			Listeners: []*fwstatefb.SyncListenEndpointT{
				listener(multicast(), 9999),
				listener(unicast(), 10000),
			},
			Tcp:                 new(uint64(120e9)),
			SyncSuppressTimeout: new(uint64(8e9)),
		}
	}

	cases := []struct {
		name   string
		update *fwstatefb.SyncConfigT
		want   *fwstatefb.SyncConfigT
	}{
		{
			name:   "nil update keeps every setting",
			update: nil,
			want:   stored(),
		},
		{
			name:   "empty update clears all lists and keeps the scalars",
			update: &fwstatefb.SyncConfigT{},
			want: func() *fwstatefb.SyncConfigT {
				cfg := stored()
				cfg.Endpoints = nil
				cfg.EndpointTargets = nil
				cfg.Listeners = nil
				return cfg
			}(),
		},
		{
			name:   "explicit zero timeout overwrites the stored one and clears the lists",
			update: &fwstatefb.SyncConfigT{SyncSuppressTimeout: new(uint64(0))},
			want: func() *fwstatefb.SyncConfigT {
				cfg := stored()
				cfg.Endpoints = nil
				cfg.EndpointTargets = nil
				cfg.Listeners = nil
				cfg.SyncSuppressTimeout = new(uint64(0))
				return cfg
			}(),
		},
		{
			name: "endpoint list carried alone replaces it and clears the listeners",
			update: &fwstatefb.SyncConfigT{
				Endpoints: []*fwstatefb.SyncEndpointT{endpoint(multicast(), 7777)},
			},
			want: func() *fwstatefb.SyncConfigT {
				cfg := stored()
				cfg.Endpoints = []*fwstatefb.SyncEndpointT{endpoint(multicast(), 7777)}
				cfg.EndpointTargets = nil
				cfg.Listeners = nil
				return cfg
			}(),
		},
		{
			name:   "empty endpoint list clears the stored one",
			update: &fwstatefb.SyncConfigT{Endpoints: []*fwstatefb.SyncEndpointT{}},
			want: func() *fwstatefb.SyncConfigT {
				cfg := stored()
				cfg.Endpoints = nil
				cfg.EndpointTargets = nil
				cfg.Listeners = nil
				return cfg
			}(),
		},
		{
			name: "listener list carried alone replaces it and clears the endpoints",
			update: &fwstatefb.SyncConfigT{
				Listeners: []*fwstatefb.SyncListenEndpointT{listener(multicast(), 7777)},
			},
			want: func() *fwstatefb.SyncConfigT {
				cfg := stored()
				cfg.Listeners = []*fwstatefb.SyncListenEndpointT{listener(multicast(), 7777)}
				cfg.Endpoints = nil
				cfg.EndpointTargets = nil
				return cfg
			}(),
		},
		{
			name: "listener list carried with the endpoints keeps both whole",
			update: &fwstatefb.SyncConfigT{
				Endpoints: []*fwstatefb.SyncEndpointT{endpoint(multicast(), 7777)},
				Listeners: []*fwstatefb.SyncListenEndpointT{listener(unicast(), 10001)},
			},
			want: func() *fwstatefb.SyncConfigT {
				cfg := stored()
				cfg.Endpoints = []*fwstatefb.SyncEndpointT{endpoint(multicast(), 7777)}
				cfg.EndpointTargets = nil
				cfg.Listeners = []*fwstatefb.SyncListenEndpointT{listener(unicast(), 10001)}
				return cfg
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			current := updateRequest("fw", nil, nil, stored()).Merge(nil)
			next := updateRequest("fw", nil, nil, tc.update).Merge(current)
			expected := updateRequest("fw", nil, nil, tc.want).Merge(nil)
			require.Equal(t, expected.UnPack(), next.UnPack())
			require.Equal(t, len(tc.want.EndpointTargets), next.SyncConfig(nil).EndpointTargetsLength())
		})
	}
}
