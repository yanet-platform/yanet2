package l3bfb_test

import (
	"bytes"
	"math"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v1"
)

// Test_VirtualService_Name verifies that every operation identifies a service
// with the same printable name in the native registry.
func Test_VirtualService_Name(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		problem string
	}{
		{"empty", "", "is required"},
		{"name fits with terminator", strings.Repeat("a", 79), ""},
		{"no room for terminator", strings.Repeat("a", 80), "must be at most 79 bytes"},
		{"limit counts bytes", strings.Repeat("я", 40), "must be at most 79 bytes"},
		{"control character", "vs\n", "must contain only printable bytes"},
		{"terminator", "vs\x00", "must contain only printable bytes"},
		{"delete character", "vs\x7f", "must contain only printable bytes"},
		{"service name", "vs0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &l3bfb.VirtualServiceT{Name: tc.value}
			config := &l3bfb.ModuleConfigT{Name: "test", DestinationFilterRules: []*l3bfb.DestinationFilterRuleT{
				{Service: "first"}, {Service: tc.value},
			}}
			for _, check := range []struct {
				field   string
				request interface{ Validate() error }
			}{
				{"service: name", fbtest.Receive(l3bfb.NewCreateServiceRequest(service))},
				{"service: name", fbtest.Receive(l3bfb.NewUpdateServiceRequest(service))},
				{"name", fbtest.Receive(l3bfb.NewDeleteServiceRequest(tc.value))},
				{"name", fbtest.Receive(l3bfb.NewGetServiceRequest(tc.value))},
				{"config: destination_filter_rules[1]: service", fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(config))},
				{"service", fbtest.Receive(l3bfb.NewListSessionsRequest(tc.value, 0, 0))},
				{"service", fbtest.Receive(l3bfb.NewUpdateRealServerStateRequest(tc.value, 0, false))},
				{"service", fbtest.Receive(l3bfb.NewUpdateRealServerWeightRequest(tc.value, 0, 1))},
			} {
				err := check.request.Validate()
				if tc.problem == "" {
					require.NoError(t, err, "%T", check.request)
				} else {
					require.EqualError(t, err, check.field+" "+tc.problem, "%T", check.request)
				}
			}
		})
	}
}

// Test_Requests_RequiredFields verifies that a module needs a name even
// when it has no destination rules and missing inputs report their path.
func Test_Requests_RequiredFields(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request interface{ Validate() error }
		message string
	}{
		{"missing service on create", fbtest.Receive(l3bfb.NewCreateServiceRequest(nil)), "service is required"},
		{"missing service on update", fbtest.Receive(l3bfb.NewUpdateServiceRequest(nil)), "service is required"},
		{"nil create", (*l3bfb.CreateServiceRequest)(nil), "service is required"},
		{"nil update", (*l3bfb.UpdateServiceRequest)(nil), "service is required"},
		{"nil delete", (*l3bfb.DeleteServiceRequest)(nil), "name is required"},
		{"nil get", (*l3bfb.GetServiceRequest)(nil), "name is required"},
		{"nil config", (*l3bfb.UpdateModuleConfigRequest)(nil), "config is required"},
		{"nil list sessions", (*l3bfb.ListSessionsRequest)(nil), "service is required"},
		{"nil state", (*l3bfb.UpdateRealServerStateRequest)(nil), "service is required"},
		{"nil weight", (*l3bfb.UpdateRealServerWeightRequest)(nil), "service is required"},
		{"missing config", fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(nil)), "config is required"},
		{"missing config name", fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(&l3bfb.ModuleConfigT{})), "config: name is required"},
		{"named config without rules", fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(&l3bfb.ModuleConfigT{Name: "l3b0"})), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.message == "" {
				require.NoError(t, tc.request.Validate())
			} else {
				require.EqualError(t, tc.request.Validate(), tc.message)
			}
		})
	}
}

// Test_FilterRules_IncompleteVectors verifies that a missing inline network
// or range rejects the entire request before the handler reads any rules.
func Test_FilterRules_IncompleteVectors(t *testing.T) {
	net4 := []*commonfb.IPv4NetworkT{commonfb.NewIPv4Network(xnetip.MustParseNetwork4("192.0.2.0/24"))}
	net6 := []*commonfb.IPv6NetworkT{commonfb.NewIPv6Network(xnetip.MustParseNetwork6("2001:db8::/64"))}
	create := fbtest.Receive(l3bfb.NewCreateServiceRequest(&l3bfb.VirtualServiceT{
		Name: "vs0",
		SourceFilterRules: []*l3bfb.SourceFilterRuleT{{
			Net4s: net4, Net6s: net6, PortRanges: []*filterfb.PortRangeT{{From: 80, To: 443}},
		}},
	}))
	config := fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(&l3bfb.ModuleConfigT{
		Name: "l3b0",
		DestinationFilterRules: []*l3bfb.DestinationFilterRuleT{{
			Net4s: net4, Net6s: net6, ProtoRanges: []*filterfb.ProtoRangeT{{From: 6 << 8, To: 6<<8 | 255}}, Service: "vs0",
		}},
	}))
	require.NoError(t, create.Validate())
	require.NoError(t, config.Validate())

	// Each vector has one inline element. Only its preceding length changes.
	check := func(element flatbuffers.Table, verify func([]byte) bool) {
		t.Helper()
		data := bytes.Clone(element.Bytes)
		flatbuffers.WriteUint32(data[element.Pos-flatbuffers.SizeUOffsetT:], math.MaxUint32)
		require.False(t, verify(data))
	}
	var net4Entry commonfb.IPv4Network
	var net6Entry commonfb.IPv6Network
	var source l3bfb.SourceFilterRule
	var port filterfb.PortRange
	require.True(t, create.Service(nil).SourceFilterRules(&source, 0))
	require.True(t, source.Net4s(&net4Entry, 0))
	require.True(t, source.Net6s(&net6Entry, 0))
	require.True(t, source.PortRanges(&port, 0))
	check(net4Entry.Table(), l3bfb.VerifyCreateServiceRequest)
	check(net6Entry.Table(), l3bfb.VerifyCreateServiceRequest)
	check(port.Table(), l3bfb.VerifyCreateServiceRequest)

	var destination l3bfb.DestinationFilterRule
	var protocol filterfb.ProtoRange
	require.True(t, config.Config(nil).DestinationFilterRules(&destination, 0))
	require.True(t, destination.Net4s(&net4Entry, 0))
	require.True(t, destination.Net6s(&net6Entry, 0))
	require.True(t, destination.ProtoRanges(&protocol, 0))
	check(net4Entry.Table(), l3bfb.VerifyUpdateModuleConfigRequest)
	check(net6Entry.Table(), l3bfb.VerifyUpdateModuleConfigRequest)
	check(protocol.Table(), l3bfb.VerifyUpdateModuleConfigRequest)
}

// Test_CreateServiceRequest_SessionCapacity verifies that only creation
// bounds the requested size and validation preserves the supplied value.
func Test_CreateServiceRequest_SessionCapacity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		size  uint32
		valid bool
	}{
		{"zero selects default", 0, true},
		{"minimum positive rounds natively", 1, true},
		{"minimum native size", 16, true},
		{"non power of two", 1000, true},
		{"maximum admitted input", 1073741824, true},
		{"above maximum", 1073741825, false},
		{"maximum uint32", math.MaxUint32, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &l3bfb.VirtualServiceT{Name: "vs0", SessionIndexSize: tc.size}
			create := fbtest.Receive(l3bfb.NewCreateServiceRequest(service))
			if tc.valid {
				require.NoError(t, create.Validate())
			} else {
				require.Error(t, create.Validate())
			}
			require.Equal(t, tc.size, create.Service(nil).SessionIndexSize())
			require.NoError(t, fbtest.Receive(l3bfb.NewUpdateServiceRequest(service)).Validate())
		})
	}
}

// Test_UpdateRealServerWeightRequest_Validate verifies that weight updates
// accept zero and the scheduler limit but reject larger values.
func Test_UpdateRealServerWeightRequest_Validate(t *testing.T) {
	for _, weight := range []uint32{0, 1, 1000} {
		require.NoError(t, fbtest.Receive(l3bfb.NewUpdateRealServerWeightRequest("vs0", 0, weight)).Validate())
	}
	request := fbtest.Receive(l3bfb.NewUpdateRealServerWeightRequest("vs0", 0, 1001))
	require.EqualError(t, request.Validate(), "weight 1001 must be in range 0..1000")
}
