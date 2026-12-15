//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"crypto/sha256"
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3BModule_ChildCounterPeriod verifies independent byte boundaries for
// the encapsulated real output and the original virtual service input.
func Test_L3BModule_ChildCounterPeriod(t *testing.T) {
	t.Run("local", func(t *testing.T) { checkChildPeriod(t, 1) })
	t.Run("aggregate", func(t *testing.T) { checkChildPeriod(t, 2) })
}

func checkChildPeriod(t *testing.T, workers int) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, workers)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	publisher, err := l3b.NewHealthPublisher(owner, []l3b.HealthAssignment{{
		ID:          "vs",
		Username:    "checker",
		VS:          "vs",
		Revision:    "revision",
		ClockDomain: domain,
		LeaseMs:     30000,
		Checks:      []l3b.HealthCheck{{Address: "192.0.2.1", ID: "probe", Retries: new(uint8(0)), MaxAgeMs: 30000}},
	}}, delivery)
	require.NoError(t, err)
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	service := &pb.VirtualService{
		Name:            "vs",
		Parent:          &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation},
		Key:             &pb.VsKey{Vip: []byte{192, 0, 2, 20}, Port: new(uint32(80))},
		Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(),
		Ops:             new(true),
		MaxSessionSlots: new(uint32(1024)),
		SourceBaseIpv4:  []byte{192, 0, 2, 30},
		Reals:           &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}}}},
	}
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	status := func() *pb.VsStatusPage {
		t.Helper()
		response, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Incarnation: ref.Incarnation})
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.True(t, proto.Equal(ref, page.Vs))
		require.Len(t, page.Reals, 1)
		require.Len(t, page.Groups, 2)
		return page
	}
	initial := status()
	real := initial.Reals[0].Real
	_, err = publisher.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
		Name:          ref.Name,
		ExpectedToken: created.Accepted.Token,
		Targets:       []*pb.SetState{{Real: real, Enabled: new(true)}},
	})
	require.NoError(t, err)
	checker := l3b.ResolvedIdentity{Username: "checker", AuthMethod: l3b.AuthMethodX509}
	open := &pb.OpenHealthStreamRequest{AssignmentId: []byte(ref.Name), ActivationId: initial.VsState.HealthActivationId}
	stream, err := publisher.OpenHealthStream(ctx, checker, open)
	require.NoError(t, err)
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	_, err = publisher.SubmitHealthView(ctx, checker, &pb.SubmitHealthViewRequest{
		Context: &pb.HealthContext{AssignmentId: open.AssignmentId, ActivationId: open.ActivationId, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("revision")},
		Checks:  []*pb.CheckerEvidence{{Vs: ref, Real: real, CheckerId: []byte("probe"), ProbeId: []byte("first"), Success: new(true), ProbeStartedMs: now, ProbeCompletedMs: now}},
	})
	require.NoError(t, err)
	module, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{ref}}},
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)

	// The real period includes one 236-to-256 success before the VS reset.
	// The VS instead counts a 236-byte empty-ring drop, so its input reaches
	// the limit one frame after the real output. Only worker zero has history.
	const forwarded uint64 = 1 << 56
	const dropped uint64 = 1 << 52
	const incoming = forwarded + dropped
	const dropBytes = dropped*320 - 40
	const inputBytes = forwarded*236 - 81 + dropBytes
	const outputBytes = (forwarded-1)*256 + 175
	require.Equal(t, uint64(math.MaxUint64-120), inputBytes)
	require.Equal(t, uint64(math.MaxUint64-80), outputBytes)
	func() {
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		key := fmt.Sprintf("vs-%x", sha256.Sum256([]byte(ref.Name)))
		storage := cpconfig.LookupObjectStorage(generation.Gen.ConfigGenEctxs.Get().Get(), objectshm.VirtualServiceObjectType, key)
		require.NotNil(t, storage)
		registry := storage.Registry.Get()
		require.NotNil(t, registry)
		handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
		seed := func(metric string, packets, bytes uint64) {
			t.Helper()
			index := cpconfig.LookupCounter(registry, metric)
			require.Less(t, index, registry.Count)
			require.EqualValues(t, 2, registry.Counter(index).Size)
			cell := (*[2]uint64)(unsafe.Pointer(handles[index].Get()))
			require.NotNil(t, cell)
			require.Zero(t, *cell)
			atomic.StoreUint64(&cell[0], packets)
			atomic.StoreUint64(&cell[1], bytes)
		}
		seed("incoming", incoming, inputBytes)
		seed("forwarded", forwarded-1, outputBytes-256)
		seed("drop", dropped+1, dropBytes+236)
		seed("ring_empty", dropped+1, dropBytes+236)
		name := fmt.Sprintf("real/%x", real.Incarnation)
		seed(name, forwarded, outputBytes)
		seed(name+"/incoming", forwarded, inputBytes-dropBytes)
	}()

	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	require.Len(t, frame, 60)
	baseline := status()
	check := func(group *pb.CounterGroup, metric string, packets, bytes uint64) {
		t.Helper()
		require.Equal(t, baseline.VsState.Publication, group.Provenance)
		if !assert.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability, metric) {
			require.Empty(t, group.Values)
			require.Empty(t, group.AccumulationId)
			return
		}
		require.NotEmpty(t, group.AccumulationId)
		for _, value := range group.Values {
			if value.Metric == metric {
				assert.Equal(t, &packets, value.Packets, metric)
				assert.Equal(t, &bytes, value.Bytes, metric)
				return
			}
		}
		t.Fatalf("missing metric %s", metric)
	}
	var previous [3][]byte
	for idx, tc := range []struct {
		worker                     int
		inputPackets, inputBytes   uint64
		outputPackets, outputBytes uint64
		restart                    string
	}{
		{0, incoming, inputBytes, forwarded, outputBytes, ""},
		{workers - 1, incoming + 1, math.MaxUint64 - 60, forwarded + 1, math.MaxUint64, ""},
		{workers - 1, incoming + 2, math.MaxUint64, 1, 80, "real"},
		{workers - 1, 1, 60, 2, 160, "vs"},
		{0, 2, 120, 3, 240, ""},
	} {
		if idx != 0 {
			result, err := dataplane.Round(tc.worker, 0, frame)
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			require.Len(t, result.Output[0], 80)
			require.Equal(t, real.Key.DestinationAddress, result.Output[0][30:34])
		}
		page := status()
		require.Equal(t, baseline.AcceptedToken, page.AcceptedToken)
		require.True(t, proto.Equal(real, page.Reals[0].Real))
		require.Equal(t, "vs", string(page.Groups[0].SemanticId))
		require.Equal(t, baseline.Groups[1].SemanticId, page.Groups[1].SemanticId)
		check(page.Groups[0], "incoming", tc.inputPackets, tc.inputBytes)
		check(page.Groups[1], "forwarded", tc.outputPackets, tc.outputBytes)
		if idx < 3 {
			check(page.Groups[0], "forwarded", forwarded-1+uint64(idx), outputBytes-256+uint64(idx)*80)
			check(page.Groups[0], "drop", dropped+1, dropBytes+236)
		} else {
			check(page.Groups[0], "forwarded", tc.inputPackets, tc.inputPackets*80)
			check(page.Groups[0], "drop", 0, 0)
		}
		if idx < 2 {
			check(page.Groups[1], "incoming", tc.outputPackets, inputBytes-dropBytes+uint64(idx)*60)
		} else {
			check(page.Groups[1], "incoming", tc.outputPackets, tc.outputPackets*60)
		}
		check(page.Groups[1], "drop", 0, 0)
		response, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		require.Equal(t, module.Accepted.Token, response.Page.AcceptedToken)
		require.NotEmpty(t, response.Page.Groups)
		totals := response.Page.Groups[0]
		check(totals, "rx", uint64(idx), uint64(idx)*60)
		check(totals, "tx", uint64(idx), uint64(idx)*80)
		check(totals, "drop", 0, 0)
		for position, group := range []*pb.CounterGroup{page.Groups[0], page.Groups[1], totals} {
			name := []string{"vs", "real", "module"}[position]
			if name == tc.restart {
				assert.NotEqual(t, previous[position], group.AccumulationId, name)
			} else if idx != 0 {
				assert.Equal(t, previous[position], group.AccumulationId, name)
			}
			previous[position] = group.AccumulationId
		}
	}
}
