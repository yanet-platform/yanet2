package builtin_test

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

// newTopologyDataplane returns an empty externally driven dataplane.
func newTopologyDataplane(t testing.TB) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
	})
}

// topologyClient connects both services through request validation.
func topologyClient(t *testing.T, dataplane *nativetest.Dataplane) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer(grpc.UnaryInterceptor(xgrpc.ValidateUnaryInterceptor()))
	builtin.NewFunction(dataplane.Instance(), builtin.WithFunctionDelivery(dataplane.Deliver)).RegisterService(server)
	builtin.NewPipeline(dataplane.Instance(), builtin.WithPipelineDelivery(dataplane.Deliver)).RegisterService(server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	connection, err := grpc.NewClient("passthrough:///topology",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	return connection
}

// requireReadReleasesPin verifies that a read returns its generation pin
// before replying, while a separate pin keeps the measured generation alive.
func requireReadReleasesPin[Response any](
	t *testing.T,
	dataplane *nativetest.Dataplane,
	read func() (Response, error),
) (Response, error) {
	t.Helper()
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	before := atomic.LoadUint64(&generation.Gen.Refcnt)
	response, err := read()
	require.Equal(t, before, atomic.LoadUint64(&generation.Gen.Refcnt), "service read retains no generation pin")
	return response, err
}

// functionDefinition returns an idle function with ordered weighted chains.
func functionDefinition(name string) *ynpb.Function {
	return &ynpb.Function{
		Id: &commonpb.FunctionId{Name: name},
		Chains: []*ynpb.FunctionChain{
			{Weight: 3, Chain: &ynpb.Chain{Name: "first", Modules: []*commonpb.ModuleId{
				{Type: "forward", Name: "second"}, {Type: "blackhole", Name: "first"},
			}}},
			{Weight: 7, Chain: &ynpb.Chain{Name: "second"}},
			{Weight: 0, Chain: &ynpb.Chain{Name: "idle"}},
		},
	}
}

// Test_Function_Roundtrip_OrderedIdleDefinitions verifies ordered RPC
// roundtrips and validation before publication.
//
// Replacement, deletion and recreation preserve idle definitions; reads
// release their pins, and malformed requests are refused.
func Test_Function_Roundtrip_OrderedIdleDefinitions(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynpb.NewFunctionServiceClient(topologyClient(t, dataplane))
	response, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.ListFunctionsResponse, error) {
		return client.List(t.Context(), &ynpb.ListFunctionsRequest{})
	})
	require.NoError(t, err)
	require.Empty(t, response.GetIds())

	for _, name := range []string{"first", "middle", "last"} {
		definition := functionDefinition(name)
		_, err := client.Update(t.Context(), &ynpb.UpdateFunctionRequest{Function: definition})
		require.NoError(t, err)
		got, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.GetFunctionResponse, error) {
			return client.Get(t.Context(), &ynpb.GetFunctionRequest{Id: definition.Id})
		})
		require.NoError(t, err)
		require.True(t, proto.Equal(definition, got.GetFunction()))
	}
	_, err = client.Update(t.Context(), &ynpb.UpdateFunctionRequest{
		Function: &ynpb.Function{Id: &commonpb.FunctionId{Name: "first"}},
	})
	require.NoError(t, err)
	got, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.GetFunctionResponse, error) {
		return client.Get(t.Context(), &ynpb.GetFunctionRequest{Id: &commonpb.FunctionId{Name: "first"}})
	})
	require.NoError(t, err)
	require.True(t, proto.Equal(&ynpb.Function{Id: &commonpb.FunctionId{Name: "first"}}, got.GetFunction()))

	_, err = client.Delete(t.Context(), &ynpb.DeleteFunctionRequest{Id: &commonpb.FunctionId{Name: "middle"}})
	require.NoError(t, err)
	_, err = client.Update(t.Context(), &ynpb.UpdateFunctionRequest{Function: functionDefinition("recreated")})
	require.NoError(t, err)
	response, err = requireReadReleasesPin(t, dataplane, func() (*ynpb.ListFunctionsResponse, error) {
		return client.List(t.Context(), &ynpb.ListFunctionsRequest{})
	})
	require.NoError(t, err)
	var names []string
	for _, id := range response.GetIds() {
		names = append(names, id.GetName())
	}
	require.Equal(t, []string{"first", "recreated", "last"}, names)

	for _, tc := range []struct {
		name string
		call func(t *testing.T) error
		want codes.Code
	}{
		{"absent get", func(t *testing.T) error {
			_, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.GetFunctionResponse, error) {
				return client.Get(t.Context(), &ynpb.GetFunctionRequest{Id: &commonpb.FunctionId{Name: "absent"}})
			})
			return err
		}, codes.NotFound},
		{"absent delete", func(t *testing.T) error {
			_, err := client.Delete(t.Context(), &ynpb.DeleteFunctionRequest{Id: &commonpb.FunctionId{Name: "absent"}})
			return err
		}, codes.NotFound},
		{"missing update payload", func(t *testing.T) error {
			_, err := client.Update(t.Context(), &ynpb.UpdateFunctionRequest{})
			return err
		}, codes.InvalidArgument},
		{"missing get identity", func(t *testing.T) error {
			_, err := client.Get(t.Context(), &ynpb.GetFunctionRequest{})
			return err
		}, codes.InvalidArgument},
		{"missing delete identity", func(t *testing.T) error {
			_, err := client.Delete(t.Context(), &ynpb.DeleteFunctionRequest{})
			return err
		}, codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, status.Code(tc.call(t)))
		})
	}
	require.Empty(t, dataplane.Instance().Agents())
}

// Test_Function_UpdateAndDelete_Concurrent verifies that concurrent writers
// and readers preserve complete definitions without reserving agents.
func Test_Function_UpdateAndDelete_Concurrent(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	service := builtin.NewFunction(dataplane.Instance(), builtin.WithFunctionDelivery(dataplane.Deliver))
	gate := make(chan struct{})
	group, ctx := errgroup.WithContext(t.Context())
	for caller := range 8 {
		group.Go(func() error {
			definition := functionDefinition(fmt.Sprintf("entry%d", caller))
			<-gate
			for range 32 {
				if _, err := service.Update(ctx, &ynpb.UpdateFunctionRequest{Function: definition}); err != nil {
					return err
				}
				got, err := service.Get(ctx, &ynpb.GetFunctionRequest{Id: definition.Id})
				if err != nil {
					return err
				}
				if !proto.Equal(definition, got.GetFunction()) {
					return fmt.Errorf("incomplete definition for %q", definition.Id.Name)
				}
				if _, err := service.List(ctx, &ynpb.ListFunctionsRequest{}); err != nil {
					return err
				}
				if _, err := service.Delete(ctx, &ynpb.DeleteFunctionRequest{Id: definition.Id}); err != nil {
					return err
				}
			}
			return nil
		})
	}
	close(gate)
	require.NoError(t, group.Wait())
	response, err := service.List(t.Context(), &ynpb.ListFunctionsRequest{})
	require.NoError(t, err)
	require.Empty(t, response.GetIds())
	require.Empty(t, dataplane.Instance().Agents())
}

// Test_Function_Exhaustion_StatusesWithoutAgents verifies that missing deletes
// remain NotFound under exhaustion and other mutation failures stay Internal.
//
// Successful and failed calls reserve no service agent or arena.
func Test_Function_Exhaustion_StatusesWithoutAgents(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	instance := dataplane.Instance()
	service := builtin.NewFunction(instance, builtin.WithFunctionDelivery(dataplane.Deliver))
	definition := functionDefinition("kept")
	_, err := service.Update(t.Context(), &ynpb.UpdateFunctionRequest{Function: definition})
	require.NoError(t, err)
	agentRegistry := instance.Cp.AgentRegistry.Get()
	published := instance.Cp.CpConfigGen.Get()
	restore := nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator)
	defer restore()
	for _, tc := range []struct {
		name string
		call func() error
		want codes.Code
	}{
		{"missing delete before allocation", func() error {
			_, err := service.Delete(t.Context(), &ynpb.DeleteFunctionRequest{Id: &commonpb.FunctionId{Name: "absent"}})
			return err
		}, codes.NotFound},
		{"update allocation failure", func() error {
			_, err := service.Update(t.Context(), &ynpb.UpdateFunctionRequest{Function: functionDefinition("new")})
			return err
		}, codes.Internal},
		{"delete allocation failure", func() error {
			_, err := service.Delete(t.Context(), &ynpb.DeleteFunctionRequest{Id: definition.Id})
			return err
		}, codes.Internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, status.Code(tc.call()))
			require.Same(t, published, instance.Cp.CpConfigGen.Get())
			require.Empty(t, instance.Agents())
			require.True(t, agentRegistry == instance.Cp.AgentRegistry.Get())
			got, err := service.Get(t.Context(), &ynpb.GetFunctionRequest{Id: definition.Id})
			require.NoError(t, err)
			require.True(t, proto.Equal(definition, got.GetFunction()))
		})
	}
}

// Test_Function_LiveTopology_PreservesForwarding verifies that service-created
// functions forward packets and preserve counters on replacement.
//
// A missing-module update or live delete leaves the old graph forwarding.
func Test_Function_LiveTopology_PreservesForwarding(t *testing.T) {
	topology := newServiceTopology(t)
	agents := topology.Dataplane.Instance().Agents()
	requireForwarding(t, topology, 1)
	replacement := forwardingFunction()
	replacement.Chains[0].Weight = 5
	_, err := topology.Function.Update(t.Context(), &ynpb.UpdateFunctionRequest{Function: replacement})
	require.NoError(t, err)
	response, err := topology.Function.Get(t.Context(), &ynpb.GetFunctionRequest{Id: replacement.Id})
	require.NoError(t, err)
	require.True(t, proto.Equal(replacement, response.GetFunction()))
	requireForwarding(t, topology, 2)
	published := topology.Dataplane.Instance().Cp.CpConfigGen.Get()
	missing := forwardingFunction()
	missing.Chains[0].Chain.Modules[0].Name = "absent"
	_, err = topology.Function.Update(t.Context(), &ynpb.UpdateFunctionRequest{Function: missing})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Same(t, published, topology.Dataplane.Instance().Cp.CpConfigGen.Get())
	requireForwarding(t, topology, 3)
	_, err = topology.Function.Delete(t.Context(), &ynpb.DeleteFunctionRequest{Id: &commonpb.FunctionId{Name: "live"}})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Same(t, published, topology.Dataplane.Instance().Cp.CpConfigGen.Get())
	requireForwarding(t, topology, 4)
	require.Equal(t, agents, topology.Dataplane.Instance().Agents())
}

// Test_Function_Delete_IdlePipelineAllowsMissingChild verifies that an idle
// pipeline can retain a deleted function name until a device reaches it.
func Test_Function_Delete_IdlePipelineAllowsMissingChild(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	functions := builtin.NewFunction(dataplane.Instance(), builtin.WithFunctionDelivery(dataplane.Deliver))
	pipelines := builtin.NewPipeline(dataplane.Instance(), builtin.WithPipelineDelivery(dataplane.Deliver))
	_, err := functions.Update(t.Context(), &ynpb.UpdateFunctionRequest{Function: functionDefinition("idle")})
	require.NoError(t, err)
	pipeline := &ynpb.Pipeline{Id: &commonpb.PipelineId{Name: "idle"}, Functions: []*commonpb.FunctionId{{Name: "idle"}}}
	_, err = pipelines.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: pipeline})
	require.NoError(t, err)
	_, err = functions.Delete(t.Context(), &ynpb.DeleteFunctionRequest{Id: &commonpb.FunctionId{Name: "idle"}})
	require.NoError(t, err)
	response, err := pipelines.Get(t.Context(), &ynpb.GetPipelineRequest{Id: pipeline.Id})
	require.NoError(t, err)
	require.True(t, proto.Equal(pipeline, response.GetPipeline()))
	require.Empty(t, dataplane.Instance().Agents())
}
