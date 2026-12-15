//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"math"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_L3BModule_GenerationWrap preserves proven periods across wrap but
// prevents a reattached path from issuing a recycled accumulation identity.
func Test_L3BModule_GenerationWrap(t *testing.T) {
	t.Run("continuing", func(t *testing.T) { checkGenerationWrap(t, false) })
	t.Run("detach and return", func(t *testing.T) { checkGenerationWrap(t, true) })
}

func checkGenerationWrap(t *testing.T, detach bool) {
	t.Helper()
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "test"})
	require.NoError(t, err)
	created, err := publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{}},
		Permit: grant.Permit,
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.20", 12345, 80)
	send := func(worker int) {
		t.Helper()
		result, err := dataplane.Round(worker, 0, frame)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{frame}, result.Drop)
	}
	send(0)
	old, err := instance.Pin()
	require.NoError(t, err)
	defer old.Release()
	require.Zero(t, old.Gen.CounterEpochsExhausted)
	// The harness has no running rounds or publishers during fault injection.
	old.Gen.Gen = math.MaxUint64
	request := &pb.GetModuleConfigStatusRequest{Name: "test"}
	expectedToken := created.Accepted.Token
	var periods [2][]byte
	read := func(adoption pb.Adoption, available bool, packets uint64) []byte {
		t.Helper()
		response, err := publisher.GetModuleConfigStatus(ctx, request)
		require.NoError(t, err)
		page := response.Page
		require.True(t, page.End.Complete)
		require.Equal(t, expectedToken, page.AcceptedToken)
		require.Equal(t, created.Accepted.Incarnation, page.Object.Incarnation)
		require.Equal(t, adoption, page.Adoption)
		require.NotEmpty(t, page.TargetPublication)
		if adoption == pb.Adoption_ADOPTION_NOT_APPLICABLE {
			require.Empty(t, page.Workers)
			require.Empty(t, page.Cohort)
		} else {
			require.Len(t, page.Workers, 2)
			for _, worker := range page.Workers {
				require.Equal(t, page.TargetPublication, worker.Publication)
			}
		}
		require.Len(t, page.Groups, 2)
		for idx, group := range page.Groups {
			require.Equal(t, []string{"module", "module:reasons"}[idx], string(group.SemanticId))
			require.Equal(t, page.TargetPublication, group.Provenance)
			if !available {
				require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
				require.Empty(t, group.Values)
				require.Empty(t, group.AccumulationId)
				continue
			}
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.NotEmpty(t, group.AccumulationId)
			if periods[idx] == nil {
				periods[idx] = group.AccumulationId
			}
			require.Equal(t, periods[idx], group.AccumulationId)
			expected := []map[string]uint64{{"rx": packets, "drop": packets, "tx": 0}, {"no_match": packets}}[idx]
			for _, value := range group.Values {
				count := expected[value.Metric]
				require.Equal(t, &count, value.Packets, value.Metric)
				require.Equal(t, new(count*uint64(len(frame))), value.Bytes, value.Metric)
				delete(expected, value.Metric)
			}
			require.Empty(t, expected)
		}
		return page.TargetPublication
	}
	before := read(pb.Adoption_ADOPTION_ADOPTED, true, 1)
	previous := before
	for number := range uint64(2) {
		pipeline := cpconfig.PipelineConfig{Name: "unrelated"}
		adoption := pb.Adoption_ADOPTION_ADOPTED
		pending := pb.Adoption_ADOPTION_PENDING
		if detach {
			pipeline.Name = "test"
			if number == 0 {
				adoption = pb.Adoption_ADOPTION_NOT_APPLICABLE
				pending = pb.Adoption_ADOPTION_UNAVAILABLE
			} else {
				pipeline.Functions = []string{"test"}
			}
		}
		// Observe the installed target before either worker takes its context.
		var during *pb.GetModuleConfigStatusResponse
		var observationErr error
		observe := cpconfig.WithDelivery(func(config *layout.DpConfig, generation *layout.CpConfigGen) {
			during, observationErr = publisher.GetModuleConfigStatus(ctx, request)
			dataplane.Deliver(config, generation)
		})
		require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{pipeline}, observe))
		require.NoError(t, observationErr)
		require.NotNil(t, during)
		require.Equal(t, pending, during.Page.Adoption)
		current, err := instance.Pin()
		require.NoError(t, err)
		installed, exhausted := current.Gen.Gen, current.Gen.CounterEpochsExhausted
		current.Release()
		require.Equal(t, number, installed)
		require.NotZero(t, exhausted)
		publication := read(adoption, !detach, 1)
		require.Equal(t, publication, during.Page.TargetPublication)
		require.NotEqual(t, before, publication)
		require.NotEqual(t, previous, publication)
		previous = publication
	}
	send(1)
	require.Equal(t, previous, read(pb.Adoption_ADOPTION_ADOPTED, !detach, 2))
	// Repeat the original low word without changing the module token.
	current := instance.Cp.CpConfigGen.Load()
	current.Gen = math.MaxUint64
	previous = read(pb.Adoption_ADOPTION_ADOPTED, !detach, 2)
	update := &pb.UpdateModuleConfigRequest{
		Config:              &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{}, Metadata: new("changed")},
		ExpectedToken:       expectedToken,
		ExpectedPublication: before,
		AdmitBeforeMs:       new(uint64(math.MaxUint64)),
	}
	_, err = publisher.UpdateModuleConfig(ctx, update)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Same(t, current, instance.Cp.CpConfigGen.Load())
	require.NotEqual(t, before, previous)
	// Neither takeover nor a later publication can restore an exhausted epoch.
	successor, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	send(0)
	publisher = l3b.NewModulePublisher(successor, delivery)
	recovered, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
	require.NoError(t, err)
	expectedToken = recovered.Page.Accepted.Token
	require.NotEqual(t, created.Accepted.Token, expectedToken)
	require.Equal(t, previous, read(pb.Adoption_ADOPTION_ADOPTED, !detach, 3))
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	send(1)
	require.NotEqual(t, previous, read(pb.Adoption_ADOPTION_ADOPTED, !detach, 4))
	current = instance.Cp.CpConfigGen.Load()
	require.EqualValues(t, 2, current.CounterEpochsExhausted)
	require.Zero(t, current.Gen)
	current.CounterEpochsExhausted, current.Gen = math.MaxUint64, math.MaxUint64
	require.ErrorContains(t, cpconfig.UpdateModules(instance, nil, delivery), "publication number exhausted")
	require.Same(t, current, instance.Cp.CpConfigGen.Load())
	require.Equal(t, uint64(math.MaxUint64), old.Gen.Gen)
	require.Zero(t, old.Gen.CounterEpochsExhausted)
}
