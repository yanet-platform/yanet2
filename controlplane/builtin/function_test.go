package builtin_test

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"

	"github.com/c2h5oh/datasize"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/google/go-cmp/cmp"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/testing/protocmp"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// newTopologyDataplane returns an empty externally driven dataplane.
func newTopologyDataplane(t testing.TB) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
	})
}

// topologyClient connects the topology services through request validation.
func topologyClient(t *testing.T, dataplane *nativetest.Dataplane) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(int(datasize.MB))
	server := grpc.NewServer(grpc.UnaryInterceptor(xgrpc.ValidateUnaryInterceptor()))
	builtin.NewInspect(dataplane.Instance()).RegisterService(server)
	builtin.NewMemory(dataplane.Instance()).RegisterService(server)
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

// listFunctionsRequest builds the empty listing request.
func listFunctionsRequest() *xgrpc.FlatBuffer[ynfb.ListFunctionsRequest] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.ListFunctionsRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.ListFunctionsRequest](builder)
}

// getFunctionWithoutID omits the lookup identity entirely.
func getFunctionWithoutID() *xgrpc.FlatBuffer[ynfb.GetFunctionRequest] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.GetFunctionRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.GetFunctionRequest](builder)
}

// updateFunctionRequest preserves missing nested fields for validation.
func updateFunctionRequest(function *ynfb.FunctionT) *xgrpc.FlatBuffer[ynfb.UpdateFunctionRequest] {
	request := ynfb.NewFunctionUpdate(function)
	return xgrpc.WrapFlatBuffer[ynfb.UpdateFunctionRequest](request.Table().Bytes)
}

// deleteFunctionRequest permits an omitted identity.
func deleteFunctionRequest(id *commonfb.FunctionIdT) *xgrpc.FlatBuffer[ynfb.DeleteFunctionRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&ynfb.DeleteFunctionRequestT{Id: id}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.DeleteFunctionRequest](builder)
}

// functionDefinition returns an idle function with ordered weighted chains.
func functionDefinition(name string) *ynfb.FunctionT {
	return &ynfb.FunctionT{
		Id: &commonfb.FunctionIdT{Name: name},
		Chains: []*ynfb.FunctionChainT{
			{Weight: 3, Chain: &ynfb.ChainT{Name: "first", Modules: []*commonfb.ModuleIdT{
				{Type: "forward", Name: "second"}, {Type: "blackhole", Name: "first"},
			}}},
			{Weight: 7, Chain: &ynfb.ChainT{Name: "second"}},
			{Weight: 0, Chain: &ynfb.ChainT{Name: "idle"}},
		},
	}
}

// serviceTopology holds services whose published input forwards to port1.
type serviceTopology struct {
	Dataplane *nativetest.Dataplane
	Function  *builtin.Function
	Pipeline  *builtin.Pipeline
}

// newServiceTopology publishes both topology levels through their services.
func newServiceTopology(t *testing.T) *serviceTopology {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0", "port1"},
		Modules:     []string{"forward"},
		DeviceTypes: []string{"plain"},
	})
	instance := dataplane.Instance()
	owner, err := agent.Attach(instance, "forward-owner", uint64(32*datasize.MB))
	require.NoError(t, err)
	module, err := forwardshm.NewConfig(owner, "forward", []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port1", Mode: forwardshm.ModeOut, Counter: "forwarded",
	}})
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))
	functions := builtin.NewFunction(instance, builtin.WithFunctionDelivery(dataplane.Deliver))
	pipelines := builtin.NewPipeline(instance, builtin.WithPipelineDelivery(dataplane.Deliver))
	_, err = functions.Update(t.Context(), ynfb.NewFunctionUpdate(forwardingFunction()))
	require.NoError(t, err)
	for _, pipeline := range []*ynpb.Pipeline{
		{Id: &commonpb.PipelineId{Name: "live"}, Functions: []*commonpb.FunctionId{{Name: "live"}}},
		{Id: &commonpb.PipelineId{Name: "empty"}},
		{Id: &commonpb.PipelineId{Name: "empty_output"}},
	} {
		_, err := pipelines.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: pipeline})
		require.NoError(t, err)
	}
	var devices []*layout.CpDevice
	for _, name := range []string{"port0", "port1"} {
		input := "empty"
		if name == "port0" {
			input = "live"
		}
		device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
			Name:   name,
			Input:  []cpconfig.DevicePipelineConfig{{Name: input, Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "empty_output", Weight: 1}},
		})
		require.NoError(t, err)
		devices = append(devices, device)
	}
	require.NoError(t, cpconfig.UpdateDevices(instance, devices, deliver))
	return &serviceTopology{Dataplane: dataplane, Function: functions, Pipeline: pipelines}
}

// forwardingFunction returns one weighted chain forwarding through the module.
func forwardingFunction() *ynfb.FunctionT {
	return &ynfb.FunctionT{
		Id: &commonfb.FunctionIdT{Name: "live"},
		Chains: []*ynfb.FunctionChainT{{Weight: 1, Chain: &ynfb.ChainT{
			Name: "forward", Modules: []*commonfb.ModuleIdT{{Type: "forward", Name: "forward"}},
		}}},
	}
}

// requireForwarding sends one packet through the live topology and checks
// that it leaves unchanged and that the live function and pipeline have
// counted the given number of input packets so far.
func requireForwarding(t *testing.T, topology *serviceTopology, inputPackets uint64) {
	t.Helper()
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options,
		&layers.Ethernet{
			SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2},
			EthernetType: layers.EthernetTypeIPv4,
		},
		&layers.IPv4{
			Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4,
			SrcIP: net.IPv4(192, 0, 2, 1), DstIP: net.IPv4(198, 51, 100, 1),
		},
		&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)},
	))
	frame := buffer.Bytes()
	result, err := topology.Dataplane.Round(0, 0, frame)
	require.NoError(t, err)
	require.Empty(t, result.Drop)
	require.Equal(t, [][]byte{frame}, result.Output)
	generation, err := topology.Dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	for _, kind := range []string{"function", "pipeline"} {
		groups, err := generation.Counters([]zone.CounterTag{
			{Key: "kind", Value: kind}, {Key: kind, Value: "live"},
		})
		require.NoError(t, err)
		require.Equal(t, inputPackets, countedInputPackets(groups), "%s input counter continues", kind)
	}
}

// countedInputPackets sums the packets the input counters of the groups
// counted over every worker; the first value of such a counter counts
// packets, the second bytes.
func countedInputPackets(groups []zone.CounterGroup) uint64 {
	var total uint64
	for _, group := range groups {
		for _, counter := range group.Counters {
			if counter.Name != "input" {
				continue
			}
			for _, values := range counter.Values {
				total += values[0]
			}
		}
	}
	return total
}

// Test_Function_UpdateGet_Roundtrip verifies that a function reads back as
// written, its chains and modules in order, including a replacement with no
// chains, and that no read keeps a generation pinned.
func Test_Function_UpdateGet_Roundtrip(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynfb.NewFunctionServiceClient(topologyClient(t, dataplane))

	for _, definition := range []*ynfb.FunctionT{
		functionDefinition("idle"),
		{Id: &commonfb.FunctionIdT{Name: "idle"}},
	} {
		_, err := client.Update(t.Context(), updateFunctionRequest(definition))
		require.NoError(t, err)
		got, err := requireReadReleasesPin(t, dataplane, func() (*ynfb.GetFunctionResponse, error) {
			return client.Get(t.Context(), ynfb.NewGetFunctionRequest(definition.Id.Name))
		})
		require.NoError(t, err)
		require.True(t, ynfb.NewFunctionUpdate(definition).Function(nil).Equal(got.Function(nil)))
	}
	require.Empty(t, dataplane.Instance().Agents())
}

// Test_Function_List_ReusesDeletedSlot verifies that functions are listed in
// registry order, a function created after a delete taking the freed slot.
func Test_Function_List_ReusesDeletedSlot(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynfb.NewFunctionServiceClient(topologyClient(t, dataplane))
	listNames := func() []string {
		response, err := requireReadReleasesPin(t, dataplane, func() (*ynfb.ListFunctionsResponse, error) {
			return client.List(t.Context(), listFunctionsRequest())
		})
		require.NoError(t, err)
		var names []string
		var id commonfb.FunctionId
		for idx := range response.IdsLength() {
			response.Ids(&id, idx)
			names = append(names, string(id.Name()))
		}
		return names
	}

	require.Empty(t, listNames())
	for _, name := range []string{"first", "middle", "last"} {
		_, err := client.Update(t.Context(), updateFunctionRequest(functionDefinition(name)))
		require.NoError(t, err)
	}
	_, err := client.Delete(t.Context(), deleteFunctionRequest(&commonfb.FunctionIdT{Name: "middle"}))
	require.NoError(t, err)
	_, err = client.Update(t.Context(), updateFunctionRequest(functionDefinition("recreated")))
	require.NoError(t, err)
	require.Equal(t, []string{"first", "recreated", "last"}, listNames())
}

// Test_Function_Refusals_Statuses verifies that an absent name reports
// NotFound and a malformed request InvalidArgument.
func Test_Function_Refusals_Statuses(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynfb.NewFunctionServiceClient(topologyClient(t, dataplane))
	absent := &commonfb.FunctionIdT{Name: "absent"}
	cases := []struct {
		name string
		call func() error
		want codes.Code
	}{
		{
			name: "absent get",
			call: func() error {
				_, err := client.Get(t.Context(), ynfb.NewGetFunctionRequest(absent.Name))
				return err
			},
			want: codes.NotFound,
		},
		{
			name: "absent delete",
			call: func() error {
				_, err := client.Delete(t.Context(), deleteFunctionRequest(absent))
				return err
			},
			want: codes.NotFound,
		},
		{
			name: "missing update payload",
			call: func() error {
				_, err := client.Update(t.Context(), updateFunctionRequest(nil))
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "missing get identity",
			call: func() error {
				_, err := client.Get(t.Context(), getFunctionWithoutID())
				return err
			},
			want: codes.InvalidArgument,
		},
		{
			name: "missing delete identity",
			call: func() error {
				_, err := client.Delete(t.Context(), deleteFunctionRequest(nil))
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

// Test_Function_UpdateAndDelete_Concurrent verifies that concurrent writers
// and readers preserve complete definitions without reserving agents.
func Test_Function_UpdateAndDelete_Concurrent(t *testing.T) {
	const callers = 8
	const rounds = 32

	dataplane := newTopologyDataplane(t)
	service := builtin.NewFunction(dataplane.Instance(), builtin.WithFunctionDelivery(dataplane.Deliver))

	// Callers open their windows together and then repeat the round, so
	// publications that are not serialized overlap within a single run.
	gate := make(chan struct{})

	group, ctx := errgroup.WithContext(t.Context())
	for caller := range callers {
		group.Go(func() error {
			definition := functionDefinition(fmt.Sprintf("entry%d", caller))
			<-gate
			for range rounds {
				if _, err := service.Update(ctx, ynfb.NewFunctionUpdate(definition)); err != nil {
					return err
				}
				got, err := service.Get(ctx, fbtest.Receive(ynfb.NewGetFunctionRequest(definition.Id.Name)))
				if err != nil {
					return err
				}
				if !ynfb.NewFunctionUpdate(definition).Function(nil).Equal(fbtest.Receive(got).Function(nil)) {
					return fmt.Errorf("incomplete definition for %q", definition.Id.Name)
				}
				if _, err := service.List(ctx, &ynfb.ListFunctionsRequest{}); err != nil {
					return err
				}
				if _, err := service.Delete(ctx, fbtest.Receive(deleteFunctionRequest(definition.Id))); err != nil {
					return err
				}
			}
			return nil
		})
	}
	close(gate)
	require.NoError(t, group.Wait())

	response, err := service.List(t.Context(), &ynfb.ListFunctionsRequest{})
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(response).IdsLength())
	require.Empty(t, dataplane.Instance().Agents())
}

// Test_Function_Exhaustion_StatusesWithoutAgents verifies that a delete of an
// absent name reports NotFound in a zone with no room left, while an update
// the zone has no room for reports ResourceExhausted.
//
// Neither publishes anything nor reserves a service agent, and the function
// published before keeps reading back.
func Test_Function_Exhaustion_StatusesWithoutAgents(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	instance := dataplane.Instance()
	service := builtin.NewFunction(instance, builtin.WithFunctionDelivery(dataplane.Deliver))
	definition := functionDefinition("kept")
	_, err := service.Update(t.Context(), ynfb.NewFunctionUpdate(definition))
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
				_, err := service.Delete(t.Context(), fbtest.Receive(deleteFunctionRequest(&commonfb.FunctionIdT{Name: "absent"})))
				return err
			},
			want: codes.NotFound,
		},
		{
			name: "update without room",
			call: func() error {
				_, err := service.Update(t.Context(), ynfb.NewFunctionUpdate(functionDefinition("new")))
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
			got, err := service.Get(t.Context(), fbtest.Receive(ynfb.NewGetFunctionRequest(definition.Id.Name)))
			require.NoError(t, err)
			require.True(t, ynfb.NewFunctionUpdate(definition).Function(nil).Equal(fbtest.Receive(got).Function(nil)))
		})
	}
}

// Test_Function_Exhaustion_DeleteWithoutRoomRemovesInPlace verifies that a
// delete of a function no device runs takes it out of the published
// generation even with no room left: nothing is built, the generation
// stays published and the function is gone.
func Test_Function_Exhaustion_DeleteWithoutRoomRemovesInPlace(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	instance := dataplane.Instance()
	service := builtin.NewFunction(instance, builtin.WithFunctionDelivery(dataplane.Deliver))
	definition := functionDefinition("kept")
	_, err := service.Update(t.Context(), ynfb.NewFunctionUpdate(definition))
	require.NoError(t, err)
	published := instance.Cp.CpConfigGen.Get()
	restore := nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator)
	defer restore()

	_, err = service.Delete(t.Context(), fbtest.Receive(deleteFunctionRequest(definition.Id)))

	require.NoError(t, err)
	require.Same(t, published, instance.Cp.CpConfigGen.Get(), "no generation is built")
	require.Empty(t, instance.Agents())
	_, err = service.Get(t.Context(), fbtest.Receive(ynfb.NewGetFunctionRequest(definition.Id.Name)))
	require.Equal(t, codes.NotFound, status.Code(err))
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
	_, err := topology.Function.Update(t.Context(), ynfb.NewFunctionUpdate(replacement))
	require.NoError(t, err)
	response, err := topology.Function.Get(t.Context(), fbtest.Receive(ynfb.NewGetFunctionRequest(replacement.Id.Name)))
	require.NoError(t, err)
	require.True(t, ynfb.NewFunctionUpdate(replacement).Function(nil).Equal(fbtest.Receive(response).Function(nil)))
	requireForwarding(t, topology, 2)

	published := topology.Dataplane.Instance().Cp.CpConfigGen.Get()
	missing := forwardingFunction()
	missing.Chains[0].Chain.Modules[0].Name = "absent"
	_, err = topology.Function.Update(t.Context(), ynfb.NewFunctionUpdate(missing))
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Same(t, published, topology.Dataplane.Instance().Cp.CpConfigGen.Get())
	requireForwarding(t, topology, 3)

	_, err = topology.Function.Delete(t.Context(), fbtest.Receive(deleteFunctionRequest(replacement.Id)))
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
	_, err := functions.Update(t.Context(), ynfb.NewFunctionUpdate(functionDefinition("idle")))
	require.NoError(t, err)
	pipeline := &ynpb.Pipeline{
		Id:        &commonpb.PipelineId{Name: "idle"},
		Functions: []*commonpb.FunctionId{{Name: "idle"}},
	}
	_, err = pipelines.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: pipeline})
	require.NoError(t, err)

	_, err = functions.Delete(t.Context(), fbtest.Receive(deleteFunctionRequest(&commonfb.FunctionIdT{Name: "idle"})))
	require.NoError(t, err)
	response, err := pipelines.Get(t.Context(), &ynpb.GetPipelineRequest{Id: pipeline.Id})
	require.NoError(t, err)
	require.Empty(t, cmp.Diff(pipeline, response.GetPipeline(), protocmp.Transform()))
	require.Empty(t, dataplane.Instance().Agents())
}
