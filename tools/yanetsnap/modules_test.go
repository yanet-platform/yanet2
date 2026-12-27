package yanetsnap_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	operatorpb "github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// Test_WriteRequest_CopiesWhatTheReadHolds verifies that a write carries
// every member its read returned and the name of the object, so what the
// dataplane compiles is what the gateway was captured holding.
func Test_WriteRequest_CopiesWhatTheReadHolds(t *testing.T) {
	prefix, err := commonpb.NewIPPrefixFromPrefix(netip.MustParsePrefix("192.0.2.0/24"))
	require.NoError(t, err)
	response := &operatorpb.LookupRouteResponse{Prefix: prefix}
	request, err := yanetsnap.WriteRequest(response, &operatorpb.InsertRouteRequest{}, "name", "main")
	require.NoError(t, err)
	expected := &operatorpb.InsertRouteRequest{Name: "main", Prefix: prefix}
	require.True(t, proto.Equal(expected, request))
}

// Test_WriteRequest_RefusesAFieldOfAnotherShape verifies that a field the
// read and the write shape differently refuses the replay: copied, it
// would publish something else than what was captured, and left out, the
// target would keep its own value of it.
func Test_WriteRequest_RefusesAFieldOfAnotherShape(t *testing.T) {
	cases := []struct {
		name      string
		response  proto.Message
		request   proto.Message
		wantError string
	}{
		{
			name:     "message of another type",
			response: &commonpb.IPv4Network{},
			request:  &commonpb.IPv6Network{},
			wantError: "the read returns addr as message common.commonpb.v1.IPv4Address " +
				"and the write takes message common.commonpb.v1.IPv6Address",
		},
		{
			name:     "enum of another type",
			response: &filterpb.Fragment{},
			request:  &l3bpb.PrepareCreateRequest{},
			wantError: "the read returns kind as enum common.filterpb.v1.FragmentKind " +
				"and the write takes enum modules.l3b.controlplane.l3bpb.v2.Kind",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := yanetsnap.WriteRequest(tc.response, tc.request, "", "")
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

// Test_WriteRequest_RefusesANameFieldTheWriteLacks verifies that a write
// with no field to bind the name of the object to is refused, instead of
// being sent unnamed.
func Test_WriteRequest_RefusesANameFieldTheWriteLacks(t *testing.T) {
	_, err := yanetsnap.WriteRequest(
		&commonpb.IPv4Address{},
		&commonpb.IPv4Address{},
		"name",
		"port0",
	)
	require.ErrorContains(t, err, `the write has no "name" field to bind the name to`)
}
