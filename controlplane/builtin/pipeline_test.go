package builtin_test

import (
	"fmt"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// pipelineRequest packs test inputs including deliberately absent fields.
func pipelineRequest[Root any](request interface {
	Pack(*flatbuffers.Builder) flatbuffers.UOffsetT
}) *xgrpc.FlatBuffer[Root] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[Root](builder)
}

// deletePipelineRequest addresses a single named pipeline.
func deletePipelineRequest(name string) *xgrpc.FlatBuffer[ynfb.DeletePipelineRequest] {
	return pipelineRequest[ynfb.DeletePipelineRequest](&ynfb.DeletePipelineRequestT{Id: &commonfb.PipelineIdT{Name: name}})
}

// pipelineMatches checks the identifier and ordered function names.
func pipelineMatches(pipeline *ynfb.Pipeline, name string, functions ...string) bool {
	if pipeline == nil || pipeline.Id(nil) == nil || string(pipeline.Id(nil).Name()) != name {
		return false
	}
	if pipeline.FunctionsLength() != len(functions) {
		return false
	}
	var function commonfb.FunctionId
	for idx, want := range functions {
		if !pipeline.Functions(&function, idx) || string(function.Name()) != want {
			return false
		}
	}
	return true
}

// Test_Pipeline_UpdateGet_Roundtrip verifies that a pipeline reads back as
// written, its functions in order, including a replacement with no
// functions, and that no read keeps a generation pinned.
func Test_Pipeline_UpdateGet_Roundtrip(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynfb.NewPipelineServiceClient(topologyClient(t, dataplane))

	for _, functions := range [][]string{{"second", "first", "second"}, {}} {
		_, err := client.Update(t.Context(), ynfb.NewUpdatePipelineRequest("idle", functions))
		require.NoError(t, err)
		got, err := requireReadReleasesPin(t, dataplane, func() (*ynfb.GetPipelineResponse, error) {
			return client.Get(t.Context(), ynfb.NewGetPipelineRequest("idle"))
		})
		require.NoError(t, err)
		require.True(t, pipelineMatches(got.Pipeline(nil), "idle", functions...))
	}
	require.Empty(t, dataplane.Instance().Agents())
}

// Test_Pipeline_List_ReusesDeletedSlot verifies that pipelines are listed in
// registry order, a pipeline created after a delete taking the freed slot.
func Test_Pipeline_List_ReusesDeletedSlot(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynfb.NewPipelineServiceClient(topologyClient(t, dataplane))
	listNames := func() []string {
		response, err := requireReadReleasesPin(t, dataplane, func() (*ynfb.ListPipelinesResponse, error) {
			return client.List(t.Context(), pipelineRequest[ynfb.ListPipelinesRequest](&ynfb.ListPipelinesRequestT{}))
		})
		require.NoError(t, err)
		var names []string
		var id commonfb.PipelineId
		for idx := range response.IdsLength() {
			response.Ids(&id, idx)
			names = append(names, string(id.Name()))
		}
		return names
	}

	require.Empty(t, listNames())
	for _, name := range []string{"first", "middle", "last"} {
		_, err := client.Update(t.Context(), ynfb.NewUpdatePipelineRequest(name, nil))
		require.NoError(t, err)
	}
	_, err := client.Delete(t.Context(), deletePipelineRequest("middle"))
	require.NoError(t, err)
	_, err = client.Update(t.Context(), ynfb.NewUpdatePipelineRequest("recreated", nil))
	require.NoError(t, err)
	require.Equal(t, []string{"first", "recreated", "last"}, listNames())
}

// Test_Pipeline_Refusals_Statuses verifies that an absent name reports
// NotFound and a malformed request InvalidArgument.
func Test_Pipeline_Refusals_Statuses(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynfb.NewPipelineServiceClient(topologyClient(t, dataplane))
	cases := []struct {
		name string
		call func() error
		want codes.Code
	}{
		{
			name: "absent get",
			call: func() error {
				_, err := client.Get(t.Context(), ynfb.NewGetPipelineRequest("absent"))
				return err
			},
			want: codes.NotFound,
		},
		{
			name: "absent delete",
			call: func() error {
				_, err := client.Delete(t.Context(), deletePipelineRequest("absent"))
				return err
			},
			want: codes.NotFound,
		},
		{
			name: "missing update payload",
			call: func() error {
				_, err := client.Update(t.Context(), pipelineRequest[ynfb.UpdatePipelineRequest](&ynfb.UpdatePipelineRequestT{}))
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "missing get identity",
			call: func() error {
				_, err := client.Get(t.Context(), pipelineRequest[ynfb.GetPipelineRequest](&ynfb.GetPipelineRequestT{}))
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "missing delete identity",
			call: func() error {
				_, err := client.Delete(t.Context(), pipelineRequest[ynfb.DeletePipelineRequest](&ynfb.DeletePipelineRequestT{}))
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
	service := ynfb.NewPipelineServiceClient(topologyClient(t, dataplane))

	// Callers open their windows together and then repeat the round, so
	// publications that are not serialized overlap within a single run.
	gate := make(chan struct{})

	group, ctx := errgroup.WithContext(t.Context())
	for caller := range callers {
		group.Go(func() error {
			name := fmt.Sprintf("entry%d", caller)
			update := ynfb.NewUpdatePipelineRequest(name, []string{"second", "first"})
			<-gate
			for range rounds {
				if _, err := service.Update(ctx, update); err != nil {
					return err
				}
				got, err := service.Get(ctx, ynfb.NewGetPipelineRequest(name))
				if err != nil {
					return err
				}
				if !pipelineMatches(got.Pipeline(nil), name, "second", "first") {
					return fmt.Errorf("incomplete definition for %q", name)
				}
				if _, err := service.List(ctx, pipelineRequest[ynfb.ListPipelinesRequest](&ynfb.ListPipelinesRequestT{})); err != nil {
					return err
				}
				if _, err := service.Delete(ctx, deletePipelineRequest(name)); err != nil {
					return err
				}
			}
			return nil
		})
	}
	close(gate)
	require.NoError(t, group.Wait())

	response, err := service.List(t.Context(), pipelineRequest[ynfb.ListPipelinesRequest](&ynfb.ListPipelinesRequestT{}))
	require.NoError(t, err)
	require.Zero(t, response.IdsLength())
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
	service := ynfb.NewPipelineServiceClient(topologyClient(t, dataplane))
	const name = "kept"
	update := ynfb.NewUpdatePipelineRequest(name, []string{"second", "first"})
	_, err := service.Update(t.Context(), update)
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
				_, err := service.Delete(t.Context(), deletePipelineRequest("absent"))
				return err
			},
			want: codes.NotFound,
		},
		{
			name: "update without room",
			call: func() error {
				_, err := service.Update(t.Context(), ynfb.NewUpdatePipelineRequest("new", nil))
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
			got, err := service.Get(t.Context(), ynfb.NewGetPipelineRequest(name))
			require.NoError(t, err)
			require.True(t, pipelineMatches(got.Pipeline(nil), name, "second", "first"))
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
	service := ynfb.NewPipelineServiceClient(topologyClient(t, dataplane))
	const name = "kept"
	update := ynfb.NewUpdatePipelineRequest(name, []string{"second", "first"})
	_, err := service.Update(t.Context(), update)
	require.NoError(t, err)
	published := instance.Cp.CpConfigGen.Get()
	restore := nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator)
	defer restore()

	_, err = service.Delete(t.Context(), deletePipelineRequest(name))

	require.NoError(t, err)
	require.Same(t, published, instance.Cp.CpConfigGen.Get(), "no generation is built")
	require.Empty(t, instance.Agents())
	_, err = service.Get(t.Context(), ynfb.NewGetPipelineRequest(name))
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

	_, err = topology.Pipeline.Update(t.Context(), ynfb.NewUpdatePipelineRequest("live", []string{"live", "second"}))
	require.NoError(t, err)
	response, err := topology.Pipeline.Get(t.Context(), ynfb.NewGetPipelineRequest("live"))
	require.NoError(t, err)
	require.True(t, pipelineMatches(response.Pipeline(nil), "live", "live", "second"))
	requireForwarding(t, topology, 2)

	published := topology.Dataplane.Instance().Cp.CpConfigGen.Get()
	_, err = topology.Pipeline.Update(t.Context(), ynfb.NewUpdatePipelineRequest("live", []string{"absent"}))
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Same(t, published, topology.Dataplane.Instance().Cp.CpConfigGen.Get())
	requireForwarding(t, topology, 3)

	_, err = topology.Pipeline.Delete(t.Context(), deletePipelineRequest("live"))
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Same(t, published, topology.Dataplane.Instance().Cp.CpConfigGen.Get())
	requireForwarding(t, topology, 4)
	require.Equal(t, agents, topology.Dataplane.Instance().Agents())
}
