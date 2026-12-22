package l3bpb_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// validVirtualService returns the smallest accepted writable virtual service.
func validVirtualService() *l3bpb.VirtualService {
	return &l3bpb.VirtualService{
		Name: "vs-1",
		Key: &l3bpb.VsKey{
			Vip:      []byte{10, 0, 0, 1},
			Protocol: l3bpb.Transport_TRANSPORT_TCP.Enum(),
			Port:     proto.Uint32(80),
		},
		Parent: &l3bpb.ObjectRef{
			Name:        "service-1",
			Incarnation: []byte("inc"),
		},
		Reals: &l3bpb.RealList{
			Members: []*l3bpb.Real{},
		},
		SessionTimeouts: &l3bpb.SessionTimeouts{},
		Scheduler:       l3bpb.Scheduler_SCHEDULER_WRR.Enum(),
	}
}

// Test_Validate_VirtualService_IPv4Source checks the selected source for configured tunnel families.
func Test_Validate_VirtualService_IPv4Source(t *testing.T) {
	ipv4 := []byte{192, 0, 2, 1}
	ipv6 := []byte{15: 1}
	zero := []byte{0, 0, 0, 0}
	for _, tc := range []struct {
		name           string
		base, override []byte
		members        [][]byte
		valid          bool
	}{
		{"missing base", nil, nil, [][]byte{ipv4}, false},
		{"zero network", []byte{0, 255, 255, 255}, nil, [][]byte{ipv4}, false},
		{"first multicast", []byte{224, 0, 0, 0}, nil, [][]byte{ipv4}, false},
		{"last multicast", []byte{239, 255, 255, 255}, nil, [][]byte{ipv4}, false},
		{"below multicast", []byte{223, 255, 255, 255}, nil, [][]byte{ipv4}, true},
		{"above multicast", []byte{240, 0, 0, 0}, nil, [][]byte{ipv4}, true},
		{"limited broadcast", ipv4, []byte{255, 255, 255, 255}, [][]byte{ipv4}, false},
		{"zero override", ipv4, zero, [][]byte{ipv6, ipv4}, false},
		{"unused base", zero, []byte{127, 0, 0, 1}, [][]byte{ipv4}, true},
		{"unused family", zero, zero, [][]byte{ipv6}, true},
		{"no members", zero, zero, nil, true},
		{"malformed unused base", []byte{0}, ipv4, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := validVirtualService()
			service.SourceBaseIpv4 = tc.base
			service.SourceBaseIpv6 = []byte{0: 0x20, 1: 1, 15: 1}
			service.SourceOverrideIpv4 = tc.override
			for _, destination := range tc.members {
				service.Reals.Members = append(service.Reals.Members, &l3bpb.Real{
					Key:           &l3bpb.RealKey{DestinationAddress: destination},
					InitialWeight: proto.Uint32(0),
				})
			}
			err := service.Validate()
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "ipv4")
			}
		})
	}
}

// Test_Validate_UnknownField_Rejected verifies that a message carrying a
// field the reader does not know is refused instead of silently applied.
func Test_Validate_UnknownField_Rejected(t *testing.T) {
	request := &l3bpb.DeleteServiceRequest{
		Name:          "svc",
		ExpectedToken: []byte("token"),
	}
	request.ProtoReflect().SetUnknown(protoreflect.RawFields{0x10, 0x01})

	err := request.Validate()
	require.ErrorContains(t, err, "unknown fields")
}

// Test_Validate_VirtualService_IPv6Source verifies that even a zero-weight
// IPv6 member activates the check for every possible client contribution.
func Test_Validate_VirtualService_IPv6Source(t *testing.T) {
	loopback := []byte{15: 1}
	multicast := []byte{0: 0xff, 15: 1}
	unicast := []byte{0: 0x20, 1: 1, 15: 1}
	for _, tc := range []struct {
		name          string
		base, address []byte
		prefix        *uint32
		wantError     string
	}{
		{"omitted base can produce zero", nil, nil, nil, "unspecified"},
		{"base can produce a mapped address", loopback, nil, nil, "IPv4-mapped"},
		{"base fixes the first byte", unicast, nil, nil, ""},
		{"multicast base", multicast, nil, nil, "multicast"},
		{"first spliced byte", []byte{8: 1, 15: 0}, nil, nil, "unspecified"},
		{"before splice", []byte{7: 1, 15: 0}, nil, nil, ""},
		{"zero prefix can produce multicast", unicast, unicast, proto.Uint32(0), "multicast"},
		{"one bit retains the first byte", multicast, unicast, proto.Uint32(1), ""},
		{"selected multicast", unicast, multicast, nil, "multicast"},
		{"last byte replaced", nil, []byte{15: 2}, proto.Uint32(120), "unspecified"},
		{"last byte retained", nil, loopback, proto.Uint32(121), ""},
		{"explicit literal", nil, loopback, proto.Uint32(128), ""},
		{"omitted prefix selects literal", nil, loopback, nil, ""},
		{"base suffix prevents zero", loopback, []byte{15: 0}, proto.Uint32(48), ""},
		{"high suffix byte prevents zero", []byte{14: 1, 15: 0}, []byte{15: 0}, proto.Uint32(48), ""},
		{"mapped marker ends outside splice", nil, []byte{11: 255, 15: 0}, proto.Uint32(56), "IPv4-mapped"},
		{"fixed byte prevents mapping", nil, []byte{11: 254, 15: 0}, proto.Uint32(56), ""},
		{"mapped marker starts outside splice", nil, []byte{10: 255, 15: 0}, proto.Uint32(88), "IPv4-mapped"},
		{"fixed first byte prevents mapping", nil, []byte{10: 254, 15: 0}, proto.Uint32(88), ""},
		{"base suffix cannot prevent mapped output", loopback, []byte{15: 0}, proto.Uint32(80), "IPv4-mapped"},
		{"base suffix ignored", loopback, []byte{15: 0}, proto.Uint32(81), "unspecified"},
		{"mapped literal", nil, []byte{10: 255, 11: 255, 15: 1}, nil, "IPv4-mapped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := validVirtualService()
			service.SourceBaseIpv4 = []byte{192, 0, 2, 1}
			service.Reals.Members = []*l3bpb.Real{{Key: &l3bpb.RealKey{DestinationAddress: []byte{192, 0, 2, 2}}}}
			service.SourceBaseIpv6 = tc.base
			if tc.address != nil {
				service.SourceTemplateIpv6 = &l3bpb.Ipv6SourceTemplate{
					Address:      tc.address,
					PrefixLength: tc.prefix,
				}
			}
			require.NoError(t, service.Validate())
			service.Reals.Members = append(service.Reals.Members, &l3bpb.Real{
				Key:           &l3bpb.RealKey{DestinationAddress: unicast},
				InitialWeight: proto.Uint32(0),
			})
			before := proto.CloneOf(service)
			err := service.Validate()
			require.True(t, proto.Equal(before, service))
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
			service.Reals.Members = service.Reals.Members[:1]
			require.NoError(t, service.Validate())
		})
	}
}

// Test_Validate_DormantIPv6Source verifies that omitting all IPv6 members
// only skips output checks, not the shape of the configured inputs.
func Test_Validate_DormantIPv6Source(t *testing.T) {
	service := validVirtualService()
	service.SourceBaseIpv6 = []byte{1}
	require.ErrorContains(t, service.Validate(), "source_base_ipv6")
	service.SourceBaseIpv6 = nil
	service.SourceTemplateIpv6 = &l3bpb.Ipv6SourceTemplate{}
	require.ErrorContains(t, service.Validate(), "source_template_ipv6")
	service.SourceTemplateIpv6.Address = []byte{15: 1}
	service.SourceTemplateIpv6.PrefixLength = proto.Uint32(129)
	require.ErrorContains(t, service.Validate(), "prefix_length")
}

// Test_Validate_VirtualService_RequiredParts verifies that a virtual service
// without its key, parent, reals wrapper or scheduler is refused.
func Test_Validate_VirtualService_RequiredParts(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*l3bpb.VirtualService)
		want   string
	}{
		{
			name:   "missing name",
			mutate: func(vs *l3bpb.VirtualService) { vs.Name = "" },
			want:   "name is required",
		},
		{
			name:   "missing key",
			mutate: func(vs *l3bpb.VirtualService) { vs.Key = nil },
			want:   "key is required",
		},
		{
			name:   "missing parent",
			mutate: func(vs *l3bpb.VirtualService) { vs.Parent = nil },
			want:   "parent is required",
		},
		{
			name:   "absent reals wrapper",
			mutate: func(vs *l3bpb.VirtualService) { vs.Reals = nil },
			want:   "reals is required",
		},
		{
			name:   "missing scheduler",
			mutate: func(vs *l3bpb.VirtualService) { vs.Scheduler = nil },
			want:   "scheduler is required",
		},
		{
			name: "unset scheduler present",
			mutate: func(vs *l3bpb.VirtualService) {
				vs.Scheduler = l3bpb.Scheduler_SCHEDULER_UNSPECIFIED.Enum()
			},
			want: "scheduler must be wrr, hash or wlc",
		},
		{
			name: "non-power-of-two ceiling",
			mutate: func(vs *l3bpb.VirtualService) {
				vs.MaxSessionSlots = proto.Uint32(1000)
			},
			want: "power of two",
		},
		{
			name: "ceiling below the minimum",
			mutate: func(vs *l3bpb.VirtualService) {
				vs.MaxSessionSlots = proto.Uint32(8)
			},
			want: "power of two",
		},
		{
			name: "ceiling above the domain",
			mutate: func(vs *l3bpb.VirtualService) {
				vs.MaxSessionSlots = proto.Uint32(1 << 31)
			},
			want: "power of two",
		},
		{
			name: "wlc power above the domain",
			mutate: func(vs *l3bpb.VirtualService) {
				vs.WlcPower = proto.Uint32(101)
			},
			want: "wlc_power must be at most 100",
		},
		{
			name: "ops on a tcp-only service",
			mutate: func(vs *l3bpb.VirtualService) {
				vs.Ops = new(true)
			},
			want: "ops requires UDP traffic",
		},
		{
			name: "unknown timeout field",
			mutate: func(vs *l3bpb.VirtualService) {
				vs.SessionTimeouts.ProtoReflect().SetUnknown(protoreflect.RawFields{0x10, 0x01})
			},
			want: "session_timeouts carries unknown fields",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := validVirtualService()
			tc.mutate(vs)
			require.ErrorContains(t, vs.Validate(), tc.want)
		})
	}
}

// Test_Validate_VirtualService_OptionalTimeouts verifies that validation
// accepts omission and preserves the distinction between omission and zero.
func Test_Validate_VirtualService_OptionalTimeouts(t *testing.T) {
	vs := validVirtualService()
	vs.SessionTimeouts = nil
	require.NoError(t, vs.Validate())

	vs.SessionTimeouts = &l3bpb.SessionTimeouts{}
	require.NoError(t, vs.Validate())
	require.Nil(t, vs.SessionTimeouts.Other)

	vs.SessionTimeouts.Other = proto.Uint32(0)
	require.NoError(t, vs.Validate())
	require.NotNil(t, vs.SessionTimeouts.Other)
	require.Zero(t, vs.SessionTimeouts.GetOther())
}

// Test_Validate_EnumValuesAreKnown verifies that an out-of-range enum number,
// which proto3 keeps on the wire, is refused instead of reaching the publisher
// as if it named a mode.
func Test_Validate_EnumValuesAreKnown(t *testing.T) {
	scheduler := l3bpb.Scheduler(99)
	vs := validVirtualService()
	vs.Scheduler = &scheduler
	require.ErrorContains(t, vs.Validate(), "scheduler must be wrr, hash or wlc")

	encapsulation := l3bpb.Encapsulation(99)
	vs = validVirtualService()
	vs.Encapsulation = &encapsulation
	require.ErrorContains(t, vs.Validate(), "encapsulation must be ipip or gre")

	protocol := l3bpb.Transport(99)
	key := &l3bpb.VsKey{Vip: []byte{10, 0, 0, 1}, Protocol: &protocol}
	require.ErrorContains(t, key.Validate(), "protocol must be tcp or udp")
}

// Test_Validate_OptionalIncarnationIsBounded verifies that the incarnation of a
// status query obeys the same bound as every other opaque identity.
func Test_Validate_OptionalIncarnationIsBounded(t *testing.T) {
	request := &l3bpb.GetVirtualServiceStatusRequest{
		Name:        "vs",
		Incarnation: make([]byte, 257),
	}
	require.ErrorContains(t, request.Validate(), "at most 256 bytes")

	request = &l3bpb.GetVirtualServiceStatusRequest{
		Name:        "vs",
		Incarnation: []byte{},
	}
	require.ErrorContains(t, request.Validate(), "incarnation is required")

	request = &l3bpb.GetVirtualServiceStatusRequest{
		Name:        "vs",
		Incarnation: make([]byte, 256),
	}
	require.NoError(t, request.Validate())
}

// Test_Validate_VsKey_AddressLength verifies that a VIP which is neither IPv4
// nor IPv6 is refused.
func Test_Validate_VsKey_AddressLength(t *testing.T) {
	key := &l3bpb.VsKey{Vip: []byte{10, 0, 1}}
	require.ErrorContains(t, key.Validate(), "4 or 16 bytes")
}

// Test_Validate_SessionKey_FamilyAndTransport verifies that the transport is
// mandatory and that a client shorter than IPv4 is refused.
func Test_Validate_SessionKey_FamilyAndTransport(t *testing.T) {
	cases := []struct {
		name string
		key  *l3bpb.SessionKey
		want string
	}{
		{
			name: "missing transport",
			key: &l3bpb.SessionKey{
				Client: []byte{10, 0, 0, 1},
				Vip:    []byte{10, 0, 0, 2},
			},
			want: "TCP or UDP",
		},
		{
			name: "short client",
			key: &l3bpb.SessionKey{
				Protocol: l3bpb.Transport_TRANSPORT_TCP,
				Client:   []byte{10, 0, 0},
				Vip:      []byte{10, 0, 0, 2},
			},
			want: "4 or 16 bytes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, tc.key.Validate(), tc.want)
		})
	}
}

// Test_Validate_CreateVirtualServiceRequest_PermitAndSlots verifies that a
// create without a permit or with an impossible capacity is refused.
func Test_Validate_CreateVirtualServiceRequest_PermitAndSlots(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*l3bpb.CreateVirtualServiceRequest)
		want   string
	}{
		{
			name:   "missing permit",
			mutate: func(*l3bpb.CreateVirtualServiceRequest) {},
			want:   "permit is required",
		},
		{
			name: "capacity above the domain",
			mutate: func(request *l3bpb.CreateVirtualServiceRequest) {
				request.Permit = []byte("permit")
				request.InitialSessionSlots = proto.Uint32((1 << 30) + 1)
			},
			want: "must be at most",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := &l3bpb.CreateVirtualServiceRequest{
				Vs: validVirtualService(),
			}
			tc.mutate(request)
			require.ErrorContains(t, request.Validate(), tc.want)
		})
	}

	// A zero size selects the profile default and a non-power-of-two size is
	// rounded upward by the publisher, so both are valid create inputs.
	for _, capacity := range []uint32{0, 1, 24, 1000, 1 << 30} {
		request := &l3bpb.CreateVirtualServiceRequest{
			Vs:                  validVirtualService(),
			Permit:              []byte("permit"),
			InitialSessionSlots: new(capacity),
		}
		require.NoError(t, request.Validate(), "initial_session_slots=%d", capacity)
	}
}

// Test_Validate_CreateVirtualServiceRequest_RoundedCeiling verifies that an
// explicit capacity fits after rounding and that default resolution stays deferred.
func Test_Validate_CreateVirtualServiceRequest_RoundedCeiling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		initial uint32
		ceiling uint32
		want    string
	}{
		{name: "profile default", initial: 0, ceiling: 16},
		{name: "fits after rounding", initial: 17, ceiling: 32},
		{name: "above ceiling", initial: 17, ceiling: 16, want: "rounded initial_session_slots exceeds max_session_slots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &l3bpb.CreateVirtualServiceRequest{
				Vs:                  validVirtualService(),
				Permit:              []byte("permit"),
				InitialSessionSlots: new(tc.initial),
			}
			request.Vs.MaxSessionSlots = new(tc.ceiling)
			if tc.want != "" {
				require.ErrorContains(t, request.Validate(), tc.want)
			} else {
				require.NoError(t, request.Validate())
			}
		})
	}
}

// Test_Validate_UpdateVirtualServiceRequest_CapacityRestated verifies that an
// update without the capacity is refused, because an update never resizes.
func Test_Validate_UpdateVirtualServiceRequest_CapacityRestated(t *testing.T) {
	request := &l3bpb.UpdateVirtualServiceRequest{
		Vs:            validVirtualService(),
		ExpectedToken: []byte("token"),
	}
	require.ErrorContains(
		t,
		request.Validate(),
		"max_session_slots is required on update",
	)
}

// Test_Validate_Resize_NewSlotsRequired verifies that a resize without the
// requested capacity is refused rather than treated as a no-op.
func Test_Validate_Resize_NewSlotsRequired(t *testing.T) {
	request := &l3bpb.ResizeVirtualServiceSessionsRequest{
		Name:          "vs-1",
		ExpectedToken: []byte("token"),
	}
	require.ErrorContains(t, request.Validate(), "new_slots is required")
}

// Test_Validate_Resize_Domain verifies that a non-power-of-two target and the
// maximum pass validation, while zero and a target above the maximum do not.
func Test_Validate_Resize_Domain(t *testing.T) {
	valid := func(slots uint32) *l3bpb.ResizeVirtualServiceSessionsRequest {
		return &l3bpb.ResizeVirtualServiceSessionsRequest{
			Name:          "vs-1",
			ExpectedToken: []byte("token"),
			NewSlots:      new(slots),
		}
	}

	require.NoError(t, valid(1025).Validate())
	require.NoError(t, valid(1<<30).Validate())

	require.ErrorContains(t, valid(0).Validate(), "must be non-zero")
	require.ErrorContains(t, valid((1<<30)+1).Validate(), "must be at most")
}

// Test_Validate_ModuleConfigBindings_Unique verifies that a configuration
// cannot bind the same virtual service twice.
func Test_Validate_ModuleConfigBindings_Unique(t *testing.T) {
	config := &l3bpb.ModuleConfig{
		Name: "config-1",
		Bindings: &l3bpb.BindingList{
			Members: []*l3bpb.ObjectRef{
				{Name: "vs-1", Incarnation: []byte("inc")},
				{Name: "vs-1", Incarnation: []byte("inc")},
			},
		},
	}
	require.ErrorContains(t, config.Validate(), "duplicates an earlier binding")

	// The same name under another incarnation is a different binding.
	config.Bindings.Members[1].Incarnation = []byte("other")
	require.NoError(t, config.Validate())
}

// Test_Validate_ListSessions_LimitBound verifies that a deployment can raise
// its record budget above the initial default.
func Test_Validate_ListSessions_LimitBound(t *testing.T) {
	accepted := &l3bpb.ListSessionsRequest{Name: "vs-1", Limit: 1000}
	require.NoError(t, accepted.Validate())

	accepted.Limit = 1001
	require.NoError(t, accepted.Validate())
}

// Test_Validate_Cursor_LengthBound verifies that a cursor above the published
// budget is refused before any server work.
func Test_Validate_Cursor_LengthBound(t *testing.T) {
	request := &l3bpb.GetServiceRequest{
		Name:   "svc",
		Cursor: make([]byte, 1025),
	}
	require.ErrorContains(t, request.Validate(), "cursor must be at most")
}

// Test_Validate_PrepareCreate_Kind verifies that an absent or unspecified kind
// is refused instead of widening the permit.
func Test_Validate_PrepareCreate_Kind(t *testing.T) {
	cases := map[string]struct {
		request *l3bpb.PrepareCreateRequest
		want    string
	}{
		"absent": {
			request: &l3bpb.PrepareCreateRequest{Name: "svc"},
			want:    "kind is required",
		},
		"unspecified": {
			request: &l3bpb.PrepareCreateRequest{Kind: l3bpb.Kind_KIND_UNSPECIFIED.Enum(), Name: "svc"},
			want:    "kind must name",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, tc.request.Validate(), tc.want)
		})
	}

	for _, kind := range []l3bpb.Kind{
		l3bpb.Kind_KIND_SERVICE,
		l3bpb.Kind_KIND_VIRTUAL_SERVICE,
		l3bpb.Kind_KIND_MODULE_CONFIG,
	} {
		request := &l3bpb.PrepareCreateRequest{Kind: kind.Enum(), Name: "svc"}
		require.NoError(t, request.Validate(), "kind=%v", kind)
	}
}

// Test_Validate_AcceptedDomains verifies that supported boundary values and
// optional descriptor forms pass validation.
func Test_Validate_AcceptedDomains(t *testing.T) {
	t.Run("capacity ceiling bounds", func(t *testing.T) {
		for _, slots := range []uint32{16, 1 << 30} {
			vs := validVirtualService()
			vs.MaxSessionSlots = new(slots)
			require.NoError(t, vs.Validate(), "max_session_slots=%d", slots)
		}
	})

	t.Run("wlc power bound", func(t *testing.T) {
		vs := validVirtualService()
		power := uint32(100)
		vs.WlcPower = &power
		require.NoError(t, vs.Validate())
	})

	t.Run("ops on a udp service", func(t *testing.T) {
		vs := validVirtualService()
		udp := l3bpb.Transport_TRANSPORT_UDP
		vs.Key.Protocol = &udp
		ops := true
		vs.Ops = &ops
		require.NoError(t, vs.Validate())
	})

	t.Run("ops when the protocol is unset", func(t *testing.T) {
		// An unset protocol selects TCP and UDP, so OPS has UDP traffic.
		vs := validVirtualService()
		vs.Key.Protocol = nil
		ops := true
		vs.Ops = &ops
		require.NoError(t, vs.Validate())
	})
}

// Test_Validate_HealthContext_SequenceStartsAtOne verifies that the initial
// view cannot be submitted with sequence zero.
func Test_Validate_HealthContext_SequenceStartsAtOne(t *testing.T) {
	ctx := &l3bpb.HealthContext{
		AssignmentId:   []byte("assignment"),
		ActivationId:   []byte("activation"),
		StreamId:       []byte("stream"),
		ConfigRevision: []byte("revision"),
	}
	require.ErrorContains(t, ctx.Validate(), "seq starts at 1")

	ctx.Seq = 1
	require.NoError(t, ctx.Validate())
}

// Test_Validate_CheckerEvidence_WindowOrder verifies that a probe which ends
// before it starts is refused.
func Test_Validate_CheckerEvidence_WindowOrder(t *testing.T) {
	evidence := &l3bpb.CheckerEvidence{
		Vs: &l3bpb.ObjectRef{
			Name:        "vs-1",
			Incarnation: []byte("inc"),
		},
		Real: &l3bpb.RealRef{
			Key: &l3bpb.RealKey{
				DestinationAddress: []byte{10, 0, 0, 3},
			},
			Incarnation: []byte("real-inc"),
		},
		CheckerId:        []byte("checker"),
		ProbeId:          []byte("probe"),
		ProbeStartedMs:   200,
		ProbeCompletedMs: 100,
	}
	require.ErrorContains(t, evidence.Validate(), "precedes")
}

// Test_Validate_NameDomain verifies that v2 names use the F01 ASCII alphabet
// and accept both endpoints of the 1..255 byte range.
func Test_Validate_NameDomain(t *testing.T) {
	cases := []struct {
		name string
		vs   string
		want string
	}{
		{
			name: "space is outside the domain",
			vs:   "vs 1",
			want: "must match",
		},
		{
			name: "slash is outside the domain",
			vs:   "vs/1",
			want: "must match",
		},
		{
			name: "non-ASCII is outside the domain",
			vs:   "café",
			want: "must match",
		},
		{
			name: "256 bytes exceeds the public name limit",
			vs:   string(makeName(256)),
			want: "must be at most 255 bytes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := validVirtualService()
			vs.Name = tc.vs
			require.ErrorContains(t, vs.Validate(), tc.want)
		})
	}

	for _, length := range []int{1, 79, 80, 255} {
		accepted := validVirtualService()
		accepted.Name = string(makeName(length))
		require.NoError(t, accepted.Validate(), "name length %d", length)
	}
}

// Test_Validate_RPCNameStorageLimit verifies that each RPC enforces the
// public name limit independently of the native registry key.
func Test_Validate_RPCNameStorageLimit(t *testing.T) {
	identity := []byte("id")
	real := &l3bpb.RealRef{
		Key: &l3bpb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}, Incarnation: identity,
	}
	type validator interface{ Validate() error }
	check := func(label, fieldError string, request validator, name *string) {
		t.Run(label, func(t *testing.T) {
			for _, length := range []int{1, 79, 80, 255, 256} {
				t.Run(strconv.Itoa(length), func(t *testing.T) {
					*name = string(makeName(length))
					if length == 256 {
						require.EqualError(t, request.Validate(), fieldError+"name must be at most 255 bytes")
						return
					}
					require.NoError(t, request.Validate())
				})
			}
		})
	}
	prepare := &l3bpb.PrepareCreateRequest{Kind: l3bpb.Kind_KIND_SERVICE.Enum()}
	deleteVS := &l3bpb.DeleteVirtualServiceRequest{ExpectedToken: identity}
	state := &l3bpb.UpdateRealServerStateRequest{
		Targets: []*l3bpb.SetState{{Real: real, Enabled: new(true)}}, ExpectedToken: identity,
	}
	weight := &l3bpb.UpdateRealServerWeightRequest{
		Targets: []*l3bpb.SetWeight{{Real: real, Weight: proto.Uint32(1)}}, ExpectedToken: identity,
	}
	getVS := &l3bpb.GetVirtualServiceRequest{}
	sessions := &l3bpb.ListSessionsRequest{}
	getConfig := &l3bpb.GetModuleConfigRequest{}
	resize := &l3bpb.ResizeVirtualServiceSessionsRequest{ExpectedToken: identity, NewSlots: proto.Uint32(16)}
	deleteConfig := &l3bpb.DeleteModuleConfigRequest{ExpectedToken: identity}
	statusVS := &l3bpb.GetVirtualServiceStatusRequest{}
	statusConfig := &l3bpb.GetModuleConfigStatusRequest{}
	createService := &l3bpb.CreateServiceRequest{Permit: identity}
	deleteService := &l3bpb.DeleteServiceRequest{ExpectedToken: identity}
	getService := &l3bpb.GetServiceRequest{}
	statusService := &l3bpb.GetServiceStatusRequest{}
	for _, tc := range []struct {
		method  string
		request validator
		name    *string
	}{
		{"PrepareCreate", prepare, &prepare.Name},
		{"DeleteVirtualService", deleteVS, &deleteVS.Name},
		{"UpdateRealServerState", state, &state.Name},
		{"UpdateRealServerWeight", weight, &weight.Name},
		{"GetVirtualService", getVS, &getVS.Name},
		{"ListSessions", sessions, &sessions.Name},
		{"GetModuleConfig", getConfig, &getConfig.Name},
		{"ResizeVirtualServiceSessions", resize, &resize.Name},
		{"DeleteModuleConfig", deleteConfig, &deleteConfig.Name},
		{"GetVirtualServiceStatus", statusVS, &statusVS.Name},
		{"GetModuleConfigStatus", statusConfig, &statusConfig.Name},
		{"CreateService", createService, &createService.Name},
		{"DeleteService", deleteService, &deleteService.Name},
		{"GetService", getService, &getService.Name},
		{"GetServiceStatus", statusService, &statusService.Name},
	} {
		check(tc.method+"/name", "", tc.request, tc.name)
	}

	createVS := &l3bpb.CreateVirtualServiceRequest{Vs: validVirtualService(), Permit: identity}
	updateVS := &l3bpb.UpdateVirtualServiceRequest{Vs: validVirtualService(), ExpectedToken: identity}
	updateVS.Vs.MaxSessionSlots = proto.Uint32(16)
	for _, tc := range []struct {
		method  string
		request validator
		service *l3bpb.VirtualService
	}{
		{"CreateVirtualService", createVS, createVS.Vs},
		{"UpdateVirtualService", updateVS, updateVS.Vs},
	} {
		check(tc.method+"/vs.name", "vs: ", tc.request, &tc.service.Name)
		tc.service.Name = "vs"
		check(tc.method+"/vs.parent.name", "vs: parent: ", tc.request, &tc.service.Parent.Name)
	}

	config := &l3bpb.ModuleConfig{Bindings: &l3bpb.BindingList{
		Members: []*l3bpb.ObjectRef{{Name: "vs", Incarnation: identity}},
	}}
	for _, tc := range []struct {
		method  string
		request validator
	}{
		{"CreateModuleConfig", &l3bpb.CreateModuleConfigRequest{Config: config, Permit: identity}},
		{"UpdateModuleConfig", &l3bpb.UpdateModuleConfigRequest{Config: config, ExpectedToken: identity}},
	} {
		config.Bindings.Members[0].Name = "vs"
		check(tc.method+"/config.name", "config: ", tc.request, &config.Name)
		config.Name = "module"
		check(tc.method+"/config.bindings.members[0].name", "config: members[0]: ", tc.request, &config.Bindings.Members[0].Name)
	}

	list := &l3bpb.ListVirtualServicesRequest{Parent: &l3bpb.ObjectRef{Incarnation: identity}}
	check("ListVirtualServices/parent.name", "parent: ", list, &list.Parent.Name)
	context := &l3bpb.HealthContext{
		AssignmentId: identity, ActivationId: identity, StreamId: identity,
		ConfigRevision: identity, Seq: 1,
	}
	checks := []*l3bpb.CheckerEvidence{{
		Vs: &l3bpb.ObjectRef{Incarnation: identity}, Real: real, CheckerId: identity, ProbeId: identity,
	}}
	check("SubmitHealthView/checks[0].vs.name", "checks[0]: vs: ",
		&l3bpb.SubmitHealthViewRequest{Context: context, Checks: checks}, &checks[0].Vs.Name,
	)
	check("SubmitHealthDelta/checks[0].vs.name", "checks[0]: vs: ",
		&l3bpb.SubmitHealthDeltaRequest{Context: context, Checks: checks}, &checks[0].Vs.Name,
	)
}

// makeName returns a domain-conforming name of the requested length.
func makeName(length int) []byte {
	name := make([]byte, length)
	for idx := range name {
		name[idx] = 'a'
	}
	return name
}

// Test_Validate_PortDomain verifies that a port above 65535 is refused.
func Test_Validate_PortDomain(t *testing.T) {
	key := &l3bpb.RealKey{
		DestinationAddress: []byte{10, 0, 0, 3},
		Port:               proto.Uint32(70000),
	}
	require.ErrorContains(t, key.Validate(), "must be at most 65535")

	key.Port = proto.Uint32(65535)
	require.NoError(t, key.Validate())
}

// Test_Validate_Metadata verifies that metadata exceeding 256 bytes, invalid
// UTF-8, and embedded NUL are refused.
func Test_Validate_Metadata(t *testing.T) {
	cases := []struct {
		name     string
		metadata string
		want     string
	}{
		{
			name:     "overlong metadata",
			metadata: string(makeName(257)),
			want:     "must be at most 256 bytes",
		},
		{
			name:     "invalid UTF-8",
			metadata: string([]byte{0xff, 0xfe}),
			want:     "valid UTF-8",
		},
		{
			name:     "embedded NUL",
			metadata: "a\x00b",
			want:     "must not contain NUL",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := validVirtualService()
			vs.Metadata = &tc.metadata
			require.ErrorContains(t, vs.Validate(), tc.want)
		})
	}
}

// Test_Validate_ConfiguredWeight verifies that the maximum weight is valid
// and the next value is refused.
func Test_Validate_ConfiguredWeight(t *testing.T) {
	real := &l3bpb.Real{
		Key: &l3bpb.RealKey{
			DestinationAddress: []byte{10, 0, 0, 3},
		},
		InitialWeight: proto.Uint32(16777216),
	}
	require.ErrorContains(t, real.Validate(), "must be at most 16777215")

	real.InitialWeight = proto.Uint32(16777215)
	require.NoError(t, real.Validate())
}

// Test_Validate_RealList_DuplicateKeyRefused verifies that two members with
// the same decoded key are refused.
func Test_Validate_RealList_DuplicateKeyRefused(t *testing.T) {
	member := func() *l3bpb.Real {
		return &l3bpb.Real{
			Key: &l3bpb.RealKey{
				DestinationAddress: []byte{10, 0, 0, 3},
			},
		}
	}
	list := &l3bpb.RealList{Members: []*l3bpb.Real{member(), member()}}
	require.ErrorContains(t, list.Validate(), "duplicates")
}

// Test_Validate_SetStateAndWeight_OperationValueRequired verifies that the
// operation value has to be present, because omission is not a valid state.
func Test_Validate_SetStateAndWeight_OperationValueRequired(t *testing.T) {
	real := &l3bpb.RealRef{
		Key: &l3bpb.RealKey{
			DestinationAddress: []byte{10, 0, 0, 3},
		},
		Incarnation: []byte("real-inc"),
	}

	require.ErrorContains(
		t,
		(&l3bpb.SetState{Real: real}).Validate(),
		"enabled is required",
	)
	require.ErrorContains(
		t,
		(&l3bpb.SetWeight{Real: real}).Validate(),
		"weight is required",
	)

	enabled := false
	require.NoError(t, (&l3bpb.SetState{
		Real:    real,
		Enabled: &enabled,
	}).Validate())
	require.NoError(t, (&l3bpb.SetWeight{
		Real:   real,
		Weight: proto.Uint32(0),
	}).Validate())
}

// Test_Validate_UpdateRealServerTargets verifies that an empty vector and a
// duplicated target are both refused even with a valid token.
func Test_Validate_UpdateRealServerTargets(t *testing.T) {
	target := func() *l3bpb.SetState {
		return &l3bpb.SetState{
			Real: &l3bpb.RealRef{
				Key: &l3bpb.RealKey{
					DestinationAddress: []byte{10, 0, 0, 3},
				},
				Incarnation: []byte("real-inc"),
			},
			Enabled: new(true),
		}
	}
	request := &l3bpb.UpdateRealServerStateRequest{
		Name:          "vs-1",
		ExpectedToken: []byte("token"),
	}
	require.ErrorContains(t, request.Validate(), "targets must not be empty")

	request.Targets = []*l3bpb.SetState{target(), target()}
	require.ErrorContains(t, request.Validate(), "duplicates")
}

// Test_Validate_SessionKey_MappedVip verifies that a VIP of the same family
// cannot be an IPv4-mapped IPv6 endpoint, as the VS identity already requires,
// while ordinary addresses of both families stay accepted.
func Test_Validate_SessionKey_MappedVip(t *testing.T) {
	client := make([]byte, 16)
	client[0], client[1] = 0x20, 0x01
	client[15] = 2
	vip := make([]byte, 16)
	vip[0], vip[1] = 0x20, 0x01
	vip[15] = 1

	mapped := make([]byte, 16)
	mapped[10], mapped[11] = 0xff, 0xff
	mapped[12], mapped[13], mapped[14], mapped[15] = 10, 0, 0, 1

	key := &l3bpb.SessionKey{
		Protocol: l3bpb.Transport_TRANSPORT_TCP,
		Client:   client,
		Vip:      mapped,
	}
	require.ErrorContains(t, key.Validate(), "must not be a mapped IPv6 endpoint")

	for name, candidate := range map[string]*l3bpb.SessionKey{
		"ipv4 vip": {
			Protocol: l3bpb.Transport_TRANSPORT_TCP,
			Client:   []byte{10, 0, 0, 1},
			Vip:      []byte{10, 0, 0, 2},
		},
		"ipv6 vip": {
			Protocol: l3bpb.Transport_TRANSPORT_TCP,
			Client:   client,
			Vip:      vip,
		},
		"udp ipv6 vip": {
			Protocol: l3bpb.Transport_TRANSPORT_UDP,
			Client:   client,
			Vip:      vip,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, candidate.Validate())
		})
	}
}

// Test_Validate_SessionKey_OneFamilyAndPortPair verifies that a mixed-family
// key and a half-present port pair are refused.
func Test_Validate_SessionKey_OneFamilyAndPortPair(t *testing.T) {
	mixed := &l3bpb.SessionKey{
		Protocol: l3bpb.Transport_TRANSPORT_TCP,
		Client:   []byte{10, 0, 0, 1},
		Vip:      make([]byte, 16),
	}
	require.ErrorContains(t, mixed.Validate(), "share one address family")

	halfPorts := &l3bpb.SessionKey{
		Protocol:   l3bpb.Transport_TRANSPORT_TCP,
		Client:     []byte{10, 0, 0, 1},
		Vip:        []byte{10, 0, 0, 2},
		ClientPort: proto.Uint32(1234),
	}
	require.ErrorContains(t, halfPorts.Validate(), "both present or both absent")
}

// Test_Validate_ListLimits verifies that the wire accepts larger policy limits.
func Test_Validate_ListLimits(t *testing.T) {
	request := &l3bpb.ListServicesRequest{Limit: 1001}
	require.NoError(t, request.Validate())

	withParent := &l3bpb.ListVirtualServicesRequest{
		Parent: &l3bpb.ObjectRef{
			Name:        "service-1",
			Incarnation: []byte("inc"),
		},
		Limit: 1001,
	}
	require.NoError(t, withParent.Validate())
}

// Test_Validate_ListVirtualServices_OptionalParent verifies that an optional
// parent needs both identity fields when present and that the cursor is bounded.
func Test_Validate_ListVirtualServices_OptionalParent(t *testing.T) {
	request := &l3bpb.ListVirtualServicesRequest{Limit: 1000}
	require.NoError(t, request.Validate())
	request.Cursor = make([]byte, 1025)
	require.ErrorContains(t, request.Validate(), "cursor must be at most 1024 bytes")
	request.Cursor = nil

	request.Parent = &l3bpb.ObjectRef{Name: "service-1"}
	require.ErrorContains(t, request.Validate(), "incarnation is required")
	request.Parent = &l3bpb.ObjectRef{Incarnation: []byte("inc")}
	require.ErrorContains(t, request.Validate(), "name is required")
	request.Parent.Name = "service-1"
	require.NoError(t, request.Validate())
}

// Test_Validate_IdentityWidth verifies that a 257-byte token is refused.
func Test_Validate_IdentityWidth(t *testing.T) {
	request := &l3bpb.DeleteServiceRequest{
		Name:          "svc",
		ExpectedToken: make([]byte, 257),
	}
	require.ErrorContains(t, request.Validate(), "must be at most 256 bytes")
}

// Test_Validate_RequestsImplementValidator verifies that every v2 request type
// carries Validate, so the gateway interceptor keeps rejecting bad input after
// a rename.
func Test_Validate_RequestsImplementValidator(t *testing.T) {
	type validator interface {
		Validate() error
	}
	requests := []validator{
		&l3bpb.GetTransactionContextRequest{},
		&l3bpb.CommitTransactionRequest{},
		&l3bpb.GetTransactionRequest{},
		&l3bpb.ListRealsRequest{},
		&l3bpb.PrepareCreateRequest{},
		&l3bpb.CreateVirtualServiceRequest{},
		&l3bpb.UpdateVirtualServiceRequest{},
		&l3bpb.DeleteVirtualServiceRequest{},
		&l3bpb.ListVirtualServicesRequest{},
		&l3bpb.CreateModuleConfigRequest{},
		&l3bpb.UpdateModuleConfigRequest{},
		&l3bpb.ListModuleConfigsRequest{},
		&l3bpb.UpdateRealServerStateRequest{},
		&l3bpb.UpdateRealServerWeightRequest{},
		&l3bpb.GetVirtualServiceRequest{},
		&l3bpb.ListSessionsRequest{},
		&l3bpb.GetModuleConfigRequest{},
		&l3bpb.ResizeVirtualServiceSessionsRequest{},
		&l3bpb.DeleteModuleConfigRequest{},
		&l3bpb.GetVirtualServiceStatusRequest{},
		&l3bpb.GetModuleConfigStatusRequest{},
		&l3bpb.CreateServiceRequest{},
		&l3bpb.DeleteServiceRequest{},
		&l3bpb.ListServicesRequest{},
		&l3bpb.GetServiceRequest{},
		&l3bpb.GetServiceStatusRequest{},
		&l3bpb.OpenHealthStreamRequest{},
		&l3bpb.SubmitHealthViewRequest{},
		&l3bpb.SubmitHealthDeltaRequest{},
		&l3bpb.HeartbeatHealthRequest{},
		&l3bpb.GetHealthOutcomeRequest{},
	}
	require.Len(t, requests, 31)
}

// Test_Validate_RealDestination_DestSet verifies that a real outside DestSet is
// refused: IPv4 0.0.0.0/8, the all-zero IPv6 address and mapped IPv6.
func Test_Validate_RealDestination_DestSet(t *testing.T) {
	mapped := make([]byte, 16)
	mapped[10] = 0xff
	mapped[11] = 0xff
	mapped[12] = 10
	mapped[13] = 0
	mapped[14] = 0
	mapped[15] = 3

	cases := []struct {
		name    string
		address []byte
		want    string
	}{
		{
			name:    "ipv4 inside 0.0.0.0/8",
			address: []byte{0, 1, 2, 3},
			want:    "0.0.0.0/8",
		},
		{
			name:    "all-zero ipv6",
			address: make([]byte, 16),
			want:    "all-zero IPv6",
		},
		{
			name:    "mapped ipv6",
			address: mapped,
			want:    "mapped IPv6",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := &l3bpb.RealKey{DestinationAddress: tc.address}
			require.ErrorContains(t, key.Validate(), tc.want)
		})
	}
}

// Test_Validate_RealDestination_LoopbackAllowed verifies that loopback and ::1
// stay inside DestSet, because the published set does not exclude them.
func Test_Validate_RealDestination_LoopbackAllowed(t *testing.T) {
	for _, address := range [][]byte{
		{127, 0, 0, 1},
		append(make([]byte, 15), 1),
	} {
		key := &l3bpb.RealKey{DestinationAddress: address}
		require.NoError(t, key.Validate())
	}
}

// Test_Validate_UpdateRealServer_StructuralPrecedesToken verifies that a
// structural vector error is reported before the missing expected token.
func Test_Validate_UpdateRealServer_StructuralPrecedesToken(t *testing.T) {
	state := &l3bpb.UpdateRealServerStateRequest{Name: "vs-1"}
	require.ErrorContains(t, state.Validate(), "targets must not be empty")

	weight := &l3bpb.UpdateRealServerWeightRequest{Name: "vs-1"}
	require.ErrorContains(t, weight.Validate(), "targets must not be empty")
}

// Test_Validate_ListScope verifies that incomplete pins and conflicting
// selectors cannot turn a scoped query into an unrestricted scan.
func Test_Validate_ListScope(t *testing.T) {
	bad := &l3bpb.ObjectRef{Name: "missing-incarnation"}
	scope := &l3bpb.ListScope{Service: validVirtualService().Parent}
	for _, tc := range []struct {
		name    string
		request interface{ Validate() error }
	}{
		{"module missing pin", &l3bpb.ListModuleConfigsRequest{Module: bad}},
		{"service missing module pin", &l3bpb.ListServicesRequest{Module: bad}},
		{"VS missing module pin", &l3bpb.ListVirtualServicesRequest{Module: bad}},
		{"real missing VS pin", &l3bpb.ListRealsRequest{Scope: &l3bpb.ListScope{Vs: bad}}},
		{"session missing Service pin", &l3bpb.ListSessionsRequest{Scope: &l3bpb.ListScope{Service: bad}}},
		{"empty hierarchy", &l3bpb.ListSessionsRequest{Scope: &l3bpb.ListScope{}}},
		{"all with parent", &l3bpb.ListSessionsRequest{All: true, Scope: scope}},
		{"named scan with scope", &l3bpb.ListSessionsRequest{Name: "vs", Scope: scope}},
		{"unknown projection", &l3bpb.ListServicesRequest{Include: []l3bpb.Include{99}}},
		{"duplicate projection", &l3bpb.ListRealsRequest{Include: []l3bpb.Include{l3bpb.Include_INCLUDE_RUNTIME, l3bpb.Include_INCLUDE_RUNTIME}}},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Error(t, tc.request.Validate()) })
	}
	require.NoError(t, (&l3bpb.ListSessionsRequest{Scope: scope}).Validate())
	require.NoError(t, (&l3bpb.ListSessionsRequest{All: true}).Validate())
}

// Test_Validate_CommitTransaction verifies that zero survives the wire
// and cannot be mistaken for an omitted weight or applied without a revision.
func Test_Validate_CommitTransaction(t *testing.T) {
	weight := &l3bpb.SetWeight{
		Real:   &l3bpb.RealRef{Key: &l3bpb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}, Incarnation: []byte("real")},
		Weight: proto.Uint32(0),
	}
	change := &l3bpb.TransactionChange{
		Target:    &l3bpb.TransactionTarget{Kind: l3bpb.Kind_KIND_VIRTUAL_SERVICE, Name: "vs"},
		Expected:  &l3bpb.AcceptedVersion{Incarnation: []byte("vs"), Token: []byte("revision")},
		Operation: &l3bpb.TransactionChange_SetPermanentWeight{SetPermanentWeight: weight},
	}
	request := &l3bpb.CommitTransactionRequest{TransactionId: []byte("attempt"), ServerEpoch: []byte("epoch"), ExpiresAtMs: 1, Changes: []*l3bpb.TransactionChange{change}}
	wire, err := proto.Marshal(request)
	require.NoError(t, err)
	var decoded l3bpb.CommitTransactionRequest
	require.NoError(t, proto.Unmarshal(wire, &decoded))
	require.NoError(t, decoded.Validate())
	require.True(t, proto.Equal(request, &decoded))
	other := proto.CloneOf(change)
	request.Changes = append(request.Changes, other)
	require.ErrorContains(t, request.Validate(), "duplicate")
	other.Operation = &l3bpb.TransactionChange_SetAdmin{SetAdmin: &l3bpb.SetState{Real: weight.Real, Enabled: proto.Bool(false)}}
	require.NoError(t, request.Validate())
	other.Expected.Token = []byte("later")
	require.ErrorContains(t, request.Validate(), "original accepted version")
	other.Expected = change.Expected
	resize := &l3bpb.TransactionChange_ResizeSlots{ResizeSlots: 1 << 30}
	growth := proto.CloneOf(change)
	growth.Operation = resize
	request.Changes = []*l3bpb.TransactionChange{growth}
	require.NoError(t, request.Validate())
	resize.ResizeSlots = 0
	require.ErrorContains(t, request.Validate(), "resize_slots must be non-zero")
	resize.ResizeSlots = (1 << 30) + 1
	require.ErrorContains(t, request.Validate(), "resize_slots must be at most")
	resize.ResizeSlots = 64
	request.Changes = []*l3bpb.TransactionChange{growth, proto.CloneOf(growth)}
	require.ErrorContains(t, request.Validate(), "duplicate resize")
	remove := proto.CloneOf(change)
	remove.Operation = &l3bpb.TransactionChange_RemoveReal{RemoveReal: weight.Real}
	deletion := proto.CloneOf(change)
	deletion.Operation = &l3bpb.TransactionChange_Delete{Delete: &l3bpb.DeleteObject{}}
	for _, conflict := range []*l3bpb.TransactionChange{remove, deletion} {
		for _, edit := range []*l3bpb.TransactionChange{change, other} {
			request.Changes = []*l3bpb.TransactionChange{edit, conflict}
			require.ErrorContains(t, request.Validate(), "conflicting")
			request.Changes = []*l3bpb.TransactionChange{conflict, edit}
			require.ErrorContains(t, request.Validate(), "conflicting")
		}
	}
	other.Operation = &l3bpb.TransactionChange_Delete{Delete: &l3bpb.DeleteObject{}}
	request.Changes = []*l3bpb.TransactionChange{other, proto.CloneOf(other)}
	require.ErrorContains(t, request.Validate(), "duplicate")
	request.Changes = []*l3bpb.TransactionChange{change}
	weight.Weight = nil
	require.Error(t, request.Validate())
	weight.Weight = proto.Uint32(0)
	change.Expected.Token = nil
	require.Error(t, request.Validate())
}

// Test_Validate_GetTransaction verifies that a lost reply requires both
// attempt identifiers and that missing evidence is not a retained rejection.
func Test_Validate_GetTransaction(t *testing.T) {
	lookup := &l3bpb.GetTransactionRequest{TransactionId: []byte("attempt"), ServerEpoch: []byte("epoch")}
	require.NoError(t, lookup.Validate())
	require.ErrorContains(t, (&l3bpb.GetTransactionRequest{ServerEpoch: lookup.ServerEpoch}).Validate(), "transaction_id")
	require.ErrorContains(t, (&l3bpb.GetTransactionRequest{TransactionId: lookup.TransactionId}).Validate(), "server_epoch")

	outcome := &l3bpb.TransactionOutcome{TransactionId: lookup.TransactionId, ServerEpoch: lookup.ServerEpoch}
	outcome.Result = &l3bpb.TransactionOutcome_Rejected{Rejected: &l3bpb.TransactionError{
		Reason: l3bpb.TransactionReason_TRANSACTION_REASON_STALE_REVISION,
	}}
	require.Equal(t, l3bpb.TransactionReason_TRANSACTION_REASON_STALE_REVISION, outcome.GetRejected().GetReason())
	require.Nil(t, outcome.GetUnavailable())

	outcome.Result = &l3bpb.TransactionOutcome_Unavailable{Unavailable: &l3bpb.TransactionError{
		Reason: l3bpb.TransactionReason_TRANSACTION_REASON_OUTCOME_UNAVAILABLE,
	}}
	require.Equal(t, l3bpb.TransactionReason_TRANSACTION_REASON_OUTCOME_UNAVAILABLE, outcome.GetUnavailable().GetReason())
	require.Nil(t, outcome.GetRejected())
}

// Test_Validate_CommitTransaction_PlannedService verifies that a module can
// pin a new Service in the same batch, but recreation needs a fresh identity.
func Test_Validate_CommitTransaction_PlannedService(t *testing.T) {
	grant := &l3bpb.CreationGrant{Permit: []byte("permit"), PlannedIncarnation: []byte("planned"), ExpiresAtMs: 2}
	create := &l3bpb.CreateObject{
		Grant: grant,
		Descriptor_: &l3bpb.ObjectDescriptor{Value: &l3bpb.ObjectDescriptor_Service{Service: &l3bpb.ServiceDescriptor{
			PolicyRef:      &l3bpb.ObjectRef{Name: "policy", Incarnation: []byte("policy-id")},
			PolicyRevision: []byte("revision"),
		}}},
	}
	service := &l3bpb.TransactionChange{
		Target:    &l3bpb.TransactionTarget{Kind: l3bpb.Kind_KIND_SERVICE, Name: "service"},
		Operation: &l3bpb.TransactionChange_Create{Create: create},
	}
	link := &l3bpb.ObjectRef{Name: service.Target.Name, Incarnation: grant.PlannedIncarnation}
	module := &l3bpb.TransactionChange{
		Target:   &l3bpb.TransactionTarget{Kind: l3bpb.Kind_KIND_MODULE_CONFIG, Name: "module"},
		Expected: &l3bpb.AcceptedVersion{Incarnation: []byte("module-id"), Token: []byte("module-revision")},
		Operation: &l3bpb.TransactionChange_Replace{Replace: &l3bpb.ObjectDescriptor{
			Value: &l3bpb.ObjectDescriptor_Module{Module: &l3bpb.ModuleDescriptor{Services: []*l3bpb.ObjectRef{link}}},
		}},
	}
	request := &l3bpb.CommitTransactionRequest{
		TransactionId: []byte("attempt"), ServerEpoch: []byte("epoch"), ExpiresAtMs: 1,
		Changes: []*l3bpb.TransactionChange{service, module},
	}
	require.NoError(t, request.Validate())
	service.Operation = (*l3bpb.TransactionChange_Create)(nil)
	require.Error(t, request.Validate())
	service.Operation = &l3bpb.TransactionChange_Create{Create: create}
	value := create.Descriptor_.Value
	create.Descriptor_.Value = (*l3bpb.ObjectDescriptor_Service)(nil)
	require.Error(t, request.Validate())
	create.Descriptor_.Value = value
	require.NoError(t, request.Validate())

	descriptor := module.GetReplace().GetModule()
	descriptor.Metadata = proto.String(strings.Repeat("x", 257))
	require.ErrorContains(t, request.Validate(), "metadata")
	descriptor.Metadata = nil
	link.Incarnation = nil
	require.ErrorContains(t, request.Validate(), "incarnation")
	link.Incarnation = grant.PlannedIncarnation

	service.Operation = &l3bpb.TransactionChange_Recreate{Recreate: create}
	service.Expected = &l3bpb.AcceptedVersion{Incarnation: []byte("original"), Token: []byte("service-revision")}
	require.NoError(t, request.Validate())
	service.Expected.Incarnation = grant.PlannedIncarnation
	require.ErrorContains(t, request.Validate(), "fresh creation grant")
}

func Test_Validate_CommitTransaction_InitialState(t *testing.T) {
	config := validVirtualService()
	config.SourceBaseIpv4 = []byte{192, 0, 2, 1}
	key := &l3bpb.RealKey{DestinationAddress: []byte{192, 0, 2, 2}}
	config.Reals.Members = []*l3bpb.Real{{Key: key, InitialWeight: proto.Uint32(1)}}
	state := &l3bpb.InitialRealState{Key: proto.CloneOf(key), Enabled: proto.Bool(false)}
	vs := &l3bpb.VirtualServiceDescriptor{Config: config, InitialStates: []*l3bpb.InitialRealState{state}}
	create := &l3bpb.CreateObject{
		Grant:       &l3bpb.CreationGrant{Permit: []byte("permit"), PlannedIncarnation: []byte("new"), ExpiresAtMs: 2},
		Descriptor_: &l3bpb.ObjectDescriptor{Value: &l3bpb.ObjectDescriptor_Vs{Vs: vs}},
	}
	change := &l3bpb.TransactionChange{
		Target:    &l3bpb.TransactionTarget{Kind: l3bpb.Kind_KIND_VIRTUAL_SERVICE, Name: config.Name},
		Operation: &l3bpb.TransactionChange_Create{Create: create},
	}
	wire, err := proto.Marshal(change)
	require.NoError(t, err)
	var decoded l3bpb.TransactionChange
	require.NoError(t, proto.Unmarshal(wire, &decoded))
	require.NoError(t, decoded.Validate())
	require.True(t, proto.Equal(change, &decoded))
	for _, wrapper := range []proto.Message{create, create.Grant, vs} {
		wrapper.ProtoReflect().SetUnknown([]byte{0x78, 1})
		require.ErrorContains(t, change.Validate(), "unknown fields")
		wrapper.ProtoReflect().SetUnknown(nil)
	}
	config.MaxSessionSlots = proto.Uint32(16)
	vs.InitialSessionSlots = proto.Uint32(17)
	require.ErrorContains(t, change.Validate(), "rounded initial_session_slots")
	vs.InitialSessionSlots = nil
	config.MaxSessionSlots = nil
	real := &l3bpb.RealRef{Key: proto.CloneOf(key), Incarnation: []byte("real")}
	weight := &l3bpb.SetWeight{Real: real, Weight: proto.Uint32(0)}
	admin := &l3bpb.SetState{Real: real, Enabled: proto.Bool(false)}
	vs.PermanentWeights = []*l3bpb.SetWeight{weight}
	require.ErrorContains(t, change.Validate(), "existing real")
	vs.PermanentWeights = nil
	vs.AdministrativeStates = []*l3bpb.SetState{admin}
	require.ErrorContains(t, change.Validate(), "existing real")
	vs.AdministrativeStates = nil
	vs.RecreateReals = []*l3bpb.RealRef{real}
	require.ErrorContains(t, change.Validate(), "existing real")
	vs.RecreateReals = nil
	state.Key.Port = proto.Uint32(0)
	require.Error(t, change.Validate())
	state.Key.Port = nil
	vs.InitialStates = append(vs.InitialStates, state)
	require.ErrorContains(t, change.Validate(), "duplicate")
	vs.InitialStates = vs.InitialStates[:1]
	change.Expected = &l3bpb.AcceptedVersion{Incarnation: []byte("old"), Token: []byte("rev")}
	change.Operation = &l3bpb.TransactionChange_Replace{Replace: create.Descriptor_}
	require.NoError(t, change.Validate())
	vs.AdministrativeStates = []*l3bpb.SetState{admin}
	require.ErrorContains(t, change.Validate(), "initial_states")
	vs.AdministrativeStates = nil
	vs.RecreateReals = []*l3bpb.RealRef{real}
	require.ErrorContains(t, change.Validate(), "initial_states")
	vs.InitialStates = nil
	require.NoError(t, change.Validate())
	vs.RecreateReals = append(vs.RecreateReals, real)
	require.ErrorContains(t, change.Validate(), "duplicate")
	vs.RecreateReals = vs.RecreateReals[:1]
	real.Incarnation = nil
	require.ErrorContains(t, change.Validate(), "incarnation")
	real.Incarnation = []byte("real")
	vs.PermanentWeights = []*l3bpb.SetWeight{weight}
	require.ErrorContains(t, change.Validate(), "conflicting")
	vs.PermanentWeights = nil
	real.Key.Port = proto.Uint32(0)
	require.ErrorContains(t, change.Validate(), "absent from replacement")
	vs.RecreateReals = nil
	vs.AdministrativeStates = []*l3bpb.SetState{admin}
	require.ErrorContains(t, change.Validate(), "absent from replacement")
	vs.PermanentWeights = []*l3bpb.SetWeight{weight}
	require.ErrorContains(t, change.Validate(), "weight edit")
	real.Key.Port = nil
	require.NoError(t, change.Validate())
	change.Operation = &l3bpb.TransactionChange_Recreate{Recreate: create}
	require.ErrorContains(t, change.Validate(), "existing real")
	vs.PermanentWeights, vs.AdministrativeStates = nil, nil
	vs.RecreateReals = []*l3bpb.RealRef{real}
	require.ErrorContains(t, change.Validate(), "existing real")
	vs.RecreateReals = nil
	config.MaxSessionSlots = proto.Uint32(16)
	vs.InitialSessionSlots = proto.Uint32(17)
	require.ErrorContains(t, change.Validate(), "rounded initial_session_slots")
}

func Test_Validate_GetTransactionContext_Probes(t *testing.T) {
	probe := &l3bpb.TransactionProbe{Target: &l3bpb.TransactionTarget{Kind: l3bpb.Kind_KIND_SERVICE, Name: "service"}}
	request := &l3bpb.GetTransactionContextRequest{Probes: []*l3bpb.TransactionProbe{probe}}
	require.NoError(t, request.Validate())
	request.Probes = append(request.Probes, proto.CloneOf(probe))
	require.ErrorContains(t, request.Validate(), "duplicate target")
	request.Probes = request.Probes[:1]
	probe.ResolveIncarnation = []byte{}
	wire, err := proto.Marshal(request)
	require.NoError(t, err)
	var decoded l3bpb.GetTransactionContextRequest
	require.NoError(t, proto.Unmarshal(wire, &decoded))
	require.ErrorContains(t, decoded.Validate(), "resolve_incarnation")
	probe.ResolveIncarnation = []byte("planned")
	require.NoError(t, request.Validate())
	probe.RecreateFrom = &l3bpb.AcceptedVersion{Incarnation: []byte("original"), Token: []byte("revision")}
	require.ErrorContains(t, request.Validate(), "cannot resolve and recreate")
	probe.ResolveIncarnation = nil
	require.NoError(t, request.Validate())
}

func Test_Validate_CommitTransaction_RealReferences(t *testing.T) {
	config := validVirtualService()
	config.SourceBaseIpv4 = []byte{192, 0, 2, 1}
	key := &l3bpb.RealKey{DestinationAddress: []byte{192, 0, 2, 2}}
	config.Reals.Members = []*l3bpb.Real{{Key: key, InitialWeight: proto.Uint32(1)}}
	vs := &l3bpb.VirtualServiceDescriptor{Config: config}
	replace := &l3bpb.TransactionChange{
		Target:    &l3bpb.TransactionTarget{Kind: l3bpb.Kind_KIND_VIRTUAL_SERVICE, Name: config.Name},
		Expected:  &l3bpb.AcceptedVersion{Incarnation: []byte("vs"), Token: []byte("revision")},
		Operation: &l3bpb.TransactionChange_Replace{Replace: &l3bpb.ObjectDescriptor{Value: &l3bpb.ObjectDescriptor_Vs{Vs: vs}}},
	}
	real := &l3bpb.RealRef{Key: proto.CloneOf(key), Incarnation: []byte("original")}
	weight := &l3bpb.SetWeight{Real: real, Weight: proto.Uint32(0)}
	state := &l3bpb.SetState{Real: proto.CloneOf(real), Enabled: proto.Bool(false)}
	setWeight, setState := proto.CloneOf(replace), proto.CloneOf(replace)
	setWeight.Operation = &l3bpb.TransactionChange_SetPermanentWeight{SetPermanentWeight: weight}
	setState.Operation = &l3bpb.TransactionChange_SetAdmin{SetAdmin: state}
	check := func(a, b *l3bpb.TransactionChange, want string) {
		t.Helper()
		for _, changes := range [][]*l3bpb.TransactionChange{{a, b}, {b, a}} {
			req := &l3bpb.CommitTransactionRequest{TransactionId: []byte("tx"), ServerEpoch: []byte("epoch"), ExpiresAtMs: 1, Changes: changes}
			if want == "" {
				require.NoError(t, req.Validate())
			} else {
				require.ErrorContains(t, req.Validate(), want)
			}
		}
	}
	resize := proto.CloneOf(replace)
	resize.Operation = &l3bpb.TransactionChange_ResizeSlots{ResizeSlots: 64}
	check(replace, resize, "")
	config.MaxSessionSlots = proto.Uint32(64)
	check(replace, resize, "")
	config.MaxSessionSlots = proto.Uint32(32)
	check(replace, resize, "exceeds replacement max_session_slots")
	resize.Target.Name = "other"
	check(replace, resize, "")
	config.MaxSessionSlots = nil
	remove, add := proto.CloneOf(replace), proto.CloneOf(replace)
	remove.Operation = &l3bpb.TransactionChange_RemoveReal{RemoveReal: real}
	add.Operation = &l3bpb.TransactionChange_AddReal{AddReal: &l3bpb.AddReal{Real: proto.CloneOf(config.Reals.Members[0])}}
	check(replace, add, "entire real collection")
	check(replace, remove, "entire real collection")
	check(replace, setWeight, "")
	vs.InitialStates = []*l3bpb.InitialRealState{{Key: key, Enabled: proto.Bool(true)}}
	check(replace, setState, "conflicting")
	check(replace, setWeight, "conflicting")
	vs.InitialStates = nil
	vs.RecreateReals = []*l3bpb.RealRef{real}
	check(replace, setState, "conflicting")
	check(replace, setWeight, "conflicting")
	newKey := proto.CloneOf(key)
	newKey.Port = proto.Uint32(0)
	config.Reals.Members = append(config.Reals.Members, &l3bpb.Real{Key: newKey, InitialWeight: proto.Uint32(1)})
	vs.InitialStates = []*l3bpb.InitialRealState{{Key: newKey, Enabled: proto.Bool(true)}}
	require.NoError(t, replace.Validate())
	config.Reals.Members = config.Reals.Members[:1]
	vs.InitialStates, vs.RecreateReals = nil, nil
	check(remove, remove, "duplicate")
	check(add, add, "duplicate")
	check(add, setState, "conflicting")
	check(remove, setWeight, "conflicting")
	req := &l3bpb.CommitTransactionRequest{TransactionId: []byte("tx"), ServerEpoch: []byte("epoch"), ExpiresAtMs: 1}
	req.Changes = []*l3bpb.TransactionChange{add, remove}
	require.ErrorContains(t, req.Validate(), "conflicting")
	req.Changes = []*l3bpb.TransactionChange{remove, add}
	require.NoError(t, req.Validate())
	add.GetAddReal().AdminEnabled = proto.Bool(false)
	require.NoError(t, req.Validate())
	add.GetAddReal().AdminEnabled = proto.Bool(true)
	require.ErrorContains(t, req.Validate(), "disabled")
	add.GetAddReal().Real.Key.Port = proto.Uint32(0)
	require.NoError(t, req.Validate())
	check(replace, add, "entire real collection")
	check(setWeight, setState, "")
	state.Real.Incarnation = []byte("different")
	check(setWeight, setState, "real incarnation")
	vs.PermanentWeights = []*l3bpb.SetWeight{weight}
	check(replace, setState, "real incarnation")
	vs.AdministrativeStates = []*l3bpb.SetState{state}
	require.ErrorContains(t, replace.Validate(), "real incarnation")
	vs.AdministrativeStates = nil
	state.Real.Incarnation = real.Incarnation
	check(replace, setState, "")
	vs.PermanentWeights = nil
	key.Port = proto.Uint32(0)
	check(replace, setState, "absent from replacement")
	check(replace, setWeight, "absent from replacement")
}
