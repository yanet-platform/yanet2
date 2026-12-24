//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
	"fmt"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_StatusBudget checks that small pages retain whole counter
// groups and cover every real, VIP and idle worker exactly once.
func Test_L3BModule_StatusBudget(t *testing.T) {
	for _, tc := range []struct {
		name         string
		steps, limit uint32
	}{
		{"bytes", 100, 100},
		{"limit", 100, 1},
		{"steps", 1, 100},
	} {
		t.Run(tc.name, func(t *testing.T) { checkStatusBudget(t, tc.steps, tc.limit) })
	}
}

func checkStatusBudget(t *testing.T, steps, limit uint32) {
	t.Helper()
	const budget, count, workers = 4096, 32, 2
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplaneWorkers(t, workers)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryRequirements = xcfg.MustNonZero(32 * datasize.MB)
	config.Policy.ReadMaxResponseBytes = new(uint32(budget))
	config.Policy.ListMaxScanSteps = &steps
	connection, _ := startConfiguredGateway(t, config, dataplane)
	client := pb.NewL3BServiceClient(connection)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	name := strings.Repeat("p", 255)
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: name, Permit: permit(pb.Kind_KIND_SERVICE, name)})
	require.NoError(t, err)
	_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
	require.NoError(t, err)
	group := &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}
	bindings := &pb.BindingList{}
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	var target *pb.VirtualService
	var token []byte
	for idx := range count {
		service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
		require.NoError(t, err)
		service.Name = fmt.Sprintf("service%03d", idx)
		service.Parent = group
		service.Key.Vip = []byte{198, 51, 100, byte(idx + 1)}
		service.MaxSessionSlots = new(uint32(128))
		if idx == 0 {
			service.Name = strings.Repeat("a", 255)
			for address := 2; address < count; address++ {
				service.Reals = pb.NewRealList(append(service.Reals.Items(), &pb.Real{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, byte(address)}}}))
			}
			target = service
		}
		created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
			Vs:                  service,
			Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
			InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		if idx == 0 {
			token = created.Accepted.Token
		}
		bindings.Members = append(bindings.Members, &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation})
	}
	module, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Services: checkedService(t, client, group, bindings.Members...)},
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	checkPage := func(t *testing.T, response proto.Message, end *pb.PageEnd, publication []byte, groups []*pb.CounterGroup) {
		t.Helper()
		require.LessOrEqual(t, proto.Size(response), budget)
		require.NotNil(t, end)
		require.Equal(t, end.Complete, len(end.NextCursor) == 0)
		require.LessOrEqual(t, len(end.NextCursor), 1024)
		require.NotEmpty(t, publication)
		for _, counters := range groups {
			require.Equal(t, publication, counters.Provenance)
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, counters.Availability)
			require.NotEmpty(t, counters.AccumulationId)
			require.NotEmpty(t, counters.Values)
			for _, value := range counters.Values {
				require.Equal(t, new(uint64(0)), value.Packets)
				require.Equal(t, new(uint64(0)), value.Bytes)
			}
		}
	}
	t.Run("virtual", func(t *testing.T) {
		// The accepted state uses canonical key order, independent of author order.
		snapshot, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: target.Name})
		require.NoError(t, err)
		require.True(t, snapshot.Page.Complete)
		_, _, states, err := pb.DecodeVirtualServiceExport(snapshot.Page.Chunk)
		require.NoError(t, err)
		require.Len(t, states, count)
		request := &pb.GetVirtualServiceStatusRequest{Name: target.Name, Limit: limit}
		seen, pages, largest := 0, 0, 0
		for {
			response, err := client.GetVirtualServiceStatus(ctx, request)
			require.NoError(t, err)
			page := response.Page
			publication := page.GetVsState().GetPublication()
			checkPage(t, response, page.End, publication, page.Groups)
			require.True(t, proto.Equal(group, page.Parent))
			require.True(t, proto.Equal(bindings.Members[0], page.Vs))
			require.Equal(t, token, page.AcceptedToken)
			groups := page.Groups
			if pages == 0 {
				require.NotEmpty(t, groups)
				require.Equal(t, "vs", string(groups[0].SemanticId))
				groups = groups[1:]
			}
			require.NotEmpty(t, page.Reals)
			require.LessOrEqual(t, len(page.Reals), int(min(limit, steps)))
			require.Len(t, groups, len(page.Reals))
			for idx, row := range page.Reals {
				require.Less(t, seen, count)
				require.True(t, proto.Equal(states[seen].Real, row.Real))
				require.Equal(t, publication, row.Publication)
				require.NotEmpty(t, row.Real.Incarnation)
				require.True(t, bytes.HasSuffix(groups[idx].SemanticId, row.Real.Incarnation))
				require.Len(t, groups[idx].Values, 15)
				require.Equal(t, "forwarded", groups[idx].Values[0].Metric)
				seen++
			}
			pages++
			largest = max(largest, proto.Size(response))
			if page.End.Complete {
				break
			}
			require.NotEqual(t, request.Cursor, page.End.NextCursor)
			request.Cursor = page.End.NextCursor
		}
		require.Equal(t, count, seen)
		require.Greater(t, pages, 1)
		t.Logf("real rows=%d pages=%d max bytes=%d", seen, pages, largest)
	})
	t.Run("module", func(t *testing.T) {
		request := &pb.GetModuleConfigStatusRequest{Name: "test", Limit: limit}
		participants := map[string]bool{}
		var cohort []byte
		seen, pages, largest := 0, 0, 0
		for {
			response, err := client.GetModuleConfigStatus(ctx, request)
			require.NoError(t, err)
			page := response.Page
			checkPage(t, response, page.End, page.TargetPublication, page.Groups)
			require.Equal(t, module.Accepted.Incarnation, page.Object.Incarnation)
			require.Equal(t, module.Accepted.Token, page.AcceptedToken)
			require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.Adoption)
			groups := page.Groups
			if pages == 0 {
				cohort = page.Cohort
				require.NotEmpty(t, cohort)
				require.GreaterOrEqual(t, len(groups), 2)
				require.Equal(t, "module", string(groups[0].SemanticId))
				require.Equal(t, "module:reasons", string(groups[1].SemanticId))
				groups = groups[2:]
			}
			require.Equal(t, cohort, page.Cohort)
			for _, worker := range page.Workers {
				require.Equal(t, page.TargetPublication, worker.Publication)
				require.Equal(t, page.Adoption, worker.Adoption)
				require.NotEmpty(t, worker.WorkerId)
				require.False(t, participants[string(worker.WorkerId)])
				participants[string(worker.WorkerId)] = true
			}
			positions := max(len(groups), len(page.Workers))
			require.Positive(t, positions)
			require.LessOrEqual(t, positions, int(min(limit, steps)))
			for _, echo := range groups {
				seen++
				require.LessOrEqual(t, seen, count)
				require.Equal(t, append([]byte("echo:"), 4, 198, 51, 100, byte(seen)), echo.SemanticId)
				require.Len(t, echo.Values, 1)
				require.Equal(t, "replied", echo.Values[0].Metric)
			}
			pages++
			largest = max(largest, proto.Size(response))
			if page.End.Complete {
				break
			}
			require.NotEqual(t, request.Cursor, page.End.NextCursor)
			request.Cursor = page.End.NextCursor
		}
		require.Len(t, participants, workers)
		require.Equal(t, count, seen)
		require.Greater(t, pages, 1)
		t.Logf("Echo groups=%d workers=%d pages=%d max bytes=%d", seen, len(participants), pages, largest)
	})
}
