package l3bfb_test

import (
	"slices"
	"strconv"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

type packable interface {
	Pack(*flatbuffers.Builder) flatbuffers.UOffsetT
}

type validator interface {
	Init([]byte, flatbuffers.UOffsetT)
	Validate() error
}

// pack produces a local buffer for a fixture with optional fields.
func pack(input packable) []byte {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish(input.Pack(builder))
	return builder.FinishedBytes()
}

// validate checks the generated view used by the request interceptor.
func validate(input packable, view validator) error {
	buffer := pack(input)
	view.Init(buffer, flatbuffers.GetUOffsetT(buffer))
	return view.Validate()
}

// Test_Validate_UnknownField_Rejected verifies that a replacement
// cannot silently discard a new field on the root or a nested table.
func Test_Validate_UnknownField_Rejected(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	builder.StartObject(3)
	builder.PrependUint32Slot(2, 1, 0)
	builder.Finish(builder.EndObject())
	require.False(t, l3bfb.VerifyDeleteServiceRequest(builder.FinishedBytes()))

	builder.Reset()
	builder.StartObject(7)
	builder.PrependUint32Slot(6, 1, 0)
	timeouts := builder.EndObject()
	l3bfb.VirtualServiceStart(builder)
	l3bfb.VirtualServiceAddSessionTimeouts(builder, timeouts)
	service := l3bfb.VirtualServiceEnd(builder)
	l3bfb.UpdateVirtualServiceRequestStart(builder)
	l3bfb.UpdateVirtualServiceRequestAddVs(builder, service)
	builder.Finish(l3bfb.UpdateVirtualServiceRequestEnd(builder))
	require.False(t, l3bfb.VerifyUpdateVirtualServiceRequest(builder.FinishedBytes()))
}

// validVirtualService returns the smallest accepted writable virtual service.
func validVirtualService() *l3bfb.VirtualServiceT {
	return &l3bfb.VirtualServiceT{
		Name: "vs-1",
		Key: &l3bfb.VsKeyT{
			Vip:      []byte{10, 0, 0, 1},
			Protocol: new(l3bfb.TransportTcp),
			Port:     new(uint32(80)),
		},
		Parent: &l3bfb.ObjectRefT{
			Name:        "service-1",
			Incarnation: []byte("inc"),
		},
		Reals: &l3bfb.RealListT{
			Members: []*l3bfb.RealT{},
		},
		SessionTimeouts: &l3bfb.SessionTimeoutsT{},
		Scheduler:       new(l3bfb.SchedulerWrr),
	}
}

// Test_Validate_VirtualService_IPv4Source verifies the selected source for configured tunnel families.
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
				service.Reals.Members = append(service.Reals.Members, &l3bfb.RealT{
					Key:           &l3bfb.RealKeyT{DestinationAddress: destination},
					InitialWeight: new(uint32(0)),
				})
			}
			err := validate(service, &l3bfb.VirtualService{})
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "ipv4")
			}
		})
	}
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
		{"zero prefix can produce multicast", unicast, unicast, new(uint32(0)), "multicast"},
		{"one bit retains the first byte", multicast, unicast, new(uint32(1)), ""},
		{"selected multicast", unicast, multicast, nil, "multicast"},
		{"last byte replaced", nil, []byte{15: 2}, new(uint32(120)), "unspecified"},
		{"last byte retained", nil, loopback, new(uint32(121)), ""},
		{"explicit literal", nil, loopback, new(uint32(128)), ""},
		{"omitted prefix selects literal", nil, loopback, nil, ""},
		{"base suffix prevents zero", loopback, []byte{15: 0}, new(uint32(48)), ""},
		{"high suffix byte prevents zero", []byte{14: 1, 15: 0}, []byte{15: 0}, new(uint32(48)), ""},
		{"mapped marker ends outside splice", nil, []byte{11: 255, 15: 0}, new(uint32(56)), "IPv4-mapped"},
		{"fixed byte prevents mapping", nil, []byte{11: 254, 15: 0}, new(uint32(56)), ""},
		{"mapped marker starts outside splice", nil, []byte{10: 255, 15: 0}, new(uint32(88)), "IPv4-mapped"},
		{"fixed first byte prevents mapping", nil, []byte{10: 254, 15: 0}, new(uint32(88)), ""},
		{"base suffix cannot prevent mapped output", loopback, []byte{15: 0}, new(uint32(80)), "IPv4-mapped"},
		{"base suffix ignored", loopback, []byte{15: 0}, new(uint32(81)), "unspecified"},
		{"mapped literal", nil, []byte{10: 255, 11: 255, 15: 1}, nil, "IPv4-mapped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := validVirtualService()
			service.SourceBaseIpv4 = []byte{192, 0, 2, 1}
			service.Reals.Members = []*l3bfb.RealT{{Key: &l3bfb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 2}}}}
			service.SourceBaseIpv6 = tc.base
			if tc.address != nil {
				service.SourceTemplateIpv6 = &l3bfb.Ipv6SourceTemplateT{
					Address:      tc.address,
					PrefixLength: tc.prefix,
				}
			}
			require.NoError(t, validate(service, &l3bfb.VirtualService{}))
			service.Reals.Members = append(service.Reals.Members, &l3bfb.RealT{
				Key:           &l3bfb.RealKeyT{DestinationAddress: unicast},
				InitialWeight: new(uint32(0)),
			})
			raw := pack(service)
			before := slices.Clone(raw)
			err := l3bfb.GetRootAsVirtualService(raw, 0).Validate()
			require.Equal(t, before, raw)
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
			service.Reals.Members = service.Reals.Members[:1]
			require.NoError(t, validate(service, &l3bfb.VirtualService{}))
		})
	}
}

// Test_Validate_DormantIPv6Source verifies that omitting all IPv6 members
// only skips output checks, not the shape of the configured inputs.
func Test_Validate_DormantIPv6Source(t *testing.T) {
	service := validVirtualService()
	service.SourceBaseIpv6 = []byte{1}
	require.ErrorContains(t, validate(service, &l3bfb.VirtualService{}), "source_base_ipv6")
	service.SourceBaseIpv6 = nil
	service.SourceTemplateIpv6 = &l3bfb.Ipv6SourceTemplateT{}
	require.ErrorContains(t, validate(service, &l3bfb.VirtualService{}), "source_template_ipv6")
	service.SourceTemplateIpv6.Address = []byte{15: 1}
	service.SourceTemplateIpv6.PrefixLength = new(uint32(129))
	require.ErrorContains(t, validate(service, &l3bfb.VirtualService{}), "prefix_length")
}

// Test_Validate_VirtualService_RequiredParts verifies that a virtual service
// without its key, parent, reals wrapper or scheduler is refused.
func Test_Validate_VirtualService_RequiredParts(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*l3bfb.VirtualServiceT)
		want   string
	}{
		{
			name:   "missing name",
			mutate: func(vs *l3bfb.VirtualServiceT) { vs.Name = "" },
			want:   "name is required",
		},
		{
			name:   "missing key",
			mutate: func(vs *l3bfb.VirtualServiceT) { vs.Key = nil },
			want:   "key is required",
		},
		{
			name:   "missing parent",
			mutate: func(vs *l3bfb.VirtualServiceT) { vs.Parent = nil },
			want:   "parent is required",
		},
		{
			name:   "absent reals wrapper",
			mutate: func(vs *l3bfb.VirtualServiceT) { vs.Reals = nil },
			want:   "reals is required",
		},
		{
			name:   "missing scheduler",
			mutate: func(vs *l3bfb.VirtualServiceT) { vs.Scheduler = nil },
			want:   "scheduler is required",
		},
		{
			name: "unset scheduler present",
			mutate: func(vs *l3bfb.VirtualServiceT) {
				vs.Scheduler = new(l3bfb.SchedulerUnspecified)
			},
			want: "scheduler must be wrr, hash or wlc",
		},
		{
			name: "non-power-of-two ceiling",
			mutate: func(vs *l3bfb.VirtualServiceT) {
				vs.MaxSessionSlots = new(uint32(1000))
			},
			want: "power of two",
		},
		{
			name: "ceiling below the minimum",
			mutate: func(vs *l3bfb.VirtualServiceT) {
				vs.MaxSessionSlots = new(uint32(8))
			},
			want: "power of two",
		},
		{
			name: "ceiling above the domain",
			mutate: func(vs *l3bfb.VirtualServiceT) {
				vs.MaxSessionSlots = new(uint32(1 << 31))
			},
			want: "power of two",
		},
		{
			name: "wlc power above the domain",
			mutate: func(vs *l3bfb.VirtualServiceT) {
				vs.WlcPower = new(uint32(101))
			},
			want: "wlc_power must be at most 100",
		},
		{
			name: "ops on a tcp-only service",
			mutate: func(vs *l3bfb.VirtualServiceT) {
				vs.Ops = new(true)
			},
			want: "ops requires UDP traffic",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := validVirtualService()
			tc.mutate(vs)
			require.ErrorContains(t, validate(vs, &l3bfb.VirtualService{}), tc.want)
		})
	}
}

// Test_Validate_VirtualService_OptionalTimeouts verifies that validation
// accepts omission and preserves the distinction between omission and zero.
func Test_Validate_VirtualService_OptionalTimeouts(t *testing.T) {
	vs := validVirtualService()
	vs.SessionTimeouts = nil
	require.NoError(t, validate(vs, &l3bfb.VirtualService{}))

	vs.SessionTimeouts = &l3bfb.SessionTimeoutsT{}
	require.NoError(t, validate(vs, &l3bfb.VirtualService{}))
	require.Nil(t, vs.SessionTimeouts.Other)

	vs.SessionTimeouts.Other = new(uint32(0))
	require.NoError(t, validate(vs, &l3bfb.VirtualService{}))
	require.NotNil(t, vs.SessionTimeouts.Other)
	require.Zero(t, *vs.SessionTimeouts.Other)
}

// Test_Validate_EnumValuesAreKnown verifies that an out-of-range enum number,
// is refused before publication.
func Test_Validate_EnumValuesAreKnown(t *testing.T) {
	scheduler := l3bfb.Scheduler(99)
	vs := validVirtualService()
	vs.Scheduler = &scheduler
	require.ErrorContains(t, validate(vs, &l3bfb.VirtualService{}), "scheduler must be wrr, hash or wlc")

	encapsulation := l3bfb.Encapsulation(99)
	vs = validVirtualService()
	vs.Encapsulation = &encapsulation
	require.ErrorContains(t, validate(vs, &l3bfb.VirtualService{}), "encapsulation must be ipip or gre")

	protocol := l3bfb.Transport(99)
	key := &l3bfb.VsKeyT{Vip: []byte{10, 0, 0, 1}, Protocol: &protocol}
	require.ErrorContains(t, validate(key, &l3bfb.VsKey{}), "protocol must be tcp or udp")
}

// Test_Validate_OptionalIncarnationIsBounded verifies that the incarnation of a
// status query obeys the same bound as every other opaque identity.
func Test_Validate_OptionalIncarnationIsBounded(t *testing.T) {
	request := &l3bfb.GetVirtualServiceStatusRequestT{
		Name:        "vs",
		Incarnation: make([]byte, 257),
	}
	require.ErrorContains(t, validate(request, &l3bfb.GetVirtualServiceStatusRequest{}), "at most 256 bytes")

	request = &l3bfb.GetVirtualServiceStatusRequestT{
		Name:        "vs",
		Incarnation: []byte{},
	}
	require.ErrorContains(t, validate(request, &l3bfb.GetVirtualServiceStatusRequest{}), "incarnation is required")

	request = &l3bfb.GetVirtualServiceStatusRequestT{
		Name:        "vs",
		Incarnation: make([]byte, 256),
	}
	require.NoError(t, validate(request, &l3bfb.GetVirtualServiceStatusRequest{}))
}

// Test_Validate_VsKey_AddressLength verifies that a VIP which is neither IPv4
// nor IPv6 is refused.
func Test_Validate_VsKey_AddressLength(t *testing.T) {
	key := &l3bfb.VsKeyT{Vip: []byte{10, 0, 1}}
	require.ErrorContains(t, validate(key, &l3bfb.VsKey{}), "4 or 16 bytes")
}

// Test_Validate_SessionKey_FamilyAndTransport verifies that the transport is
// mandatory and that a client shorter than IPv4 is refused.
func Test_Validate_SessionKey_FamilyAndTransport(t *testing.T) {
	cases := []struct {
		name string
		key  *l3bfb.SessionKeyT
		want string
	}{
		{
			name: "missing transport",
			key: &l3bfb.SessionKeyT{
				Client: []byte{10, 0, 0, 1},
				Vip:    []byte{10, 0, 0, 2},
			},
			want: "TCP or UDP",
		},
		{
			name: "short client",
			key: &l3bfb.SessionKeyT{
				Protocol: l3bfb.TransportTcp,
				Client:   []byte{10, 0, 0},
				Vip:      []byte{10, 0, 0, 2},
			},
			want: "4 or 16 bytes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, validate(tc.key, &l3bfb.SessionKey{}), tc.want)
		})
	}
}

// Test_Validate_CreateVirtualServiceRequest_PermitAndSlots verifies that a
// create without a permit or with an impossible capacity is refused.
func Test_Validate_CreateVirtualServiceRequest_PermitAndSlots(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*l3bfb.CreateVirtualServiceRequestT)
		want   string
	}{
		{
			name:   "missing permit",
			mutate: func(*l3bfb.CreateVirtualServiceRequestT) {},
			want:   "permit is required",
		},
		{
			name: "capacity above the domain",
			mutate: func(request *l3bfb.CreateVirtualServiceRequestT) {
				request.Permit = []byte("permit")
				request.InitialSessionSlots = new(uint32((1 << 30) + 1))
			},
			want: "must be at most",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := &l3bfb.CreateVirtualServiceRequestT{
				Vs: validVirtualService(),
			}
			tc.mutate(request)
			require.ErrorContains(t, validate(request, &l3bfb.CreateVirtualServiceRequest{}), tc.want)
		})
	}

	// A zero size selects the profile default and a non-power-of-two size is
	// rounded upward by the publisher, so both are valid create inputs.
	for _, capacity := range []uint32{0, 1, 24, 1000, 1 << 30} {
		request := &l3bfb.CreateVirtualServiceRequestT{
			Vs:                  validVirtualService(),
			Permit:              []byte("permit"),
			InitialSessionSlots: new(capacity),
		}
		require.NoError(t, validate(request, &l3bfb.CreateVirtualServiceRequest{}), "initial_session_slots=%d", capacity)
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
			request := &l3bfb.CreateVirtualServiceRequestT{
				Vs:                  validVirtualService(),
				Permit:              []byte("permit"),
				InitialSessionSlots: new(tc.initial),
			}
			request.Vs.MaxSessionSlots = new(tc.ceiling)
			if tc.want != "" {
				require.ErrorContains(t, validate(request, &l3bfb.CreateVirtualServiceRequest{}), tc.want)
			} else {
				require.NoError(t, validate(request, &l3bfb.CreateVirtualServiceRequest{}))
			}
		})
	}
}

// Test_Validate_UpdateVirtualServiceRequest_CapacityRestated verifies that an
// update without the capacity is refused, because an update never resizes.
func Test_Validate_UpdateVirtualServiceRequest_CapacityRestated(t *testing.T) {
	request := &l3bfb.UpdateVirtualServiceRequestT{
		Vs:            validVirtualService(),
		ExpectedToken: []byte("token"),
	}
	require.ErrorContains(
		t,
		validate(request, &l3bfb.UpdateVirtualServiceRequest{}),
		"max_session_slots is required on update",
	)
}

// Test_Validate_Resize_NewSlotsRequired verifies that a resize without the
// requested capacity is refused rather than treated as a no-op.
func Test_Validate_Resize_NewSlotsRequired(t *testing.T) {
	request := &l3bfb.ResizeVirtualServiceSessionsRequestT{
		Name:          "vs-1",
		ExpectedToken: []byte("token"),
	}
	require.ErrorContains(t, validate(request, &l3bfb.ResizeVirtualServiceSessionsRequest{}), "new_slots is required")
}

// Test_Validate_Resize_Domain verifies that a non-power-of-two target and the
// maximum pass validation, while zero and a target above the maximum do not.
func Test_Validate_Resize_Domain(t *testing.T) {
	valid := func(slots uint32) *l3bfb.ResizeVirtualServiceSessionsRequestT {
		return &l3bfb.ResizeVirtualServiceSessionsRequestT{
			Name:          "vs-1",
			ExpectedToken: []byte("token"),
			NewSlots:      new(slots),
		}
	}

	require.NoError(t, validate(valid(1025), &l3bfb.ResizeVirtualServiceSessionsRequest{}))
	require.NoError(t, validate(valid(1<<30), &l3bfb.ResizeVirtualServiceSessionsRequest{}))

	require.ErrorContains(t, validate(valid(0), &l3bfb.ResizeVirtualServiceSessionsRequest{}), "must be non-zero")
	require.ErrorContains(t, validate(valid((1<<30)+1), &l3bfb.ResizeVirtualServiceSessionsRequest{}), "must be at most")
}

// Test_Validate_ModuleConfigBindings_Unique verifies that a configuration
// cannot bind the same virtual service twice.
func Test_Validate_ModuleConfigBindings_Unique(t *testing.T) {
	config := &l3bfb.ModuleConfigT{
		Name: "config-1",
		Bindings: &l3bfb.BindingListT{
			Members: []*l3bfb.ObjectRefT{
				{Name: "vs-1", Incarnation: []byte("inc")},
				{Name: "vs-1", Incarnation: []byte("inc")},
			},
		},
	}
	require.ErrorContains(t, validate(config, &l3bfb.ModuleConfig{}), "duplicates an earlier binding")

	// The same name under another incarnation is a different binding.
	config.Bindings.Members[1].Incarnation = []byte("other")
	require.NoError(t, validate(config, &l3bfb.ModuleConfig{}))
}

// Test_Validate_ListSessions_LimitBound verifies that a deployment can raise
// its record budget above the initial default.
func Test_Validate_ListSessions_LimitBound(t *testing.T) {
	accepted := &l3bfb.ListSessionsRequestT{Name: "vs-1", Limit: 1000}
	require.NoError(t, validate(accepted, &l3bfb.ListSessionsRequest{}))

	accepted.Limit = 1001
	require.NoError(t, validate(accepted, &l3bfb.ListSessionsRequest{}))
}

// Test_Validate_Cursor_LengthBound verifies that a cursor above the published
// budget is refused before any server work.
func Test_Validate_Cursor_LengthBound(t *testing.T) {
	request := &l3bfb.GetServiceRequestT{
		Name:   "svc",
		Cursor: make([]byte, 1025),
	}
	require.ErrorContains(t, validate(request, &l3bfb.GetServiceRequest{}), "cursor must be at most")
}

// Test_Validate_PrepareCreate_Kind verifies that an absent or unspecified kind
// is refused instead of widening the permit.
func Test_Validate_PrepareCreate_Kind(t *testing.T) {
	cases := map[string]struct {
		request *l3bfb.PrepareCreateRequestT
		want    string
	}{
		"absent": {
			request: &l3bfb.PrepareCreateRequestT{Name: "svc"},
			want:    "kind is required",
		},
		"unspecified": {
			request: &l3bfb.PrepareCreateRequestT{Kind: new(l3bfb.KindUnspecified), Name: "svc"},
			want:    "kind must name",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, validate(tc.request, &l3bfb.PrepareCreateRequest{}), tc.want)
		})
	}

	for _, kind := range []l3bfb.Kind{
		l3bfb.KindService,
		l3bfb.KindVirtualService,
		l3bfb.KindModuleConfig,
	} {
		request := &l3bfb.PrepareCreateRequestT{Kind: new(kind), Name: "svc"}
		require.NoError(t, validate(request, &l3bfb.PrepareCreateRequest{}), "kind=%v", kind)
	}
}

// Test_Validate_AcceptedDomains verifies that supported boundary values and
// optional descriptor forms pass validation.
func Test_Validate_AcceptedDomains(t *testing.T) {
	t.Run("capacity ceiling bounds", func(t *testing.T) {
		for _, slots := range []uint32{16, 1 << 30} {
			vs := validVirtualService()
			vs.MaxSessionSlots = new(slots)
			require.NoError(t, validate(vs, &l3bfb.VirtualService{}), "max_session_slots=%d", slots)
		}
	})

	t.Run("wlc power bound", func(t *testing.T) {
		vs := validVirtualService()
		power := uint32(100)
		vs.WlcPower = &power
		require.NoError(t, validate(vs, &l3bfb.VirtualService{}))
	})

	t.Run("ops on a udp service", func(t *testing.T) {
		vs := validVirtualService()
		udp := l3bfb.TransportUdp
		vs.Key.Protocol = &udp
		ops := true
		vs.Ops = &ops
		require.NoError(t, validate(vs, &l3bfb.VirtualService{}))
	})

	t.Run("ops when the protocol is unset", func(t *testing.T) {
		// An unset protocol selects TCP and UDP, so OPS has UDP traffic.
		vs := validVirtualService()
		vs.Key.Protocol = nil
		ops := true
		vs.Ops = &ops
		require.NoError(t, validate(vs, &l3bfb.VirtualService{}))
	})
}

// Test_Validate_HealthContext_SequenceStartsAtOne verifies that the initial
// view cannot be submitted with sequence zero.
func Test_Validate_HealthContext_SequenceStartsAtOne(t *testing.T) {
	ctx := &l3bfb.HealthContextT{
		AssignmentId:   []byte("assignment"),
		ActivationId:   []byte("activation"),
		StreamId:       []byte("stream"),
		ConfigRevision: []byte("revision"),
	}
	require.ErrorContains(t, validate(ctx, &l3bfb.HealthContext{}), "seq starts at 1")

	ctx.Seq = 1
	require.NoError(t, validate(ctx, &l3bfb.HealthContext{}))
}

// Test_Validate_CheckerEvidence_WindowOrder verifies that a probe which ends
// before it starts is refused.
func Test_Validate_CheckerEvidence_WindowOrder(t *testing.T) {
	evidence := &l3bfb.CheckerEvidenceT{
		Vs: &l3bfb.ObjectRefT{
			Name:        "vs-1",
			Incarnation: []byte("inc"),
		},
		Real: &l3bfb.RealRefT{
			Key: &l3bfb.RealKeyT{
				DestinationAddress: []byte{10, 0, 0, 3},
			},
			Incarnation: []byte("real-inc"),
		},
		CheckerId:        []byte("checker"),
		ProbeId:          []byte("probe"),
		ProbeStartedMs:   200,
		ProbeCompletedMs: 100,
	}
	require.ErrorContains(t, validate(evidence, &l3bfb.CheckerEvidence{}), "precedes")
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
			require.ErrorContains(t, validate(vs, &l3bfb.VirtualService{}), tc.want)
		})
	}

	for _, length := range []int{1, 79, 80, 255} {
		accepted := validVirtualService()
		accepted.Name = string(makeName(length))
		require.NoError(t, validate(accepted, &l3bfb.VirtualService{}), "name length %d", length)
	}
}

// Test_Validate_RPCNameStorageLimit verifies that each RPC enforces the
// public name limit independently of the native registry key.
func Test_Validate_RPCNameStorageLimit(t *testing.T) {
	identity := []byte("id")
	real := &l3bfb.RealRefT{
		Key: &l3bfb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}}, Incarnation: identity,
	}
	check := func(label, fieldError string, request packable, view validator, name *string) {
		t.Run(label, func(t *testing.T) {
			for _, length := range []int{1, 79, 80, 255, 256} {
				t.Run(strconv.Itoa(length), func(t *testing.T) {
					*name = string(makeName(length))
					if length == 256 {
						require.EqualError(t, validate(request, view), fieldError+"name must be at most 255 bytes")
						return
					}
					require.NoError(t, validate(request, view))
				})
			}
		})
	}
	prepare := &l3bfb.PrepareCreateRequestT{Kind: new(l3bfb.KindService)}
	deleteVS := &l3bfb.DeleteVirtualServiceRequestT{ExpectedToken: identity}
	state := &l3bfb.UpdateRealServerStateRequestT{
		Targets: []*l3bfb.SetStateT{{Real: real, Enabled: new(true)}}, ExpectedToken: identity,
	}
	weight := &l3bfb.UpdateRealServerWeightRequestT{
		Targets: []*l3bfb.SetWeightT{{Real: real, Weight: new(uint32(1))}}, ExpectedToken: identity,
	}
	getVS := &l3bfb.GetVirtualServiceRequestT{}
	sessions := &l3bfb.ListSessionsRequestT{}
	getConfig := &l3bfb.GetModuleConfigRequestT{}
	resize := &l3bfb.ResizeVirtualServiceSessionsRequestT{ExpectedToken: identity, NewSlots: new(uint32(16))}
	deleteConfig := &l3bfb.DeleteModuleConfigRequestT{ExpectedToken: identity}
	statusVS := &l3bfb.GetVirtualServiceStatusRequestT{}
	statusConfig := &l3bfb.GetModuleConfigStatusRequestT{}
	createService := &l3bfb.CreateServiceRequestT{Permit: identity}
	deleteService := &l3bfb.DeleteServiceRequestT{ExpectedToken: identity}
	getService := &l3bfb.GetServiceRequestT{}
	statusService := &l3bfb.GetServiceStatusRequestT{}
	for _, tc := range []struct {
		method  string
		request packable
		view    validator
		name    *string
	}{
		{"PrepareCreate", prepare, &l3bfb.PrepareCreateRequest{}, &prepare.Name},
		{"DeleteVirtualService", deleteVS, &l3bfb.DeleteVirtualServiceRequest{}, &deleteVS.Name},
		{"UpdateRealServerState", state, &l3bfb.UpdateRealServerStateRequest{}, &state.Name},
		{"UpdateRealServerWeight", weight, &l3bfb.UpdateRealServerWeightRequest{}, &weight.Name},
		{"GetVirtualService", getVS, &l3bfb.GetVirtualServiceRequest{}, &getVS.Name},
		{"ListSessions", sessions, &l3bfb.ListSessionsRequest{}, &sessions.Name},
		{"GetModuleConfig", getConfig, &l3bfb.GetModuleConfigRequest{}, &getConfig.Name},
		{"ResizeVirtualServiceSessions", resize, &l3bfb.ResizeVirtualServiceSessionsRequest{}, &resize.Name},
		{"DeleteModuleConfig", deleteConfig, &l3bfb.DeleteModuleConfigRequest{}, &deleteConfig.Name},
		{"GetVirtualServiceStatus", statusVS, &l3bfb.GetVirtualServiceStatusRequest{}, &statusVS.Name},
		{"GetModuleConfigStatus", statusConfig, &l3bfb.GetModuleConfigStatusRequest{}, &statusConfig.Name},
		{"CreateService", createService, &l3bfb.CreateServiceRequest{}, &createService.Name},
		{"DeleteService", deleteService, &l3bfb.DeleteServiceRequest{}, &deleteService.Name},
		{"GetService", getService, &l3bfb.GetServiceRequest{}, &getService.Name},
		{"GetServiceStatus", statusService, &l3bfb.GetServiceStatusRequest{}, &statusService.Name},
	} {
		check(tc.method+"/name", "", tc.request, tc.view, tc.name)
	}

	createVS := &l3bfb.CreateVirtualServiceRequestT{Vs: validVirtualService(), Permit: identity}
	updateVS := &l3bfb.UpdateVirtualServiceRequestT{Vs: validVirtualService(), ExpectedToken: identity}
	updateVS.Vs.MaxSessionSlots = new(uint32(16))
	for _, tc := range []struct {
		method  string
		request packable
		view    validator
		service *l3bfb.VirtualServiceT
	}{
		{"CreateVirtualService", createVS, &l3bfb.CreateVirtualServiceRequest{}, createVS.Vs},
		{"UpdateVirtualService", updateVS, &l3bfb.UpdateVirtualServiceRequest{}, updateVS.Vs},
	} {
		check(tc.method+"/vs.name", "vs: ", tc.request, tc.view, &tc.service.Name)
		tc.service.Name = "vs"
		check(tc.method+"/vs.parent.name", "vs: parent: ", tc.request, tc.view, &tc.service.Parent.Name)
	}

	config := &l3bfb.ModuleConfigT{Bindings: &l3bfb.BindingListT{
		Members: []*l3bfb.ObjectRefT{{Name: "vs", Incarnation: identity}},
	}}
	for _, tc := range []struct {
		method  string
		request packable
		view    validator
	}{
		{"CreateModuleConfig", &l3bfb.CreateModuleConfigRequestT{Config: config, Permit: identity}, &l3bfb.CreateModuleConfigRequest{}},
		{"UpdateModuleConfig", &l3bfb.UpdateModuleConfigRequestT{Config: config, ExpectedToken: identity}, &l3bfb.UpdateModuleConfigRequest{}},
	} {
		config.Bindings.Members[0].Name = "vs"
		check(tc.method+"/config.name", "config: ", tc.request, tc.view, &config.Name)
		config.Name = "module"
		check(tc.method+"/config.bindings.members[0].name", "config: members[0]: ", tc.request, tc.view, &config.Bindings.Members[0].Name)
	}

	list := &l3bfb.ListVirtualServicesRequestT{Parent: &l3bfb.ObjectRefT{Incarnation: identity}}
	check("ListVirtualServices/parent.name", "parent: ", list, &l3bfb.ListVirtualServicesRequest{}, &list.Parent.Name)
	context := &l3bfb.HealthContextT{
		AssignmentId: identity, ActivationId: identity, StreamId: identity,
		ConfigRevision: identity, Seq: 1,
	}
	checks := []*l3bfb.CheckerEvidenceT{{
		Vs: &l3bfb.ObjectRefT{Incarnation: identity}, Real: real, CheckerId: identity, ProbeId: identity,
	}}
	check("SubmitHealthView/checks[0].vs.name", "checks[0]: vs: ",
		&l3bfb.SubmitHealthViewRequestT{Context: context, Checks: checks}, &l3bfb.SubmitHealthViewRequest{}, &checks[0].Vs.Name,
	)
	check("SubmitHealthDelta/checks[0].vs.name", "checks[0]: vs: ",
		&l3bfb.SubmitHealthDeltaRequestT{Context: context, Checks: checks}, &l3bfb.SubmitHealthDeltaRequest{}, &checks[0].Vs.Name,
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
	key := &l3bfb.RealKeyT{
		DestinationAddress: []byte{10, 0, 0, 3},
		Port:               new(uint32(70000)),
	}
	require.ErrorContains(t, validate(key, &l3bfb.RealKey{}), "must be at most 65535")

	key.Port = new(uint32(65535))
	require.NoError(t, validate(key, &l3bfb.RealKey{}))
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
			vs.Metadata = tc.metadata
			require.ErrorContains(t, validate(vs, &l3bfb.VirtualService{}), tc.want)
		})
	}
}

// Test_Validate_ConfiguredWeight verifies that the maximum weight is valid
// and the next value is refused.
func Test_Validate_ConfiguredWeight(t *testing.T) {
	real := &l3bfb.RealT{
		Key: &l3bfb.RealKeyT{
			DestinationAddress: []byte{10, 0, 0, 3},
		},
		InitialWeight: new(uint32(16777216)),
	}
	require.ErrorContains(t, validate(real, &l3bfb.Real{}), "must be at most 16777215")

	real.InitialWeight = new(uint32(16777215))
	require.NoError(t, validate(real, &l3bfb.Real{}))
}

// Test_Validate_RealList_DuplicateKeyRefused verifies that two members with
// the same decoded key are refused.
func Test_Validate_RealList_DuplicateKeyRefused(t *testing.T) {
	member := func() *l3bfb.RealT {
		return &l3bfb.RealT{
			Key: &l3bfb.RealKeyT{
				DestinationAddress: []byte{10, 0, 0, 3},
			},
		}
	}
	list := &l3bfb.RealListT{Members: []*l3bfb.RealT{member(), member()}}
	require.ErrorContains(t, validate(list, &l3bfb.RealList{}), "duplicates")
}

// Test_Validate_SetStateAndWeight_OperationValueRequired verifies that the
// operation value has to be present, because omission is not a valid state.
func Test_Validate_SetStateAndWeight_OperationValueRequired(t *testing.T) {
	real := &l3bfb.RealRefT{
		Key: &l3bfb.RealKeyT{
			DestinationAddress: []byte{10, 0, 0, 3},
		},
		Incarnation: []byte("real-inc"),
	}

	require.ErrorContains(
		t,
		validate(&l3bfb.SetStateT{Real: real}, &l3bfb.SetState{}),
		"enabled is required",
	)
	require.ErrorContains(
		t,
		validate(&l3bfb.SetWeightT{Real: real}, &l3bfb.SetWeight{}),
		"weight is required",
	)

	enabled := false
	require.NoError(t, validate(&l3bfb.SetStateT{
		Real:    real,
		Enabled: &enabled,
	}, &l3bfb.SetState{}))
	require.NoError(t, validate(&l3bfb.SetWeightT{
		Real:   real,
		Weight: new(uint32(0)),
	}, &l3bfb.SetWeight{}))
}

// Test_Validate_UpdateRealServerTargets verifies that an empty vector and a
// duplicated target are both refused even with a valid token.
func Test_Validate_UpdateRealServerTargets(t *testing.T) {
	target := func() *l3bfb.SetStateT {
		return &l3bfb.SetStateT{
			Real: &l3bfb.RealRefT{
				Key: &l3bfb.RealKeyT{
					DestinationAddress: []byte{10, 0, 0, 3},
				},
				Incarnation: []byte("real-inc"),
			},
			Enabled: new(true),
		}
	}
	request := &l3bfb.UpdateRealServerStateRequestT{
		Name:          "vs-1",
		ExpectedToken: []byte("token"),
	}
	require.ErrorContains(t, validate(request, &l3bfb.UpdateRealServerStateRequest{}), "targets must not be empty")

	request.Targets = []*l3bfb.SetStateT{target(), target()}
	require.ErrorContains(t, validate(request, &l3bfb.UpdateRealServerStateRequest{}), "duplicates")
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

	key := &l3bfb.SessionKeyT{
		Protocol: l3bfb.TransportTcp,
		Client:   client,
		Vip:      mapped,
	}
	require.ErrorContains(t, validate(key, &l3bfb.SessionKey{}), "must not be a mapped IPv6 endpoint")

	for name, candidate := range map[string]*l3bfb.SessionKeyT{
		"ipv4 vip": {
			Protocol: l3bfb.TransportTcp,
			Client:   []byte{10, 0, 0, 1},
			Vip:      []byte{10, 0, 0, 2},
		},
		"ipv6 vip": {
			Protocol: l3bfb.TransportTcp,
			Client:   client,
			Vip:      vip,
		},
		"udp ipv6 vip": {
			Protocol: l3bfb.TransportUdp,
			Client:   client,
			Vip:      vip,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, validate(candidate, &l3bfb.SessionKey{}))
		})
	}
}

// Test_Validate_SessionKey_OneFamilyAndPortPair verifies that a mixed-family
// key and a half-present port pair are refused.
func Test_Validate_SessionKey_OneFamilyAndPortPair(t *testing.T) {
	mixed := &l3bfb.SessionKeyT{
		Protocol: l3bfb.TransportTcp,
		Client:   []byte{10, 0, 0, 1},
		Vip:      make([]byte, 16),
	}
	require.ErrorContains(t, validate(mixed, &l3bfb.SessionKey{}), "share one address family")

	halfPorts := &l3bfb.SessionKeyT{
		Protocol:   l3bfb.TransportTcp,
		Client:     []byte{10, 0, 0, 1},
		Vip:        []byte{10, 0, 0, 2},
		ClientPort: new(uint32(1234)),
	}
	require.ErrorContains(t, validate(halfPorts, &l3bfb.SessionKey{}), "both present or both absent")
}

// Test_Validate_ListLimits verifies that the wire accepts larger policy limits.
func Test_Validate_ListLimits(t *testing.T) {
	request := &l3bfb.ListServicesRequestT{Limit: 1001}
	require.NoError(t, validate(request, &l3bfb.ListServicesRequest{}))

	withParent := &l3bfb.ListVirtualServicesRequestT{
		Parent: &l3bfb.ObjectRefT{
			Name:        "service-1",
			Incarnation: []byte("inc"),
		},
		Limit: 1001,
	}
	require.NoError(t, validate(withParent, &l3bfb.ListVirtualServicesRequest{}))
}

// Test_Validate_ListVirtualServices_OptionalParent verifies that an optional
// parent needs both identity fields when present and that the cursor is bounded.
func Test_Validate_ListVirtualServices_OptionalParent(t *testing.T) {
	request := &l3bfb.ListVirtualServicesRequestT{Limit: 1000}
	require.NoError(t, validate(request, &l3bfb.ListVirtualServicesRequest{}))
	request.Cursor = make([]byte, 1025)
	require.ErrorContains(t, validate(request, &l3bfb.ListVirtualServicesRequest{}), "cursor must be at most 1024 bytes")
	request.Cursor = nil

	request.Parent = &l3bfb.ObjectRefT{Name: "service-1"}
	require.ErrorContains(t, validate(request, &l3bfb.ListVirtualServicesRequest{}), "incarnation is required")
	request.Parent = &l3bfb.ObjectRefT{Incarnation: []byte("inc")}
	require.ErrorContains(t, validate(request, &l3bfb.ListVirtualServicesRequest{}), "name is required")
	request.Parent.Name = "service-1"
	require.NoError(t, validate(request, &l3bfb.ListVirtualServicesRequest{}))
}

// Test_Validate_IdentityWidth verifies that a 257-byte token is refused.
func Test_Validate_IdentityWidth(t *testing.T) {
	request := &l3bfb.DeleteServiceRequestT{
		Name:          "svc",
		ExpectedToken: make([]byte, 257),
	}
	require.ErrorContains(t, validate(request, &l3bfb.DeleteServiceRequest{}), "must be at most 256 bytes")
}

// Test_Validate_RequestsImplementValidator verifies that every v2 request type
// carries Validate, so the gateway interceptor keeps rejecting bad input after
// a rename.
func Test_Validate_RequestsImplementValidator(t *testing.T) {
	requests := []validator{
		&l3bfb.PrepareCreateRequest{},
		&l3bfb.CreateVirtualServiceRequest{},
		&l3bfb.UpdateVirtualServiceRequest{},
		&l3bfb.DeleteVirtualServiceRequest{},
		&l3bfb.ListVirtualServicesRequest{},
		&l3bfb.CreateModuleConfigRequest{},
		&l3bfb.UpdateModuleConfigRequest{},
		&l3bfb.ListModuleConfigsRequest{},
		&l3bfb.UpdateRealServerStateRequest{},
		&l3bfb.UpdateRealServerWeightRequest{},
		&l3bfb.GetVirtualServiceRequest{},
		&l3bfb.ListSessionsRequest{},
		&l3bfb.GetModuleConfigRequest{},
		&l3bfb.ResizeVirtualServiceSessionsRequest{},
		&l3bfb.DeleteModuleConfigRequest{},
		&l3bfb.GetVirtualServiceStatusRequest{},
		&l3bfb.GetModuleConfigStatusRequest{},
		&l3bfb.CreateServiceRequest{},
		&l3bfb.DeleteServiceRequest{},
		&l3bfb.ListServicesRequest{},
		&l3bfb.GetServiceRequest{},
		&l3bfb.GetServiceStatusRequest{},
		&l3bfb.OpenHealthStreamRequest{},
		&l3bfb.SubmitHealthViewRequest{},
		&l3bfb.SubmitHealthDeltaRequest{},
		&l3bfb.HeartbeatHealthRequest{},
		&l3bfb.GetHealthOutcomeRequest{},
	}
	require.Len(t, requests, 27)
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
			key := &l3bfb.RealKeyT{DestinationAddress: tc.address}
			require.ErrorContains(t, validate(key, &l3bfb.RealKey{}), tc.want)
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
		key := &l3bfb.RealKeyT{DestinationAddress: address}
		require.NoError(t, validate(key, &l3bfb.RealKey{}))
	}
}

// Test_Validate_UpdateRealServer_StructuralPrecedesToken verifies that a
// structural vector error is reported before the missing expected token.
func Test_Validate_UpdateRealServer_StructuralPrecedesToken(t *testing.T) {
	state := &l3bfb.UpdateRealServerStateRequestT{Name: "vs-1"}
	require.ErrorContains(t, validate(state, &l3bfb.UpdateRealServerStateRequest{}), "targets must not be empty")

	weight := &l3bfb.UpdateRealServerWeightRequestT{Name: "vs-1"}
	require.ErrorContains(t, validate(weight, &l3bfb.UpdateRealServerWeightRequest{}), "targets must not be empty")
}

// Test_SnapshotPage_Validate verifies that a terminal chunk exhausts the
// declared byte count and an intermediate one advances the cursor.
func Test_SnapshotPage_Validate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		offset, total uint64
		chunk, cursor []byte
		complete      bool
		valid         bool
	}{
		{"empty terminal", 0, 0, nil, nil, true, true},
		{"final fragment", 3, 5, []byte{4, 5}, nil, true, true},
		{"first fragment", 0, 5, []byte{1}, []byte{2}, false, true},
		{"early completion", 3, 5, []byte{4}, nil, true, false},
		{"trailing cursor", 3, 5, []byte{4, 5}, []byte{1}, true, false},
		{"missing cursor", 3, 5, []byte{4}, nil, false, false},
		{"oversized cursor", 3, 5, []byte{4}, make([]byte, 1025), false, false},
		{"stalled page", 1, 5, nil, []byte{2}, false, false},
		{"past total", 6, 5, nil, nil, true, false},
		{"overflow", ^uint64(0), ^uint64(0), []byte{1}, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := &l3bfb.SnapshotPageT{
				Accepted:        &l3bfb.AcceptedVersionT{Incarnation: []byte{1}, Token: []byte{2}},
				EncodingVersion: l3bfb.SnapshotEncodingVersion,
				Offset:          tc.offset, TotalBytes: tc.total, Chunk: tc.chunk, Complete: tc.complete, NextCursor: tc.cursor,
			}
			err := validate(page, &l3bfb.SnapshotPage{})
			if tc.valid {
				require.NoError(t, err)
				page.EncodingVersion = 1
				require.ErrorContains(t, validate(page, &l3bfb.SnapshotPage{}), "encoding version")
			} else {
				require.Error(t, err)
			}
		})
	}
}

// Test_HealthSubmission_Presence verifies that a failed probe with zero
// weight survives receipt with a full-width sequence and timestamp.
func Test_HealthSubmission_Presence(t *testing.T) {
	context := &l3bfb.HealthContextT{
		AssignmentId: []byte{1}, ActivationId: []byte{2}, StreamId: []byte{3},
		Seq: ^uint64(0), ConfigRevision: []byte{4},
	}
	checks := []*l3bfb.CheckerEvidenceT{{
		Vs:        &l3bfb.ObjectRefT{Name: "vs", Incarnation: []byte{5}},
		Real:      &l3bfb.RealRefT{Key: &l3bfb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}}, Incarnation: []byte{6}},
		CheckerId: []byte{7}, ProbeId: []byte{8}, ProbeCompletedMs: ^uint64(0),
		Success: new(false), QuorumWeight: new(uint32(0)),
	}}
	request := &l3bfb.SubmitHealthDeltaRequestT{Context: context, Checks: checks}
	var delta l3bfb.SubmitHealthDeltaRequest
	require.True(t, delta.InitFlatBuffer(pack(request)))
	require.NoError(t, delta.Validate())
	require.Equal(t, request, delta.UnPack())
	checks[0].Success = nil
	checks[0].QuorumWeight = nil
	var view l3bfb.SubmitHealthViewRequest
	require.True(t, view.InitFlatBuffer(pack(&l3bfb.SubmitHealthViewRequestT{Context: context, Checks: checks})))
	require.NoError(t, view.Validate())
	var check l3bfb.CheckerEvidence
	require.True(t, view.Checks(&check, 0))
	require.Nil(t, check.Success())
	require.Nil(t, check.QuorumWeight())
}
