package guest_test

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	distributor "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/operators/l3b"
)

// Capture the raw target before the server rounds it to a power of two.
type growthClient struct {
	pb.L3BServiceClient
	requests []*pb.ResizeVirtualServiceSessionsRequest
}

func (m *growthClient) ResizeVirtualServiceSessions(ctx context.Context, request *pb.ResizeVirtualServiceSessionsRequest, options ...grpc.CallOption) (*pb.ResizeVirtualServiceSessionsResponse, error) {
	m.requests = append(m.requests, proto.CloneOf(request))
	return m.L3BServiceClient.ResizeVirtualServiceSessions(ctx, request, options...)
}

// Test_L3B_Traffic verifies that the TLS observer controls eligibility while
// the same UDP session and accepted configuration remain readable.
func Test_L3B_Traffic(t *testing.T) {
	step := os.Getenv("L3B_TRAFFIC")
	if step == "" {
		t.Skip("requires the UDP fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	connection := fixtureConnection(t, "client")
	client := pb.NewL3BServiceClient(connection)
	switch step {
	case "empty-tcp6":
		result, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: "tcp6"})
		require.NoError(t, err)
		require.NoError(t, result.Page.Validate())
		require.True(t, result.Page.Complete)
		require.Empty(t, result.Page.Records)
		t.Log("malformed MSS tail: no TCP6 session")
		return
	case "parents-before", "parents-created", "parents-removed":
		checkOperatorParents(t, ctx, client, step)
		return
	}
	if step == "read-target" {
		checkServingTarget(t, ctx, client)
		return
	}
	if step == "operator-blocked" {
		checkVIPExclusion(t, ctx, client, true)
		return
	}
	if step == "exclude" || step == "lost-rpc" {
		checkRouteOutput(t, ctx, connection, step == "exclude")
		return
	}
	reverse := distributor.NewUnrdupServiceClient(connection)
	if step == "reverse-before" || step == "reverse-after" {
		view, err := reverse.ShowConfig(ctx, &distributor.ShowConfigRequest{Name: "reverse"})
		require.NoError(t, err)
		require.True(t, view.GetObserved().GetAdopted())
		require.Len(t, view.Observed.Budgets, 1)
		bucket := view.Observed.Budgets[0]
		require.True(t, bucket.Available)
		require.NotNil(t, bucket.CreditMilli)
		budget, err := proto.MarshalOptions{Deterministic: true}.Marshal(bucket)
		require.NoError(t, err)
		totals := map[string]uint64{}
		for _, counter := range view.Observed.Counters {
			require.NotEmpty(t, counter.Values)
			totals[counter.Name] += counter.Values[0]
		}
		require.Contains(t, totals, "unrdup_unserved")
		if step == "reverse-before" {
			totals["unrdup_unserved"] += 4
		}
		for _, name := range []string{"unrdup_unserved", "unrdup_owned", "unrdup_not_owned", "unrdup_redistributed", "unrdup_clones_sent"} {
			require.Contains(t, totals, name)
			budget = binary.BigEndian.AppendUint64(budget, totals[name])
		}
		if step == "reverse-before" {
			require.NoError(t, os.WriteFile("/run/excluded-reverse", budget, 0600))
			return
		}
		prior, err := os.ReadFile("/run/excluded-reverse")
		require.NoError(t, err)
		require.Equal(t, prior, budget)
		return
	}
	if step == "fanout" {
		view, err := reverse.ShowConfig(ctx, &distributor.ShowConfigRequest{Name: "reverse"})
		require.NoError(t, err)
		require.True(t, view.GetObserved().GetAdopted())
		require.Len(t, view.Observed.Budgets, 1)
		bucket := view.Observed.Budgets[0]
		require.True(t, bucket.Available && bucket.FanoutReady)
		require.Equal(t, new(uint64(1000)), bucket.CreditMilli)
		totals := map[string]uint64{}
		for _, counter := range view.Observed.Counters {
			totals[counter.Name] += counter.Values[0]
		}
		require.EqualValues(t, 2, totals["unrdup_owned"])
		require.EqualValues(t, 1, totals["unrdup_clone_miss"])
		require.EqualValues(t, 1, totals["unrdup_clones_sent"])
		return
	}
	name, assignment := "l3b-svc", "local"
	if step == "tcp6" || step == "tcp6-refresh" || step == "cold-tcp6" || step == "grow-tcp6" {
		name, assignment = "tcp6", "tcp6"
	}
	if step == "bootstrap" {
		require.Eventually(t, func() bool {
			result, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "l3b_0"})
			return err == nil && result.GetPage().GetComplete()
		}, 20*time.Second, 100*time.Millisecond)
		t.Log("operator created the inventory before pipeline attachment")
		return
	}
	if step == "create" || step == "cold-bound" {
		parent, err := client.GetService(ctx, &pb.GetServiceRequest{Name: name})
		require.NoError(t, err)
		module := &pb.ModuleConfig{Name: "l3b_0", Metadata: new(""), Services: &pb.ServiceList{}, Confirmed: &pb.BindingList{}}
		stored, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: module.Name})
		require.NoError(t, err)
		empty, err := pb.EncodeModuleConfigExport(module)
		require.NoError(t, err)
		for _, member := range []string{name, "tcp6"} {
			result, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: member})
			require.NoError(t, err)
			require.True(t, result.Page.Complete)
			service, slots, states, err := pb.DecodeVirtualServiceExport(result.Page.Chunk)
			require.NoError(t, err)
			require.Equal(t, parent.Page.Accepted.Incarnation, service.Parent.Incarnation)
			require.EqualValues(t, 64, slots)
			require.Len(t, states, 1)
			require.Equal(t, new(true), states[0].AdminEnabled)
			module.Confirmed.Members = append(module.Confirmed.Members, &pb.ObjectRef{Name: member, Incarnation: result.Page.Accepted.Incarnation})
		}
		if step == "cold-bound" {
			module.Services = trafficServices(t, ctx, client)
			bound, err := pb.EncodeModuleConfigExport(module)
			require.NoError(t, err)
			require.Equal(t, bound, stored.Page.Chunk)
			workers, _ := waitModuleAdoption(t, ctx, client, module.Name, stored.Page.Accepted)
			require.NotEmpty(t, workers)
			t.Log("operator admitted both VIPs in authored order")
			return
		}
		require.Equal(t, empty, stored.Page.Chunk)
		ref := module.Confirmed.Members[0]
		projected := &distributor.Service{Vip: commonpb.NewIPAddressV4([4]byte{198, 51, 100, 10}), Ingress: "01:00.0", Incarnation: parent.Page.Accepted.Incarnation, ModuleIncarnation: stored.Page.Accepted.Incarnation,
			Peers: &distributor.AddressList{Members: []*commonpb.IPAddress{commonpb.NewIPAddressV4([4]byte{192, 0, 2, 2})}}, Locals: &distributor.AddressList{Members: []*commonpb.IPAddress{commonpb.NewIPAddressV4([4]byte{10, 0, 0, 100})}}, FanoutRate: 1, FanoutBurst: 2,
			Endpoints: []*distributor.Endpoint{{Protocol: distributor.Protocol_PROTOCOL_UDP, Port: 53, VsIncarnation: ref.Incarnation}}}
		_, err = reverse.UpdateConfig(ctx, &distributor.UpdateConfigRequest{Name: "reverse", Config: &distributor.Config{SourceV4: commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("10.0.0.100/32")), Services: []*distributor.Service{projected}}})
		require.NoError(t, err)
		adoption, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: module.Name})
		require.NoError(t, err)
		require.Equal(t, pb.Adoption_ADOPTION_NOT_APPLICABLE, adoption.GetPage().GetAdoption())
	}
	paired := step == "enable-pair" || step == "remove-pinned"
	readStatus := func() *pb.GetVirtualServiceStatusResponse {
		t.Helper()
		request := &pb.GetVirtualServiceStatusRequest{Name: name}
		reply, err := client.GetVirtualServiceStatus(ctx, request)
		for retries := 2; retries > 0 && errors.Is(err, pb.ErrPublicationChanged); retries-- {
			require.Nil(t, reply)
			reply, err = client.GetVirtualServiceStatus(ctx, request)
		}
		require.NoError(t, err)
		return reply
	}
	read := func() *pb.VsStatusPage {
		t.Helper()
		reply := readStatus()
		count := 1
		if paired {
			count = 2
		}
		require.Len(t, reply.GetPage().GetReals(), count)
		return reply.GetPage()
	}
	if step == "add-real" || step == "readd-real" {
		state := readStatus().Page
		old := state.VsState.HealthActivationId
		address := []byte{192, 0, 2, 3}
		if step == "readd-real" {
			require.Empty(t, state.Reals)
			address = []byte{192, 0, 2, 1}
			previous, err := os.ReadFile("/run/l3b-activation")
			require.NoError(t, err)
			old = previous
		} else {
			require.Len(t, state.Reals, 1)
		}
		view, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		service, _, _, err := pb.DecodeVirtualServiceExport(view.Page.Chunk)
		require.NoError(t, err)
		key := &pb.RealKey{DestinationAddress: address}
		service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: key})
		updated, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: state.AcceptedToken})
		require.NoError(t, err)
		current := readStatus()
		require.Len(t, current.Page.Reals, len(state.Reals)+1)
		require.NotEmpty(t, current.Page.VsState.HealthActivationId)
		require.NotEqual(t, old, current.Page.VsState.HealthActivationId)
		require.False(t, current.Page.Reals[0].GetEffectiveEnabled())
		_, err = client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment), ActivationId: old})
		require.Equal(t, codes.Aborted, status.Code(err))
		if step == "add-real" {
			require.True(t, proto.Equal(state.Reals[0].Real, current.Page.Reals[0].Real))
		}
		require.False(t, current.Page.Reals[len(state.Reals)].GetAdminEnabled())
		added := current.Page.Reals[len(state.Reals)].Real
		require.True(t, proto.Equal(key, added.Key))
		_, err = client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: name, ExpectedToken: updated.Accepted.Token, Targets: []*pb.SetState{{Real: added, Enabled: new(true)}},
		})
		require.NoError(t, err)
		return
	}
	state := read()
	real := state.Reals[0].Real
	if step == "rebind-udp" {
		stored, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "l3b_0"})
		require.NoError(t, err)
		module := &pb.ModuleConfig{Name: "l3b_0", Metadata: new(""), Services: trafficServices(t, ctx, client), ExcludedVips: [][]byte{netip.MustParseAddr("2001:db8:1::10").AsSlice()}}
		require.True(t, state.Reals[0].GetEffectiveEnabled())
		require.NotNil(t, state.Reals[0].DeadlineMs)
		updated, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
			Config:              module,
			ExpectedToken:       stored.Page.Accepted.Token,
			ExpectedPublication: state.VsState.Publication,
			AdmitBeforeMs:       state.Reals[0].DeadlineMs,
		})
		require.NoError(t, err)
		waitModuleAdoption(t, ctx, client, module.Name, updated.Accepted)
		return
	}
	if step == "grow-tcp6" || step == "remove-real" || step == "remove-pinned" {
		request := &pb.ListSessionsRequest{Name: name}
		// A concurrent refresh may refuse the entire page, never a partial row.
		pins := func(count int) *pb.SessionPage {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for {
				result, err := client.ListSessions(ctx, request)
				if err != nil {
					require.Nil(t, result)
					require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
				} else {
					require.NoError(t, result.Page.Validate())
					require.True(t, result.Page.Complete)
					require.LessOrEqual(t, len(result.Page.Records), count)
					if len(result.Page.Records) == count {
						return result.Page
					}
				}
				require.True(t, time.Now().Before(deadline), "waiting for %d rows: %v, %v", count, result, err)
				time.Sleep(20 * time.Millisecond)
			}
		}
		// Adoption alone does not say which workers received the two flows.
		counters := ynpb.NewCountersServiceClient(connection)
		incoming := func() [2]uint64 {
			t.Helper()
			result, err := counters.ByTags(ctx, &ynpb.CountersByTagsRequest{
				Tags: []*ynpb.CounterTag{
					{Key: "kind", Value: "object"},
					{Key: "object_type", Value: "l3b_virtual_service"},
					{Key: "object_name", Value: fmt.Sprintf("vs-%x", sha256.Sum256([]byte(name)))},
				},
				Query: []string{"incoming"},
			})
			require.NoError(t, err)
			require.Len(t, result.Groups, 1)
			require.Len(t, result.Groups[0].Counters, 1)
			instances := result.Groups[0].Counters[0].Instances
			require.Len(t, instances, 2)
			var packets [2]uint64
			for idx, worker := range instances {
				require.Len(t, worker.Values, 2)
				packets[idx] = worker.Values[0]
			}
			return packets
		}
		// Bracket the mutation with live traffic: the RPC itself can finish between sends.
		waitForTraffic := func(baseline [2]uint64) [2]uint64 {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for {
				last := incoming()
				if last[0] > baseline[0] && last[1] > baseline[1] {
					return last
				}
				require.True(t, time.Now().Before(deadline), "waiting for traffic on both workers: baseline=%v last=%v", baseline, last)
				time.Sleep(10 * time.Millisecond)
			}
		}
		if step != "grow-tcp6" {
			for _, member := range state.Reals {
				require.True(t, member.GetEffectiveEnabled())
			}
			// The original UDP key also has a copy in the previous layer.
			before := pins(3)
			for _, row := range before.Records[:2] {
				require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, row.LayerRole)
				require.True(t, proto.Equal(real, row.Real))
			}
			require.Equal(t, pb.LayerRole_LAYER_ROLE_BACK, before.Records[2].LayerRole)
			if !paired {
				data, err := os.ReadFile("/run/l3b-removed")
				require.NoError(t, err)
				var previous pb.SessionPage
				require.NoError(t, proto.Unmarshal(data, &previous))
				require.Equal(t, previous.ChainId, before.ChainId)
				require.True(t, proto.Equal(previous.Records[2], before.Records[2]))
				for idx, row := range before.Records[:2] {
					old := previous.Records[idx]
					require.True(t, proto.Equal(old.Key, row.Key))
					require.Equal(t, old.LayerId, row.LayerId)
					require.Greater(t, old.ExpiresAtMs, before.NowMs)
					require.NotEqual(t, old.Real.Incarnation, row.Real.Incarnation)
				}
				t.Log("both live UDP flows moved to the survivor; back unchanged")
			}
			view, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
			require.NoError(t, err)
			service, _, _, err := pb.DecodeVirtualServiceExport(view.Page.Chunk)
			require.NoError(t, err)
			service.Reals = &pb.RealList{Members: service.Reals.GetMembers()[1:]}
			start := waitForTraffic(incoming())
			updated, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: state.AcceptedToken})
			require.NoError(t, err)
			end := incoming()
			current := readStatus()
			require.Equal(t, updated.Accepted.Token, current.Page.AcceptedToken)
			require.NotEqual(t, state.AcceptedToken, current.Page.AcceptedToken)
			require.Len(t, current.Page.Reals, len(state.Reals)-1)
			if paired {
				require.True(t, proto.Equal(state.Reals[1].Real, current.Page.Reals[0].Real))
				require.False(t, current.Page.Reals[0].GetEffectiveEnabled())
				require.NotEmpty(t, current.Page.VsState.HealthActivationId)
				require.NotEqual(t, state.VsState.HealthActivationId, current.Page.VsState.HealthActivationId)
			} else {
				require.Empty(t, current.Page.VsState.HealthActivationId)
			}
			after := pins(3)
			require.Equal(t, before.ChainId, after.ChainId)
			for idx, row := range after.Records {
				require.True(t, proto.Equal(before.Records[idx].Real, row.Real))
				require.True(t, proto.Equal(before.Records[idx].Key, row.Key))
				require.Equal(t, before.Records[idx].LayerId, row.LayerId)
			}
			last := waitForTraffic(end)
			if paired {
				data, err := proto.Marshal(after)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile("/run/l3b-removed", data, 0600))
			}
			t.Logf("UDP incoming by worker: before=%v after RPC=%v after removal=%v", start, end, last)
			for idx := range start {
				require.GreaterOrEqual(t, end[idx], start[idx], "worker %d counter reset during removal", idx)
			}
			return
		}
		require.EqualValues(t, 64, state.VsState.FrontSlots)
		before := pins(2)
		start := waitForTraffic(incoming())
		grown, err := client.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequest{
			Name: name, ExpectedToken: state.AcceptedToken, NewSlots: new(uint32(128)),
		})
		require.NoError(t, err)
		end := incoming()
		after := pins(4)
		require.NotEqual(t, before.ChainId, after.ChainId)
		for idx, previous := range before.Records {
			back := after.Records[idx+2]
			require.Equal(t, pb.LayerRole_LAYER_ROLE_BACK, back.LayerRole)
			require.Equal(t, previous.LayerId, back.LayerId)
			require.True(t, proto.Equal(previous.Key, back.Key))
			require.True(t, proto.Equal(real, back.Real))
			require.GreaterOrEqual(t, back.ExpiresAtMs, previous.ExpiresAtMs)
			position := slices.IndexFunc(after.Records[:2], func(row *pb.SessionRecord) bool {
				return proto.Equal(row.Key, back.Key)
			})
			require.NotEqual(t, -1, position, "no front copy for %v", back.Key)
			front := after.Records[position]
			require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, front.LayerRole)
			require.NotEqual(t, back.LayerId, front.LayerId)
			require.True(t, proto.Equal(back.Real, front.Real))
			require.GreaterOrEqual(t, front.ExpiresAtMs, back.ExpiresAtMs)
		}
		current := read()
		require.Equal(t, grown.Accepted.Token, current.AcceptedToken)
		require.EqualValues(t, 128, current.VsState.FrontSlots)
		require.EqualValues(t, 64, current.VsState.GetBackSlots())
		adoption, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "l3b_0"})
		require.NoError(t, err)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, adoption.Page.Adoption)
		require.Len(t, adoption.Page.Workers, 2)
		last := waitForTraffic(end)
		t.Logf("TCP6 incoming by worker: before=%v after RPC=%v after copies=%v", start, end, last)
		for idx := range start {
			require.GreaterOrEqual(t, end[idx], start[idx], "worker %d counter reset during growth", idx)
		}
		t.Log("TCP6 growth 64 -> 128: both flows copied under traffic, module adopted by two workers")
		return
	}
	if step == "cold-reset" {
		_, err := client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment), ActivationId: state.VsState.HealthActivationId})
		require.NoError(t, err)
		require.False(t, read().Reals[0].GetEffectiveEnabled())
		return
	}
	if step == "echo" {
		observed, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "l3b_0"})
		require.NoError(t, err)
		require.LessOrEqual(t, proto.Size(observed), 4096)
		require.Len(t, observed.Page.Groups, 4)
		reasons := observed.Page.Groups[1]
		require.Equal(t, []byte("module:reasons"), reasons.SemanticId)
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, reasons.Availability)
		// The UDP probe before Echo runs before the first health view.
		drops := map[string]uint64{}
		for _, value := range reasons.Values {
			if value.GetPackets() != 0 {
				drops[value.Metric] += value.GetPackets()
			}
		}
		// The distributor rejects bad ICMP checksums before L3B.
		require.Equal(t, map[string]uint64{"ring_empty": 1}, drops)
		view, err := reverse.ShowConfig(ctx, &distributor.ShowConfigRequest{Name: "reverse"})
		require.NoError(t, err)
		var badChecksum, malformed uint64
		for _, counter := range view.GetObserved().GetCounters() {
			switch counter.Name {
			case "unrdup_bad_icmp4_checksum":
				badChecksum += counter.Values[0]
			case "unrdup_malformed", "unrdup_unsupported_icmp":
				malformed += counter.Values[0]
			}
		}
		require.EqualValues(t, 1, badChecksum)
		require.Zero(t, malformed)
		echo := observed.Page.Groups[2]
		require.Equal(t, append([]byte("echo:"), 4, 198, 51, 100, 10), echo.SemanticId)
		require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, echo.Availability)
		require.Len(t, echo.Values, 1)
		require.EqualValues(t, 1, echo.Values[0].GetPackets())
		require.False(t, state.Reals[0].GetEffectiveEnabled())
		t.Logf("One Echo reply before admission, one ICMP checksum drop, status %d bytes", proto.Size(observed))
		return
	}
	// WLC can publish a new generation between the VS and module reads.
	confirmedWLC := func() *pb.VsStatusPage {
		t.Helper()
		var observed *pb.VsStatusPage
		require.Eventually(t, func() bool {
			result, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
			if err != nil {
				return false
			}
			observed = result.Page
			wlc := observed.VsState.Wlc
			return wlc.GetApplicable() && wlc.GetFreshness() == pb.WlcFreshness_WLC_FRESHNESS_FRESH && len(wlc.GetConfirmationId()) != 0
		}, 10*time.Second, 50*time.Millisecond)
		return observed
	}
	if step == "wlc" {
		checkTrafficServing(t, ctx, client, state, pb.Scheduler_SCHEDULER_HASH, true)
		adoption, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "l3b_0"})
		require.NoError(t, err)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, adoption.Page.Adoption)
		require.NotEmpty(t, adoption.Page.Workers)
		view, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		service, _, _, err := pb.DecodeVirtualServiceExport(view.Page.Chunk)
		require.NoError(t, err)
		service.Scheduler = pb.Scheduler_SCHEDULER_WLC.Enum()
		for _, member := range service.Reals.GetMembers() {
			member.InitialWeight = nil
		}
		updated, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: state.AcceptedToken})
		require.NoError(t, err)
		observed := confirmedWLC()
		require.Equal(t, updated.Accepted.Token, observed.AcceptedToken)
		require.EqualValues(t, 1, observed.Reals[0].GetSelectorWeight())
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, observed.VsState.Wlc.Adoption)
		require.Equal(t, adoption.Page.Cohort, observed.VsState.Wlc.Cohort)
		checkTrafficServing(t, ctx, client, observed, pb.Scheduler_SCHEDULER_WLC, true)
		require.Len(t, observed.Groups, 2)
		// One UDP datagram and both owned ICMP errors reached the same real.
		require.EqualValues(t, 3, observed.Groups[1].Values[0].GetPackets())
		t.Logf("WLC confirmed by %d workers with one live UDP pin", len(adoption.Page.Workers))
		return
	}
	if step == "enable" {
		require.NoError(t, os.WriteFile("/run/l3b-real-id", real.Incarnation, 0600))
	}
	if step == "resize" {
		require.EqualValues(t, 64, state.VsState.FrontSlots)
		require.Equal(t, new(uint32(1)), state.VsState.FrontOccupiedSlots)
		growth := &growthClient{L3BServiceClient: client}
		skipped, err := l3boperator.AutoGrowOnce(ctx, growth, name, state.Vs.Incarnation, 2)
		require.NoError(t, err)
		require.Nil(t, skipped)
		require.Empty(t, growth.requests)
		grown, err := l3boperator.AutoGrowOnce(ctx, growth, name, state.Vs.Incarnation, 1)
		require.NoError(t, err)
		require.NotNil(t, grown)
		require.Len(t, growth.requests, 1)
		request := growth.requests[0]
		require.Equal(t, name, request.Name)
		require.Equal(t, state.AcceptedToken, request.ExpectedToken)
		require.EqualValues(t, 128, request.GetNewSlots())
		current := read()
		require.Equal(t, grown.Token, current.AcceptedToken)
		require.Equal(t, request.GetNewSlots(), current.VsState.FrontSlots)
		require.Equal(t, new(uint32(0)), current.VsState.FrontOccupiedSlots)
		require.Equal(t, new(uint32(64)), current.VsState.BackSlots)
		skipped, err = l3boperator.AutoGrowOnce(ctx, growth, name, state.Vs.Incarnation, 1)
		require.NoError(t, err)
		require.Nil(t, skipped)
		require.Len(t, growth.requests, 1)
		t.Logf("automatic growth: 1/64 below 2%%, crossed 1%%, requested %d slots, O14 calls=%d", request.GetNewSlots(), len(growth.requests))
		require.NoError(t, os.WriteFile("/run/l3b-activation", state.VsState.HealthActivationId, 0600))
	}
	if step == "create" {
		require.True(t, state.Reals[0].GetAdminEnabled())
		require.False(t, state.Reals[0].GetEffectiveEnabled())
		t.Log("administratively enabled, waiting for checker evidence")
		return
	}
	if step == "tcp6" {
		require.True(t, state.Reals[0].GetAdminEnabled())
	}
	weightUpdate := step == "weight-zero" || step == "weight-up"
	if step == "enable" || step == "enable-pair" || step == "cold-udp" || step == "disable" || assignment == "tcp6" || weightUpdate {
		enable := step != "disable"
		activation := state.GetVsState().GetHealthActivationId()
		require.NotEmpty(t, activation)
		header := &pb.HealthContext{AssignmentId: []byte(assignment), ActivationId: activation, ConfigRevision: []byte("v2"), Seq: 1}
		if enable && !weightUpdate {
			opened, err := client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: header.AssignmentId, ActivationId: activation})
			require.NoError(t, err)
			header.StreamId = opened.GetStreamId()
			if step == "enable" {
				require.NoError(t, os.WriteFile("/run/l3b-stream", header.StreamId, 0600))
			}
		} else {
			stream, err := os.ReadFile("/run/l3b-stream")
			header.StreamId = stream
			require.NoError(t, err)
			header.Seq = 2
			if step == "weight-up" {
				header.Seq++
			}
		}
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		checks := []*pb.CheckerEvidence{{Vs: state.Vs, Real: real, CheckerId: []byte("probe"), ProbeId: []byte(step), ProbeStartedMs: now, ProbeCompletedMs: now, Success: &enable}}
		if assignment == "local" {
			checks[0].QuorumWeight = new(uint32(1))
			if step == "weight-zero" {
				checks[0].QuorumWeight = new(uint32(0))
			}
		}
		if paired {
			_, err = client.SubmitHealthView(ctx, &pb.SubmitHealthViewRequest{Context: header, Checks: checks})
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			second := proto.CloneOf(checks[0])
			second.Real = state.Reals[1].Real
			second.ProbeId = []byte("survivor")
			checks = append(checks, second)
		}
		var outcome *pb.HealthOutcome
		if header.Seq == 1 {
			result, err := client.SubmitHealthView(ctx, &pb.SubmitHealthViewRequest{Context: header, Checks: checks})
			require.NoError(t, err)
			outcome = result.GetOutcome()
		} else {
			result, err := client.SubmitHealthDelta(ctx, &pb.SubmitHealthDeltaRequest{Context: header, Checks: checks})
			require.NoError(t, err)
			outcome = result.GetOutcome()
		}
		after := read()
		require.Equal(t, pb.OutcomeState_OUTCOME_STATE_PUBLISHED, outcome.GetState())
		require.NotEmpty(t, outcome.GetTargetPublication())
		if after.VsState.Wlc.Mode == pb.Scheduler_SCHEDULER_WLC {
			// WLC may have published a sample since the health observation.
			receipt, err := client.GetHealthOutcome(ctx, &pb.GetHealthOutcomeRequest{Context: header})
			require.NoError(t, err)
			require.True(t, proto.Equal(outcome, receipt.Outcome))
			if weightUpdate {
				// Quorum weight changes route eligibility, not the scheduler's input.
				require.NotEmpty(t, state.VsState.Wlc.InputPublication)
				require.Equal(t, state.VsState.Wlc.InputPublication, after.VsState.Wlc.InputPublication)
				require.NotEqual(t, outcome.TargetPublication, after.VsState.Wlc.InputPublication)
			} else {
				require.Equal(t, outcome.TargetPublication, after.VsState.Wlc.InputPublication)
			}
		} else if step != "cold-udp" && step != "cold-tcp6" {
			require.Equal(t, outcome.GetTargetPublication(), after.GetVsState().GetPublication())
		}
		require.Equal(t, state.AcceptedToken, after.AcceptedToken)
		for _, member := range after.Reals {
			require.Equal(t, &enable, member.EffectiveEnabled)
		}
		if weightUpdate {
			require.NotNil(t, after.Reals[0].Quorum)
			require.Equal(t, checks[0].QuorumWeight, after.Reals[0].Quorum.Weight)
			require.True(t, after.Reals[0].GetHealthEligible())
		}
		if step == "disable" {
			confirmed := confirmedWLC()
			require.Equal(t, after.AcceptedToken, confirmed.AcceptedToken)
			require.Equal(t, outcome.TargetPublication, confirmed.VsState.Wlc.InputPublication)
			require.Equal(t, after.VsState.HealthActivationId, confirmed.VsState.HealthActivationId)
			checkTrafficServing(t, ctx, client, confirmed, pb.Scheduler_SCHEDULER_WLC, false)
		}
		t.Logf("TLS checker %s published, VS token preserved", step)
		return
	}
	result, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: name})
	require.NoError(t, err)
	page := result.GetPage()
	require.NoError(t, page.Validate())
	require.True(t, page.GetComplete())
	if step == "empty" {
		require.Empty(t, page.Records)
		return
	}
	if step == "resize" || step == "repin" || step == "both-unchanged" {
		require.EqualValues(t, 128, read().VsState.FrontSlots)
		require.EqualValues(t, 64, read().VsState.GetBackSlots())
		previous, err := os.ReadFile("/run/l3b-pin")
		require.NoError(t, err)
		var back pb.SessionRecord
		require.NoError(t, proto.Unmarshal(previous, &back))
		back.LayerRole = pb.LayerRole_LAYER_ROLE_BACK
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		require.Greater(t, back.ExpiresAtMs, now, "back expired before %s", step)
		t.Logf("%s: back still live for %d ms", step, back.ExpiresAtMs-now)
		if step == "resize" {
			require.Len(t, page.Records, 1)
			require.True(t, proto.Equal(&back, page.Records[0]))
			return
		}
		require.Len(t, page.Records, 2)
		require.True(t, proto.Equal(&back, page.Records[1]))
		front := page.Records[0]
		require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, front.LayerRole)
		require.True(t, proto.Equal(back.Key, front.Key))
		require.True(t, proto.Equal(back.Real, front.Real))
		require.True(t, proto.Equal(real, front.Real))
		require.Greater(t, front.ExpiresAtMs, back.ExpiresAtMs)
		encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(front)
		require.NoError(t, err)
		if step == "repin" {
			require.NoError(t, os.WriteFile("/run/l3b-front", encoded, 0600))
			return
		}
		prior, err := os.ReadFile("/run/l3b-front")
		require.NoError(t, err)
		require.Equal(t, prior, encoded)
		return
	}
	require.Len(t, page.Records, 1)
	row := page.Records[0]
	require.True(t, proto.Equal(real, row.Real))
	require.Equal(t, []byte{10, 0, 0, 1}, row.Key.Client)
	require.Equal(t, []byte{198, 51, 100, 10}, row.Key.Vip)
	require.Equal(t, pb.Transport_TRANSPORT_UDP, row.Key.Protocol)
	require.EqualValues(t, 12345, row.Key.GetClientPort())
	require.EqualValues(t, 53, row.Key.GetVipPort())
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(row)
	require.NoError(t, err)
	if step == "pin" {
		require.NoError(t, os.WriteFile("/run/l3b-pin", data, 0600))
	} else {
		before, err := os.ReadFile("/run/l3b-pin")
		require.NoError(t, err)
		require.Equal(t, before, data)
	}
	t.Logf("UDP pin %s, expiry %d", step, row.GetExpiresAtMs())
}

func trafficServices(t *testing.T, ctx context.Context, c pb.L3BServiceClient) *pb.ServiceList {
	t.Helper()
	r, err := c.GetService(ctx, &pb.GetServiceRequest{Name: "l3b-svc"})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: "l3b-svc", Incarnation: r.Page.Accepted.Incarnation}
	list, err := c.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: ref})
	require.NoError(t, err)
	require.True(t, list.Page.Complete)
	require.Len(t, list.Page.Members, 2)
	return &pb.ServiceList{Members: []*pb.ServiceBinding{{Service: ref, MembershipRevision: list.Page.MembershipRevision}}}
}

func fixtureConnection(t *testing.T, identity string) *grpc.ClientConn {
	t.Helper()
	certificate, err := tls.LoadX509KeyPair("/mnt/config/"+identity+".pem", "/mnt/config/"+identity+".key")
	require.NoError(t, err)
	ca, err := os.ReadFile("/mnt/config/ca.pem")
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(ca))
	connection, err := grpc.NewClient("127.0.0.1:8443", grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}})))
	require.NoError(t, err)
	t.Cleanup(func() {
		if connection.GetState() != connectivity.Shutdown {
			require.NoError(t, connection.Close())
		}
	})
	return connection
}
