//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"path/filepath"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_StatusCellBudget verifies that deferred groups and both
// workers survive pagination when the first Echo group hits a page boundary.
func Test_L3BModule_StatusCellBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		budget uint32
	}{
		{"102 pairs defer first Echo", 102},
		{"101 pairs defer reasons", 101},
		{"2 pairs fit only Echo", 2},
	} {
		t.Run(tc.name, func(t *testing.T) { checkStatusCellBudget(t, tc.budget) })
	}
}

// checkStatusCellBudget uses one path, one VIP and two active workers.
func checkStatusCellBudget(t *testing.T, budget uint32) {
	t.Helper()
	ctx := t.Context()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplaneWorkers(t, 2)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryRequirements = xcfg.MustNonZero(32 * datasize.MB)
	config.Policy.StatusMaxCounterCells = &budget
	connection, _ := startConfiguredGateway(t, config, dataplane)
	client := pb.NewL3BServiceClient(connection)
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(128))
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	reference := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	module, err := client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Services: checkedService(t, client, service.Parent, reference)},
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	echo := nativeFrame(t, false, layers.IPProtocolICMPv4, "10.0.0.1", "192.0.2.20", 0, 0)
	miss := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.21", 12345, 80)
	for worker := range 2 {
		result, err := dataplane.Round(worker, 0, echo)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		require.Len(t, result.Output[0], len(echo))
		require.Zero(t, result.Output[0][34])
	}
	result, err := dataplane.Round(1, 0, miss)
	require.NoError(t, err)
	require.Equal(t, [][]byte{miss}, result.Drop)
	require.Empty(t, result.Output)

	// Each metric costs two pairs, including the zero-valued reasons.
	semantics := []string{"module", "module:reasons", string(append([]byte("echo:"), 4, 192, 0, 2, 20))}
	widths := []int{3, 48, 1}
	replies, dropped := uint64(2*len(echo)), uint64(len(miss))
	want := map[string][2]uint64{
		"rx":       {3, replies + dropped},
		"tx":       {2, replies},
		"drop":     {1, dropped},
		"no_match": {1, dropped},
		"replied":  {2, replies},
	}
	var publication, cohort []byte
	for _, limit := range []uint32{100, 1} {
		request := &pb.GetModuleConfigStatusRequest{Name: "test", Limit: limit}
		workers := map[string]bool{}
		cursors := map[string]bool{}
		seen := 0
		for {
			require.False(t, cursors[string(request.Cursor)], "repeated cursor")
			cursors[string(request.Cursor)] = true
			response, err := client.GetModuleConfigStatus(ctx, request)
			require.NoError(t, err)
			page := response.Page
			require.Equal(t, module.Accepted.Token, page.AcceptedToken)
			require.Equal(t, module.Accepted.Incarnation, page.Object.Incarnation)
			require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, page.Adoption)
			if publication == nil {
				publication, cohort = page.TargetPublication, page.Cohort
				require.NotEmpty(t, publication)
				require.NotEmpty(t, cohort)
			}
			require.Equal(t, publication, page.TargetPublication)
			require.Equal(t, cohort, page.Cohort)
			require.Positive(t, len(page.Workers)+len(page.Groups))
			require.LessOrEqual(t, len(page.Workers), int(limit))
			for _, worker := range page.Workers {
				require.NotEmpty(t, worker.WorkerId)
				require.Equal(t, page.Adoption, worker.Adoption)
				require.Equal(t, publication, worker.Publication)
				require.False(t, workers[string(worker.WorkerId)], "duplicate worker")
				workers[string(worker.WorkerId)] = true
			}
			require.LessOrEqual(t, len(workers), 2)
			if len(request.Cursor) == 0 && limit == 100 {
				switch budget {
				case 102:
					require.Len(t, page.Groups, 2)
				case 101:
					require.Len(t, page.Groups, 1)
				}
			}
			used := 0
			for _, group := range page.Groups {
				require.Less(t, seen, len(semantics))
				idx := seen
				seen++
				require.Equal(t, semantics[idx], string(group.SemanticId))
				require.Equal(t, publication, group.Provenance)
				if budget == 2 && idx < 2 {
					require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
					require.Empty(t, group.Values)
					require.Empty(t, group.AccumulationId)
					continue
				}
				require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
				require.NotEmpty(t, group.AccumulationId)
				require.Len(t, group.Values, widths[idx])
				used += 2 * widths[idx]
				metrics := map[string]bool{}
				for _, value := range group.Values {
					require.False(t, metrics[value.Metric], value.Metric)
					metrics[value.Metric] = true
					pair := want[value.Metric]
					require.Equal(t, &pair[0], value.Packets, value.Metric)
					require.Equal(t, &pair[1], value.Bytes, value.Metric)
				}
				for _, metric := range [][]string{{"rx", "tx", "drop"}, {"no_match", "policy_denied"}, {"replied"}}[idx] {
					require.Contains(t, metrics, metric)
				}
			}
			require.LessOrEqual(t, used, int(budget))
			require.NotNil(t, page.End)
			require.Equal(t, page.End.Complete, len(page.End.NextCursor) == 0)
			if page.End.Complete {
				break
			}
			require.LessOrEqual(t, len(page.End.NextCursor), 1024)
			request.Cursor = page.End.NextCursor
		}
		require.Equal(t, len(semantics), seen)
		require.Len(t, workers, 2)
	}
}
