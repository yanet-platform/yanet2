package guest_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	distributor "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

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
	client := pb.NewL3bServiceClient(connection)
	switch step {
	case "empty-tcp6":
		result, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: "tcp6"})
		require.NoError(t, err)
		require.NoError(t, result.Page.Validate())
		require.True(t, result.Page.Complete)
		require.Empty(t, result.Page.Records)
		t.Log("malformed MSS tail: no TCP6 session")
		return
	}
	reverse := distributor.NewUnrdupServiceClient(connection)
	if step == "reverse-before" || step == "reverse-after" {
		reply, err := reverse.ShowConfig(ctx, distributor.NewShowConfigRequest("reverse", false))
		require.NoError(t, err)
		view := reply.UnPack()
		require.NotNil(t, view.Observed)
		require.True(t, view.Observed.Adopted)
		require.Len(t, view.Observed.Budgets, 1)
		bucket := view.Observed.Budgets[0]
		require.True(t, bucket.Available)
		require.NotNil(t, bucket.CreditMilli)
		builder := flatbuffers.NewBuilder(128)
		builder.Finish(bucket.Pack(builder))
		budget := builder.FinishedBytes()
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
		reply, err := reverse.ShowConfig(ctx, distributor.NewShowConfigRequest("reverse", false))
		require.NoError(t, err)
		view := reply.UnPack()
		require.NotNil(t, view.Observed)
		require.True(t, view.Observed.Adopted)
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
	name := "l3b-svc"
	if step == "tcp6" || step == "tcp6-refresh" || step == "cold-tcp6" || step == "grow-tcp6" {
		name = "tcp6"
	}
	if step == "create" {
		createInventory(t, ctx, client)
	}
	if step == "create" || step == "cold-bound" {
		parent, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: name})
		require.NoError(t, err)
		module := &pb.ModuleConfigT{Name: "l3b_0", Metadata: "", Services: &pb.ServiceListT{}, Confirmed: &pb.BindingListT{}}
		stored, err := pb.Call(ctx, client.GetModuleConfig, &pb.GetModuleConfigRequestT{Name: module.Name})
		require.NoError(t, err)
		empty, err := pb.EncodeModuleConfigExport(module)
		require.NoError(t, err)
		for _, member := range []string{name, "tcp6"} {
			result, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: member})
			require.NoError(t, err)
			require.True(t, result.Page.Complete)
			service, slots, states, err := pb.DecodeVirtualState(result.Page.Chunk)
			require.NoError(t, err)
			require.Equal(t, parent.Page.Accepted.Incarnation, service.Parent.Incarnation)
			require.EqualValues(t, 64, slots)
			require.Len(t, states, 1)
			require.Equal(t, new(true), states[0].AdminEnabled)
			module.Confirmed.Members = append(module.Confirmed.Members, &pb.ObjectRefT{Name: member, Incarnation: result.Page.Accepted.Incarnation})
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
		projected := &distributor.ServiceT{Vip: commonfb.NewIPAddressFromAddr(netip.AddrFrom4([4]byte{198, 51, 100, 10})), Ingress: "01:00.0", ModuleIncarnation: stored.Page.Accepted.Incarnation,
			Peers: []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(netip.AddrFrom4([4]byte{192, 0, 2, 2}))}, Locals: []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(netip.AddrFrom4([4]byte{10, 0, 0, 100}))}, FanoutRate: 1, FanoutBurst: 2,
			Endpoints: []*distributor.EndpointT{{Protocol: distributor.ProtocolPROTOCOL_UDP, Port: 53, VsIncarnation: ref.Incarnation}}}
		_, err = reverse.UpdateConfig(ctx, distributor.NewUpdateConfigRequest("reverse", &distributor.ConfigT{SourceV4: commonfb.NewIPv4Network(xnetip.MustParseNetwork4("10.0.0.100/32")), Services: []*distributor.ServiceT{projected}}, nil))
		require.NoError(t, err)
		adoption, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: module.Name})
		require.NoError(t, err)
		require.Equal(t, pb.AdoptionNotApplicable, adoption.Page.Adoption)
	}
	paired := step == "enable-pair" || step == "remove-pinned"
	// A continuation pins the accepted version, but can observe a newer publication.
	fetchStatus := func() (*pb.GetVirtualServiceStatusResponseT, error) {
		request := &pb.GetVirtualServiceStatusRequestT{Name: name, Limit: 1}
		var result *pb.GetVirtualServiceStatusResponseT
		for range 3 {
			reply, err := pb.Call(ctx, client.GetVirtualServiceStatus, request)
			if err != nil {
				return reply, err
			}
			page := reply.Page
			if page == nil || page.Vs == nil || page.Vs.Name != name || page.VsState == nil || page.End == nil {
				return nil, errors.New("invalid virtual service status page")
			}
			if result == nil {
				result = reply
				request.Incarnation = page.Vs.Incarnation
			} else {
				first := result.Page
				if !pb.Equal(first.Vs, page.Vs) || !pb.Equal(first.Parent, page.Parent) ||
					!slices.Equal(first.AcceptedToken, page.AcceptedToken) {
					return nil, errors.New("virtual service changed between status pages")
				}
				if !slices.Equal(first.VsState.Publication, page.VsState.Publication) {
					return nil, pb.ErrPublicationChanged
				}
				first.Reals = append(first.Reals, page.Reals...)
				first.Groups = append(first.Groups, page.Groups...)
				first.End = page.End
			}
			next := page.End.NextCursor
			if page.End.Complete != (len(next) == 0) || !page.End.Complete && slices.Equal(request.Cursor, next) {
				return nil, errors.New("invalid virtual service status cursor")
			}
			if page.End.Complete {
				return result, nil
			}
			request.Cursor = next
		}
		return nil, errors.New("status exceeds one service page and two real pages")
	}
	readStatus := func() *pb.GetVirtualServiceStatusResponseT {
		t.Helper()
		reply, err := fetchStatus()
		for retries := 2; retries > 0 && errors.Is(err, pb.ErrPublicationChanged); retries-- {
			require.Nil(t, reply)
			reply, err = fetchStatus()
		}
		require.NoError(t, err)
		return reply
	}
	read := func() *pb.VsStatusPageT {
		t.Helper()
		reply := readStatus()
		count := 1
		if paired {
			count = 2
		}
		require.Len(t, reply.Page.Reals, count)
		return reply.Page
	}
	if step == "add-real" || step == "readd-real" {
		state := readStatus().Page
		address := []byte{192, 0, 2, 3}
		if step == "readd-real" {
			require.Empty(t, state.Reals)
			address = []byte{192, 0, 2, 1}
		} else {
			require.Len(t, state.Reals, 1)
		}
		view, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name})
		require.NoError(t, err)
		service, _, _, err := pb.DecodeVirtualState(view.Page.Chunk)
		require.NoError(t, err)
		key := &pb.RealKeyT{DestinationAddress: address}
		service.Reals.Members = append(service.Reals.Members, &pb.RealT{Key: key, AssignmentId: make([]byte, 32)})
		updated, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: state.AcceptedToken})
		require.NoError(t, err)
		current := readStatus()
		require.Len(t, current.Page.Reals, len(state.Reals)+1)
		require.False(t, pb.Value(current.Page.Reals[len(state.Reals)].EffectiveEnabled))
		if step == "readd-real" {
			old, err := os.ReadFile("/run/l3b-real-id")
			require.NoError(t, err)
			require.NotEqual(t, old, current.Page.Reals[0].Real.Incarnation)
		}
		if step == "add-real" {
			require.True(t, pb.Equal(state.Reals[0].Real, current.Page.Reals[0].Real))
		}
		require.False(t, current.Page.Reals[len(state.Reals)].AdminEnabled)
		added := current.Page.Reals[len(state.Reals)].Real
		require.True(t, pb.Equal(key, added.Key))
		_, err = pb.Call(ctx, client.UpdateRealServerState, &pb.UpdateRealServerStateRequestT{
			Name: name, ExpectedToken: updated.Accepted.Token, Targets: []*pb.SetStateT{{Real: added, Enabled: new(true)}},
		})
		require.NoError(t, err)
		return
	}
	state := read()
	real := state.Reals[0].Real
	if step == "rebind-udp" {
		stored, err := pb.Call(ctx, client.GetModuleConfig, &pb.GetModuleConfigRequestT{Name: "l3b_0"})
		require.NoError(t, err)
		module := &pb.ModuleConfigT{Name: "l3b_0", Metadata: "", Services: trafficServices(t, ctx, client), ExcludedVips: []*pb.VipT{{Address: netip.MustParseAddr("2001:db8:1::10").AsSlice()}}}
		require.True(t, pb.Value(state.Reals[0].EffectiveEnabled))
		require.NotNil(t, state.Reals[0].DeadlineMs)
		updated, err := pb.Call(ctx, client.UpdateModuleConfig, &pb.UpdateModuleConfigRequestT{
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
		request := &pb.ListSessionsRequestT{Name: name}
		// A concurrent refresh may refuse the entire page, never a partial row.
		pins := func(count int) *pb.SessionPageT {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for {
				result, err := pb.Call(ctx, client.ListSessions, request)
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
		counters := ynfb.NewCountersServiceClient(connection)
		incoming := func() [2]uint64 {
			t.Helper()
			query := &ynfb.CountersByTagsRequestT{
				Tags: []*ynfb.CounterTagT{
					{Key: "kind", Value: "object"},
					{Key: "object_type", Value: "l3b_virtual_service"},
					{Key: "object_name", Value: fmt.Sprintf("vs-%x", sha256.Sum256([]byte(name)))},
				},
				Query: []string{"incoming"},
			}
			builder := flatbuffers.NewBuilder(256)
			builder.Finish(query.Pack(builder))
			reply, err := counters.ByTags(ctx, xgrpc.TakeFlatBuffer[ynfb.CountersByTagsRequest](builder))
			require.NoError(t, err)
			result := reply.UnPack()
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
				require.True(t, pb.Value(member.EffectiveEnabled))
			}
			// The original UDP key also has a copy in the previous layer.
			before := pins(3)
			for _, row := range before.Records[:2] {
				require.Equal(t, pb.LayerRoleFront, row.LayerRole)
				require.True(t, pb.Equal(real, row.Real))
			}
			require.Equal(t, pb.LayerRoleBack, before.Records[2].LayerRole)
			if !paired {
				data, err := os.ReadFile("/run/l3b-removed")
				require.NoError(t, err)
				var prior pb.ListSessionsResponse
				require.True(t, prior.InitFlatBuffer(data))
				previous := prior.UnPack().Page
				require.Equal(t, previous.ChainId, before.ChainId)
				require.True(t, pb.Equal(previous.Records[2], before.Records[2]))
				for idx, row := range before.Records[:2] {
					old := previous.Records[idx]
					require.True(t, pb.Equal(old.Key, row.Key))
					require.Equal(t, old.LayerId, row.LayerId)
					require.Greater(t, old.ExpiresAtMs, before.NowMs)
					require.NotEqual(t, old.Real.Incarnation, row.Real.Incarnation)
				}
				t.Log("both live UDP flows moved to the survivor; back unchanged")
			}
			view, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name})
			require.NoError(t, err)
			service, _, _, err := pb.DecodeVirtualState(view.Page.Chunk)
			require.NoError(t, err)
			service.Reals = &pb.RealListT{Members: service.Reals.Members[1:]}
			start := waitForTraffic(incoming())
			updated, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: state.AcceptedToken})
			require.NoError(t, err)
			end := incoming()
			current := readStatus()
			require.Equal(t, updated.Accepted.Token, current.Page.AcceptedToken)
			require.NotEqual(t, state.AcceptedToken, current.Page.AcceptedToken)
			require.Len(t, current.Page.Reals, len(state.Reals)-1)
			if paired {
				require.True(t, pb.Equal(state.Reals[1].Real, current.Page.Reals[0].Real))
				require.True(t, pb.Value(current.Page.Reals[0].EffectiveEnabled))
			}
			after := pins(3)
			require.Equal(t, before.ChainId, after.ChainId)
			require.True(t, pb.Equal(before.Records[2], after.Records[2]))
			for idx, row := range after.Records[:2] {
				require.Equal(t, pb.LayerRoleFront, row.LayerRole)
				require.True(t, pb.Equal(before.Records[idx].Real, row.Real) ||
					paired && pb.Equal(current.Page.Reals[0].Real, row.Real))
				require.True(t, pb.Equal(before.Records[idx].Key, row.Key))
				require.Equal(t, before.Records[idx].LayerId, row.LayerId)
			}
			last := waitForTraffic(end)
			if paired {
				data := pb.Pack(&pb.ListSessionsResponseT{Page: before})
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
		grown, err := pb.Call(ctx, client.ResizeVirtualServiceSessions, &pb.ResizeVirtualServiceSessionsRequestT{
			Name: name, ExpectedToken: state.AcceptedToken, NewSlots: new(uint32(128)),
		})
		require.NoError(t, err)
		end := incoming()
		after := pins(4)
		require.NotEqual(t, before.ChainId, after.ChainId)
		for idx, previous := range before.Records {
			back := after.Records[idx+2]
			require.Equal(t, pb.LayerRoleBack, back.LayerRole)
			require.Equal(t, previous.LayerId, back.LayerId)
			require.True(t, pb.Equal(previous.Key, back.Key))
			require.True(t, pb.Equal(real, back.Real))
			require.GreaterOrEqual(t, back.ExpiresAtMs, previous.ExpiresAtMs)
			position := slices.IndexFunc(after.Records[:2], func(row *pb.SessionRecordT) bool {
				return pb.Equal(row.Key, back.Key)
			})
			require.NotEqual(t, -1, position, "no front copy for %v", back.Key)
			front := after.Records[position]
			require.Equal(t, pb.LayerRoleFront, front.LayerRole)
			require.NotEqual(t, back.LayerId, front.LayerId)
			require.True(t, pb.Equal(back.Real, front.Real))
			require.GreaterOrEqual(t, front.ExpiresAtMs, back.ExpiresAtMs)
		}
		current := read()
		require.Equal(t, grown.Accepted.Token, current.AcceptedToken)
		require.EqualValues(t, 128, current.VsState.FrontSlots)
		require.EqualValues(t, 64, pb.Value(current.VsState.BackSlots))
		adoption, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: "l3b_0"})
		require.NoError(t, err)
		require.Equal(t, pb.AdoptionAdopted, adoption.Page.Adoption)
		require.Len(t, adoption.Page.Workers, 2)
		last := waitForTraffic(end)
		t.Logf("TCP6 incoming by worker: before=%v after RPC=%v after copies=%v", start, end, last)
		for idx := range start {
			require.GreaterOrEqual(t, end[idx], start[idx], "worker %d counter reset during growth", idx)
		}
		t.Log("TCP6 growth 64 -> 128: both flows copied under traffic, module adopted by two workers")
		return
	}
	if step == "cold-reset" || step == "exclude" {
		stored, err := pb.Call(ctx, client.GetModuleConfig, &pb.GetModuleConfigRequestT{Name: "l3b_0"})
		require.NoError(t, err)
		module := &pb.ModuleConfigT{Name: "l3b_0", Services: trafficServices(t, ctx, client)}
		if step == "exclude" {
			module.ExcludedVips = []*pb.VipT{{Address: []byte{198, 51, 100, 10}}}
		}
		updated, err := pb.Call(ctx, client.UpdateModuleConfig, &pb.UpdateModuleConfigRequestT{Config: module, ExpectedToken: stored.Page.Accepted.Token})
		require.NoError(t, err)
		waitModuleAdoption(t, ctx, client, module.Name, updated.Accepted)
		if step == "exclude" {
			return
		}
		require.False(t, pb.Value(read().Reals[0].EffectiveEnabled))
		return
	}
	if step == "echo" {
		observed, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: "l3b_0"})
		require.NoError(t, err)
		require.LessOrEqual(t, pb.Size(observed), 4096)
		require.Len(t, observed.Page.Groups, 4)
		reasons := observed.Page.Groups[1]
		require.Equal(t, []byte("module:reasons"), reasons.SemanticId)
		require.Equal(t, pb.AvailabilityAvailable, reasons.Availability)
		// The UDP probe before Echo runs before the first health view.
		drops := map[string]uint64{}
		for _, value := range reasons.Values {
			if pb.Value(value.Packets) != 0 {
				drops[value.Metric] += pb.Value(value.Packets)
			}
		}
		// The distributor rejects bad ICMP checksums before L3B.
		require.Equal(t, map[string]uint64{"ring_empty": 1}, drops)
		reply, err := reverse.ShowConfig(ctx, distributor.NewShowConfigRequest("reverse", false))
		require.NoError(t, err)
		view := reply.UnPack()
		require.NotNil(t, view.Observed)
		var badChecksum, malformed uint64
		for _, counter := range view.Observed.Counters {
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
		require.Equal(t, pb.AvailabilityAvailable, echo.Availability)
		require.Len(t, echo.Values, 1)
		require.EqualValues(t, 1, pb.Value(echo.Values[0].Packets))
		require.False(t, pb.Value(state.Reals[0].EffectiveEnabled))
		t.Logf("One Echo reply before admission, one ICMP checksum drop, status %d bytes", pb.Size(observed))
		return
	}
	// WLC can publish a new generation between the VS and module reads.
	confirmedWLC := func() *pb.VsStatusPageT {
		t.Helper()
		var observed *pb.VsStatusPageT
		require.Eventually(t, func() bool {
			result, err := fetchStatus()
			if err != nil {
				return false
			}
			observed = result.Page
			wlc := observed.VsState.Wlc
			return pb.Value(wlc.Applicable) && wlc.Freshness == pb.WlcFreshnessFresh && len(wlc.ConfirmationId) != 0
		}, 10*time.Second, 50*time.Millisecond)
		return observed
	}
	if step == "wlc" {
		require.True(t, pb.Value(state.Reals[0].EffectiveEnabled))
		adoption, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: "l3b_0"})
		require.NoError(t, err)
		require.Equal(t, pb.AdoptionAdopted, adoption.Page.Adoption)
		require.NotEmpty(t, adoption.Page.Workers)
		view, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name})
		require.NoError(t, err)
		service, _, _, err := pb.DecodeVirtualState(view.Page.Chunk)
		require.NoError(t, err)
		service.Scheduler = new(pb.SchedulerWlc)
		for _, member := range service.Reals.Members {
			member.InitialWeight = nil
		}
		updated, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: state.AcceptedToken})
		require.NoError(t, err)
		observed := confirmedWLC()
		require.Equal(t, updated.Accepted.Token, observed.AcceptedToken)
		require.EqualValues(t, 1, pb.Value(observed.Reals[0].SelectorWeight))
		require.Equal(t, pb.AdoptionAdopted, observed.VsState.Wlc.Adoption)
		require.Equal(t, adoption.Page.Cohort, observed.VsState.Wlc.Cohort)
		require.True(t, pb.Value(observed.Reals[0].EffectiveEnabled))
		require.Len(t, observed.Groups, 2)
		// One UDP datagram and both owned ICMP errors reached the same real.
		require.EqualValues(t, 3, pb.Value(observed.Groups[1].Values[0].Packets))
		t.Logf("WLC confirmed by %d workers with one live UDP pin", len(adoption.Page.Workers))
		return
	}
	if step == "enable" {
		require.NoError(t, os.WriteFile("/run/l3b-real-id", real.Incarnation, 0600))
	}
	if step == "resize" {
		require.EqualValues(t, 64, state.VsState.FrontSlots)
		require.Equal(t, new(uint32(1)), state.VsState.FrontOccupiedSlots)
		request := &pb.ResizeVirtualServiceSessionsRequestT{Name: name, ExpectedToken: state.AcceptedToken, NewSlots: new(uint32(128))}
		grown, err := pb.Call(ctx, client.ResizeVirtualServiceSessions, request)
		require.NoError(t, err)
		current := read()
		require.Equal(t, grown.Accepted.Token, current.AcceptedToken)
		require.Equal(t, pb.Value(request.NewSlots), current.VsState.FrontSlots)
		require.Equal(t, new(uint32(0)), current.VsState.FrontOccupiedSlots)
		require.Equal(t, new(uint32(64)), current.VsState.BackSlots)
	}
	if step == "create" {
		require.True(t, state.Reals[0].AdminEnabled)
		require.False(t, pb.Value(state.Reals[0].EffectiveEnabled))
		t.Log("administratively enabled, waiting for checker evidence")
		return
	}
	if step == "tcp6" {
		require.True(t, state.Reals[0].AdminEnabled)
	}
	if step == "enable" || step == "enable-pair" || step == "disable" || name == "tcp6" {
		request := &pb.ListRealServerStatesRequestT{Vs: state.Vs, Limit: 1}
		rows, err := pb.Call(ctx, client.ListRealServerStates, request)
		require.NoError(t, err)
		require.NotNil(t, rows.End)
		require.Len(t, rows.States, 1)
		for !rows.End.Complete {
			require.Less(t, len(rows.States), len(state.Reals))
			require.NotEmpty(t, rows.End.NextCursor)
			require.NotEqual(t, request.Cursor, rows.End.NextCursor)
			request.Cursor = rows.End.NextCursor
			page, err := pb.Call(ctx, client.ListRealServerStates, request)
			require.NoError(t, err)
			require.NotNil(t, page.End)
			require.Len(t, page.States, 1)
			rows.States = append(rows.States, page.States...)
			rows.End = page.End
		}
		require.Empty(t, rows.End.NextCursor)
		require.Len(t, rows.States, len(state.Reals))
		group := &pb.BatchUpdateRealServerStateGroupT{Vs: state.Vs}
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		enable := step != "disable"
		until := now + 300000
		if !enable {
			until = 0
		}
		for _, row := range rows.States {
			group.Targets = append(group.Targets, &pb.SetOperationalStateT{Real: row.Real, AssignmentId: row.AssignmentId, ExpectedToken: row.Token, Sequence: row.Sequence + 1, Enabled: &enable, Weight: new(uint32(1)), ValidUntilMs: &until})
		}
		res, err := pb.Call(ctx, client.BatchUpdateRealServerState, &pb.BatchUpdateRealServerStateRequestT{Groups: []*pb.BatchUpdateRealServerStateGroupT{group}})
		require.NoError(t, err)
		require.Nil(t, res.Results[0].Error)
		for _, target := range res.Results[0].Targets {
			require.NotEmpty(t, target.Token)
		}
		after := read()
		require.Equal(t, state.AcceptedToken, after.AcceptedToken)
		for _, r := range after.Reals {
			require.Equal(t, enable, pb.Value(r.EffectiveEnabled))
		}
		return
	}
	result, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: name})
	require.NoError(t, err)
	page := result.Page
	require.NoError(t, page.Validate())
	require.True(t, page.Complete)
	if step == "empty" {
		require.Empty(t, page.Records)
		return
	}
	if step == "resize" || step == "repin" || step == "both-unchanged" {
		require.EqualValues(t, 128, read().VsState.FrontSlots)
		require.EqualValues(t, 64, pb.Value(read().VsState.BackSlots))
		previous, err := os.ReadFile("/run/l3b-pin")
		require.NoError(t, err)
		var pin pb.ListSessionsResponse
		require.True(t, pin.InitFlatBuffer(previous))
		priorPage := pin.UnPack().Page
		require.Equal(t, priorPage.ClockDomain, page.ClockDomain)
		records := priorPage.Records
		require.Len(t, records, 1)
		back := *records[0]
		back.LayerRole = pb.LayerRoleBack
		require.Greater(t, back.ExpiresAtMs, page.NowMs, "back expired before %s", step)
		t.Logf("%s: back still live for %d ms", step, back.ExpiresAtMs-page.NowMs)
		if step == "resize" {
			require.Len(t, page.Records, 1)
			require.True(t, pb.Equal(&back, page.Records[0]))
			return
		}
		require.Len(t, page.Records, 2)
		require.True(t, pb.Equal(&back, page.Records[1]))
		front := page.Records[0]
		require.Equal(t, pb.LayerRoleFront, front.LayerRole)
		require.True(t, pb.Equal(back.Key, front.Key))
		require.True(t, pb.Equal(back.Real, front.Real))
		require.True(t, pb.Equal(real, front.Real))
		require.Greater(t, front.ExpiresAtMs, back.ExpiresAtMs)
		encoded := pb.Pack(front)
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
	require.True(t, pb.Equal(real, row.Real))
	require.Equal(t, []byte{10, 0, 0, 1}, row.Key.Client)
	require.Equal(t, []byte{198, 51, 100, 10}, row.Key.Vip)
	require.Equal(t, pb.TransportUdp, row.Key.Protocol)
	require.EqualValues(t, 12345, pb.Value(row.Key.ClientPort))
	require.EqualValues(t, 53, pb.Value(row.Key.VipPort))
	data := pb.Pack(&pb.ListSessionsResponseT{Page: &pb.SessionPageT{ClockDomain: page.ClockDomain, Records: []*pb.SessionRecordT{row}}})
	if step == "pin" {
		require.NoError(t, os.WriteFile("/run/l3b-pin", data, 0600))
	} else {
		before, err := os.ReadFile("/run/l3b-pin")
		require.NoError(t, err)
		require.Equal(t, before, data)
	}
	t.Logf("UDP pin %s, expiry %d", step, row.ExpiresAtMs)
}

// trafficServices returns one binding at the current membership revision.
//
// The guest must list both virtual services of l3b-svc on a single page.
func trafficServices(t *testing.T, ctx context.Context, c *pb.L3bServiceClient) *pb.ServiceListT {
	t.Helper()
	r, err := pb.Call(ctx, c.GetService, &pb.GetServiceRequestT{Name: "l3b-svc"})
	require.NoError(t, err)
	ref := &pb.ObjectRefT{Name: "l3b-svc", Incarnation: r.Page.Accepted.Incarnation}
	list, err := pb.Call(ctx, c.ListVirtualServices, &pb.ListVirtualServicesRequestT{Parent: ref})
	require.NoError(t, err)
	require.True(t, list.Page.Complete)
	require.Len(t, list.Page.Members, 2)
	return &pb.ServiceListT{Members: []*pb.ServiceBindingT{{Service: ref, MembershipRevision: list.Page.MembershipRevision}}}
}

// createInventory leaves module l3b_0 unbound to the new service l3b-svc.
//
// The guest gateway must grant creation permits for unused names and accept
// the ACL fixture certificate for the guest/allow policy. The UDP and TCP
// virtual services each start with 64 slots, a 1024-slot ceiling and one
// administratively enabled real at 192.0.2.1.
func createInventory(t *testing.T, ctx context.Context, c *pb.L3bServiceClient) {
	t.Helper()
	permit := func(kind pb.Kind, name string) []byte {
		r, err := pb.Call(ctx, c.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return r.Permit
	}
	const name = "l3b-svc"
	policy := &pb.PolicyRefT{Source: "guest", Key: "allow"}
	created, err := pb.Call(ctx, c.CreateService, &pb.CreateServiceRequestT{Name: name, PolicyRef: policy, Permit: permit(pb.KindService, name)})
	require.NoError(t, err)
	parent := &pb.ObjectRefT{Name: name, Incarnation: created.Accepted.Incarnation}
	writer := pb.NewL3bServiceClient(fixtureConnection(t, "acl"))
	_, err = pb.Call(ctx, writer.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: parent, ExpectedToken: created.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: policy, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)
	for _, vs := range []*pb.VirtualServiceT{
		{Name: name, Key: &pb.VsKeyT{Vip: []byte{198, 51, 100, 10}, Protocol: new(pb.TransportUdp), Port: new(uint32(53))}, SessionTimeouts: &pb.SessionTimeoutsT{Udp: new(uint32(300000)), Other: new(uint32(240000))}},
		{Name: "tcp6", Key: &pb.VsKeyT{Vip: netip.MustParseAddr("2001:db8:1::10").AsSlice(), Protocol: new(pb.TransportTcp), Port: new(uint32(443))}, Encapsulation: new(pb.EncapsulationGre), SourceOverrideIpv4: []byte{10, 0, 0, 101}, SessionTimeouts: &pb.SessionTimeoutsT{TcpSyn: new(uint32(300000))}},
	} {
		vs.Parent = parent
		vs.SourceBaseIpv4 = []byte{10, 0, 0, 100}
		vs.MaxSessionSlots = new(uint32(1024))
		vs.Scheduler = new(pb.SchedulerHash)
		vs.Reals = &pb.RealListT{Members: []*pb.RealT{{Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}}, InitialAdminEnabled: new(true), AssignmentId: make([]byte, 32)}}}
		_, err = pb.Call(ctx, c.CreateVirtualService, &pb.CreateVirtualServiceRequestT{Vs: vs, InitialSessionSlots: new(uint32(64)), Permit: permit(pb.KindVirtualService, vs.Name)})
		require.NoError(t, err)
	}
	_, err = pb.Call(ctx, c.CreateModuleConfig, &pb.CreateModuleConfigRequestT{Config: &pb.ModuleConfigT{Name: "l3b_0", Metadata: "", Services: &pb.ServiceListT{}}, Permit: permit(pb.KindModuleConfig, "l3b_0")})
	require.NoError(t, err)
}
