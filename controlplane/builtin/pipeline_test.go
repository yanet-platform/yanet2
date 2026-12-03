package builtin_test

import (
	"fmt"
	"net"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// pipelineDefinition returns an idle pipeline with ordered function names.
func pipelineDefinition(name string) *ynpb.Pipeline {
	return &ynpb.Pipeline{
		Id:        &commonpb.PipelineId{Name: name},
		Functions: []*commonpb.FunctionId{{Name: "second"}, {Name: "first"}},
	}
}

// Test_Pipeline_Roundtrip_OrderedIdleDefinitions verifies ordered RPC
// roundtrips and validation before publication.
//
// Replacement, deletion and recreation preserve idle definitions; reads
// release their pins, and malformed requests are refused.
func Test_Pipeline_Roundtrip_OrderedIdleDefinitions(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	client := ynpb.NewPipelineServiceClient(topologyClient(t, dataplane))
	response, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.ListPipelinesResponse, error) {
		return client.List(t.Context(), &ynpb.ListPipelinesRequest{})
	})
	require.NoError(t, err)
	require.Empty(t, response.GetIds())

	for _, name := range []string{"first", "middle", "last"} {
		definition := pipelineDefinition(name)
		_, err := client.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: definition})
		require.NoError(t, err)
		got, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.GetPipelineResponse, error) {
			return client.Get(t.Context(), &ynpb.GetPipelineRequest{Id: definition.Id})
		})
		require.NoError(t, err)
		require.True(t, proto.Equal(definition, got.GetPipeline()))
	}
	_, err = client.Update(t.Context(), &ynpb.UpdatePipelineRequest{
		Pipeline: &ynpb.Pipeline{Id: &commonpb.PipelineId{Name: "first"}},
	})
	require.NoError(t, err)
	got, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.GetPipelineResponse, error) {
		return client.Get(t.Context(), &ynpb.GetPipelineRequest{Id: &commonpb.PipelineId{Name: "first"}})
	})
	require.NoError(t, err)
	require.True(t, proto.Equal(&ynpb.Pipeline{Id: &commonpb.PipelineId{Name: "first"}}, got.GetPipeline()))

	_, err = client.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: &commonpb.PipelineId{Name: "middle"}})
	require.NoError(t, err)
	_, err = client.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: pipelineDefinition("recreated")})
	require.NoError(t, err)
	response, err = requireReadReleasesPin(t, dataplane, func() (*ynpb.ListPipelinesResponse, error) {
		return client.List(t.Context(), &ynpb.ListPipelinesRequest{})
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
			_, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.GetPipelineResponse, error) {
				return client.Get(t.Context(), &ynpb.GetPipelineRequest{Id: &commonpb.PipelineId{Name: "absent"}})
			})
			return err
		}, codes.NotFound},
		{"absent delete", func(t *testing.T) error {
			_, err := client.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: &commonpb.PipelineId{Name: "absent"}})
			return err
		}, codes.NotFound},
		{"missing update payload", func(t *testing.T) error {
			_, err := client.Update(t.Context(), &ynpb.UpdatePipelineRequest{})
			return err
		}, codes.InvalidArgument},
		{"missing get identity", func(t *testing.T) error {
			_, err := client.Get(t.Context(), &ynpb.GetPipelineRequest{})
			return err
		}, codes.InvalidArgument},
		{"missing delete identity", func(t *testing.T) error {
			_, err := client.Delete(t.Context(), &ynpb.DeletePipelineRequest{})
			return err
		}, codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, status.Code(tc.call(t)))
		})
	}
	require.Empty(t, dataplane.Instance().Agents())
}

// Test_Pipeline_UpdateAndDelete_Concurrent verifies that concurrent writers
// and readers preserve complete definitions without reserving agents.
func Test_Pipeline_UpdateAndDelete_Concurrent(t *testing.T) {
	dataplane := newTopologyDataplane(t)
	service := builtin.NewPipeline(dataplane.Instance(), builtin.WithPipelineDelivery(dataplane.Deliver))
	gate := make(chan struct{})
	group, ctx := errgroup.WithContext(t.Context())
	for caller := range 8 {
		group.Go(func() error {
			definition := pipelineDefinition(fmt.Sprintf("entry%d", caller))
			<-gate
			for range 32 {
				if _, err := service.Update(ctx, &ynpb.UpdatePipelineRequest{Pipeline: definition}); err != nil {
					return err
				}
				got, err := service.Get(ctx, &ynpb.GetPipelineRequest{Id: definition.Id})
				if err != nil {
					return err
				}
				if !proto.Equal(definition, got.GetPipeline()) {
					return fmt.Errorf("incomplete definition for %q", definition.Id.Name)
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

// Test_Pipeline_Exhaustion_StatusesWithoutAgents verifies that missing deletes
// remain NotFound under exhaustion and other mutation failures stay Internal.
//
// Successful and failed calls reserve no service agent or arena.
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
	for _, tc := range []struct {
		name string
		call func() error
		want codes.Code
	}{
		{"missing delete before allocation", func() error {
			_, err := service.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: &commonpb.PipelineId{Name: "absent"}})
			return err
		}, codes.NotFound},
		{"update allocation failure", func() error {
			_, err := service.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: pipelineDefinition("new")})
			return err
		}, codes.Internal},
		{"delete allocation failure", func() error {
			_, err := service.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: definition.Id})
			return err
		}, codes.Internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, status.Code(tc.call()))
			require.Same(t, published, instance.Cp.CpConfigGen.Get())
			require.Empty(t, instance.Agents())
			require.True(t, agentRegistry == instance.Cp.AgentRegistry.Get())
			got, err := service.Get(t.Context(), &ynpb.GetPipelineRequest{Id: definition.Id})
			require.NoError(t, err)
			require.True(t, proto.Equal(definition, got.GetPipeline()))
		})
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
		Target: "port1", Mode: forwardshm.ModeOut, Counter: "forwarded",
	}})
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))
	functions := builtin.NewFunction(instance, builtin.WithFunctionDelivery(dataplane.Deliver))
	pipelines := builtin.NewPipeline(instance, builtin.WithPipelineDelivery(dataplane.Deliver))
	_, err = functions.Update(t.Context(), &ynpb.UpdateFunctionRequest{Function: forwardingFunction()})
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
func forwardingFunction() *ynpb.Function {
	return &ynpb.Function{
		Id: &commonpb.FunctionId{Name: "live"},
		Chains: []*ynpb.FunctionChain{{Weight: 1, Chain: &ynpb.Chain{
			Name: "forward", Modules: []*commonpb.ModuleId{{Type: "forward", Name: "forward"}},
		}}},
	}
}

// requireForwarding checks packet delivery and cumulative topology counters.
func requireForwarding(t *testing.T, topology *serviceTopology, packets uint64) {
	t.Helper()
	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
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
		var total uint64
		for _, group := range groups {
			for _, counter := range group.Counters {
				if counter.Name == "input" {
					for _, values := range counter.Values {
						total += values[0]
					}
				}
			}
		}
		require.Equal(t, packets, total, "%s input counter continues", kind)
	}
}

// Test_Pipeline_LiveTopology_PreservesForwarding verifies that service-created
// pipelines forward packets and preserve counters on replacement.
//
// A missing-function update or live delete leaves the old graph forwarding.
func Test_Pipeline_LiveTopology_PreservesForwarding(t *testing.T) {
	topology := newServiceTopology(t)
	second := forwardingFunction()
	second.Id.Name = "second"
	_, err := topology.Function.Update(t.Context(), &ynpb.UpdateFunctionRequest{Function: second})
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
	require.True(t, proto.Equal(replacement, response.GetPipeline()))
	requireForwarding(t, topology, 2)
	published := topology.Dataplane.Instance().Cp.CpConfigGen.Get()
	_, err = topology.Pipeline.Update(t.Context(), &ynpb.UpdatePipelineRequest{Pipeline: &ynpb.Pipeline{
		Id: &commonpb.PipelineId{Name: "live"}, Functions: []*commonpb.FunctionId{{Name: "absent"}},
	}})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Same(t, published, topology.Dataplane.Instance().Cp.CpConfigGen.Get())
	requireForwarding(t, topology, 3)
	_, err = topology.Pipeline.Delete(t.Context(), &ynpb.DeletePipelineRequest{Id: &commonpb.PipelineId{Name: "live"}})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Same(t, published, topology.Dataplane.Instance().Cp.CpConfigGen.Get())
	requireForwarding(t, topology, 4)
	require.Equal(t, agents, topology.Dataplane.Instance().Agents())
}
