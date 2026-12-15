//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_CounterPairs verifies that live packet and byte totals
// describe whole frames and missing period evidence suppresses the values.
func Test_L3BModule_CounterPairs(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{
		Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent"),
	})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	module, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{ref}}},
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	semantics := []string{"module", "module:reasons", "echo:\x04" + string(service.Key.Vip)}
	read := func(t *testing.T) []*pb.CounterGroup {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, module.Accepted.Token, page.AcceptedToken)
		require.Len(t, page.Groups, 3)
		for idx, group := range page.Groups {
			require.Equal(t, page.TargetPublication, group.Provenance)
			require.Equal(t, semantics[idx], string(group.SemanticId))
			if group.Availability == pb.Availability_AVAILABILITY_UNAVAILABLE {
				require.Empty(t, group.Values)
				require.Empty(t, group.AccumulationId)
				continue
			}
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.NotEmpty(t, group.AccumulationId)
			require.NotEmpty(t, group.Values)
		}
		return page.Groups
	}
	t.Run("traffic", func(t *testing.T) {
		const rounds uint64 = 1 << 20
		frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.21", 12345, 80)
		length := uint64(len(frame))
		before := read(t)
		for _, group := range before {
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			for _, value := range group.Values {
				require.Equal(t, new(uint64(0)), value.Packets, value.Metric)
				require.Equal(t, new(uint64(0)), value.Bytes, value.Metric)
			}
		}
		last := map[string]uint64{}
		samples := map[string]int{}
		conflicts := 0
		observe := func(final bool) {
			t.Helper()
			for idx, group := range read(t) {
				if group.Availability == pb.Availability_AVAILABILITY_UNAVAILABLE {
					require.False(t, final, "missing final group %s", group.SemanticId)
					conflicts++
					continue
				}
				require.Equal(t, before[idx].AccumulationId, group.AccumulationId)
				require.Len(t, group.Values, len(before[idx].Values))
				for position, value := range group.Values {
					metric := value.Metric
					if metric != before[idx].Values[position].Metric {
						t.Fatalf("unexpected metric %q at position %d", metric, position)
					}
					if value.Packets == nil || value.Bytes == nil {
						t.Fatalf("%s: incomplete pair", metric)
					}
					packets := *value.Packets
					if packets > rounds || *value.Bytes != packets*length || packets < last[metric] {
						t.Fatalf("%s: packets=%d bytes=%d frame=%d previous=%d", metric, packets, *value.Bytes, length, last[metric])
					}
					if packets != last[metric] && packets < rounds && !final {
						samples[metric]++
					}
					last[metric] = packets
				}
			}
		}
		const batches = 32
		runBatch := func() {
			var wg errgroup.Group
			done := make(chan struct{})
			wg.Go(func() error {
				defer close(done)
				_, err := dataplane.MeasureRounds(rounds/batches, [][]byte{frame}, nativetest.BenchConfig{DeviceIDs: []uint16{0}})
				return err
			})
			// Join even if a torn pair fails the test before the last round.
			defer func() { require.NoError(t, wg.Wait()) }()
			for {
				select {
				case <-done:
					return
				default:
					observe(false)
				}
			}
		}
		for range batches {
			runBatch()
			observe(false)
		}
		clear(last)
		observe(true)
		t.Logf("distinct intermediate samples=%v unavailable groups=%d", samples, conflicts)
		for _, metric := range []string{"rx", "drop", "no_match"} {
			require.Equal(t, rounds, last[metric], metric)
			require.GreaterOrEqual(t, samples[metric], 16, metric)
		}
		require.Contains(t, last, "tx")
		require.Zero(t, last["tx"])
	})
	t.Run("missing period evidence", func(t *testing.T) {
		frame := nativeFrame(t, false, layers.IPProtocolICMPv4, "10.0.0.1", "192.0.2.20", 0, 0)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		before := read(t)
		for _, group := range before {
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
		}
		require.Len(t, before[2].Values, 1)
		require.Equal(t, uint64(1), before[2].Values[0].GetPackets())
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		record := (*layout.ModuleConfig)(unsafe.Pointer(generation.LookupModule("l3b", "test")))
		require.NotNil(t, record)
		require.EqualValues(t, 1, record.EchoGroupCount)
		echo := record.EchoGroups.Get()
		require.NotNil(t, echo)
		positions, known := cpconfig.ModulePositions(generation, "l3b", "test")
		require.True(t, known)
		require.Len(t, positions, 1)
		item := cpconfig.LookupModuleStorage(generation.Gen.ConfigGenEctxs.Get().Get(), positions[0])
		require.NotNil(t, item)
		for _, tc := range []struct {
			name    string
			field   *uint64
			first   int
			invalid uint64
		}{
			{"VIP binding", &echo.BindingEpoch, 2, 0},
			{"position period", &item.PositionEpoch, 0, 0},
			{"position count", &item.PositionCount, 0, 0},
			{"future VIP binding", &echo.BindingEpoch, 2, generation.Gen.Gen + 1},
			{"future position period", &item.PositionEpoch, 0, generation.Gen.Gen + 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				saved := *tc.field
				require.NotZero(t, saved)
				defer func() { *tc.field = saved }()
				*tc.field = tc.invalid
				for idx, group := range read(t) {
					if idx < tc.first {
						require.True(t, proto.Equal(before[idx], group))
					} else {
						require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
					}
				}
			})
		}
		for idx, group := range read(t) {
			require.True(t, proto.Equal(before[idx], group))
		}
	})
	t.Run("writer stamp exhaustion", func(t *testing.T) {
		stamp := &instance.Dp.Workers.Get().Get().CounterSequence
		atomic.StoreUint64(stamp, math.MaxUint64-1)
		frame := nativeFrame(t, false, layers.IPProtocolICMPv4, "10.0.0.1", "192.0.2.20", 0, 0)
		for range 2 {
			result, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Len(t, result.Output, 1)
			require.Equal(t, uint64(math.MaxUint64), atomic.LoadUint64(stamp))
			for _, group := range read(t) {
				require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
			}
		}
	})
}
