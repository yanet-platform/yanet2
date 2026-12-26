package builtin_test

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

// pipelineDefinition returns an idle pipeline with ordered function names.
func pipelineDefinition(name string) *ynpb.Pipeline {
	return &ynpb.Pipeline{
		Id:        &commonpb.PipelineId{Name: name},
		Functions: []*commonpb.FunctionId{{Name: "second"}, {Name: "first"}},
	}
}

// Test_Pipeline_UpdateGet_Roundtrip verifies that a pipeline reads back as
// written, its functions in order, including a replacement with no
// functions, and that no read keeps a generation pinned.
func Test_Pipeline_UpdateGet_Roundtrip(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynpb.NewPipelineServiceClient(topologyClient(t, dataplane))

	for _, definition := range []*ynpb.Pipeline{
		pipelineDefinition("idle"),
		{Id: &commonpb.PipelineId{Name: "idle"}},
	} {
		_, err := client.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: definition})
		require.NoError(t, err)
		got, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.GetPipelineResponse, error) {
			return client.Get(t.Context(), &ynpb.GetPipelineRequest{Id: definition.Id})
		})
		require.NoError(t, err)
		require.Empty(t, cmp.Diff(definition, got.GetPipeline(), protocmp.Transform()))
	}
	require.Empty(t, dataplane.Instance().Agents())
}

// Test_Pipeline_List_ReusesDeletedSlot verifies that pipelines are listed in
// registry order, a pipeline created after a delete taking the freed slot.
func Test_Pipeline_List_ReusesDeletedSlot(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynpb.NewPipelineServiceClient(topologyClient(t, dataplane))
	listNames := func() []string {
		response, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.ListPipelinesResponse, error) {
			return client.List(t.Context(), &ynpb.ListPipelinesRequest{})
		})
		require.NoError(t, err)
		var names []string
		for _, id := range response.GetIds() {
			names = append(names, id.GetName())
		}
		return names
	}

	require.Empty(t, listNames())
	for _, name := range []string{"first", "middle", "last"} {
		_, err := client.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: pipelineDefinition(name)})
		require.NoError(t, err)
	}
	_, err := client.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: &commonpb.PipelineId{Name: "middle"}})
	require.NoError(t, err)
	_, err = client.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: pipelineDefinition("recreated")})
	require.NoError(t, err)
	require.Equal(t, []string{"first", "recreated", "last"}, listNames())
}

// Test_Pipeline_Refusals_Statuses verifies that an absent name reports
// NotFound and a malformed request InvalidArgument.
func Test_Pipeline_Refusals_Statuses(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynpb.NewPipelineServiceClient(topologyClient(t, dataplane))
	absent := &commonpb.PipelineId{Name: "absent"}
	cases := []struct {
		name string
		call func() error
		want codes.Code
	}{
		{
			name: "absent get",
			call: func() error {
				_, err := client.Get(t.Context(), &ynpb.GetPipelineRequest{Id: absent})
				return err
			},
			want: codes.NotFound,
		},
		{
			name: "absent delete",
			call: func() error {
				_, err := client.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: absent})
				return err
			},
			want: codes.NotFound,
		},
		{
			name: "missing update payload",
			call: func() error {
				_, err := client.Update(t.Context(), &ynpb.UpdatePipelineRequest{})
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "missing get identity",
			call: func() error {
				_, err := client.Get(t.Context(), &ynpb.GetPipelineRequest{})
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "missing delete identity",
			call: func() error {
				_, err := client.Delete(t.Context(), &ynpb.DeletePipelineRequest{})
				return err
			},
			want: codes.InvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, status.Code(tc.call()))
		})
	}
}

// Test_Pipeline_UpdateAndDelete_Concurrent verifies that concurrent writers
// and readers preserve complete definitions without reserving agents.
func Test_Pipeline_UpdateAndDelete_Concurrent(t *testing.T) {
	const callers = 8
	const rounds = 32

	dataplane := newTopologyDataplane(t)
	service := builtin.NewPipeline(dataplane.Instance(), builtin.WithPipelineDelivery(dataplane.Deliver))

	// Callers open their windows together and then repeat the round, so
	// publications that are not serialized overlap within a single run.
	gate := make(chan struct{})

	group, ctx := errgroup.WithContext(t.Context())
	for caller := range callers {
		group.Go(func() error {
			definition := pipelineDefinition(fmt.Sprintf("entry%d", caller))
			<-gate
			for range rounds {
				if _, err := service.Update(ctx, &ynpb.UpdatePipelineRequest{Pipeline: definition}); err != nil {
					return err
				}
				got, err := service.Get(ctx, &ynpb.GetPipelineRequest{Id: definition.Id})
				if err != nil {
					return err
				}
				if diff := cmp.Diff(definition, got.GetPipeline(), protocmp.Transform()); diff != "" {
					return fmt.Errorf("incomplete definition for %q: %s", definition.Id.Name, diff)
				}
				if _, err := service.List(ctx, &ynpb.ListPipelinesRequest{}); err != nil {
					return err
				}
				if _, err := service.Delete(ctx, &ynpb.DeletePipelineRequest{Id: definition.Id}); err != nil {
					return err
				}
			}
			return nil
		})
	}
	close(gate)
	require.NoError(t, group.Wait())

	response, err := service.List(t.Context(), &ynpb.ListPipelinesRequest{})
	require.NoError(t, err)
	require.Empty(t, response.GetIds())
	require.Empty(t, dataplane.Instance().Agents())
}

// Test_Pipeline_Exhaustion_StatusesWithoutAgents verifies that a delete of an
// absent name reports NotFound in a zone with no room left, while an update
// the zone has no room for reports ResourceExhausted.
//
// Neither publishes anything nor reserves a service agent, and the pipeline
// published before keeps reading back.
func Test_Pipeline_Exhaustion_StatusesWithoutAgents(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	instance := dataplane.Instance()
	service := builtin.NewPipeline(instance, builtin.WithPipelineDelivery(dataplane.Deliver))
	definition := pipelineDefinition("kept")
	_, err := service.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: definition})
	require.NoError(t, err)
	agentRegistry := instance.Cp.AgentRegistry.Get()
	published := instance.Cp.CpConfigGen.Get()
	restore := nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator)
	defer restore()

	cases := []struct {
		name string
		call func() error
		want codes.Code
	}{
		{
			name: "absent delete",
			call: func() error {
				_, err := service.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: &commonpb.PipelineId{Name: "absent"}})
				return err
			},
			want: codes.NotFound,
		},
		{
			name: "update without room",
			call: func() error {
				_, err := service.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: pipelineDefinition("new")})
				return err
			},
			want: codes.ResourceExhausted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, status.Code(tc.call()))
			require.Same(t, published, instance.Cp.CpConfigGen.Get())
			require.Empty(t, instance.Agents())
			require.Same(t, agentRegistry, instance.Cp.AgentRegistry.Get())
			got, err := service.Get(t.Context(), &ynpb.GetPipelineRequest{Id: definition.Id})
			require.NoError(t, err)
			require.Empty(t, cmp.Diff(definition, got.GetPipeline(), protocmp.Transform()))
		})
	}
}

// Test_Pipeline_Exhaustion_DeleteWithoutRoomRemovesInPlace verifies that a
// delete of a pipeline no device runs takes it out of the published
// generation even with no room left: nothing is built, the generation
// stays published and the pipeline is gone.
func Test_Pipeline_Exhaustion_DeleteWithoutRoomRemovesInPlace(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	instance := dataplane.Instance()
	service := builtin.NewPipeline(instance, builtin.WithPipelineDelivery(dataplane.Deliver))
	definition := pipelineDefinition("kept")
	_, err := service.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: definition})
	require.NoError(t, err)
	published := instance.Cp.CpConfigGen.Get()
	restore := nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator)
	defer restore()

	_, err = service.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: definition.Id})

	require.NoError(t, err)
	require.Same(t, published, instance.Cp.CpConfigGen.Get(), "no generation is built")
	require.Empty(t, instance.Agents())
	_, err = service.Get(t.Context(), &ynpb.GetPipelineRequest{Id: definition.Id})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_Pipeline_LiveTopology_PreservesForwarding verifies that service-created
// pipelines forward packets and preserve counters on replacement.
//
// A missing-function update or live delete leaves the old graph forwarding.
func Test_Pipeline_LiveTopology_PreservesForwarding(t *testing.T) {
	topology := newServiceTopology(t)
	second := forwardingFunction()
	second.Id.Name = "second"
	_, err := topology.Function.Update(t.Context(), ynfb.NewFunctionUpdate(second))
	require.NoError(t, err)
	agents := topology.Dataplane.Instance().Agents()
	requireForwarding(t, topology, 1)

	replacement := &ynpb.Pipeline{
		Id:        &commonpb.PipelineId{Name: "live"},
		Functions: []*commonpb.FunctionId{{Name: "live"}, {Name: "second"}},
	}
	_, err = topology.Pipeline.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: replacement})
	require.NoError(t, err)
	response, err := topology.Pipeline.Get(t.Context(), &ynpb.GetPipelineRequest{Id: replacement.Id})
	require.NoError(t, err)
	require.Empty(t, cmp.Diff(replacement, response.GetPipeline(), protocmp.Transform()))
	requireForwarding(t, topology, 2)

	published := topology.Dataplane.Instance().Cp.CpConfigGen.Get()
	missing := &ynpb.Pipeline{
		Id:        replacement.Id,
		Functions: []*commonpb.FunctionId{{Name: "absent"}},
	}
	_, err = topology.Pipeline.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: missing})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Same(t, published, topology.Dataplane.Instance().Cp.CpConfigGen.Get())
	requireForwarding(t, topology, 3)

	_, err = topology.Pipeline.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: replacement.Id})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Same(t, published, topology.Dataplane.Instance().Cp.CpConfigGen.Get())
	requireForwarding(t, topology, 4)
	require.Equal(t, agents, topology.Dataplane.Instance().Agents())
}
