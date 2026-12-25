package l3bpb_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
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
		Reals:           &l3bpb.RealList{},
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
				service.Reals = &l3bpb.RealList{Members: append(service.Reals.GetMembers(), &l3bpb.Real{
					Key:           &l3bpb.RealKey{DestinationAddress: destination},
					InitialWeight: proto.Uint32(0),
				})}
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
			service.Reals = &l3bpb.RealList{Members: []*l3bpb.Real{{Key: &l3bpb.RealKey{DestinationAddress: []byte{192, 0, 2, 2}}}}}
			service.SourceBaseIpv6 = tc.base
			if tc.address != nil {
				service.SourceTemplateIpv6 = &l3bpb.Ipv6SourceTemplate{
					Address:      tc.address,
					PrefixLength: tc.prefix,
				}
			}
			require.NoError(t, service.Validate())
			service.Reals = &l3bpb.RealList{Members: append(service.Reals.GetMembers(), &l3bpb.Real{
				Key:           &l3bpb.RealKey{DestinationAddress: unicast},
				InitialWeight: proto.Uint32(0),
			})}
			before := proto.CloneOf(service)
			err := service.Validate()
			require.True(t, proto.Equal(before, service))
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
			service.Reals = &l3bpb.RealList{Members: service.Reals.GetMembers()[:1]}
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

// Test_Validate_ExplicitClear verifies that only a present wrapper clears a list.
func Test_Validate_ExplicitClear(t *testing.T) {
	for _, input := range []string{`{}`, `{"members":[]}`, `{"members":null}`} {
		for _, collection := range []proto.Message{&l3bpb.RealList{}, &l3bpb.ServiceList{}} {
			require.NoError(t, protojson.Unmarshal([]byte(input), collection))
			wire, err := proto.Marshal(collection)
			require.NoError(t, err)
			require.NoError(t, proto.Unmarshal(wire, collection))
			switch list := collection.(type) {
			case *l3bpb.RealList:
				require.Empty(t, list.Members)
				require.NoError(t, list.Validate())
			case *l3bpb.ServiceList:
				require.Empty(t, list.Members)
				require.NoError(t, (&l3bpb.ModuleConfig{Name: "edge", Services: list}).Validate())
			}
		}
	}
	for _, input := range []string{`{"members":{}}`, `{"members":[null]}`, `{"members":{"items":null}}`,
		`{"members":{"items":[]}}`, `{"members":{"items":[null]}}`, `{"empty":null}`, `{"empty":{}}`} {
		require.Error(t, protojson.Unmarshal([]byte(input), &l3bpb.RealList{}), input)
		require.Error(t, protojson.Unmarshal([]byte(input), &l3bpb.ServiceList{}), input)
	}
	for _, input := range []string{`{}`, `{"services":null}`} {
		config := &l3bpb.ModuleConfig{Name: "edge"}
		require.NoError(t, protojson.Unmarshal([]byte(input), config))
		config.Name = "edge"
		require.ErrorContains(t, config.Validate(), "services is required")
	}
	require.Error(t, (*l3bpb.RealList)(nil).Validate())
	real, err := proto.Marshal(&l3bpb.Real{Key: &l3bpb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}})
	require.NoError(t, err)
	binding, err := proto.Marshal(&l3bpb.ServiceBinding{
		Service:            &l3bpb.ObjectRef{Name: "svc", Incarnation: []byte("inc")},
		MembershipRevision: []byte("revision"),
	})
	require.NoError(t, err)
	for _, tag := range []protowire.Number{1, 2, 3} {
		var payload []byte
		if tag == 2 {
			payload = protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), nil)
		}
		wire := protowire.AppendBytes(protowire.AppendTag(nil, tag, protowire.BytesType), payload)
		reals := &l3bpb.RealList{}
		require.NoError(t, proto.Unmarshal(wire, reals))
		require.ErrorContains(t, reals.Validate(), "unknown fields")
		config := &l3bpb.ModuleConfig{Name: "edge", Services: &l3bpb.ServiceList{}}
		require.NoError(t, proto.Unmarshal(wire, config.Services))
		require.ErrorContains(t, config.Validate(), "unknown fields")

		mixed := protowire.AppendTag(wire, 4, protowire.BytesType)
		require.NoError(t, proto.Unmarshal(protowire.AppendBytes(mixed, real), reals))
		require.Len(t, reals.Members, 1)
		require.NoError(t, reals.Members[0].Validate())
		require.ErrorContains(t, reals.Validate(), "unknown fields")
		require.NoError(t, proto.Unmarshal(protowire.AppendBytes(mixed, binding), config.Services))
		require.Len(t, config.Services.Members, 1)
		require.ErrorContains(t, config.Validate(), "unknown fields")
	}
	require.Error(t, (&l3bpb.RealList{Members: []*l3bpb.Real{nil}}).Validate())
	require.Error(t, (&l3bpb.ModuleConfig{Name: "edge", Services: &l3bpb.ServiceList{Members: []*l3bpb.ServiceBinding{nil}}}).Validate())
}

func Test_Validate_ModuleConfigLegacyWire(t *testing.T) {
	legacy, err := proto.Marshal(&l3bpb.BindingList{Members: []*l3bpb.ObjectRef{
		{Name: "vs-1", Incarnation: []byte("inc")},
	}})
	require.NoError(t, err)
	for _, services := range []*l3bpb.ServiceList{nil, {}} {
		body, err := proto.Marshal(&l3bpb.ModuleConfig{Name: "config-1", Services: services})
		require.NoError(t, err)
		body = protowire.AppendBytes(protowire.AppendTag(body, 18, protowire.BytesType), legacy)
		var config l3bpb.ModuleConfig
		require.NoError(t, proto.Unmarshal(body, &config))
		require.ErrorContains(t, config.Validate(), "unknown fields")
	}
}

// Test_Validate_ModuleConfigBindings_Unique verifies that a configuration
// cannot bind the same Service twice.
func Test_Validate_ModuleConfigBindings_Unique(t *testing.T) {
	config := &l3bpb.ModuleConfig{
		Name: "config-1",
		Services: &l3bpb.ServiceList{Members: []*l3bpb.ServiceBinding{
			{Service: &l3bpb.ObjectRef{Name: "vs-1", Incarnation: []byte("inc")}, MembershipRevision: []byte("revision")},
			{Service: &l3bpb.ObjectRef{Name: "vs-1", Incarnation: []byte("inc")}, MembershipRevision: []byte("revision")},
		}},
	}
	require.ErrorContains(t, config.Validate(), "duplicate service")

	// A second incarnation does not make the name unique.
	config.Services.GetMembers()[1].Service.Incarnation = []byte("other")
	require.ErrorContains(t, config.Validate(), "duplicate service")
	config.Services.GetMembers()[1].Service.Name = "vs-2"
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
	check := func(limit int, label, fieldError string, request validator, name *string) {
		t.Run(label, func(t *testing.T) {
			for _, length := range []int{1, 79, 80, 255, 256} {
				t.Run(strconv.Itoa(length), func(t *testing.T) {
					*name = string(makeName(length))
					if length > limit {
						require.EqualError(t, request.Validate(), fieldError+"name must be at most "+strconv.Itoa(limit)+" bytes")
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
	createService := &l3bpb.CreateServiceRequest{PolicyRef: &l3bpb.PolicyRef{Source: "test", Key: "allow"}, Permit: identity}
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
		{"ResizeVirtualServiceSessions", resize, &resize.Name},
		{"GetVirtualServiceStatus", statusVS, &statusVS.Name},
		{"CreateService", createService, &createService.Name},
		{"DeleteService", deleteService, &deleteService.Name},
		{"GetService", getService, &getService.Name},
		{"GetServiceStatus", statusService, &statusService.Name},
	} {
		check(255, tc.method+"/name", "", tc.request, tc.name)
	}

	prepare.Kind = l3bpb.Kind_KIND_MODULE_CONFIG.Enum()
	check(79, "PrepareCreate/module.name", "", prepare, &prepare.Name)
	check(79, "GetModuleConfig/name", "", getConfig, &getConfig.Name)
	check(79, "DeleteModuleConfig/name", "", deleteConfig, &deleteConfig.Name)
	check(79, "GetModuleConfigStatus/name", "", statusConfig, &statusConfig.Name)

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
		check(255, tc.method+"/vs.name", "vs: ", tc.request, &tc.service.Name)
		tc.service.Name = "vs"
		check(255, tc.method+"/vs.parent.name", "vs: parent: ", tc.request, &tc.service.Parent.Name)
	}

	config := &l3bpb.ModuleConfig{Services: &l3bpb.ServiceList{Members: []*l3bpb.ServiceBinding{{Service: &l3bpb.ObjectRef{Name: "vs", Incarnation: identity}, MembershipRevision: []byte("revision")}}}}
	for _, tc := range []struct {
		method  string
		request validator
	}{
		{"CreateModuleConfig", &l3bpb.CreateModuleConfigRequest{Config: config, Permit: identity}},
		{"UpdateModuleConfig", &l3bpb.UpdateModuleConfigRequest{Config: config, ExpectedToken: identity}},
	} {
		config.Services.GetMembers()[0].Service.Name = "vs"
		check(79, tc.method+"/config.name", "config: ", tc.request, &config.Name)
		config.Name = "module"
		check(255, tc.method+"/config.services.members[0].service.name", "config: members[0]: ", tc.request, &config.Services.GetMembers()[0].Service.Name)
	}

	list := &l3bpb.ListVirtualServicesRequest{Parent: &l3bpb.ObjectRef{Incarnation: identity}}
	check(255, "ListVirtualServices/parent.name", "parent: ", list, &list.Parent.Name)
	context := &l3bpb.HealthContext{
		AssignmentId: identity, ActivationId: identity, StreamId: identity,
		ConfigRevision: identity, Seq: 1,
	}
	checks := []*l3bpb.CheckerEvidence{{
		Vs: &l3bpb.ObjectRef{Incarnation: identity}, Real: real, CheckerId: identity, ProbeId: identity,
	}}
	check(255, "SubmitHealthView/checks[0].vs.name", "checks[0]: vs: ",
		&l3bpb.SubmitHealthViewRequest{Context: context, Checks: checks}, &checks[0].Vs.Name,
	)
	check(255, "SubmitHealthDelta/checks[0].vs.name", "checks[0]: vs: ",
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
			vs.Metadata = new(tc.metadata)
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
