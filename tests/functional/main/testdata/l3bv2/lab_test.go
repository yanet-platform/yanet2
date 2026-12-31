package guest_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	fb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// Test_Lab_RPC gives the Python lab probes the guest's typed FlatBuffers client.
func Test_Lab_RPC(t *testing.T) {
	method := os.Getenv("L3B_LAB_METHOD")
	if method == "" {
		t.Skip("requires a lab request")
	}
	owner := os.Getenv("L3B_LAB_OWNER")
	require.Contains(t, []string{"l3b-operator", "checker", "acl-operator"}, owner)
	client := fb.NewL3bServiceClient(connect(t, "/run/l3b/", "127.0.0.1:9443", owner))
	switch method {
	case "GetVirtualServiceStatus":
		labCall(t, client.GetVirtualServiceStatus, new(fb.GetVirtualServiceStatusRequestT))
	case "ListRealServerStates":
		labCall(t, client.ListRealServerStates, new(fb.ListRealServerStatesRequestT))
	case "BatchUpdateRealServerState":
		labCall(t, client.BatchUpdateRealServerState, new(fb.BatchUpdateRealServerStateRequestT))
	case "PrepareCreate":
		labCall(t, client.PrepareCreate, new(fb.PrepareCreateRequestT))
	case "CreateService":
		labCall(t, client.CreateService, new(fb.CreateServiceRequestT))
	case "BatchGetServicePolicies":
		labCall(t, client.BatchGetServicePolicies, new(fb.BatchGetServicePoliciesRequestT))
	case "ApplyServicePolicy":
		labCall(t, client.ApplyServicePolicy, new(fb.ApplyServicePolicyRequestT))
	case "ListSessions":
		labCall(t, client.ListSessions, new(fb.ListSessionsRequestT))
	default:
		t.Fatalf("unexpected lab method %q", method)
	}
}

func labCall[Q, R any, V interface{ UnPack() *R }](t *testing.T, method func(context.Context, *xgrpc.FlatBuffer[Q], ...grpc.CallOption) (V, error), request fb.Packable) {
	t.Helper()
	decoder := json.NewDecoder(os.Stdin)
	decoder.DisallowUnknownFields()
	require.NoError(t, decoder.Decode(request))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	response, err := fb.Call(ctx, method, request)
	require.NoError(t, err)
	require.NoError(t, json.NewEncoder(os.Stdout).Encode(response))
}
