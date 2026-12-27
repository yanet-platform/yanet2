package l3bfb_test

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v1"
)

// Test_VirtualService_Name verifies that every operation identifies a service
// with the same printable name in the native registry.
func Test_VirtualService_Name(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		valid bool
	}{
		{"empty", "", false},
		{"name fits with terminator", strings.Repeat("a", 79), true},
		{"no room for terminator", strings.Repeat("a", 80), false},
		{"limit counts bytes", strings.Repeat("я", 40), false},
		{"control character", "vs\n", false},
		{"terminator", "vs\x00", false},
		{"delete character", "vs\x7f", false},
		{"service name", "vs0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &l3bfb.VirtualServiceT{Name: tc.value}
			config := &l3bfb.ModuleConfigT{Name: "test", DestinationFilterRules: []*l3bfb.DestinationFilterRuleT{
				{Service: "first"}, {Service: tc.value},
			}}
			for _, request := range []interface{ Validate() error }{
				fbtest.Receive(l3bfb.NewCreateServiceRequest(service)),
				fbtest.Receive(l3bfb.NewUpdateServiceRequest(service)),
				fbtest.Receive(l3bfb.NewDeleteServiceRequest(tc.value)),
				fbtest.Receive(l3bfb.NewGetServiceRequest(tc.value)),
				fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(config)),
				fbtest.Receive(l3bfb.NewListSessionsRequest(tc.value, 0, 0)),
				fbtest.Receive(l3bfb.NewUpdateRealServerStateRequest(tc.value, 0, false)),
				fbtest.Receive(l3bfb.NewUpdateRealServerWeightRequest(tc.value, 0, 1)),
			} {
				if tc.valid {
					require.NoError(t, request.Validate(), "%T", request)
				} else {
					require.Error(t, request.Validate(), "%T", request)
				}
			}
		})
	}
}

// Test_Requests_RequiredFields verifies that a missing nested table or name
// reports its field path before publication.
func Test_Requests_RequiredFields(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request interface{ Validate() error }
		message string
	}{
		{"missing service on create", fbtest.Receive(l3bfb.NewCreateServiceRequest(nil)), "service is required"},
		{"missing service on update", fbtest.Receive(l3bfb.NewUpdateServiceRequest(nil)), "service is required"},
		{"missing service name", fbtest.Receive(l3bfb.NewCreateServiceRequest(&l3bfb.VirtualServiceT{})), "service: name is required"},
		{"missing config", fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(nil)), "config is required"},
		{"missing config name", fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(&l3bfb.ModuleConfigT{})), "config: name is required"},
		{
			"missing service in second destination",
			fbtest.Receive(l3bfb.NewUpdateModuleConfigRequest(&l3bfb.ModuleConfigT{
				Name: "module", DestinationFilterRules: []*l3bfb.DestinationFilterRuleT{{Service: "vs0"}, {}},
			})),
			"config: destination_filter_rules[1]: service is required",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.EqualError(t, tc.request.Validate(), tc.message)
		})
	}
}

// Test_CreateServiceRequest_SessionCapacity verifies that only creation
// allocates a session table and bounds its initial size.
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

// Test_UpdateRealServerWeightRequest_Validate verifies that the scheduler
// accepts zero and its largest weight but rejects larger values.
func Test_UpdateRealServerWeightRequest_Validate(t *testing.T) {
	for _, weight := range []uint32{0, 1, 1000} {
		require.NoError(t, fbtest.Receive(l3bfb.NewUpdateRealServerWeightRequest("vs0", 0, weight)).Validate())
	}
	require.Error(t, fbtest.Receive(l3bfb.NewUpdateRealServerWeightRequest("vs0", 0, 1001)).Validate())
}
