package yanetsnap_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	fwstatemapfb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapfb/v1"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// fakeInspect answers the instance description a capture starts with.
type fakeInspect struct {
	ynfb.UnimplementedInspectServiceServer
	response *ynfb.InspectResponseT
}

func (m *fakeInspect) Inspect(ctx context.Context, request *ynfb.InspectRequest) (*xgrpc.FlatBuffer[ynfb.InspectResponse], error) {
	return xgrpc.WrapFlatBuffer[ynfb.InspectResponse](snaptest.Inspect(m.response)), nil
}

// fakeFunctions returns one function, named as it is asked.
type fakeFunctions struct {
	ynfb.UnimplementedFunctionServiceServer
}

func (m *fakeFunctions) Get(
	ctx context.Context,
	request *ynfb.GetFunctionRequest,
) (*xgrpc.FlatBuffer[ynfb.GetFunctionResponse], error) {
	builder := flatbuffers.NewBuilder(128)
	response := ynfb.GetFunctionResponseT{
		Function: &ynfb.FunctionT{Id: &commonfb.FunctionIdT{Name: string(request.Id(nil).Name())}},
	}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.GetFunctionResponse](builder), nil
}

// fakePipelines returns a complete read with repeated references.
type fakePipelines struct {
	ynfb.UnimplementedPipelineServiceServer
}

func (m *fakePipelines) Get(
	ctx context.Context,
	request *ynfb.GetPipelineRequest,
) (*xgrpc.FlatBuffer[ynfb.GetPipelineResponse], error) {
	image := snaptest.Pipeline(string(request.Id(nil).Name()), "route", "acl", "route")
	return xgrpc.WrapFlatBuffer[ynfb.GetPipelineResponse](image), nil
}

// fakeRouteMPLS echoes the requested name so each file identifies its owner.
type fakeRouteMPLS struct {
	routemplsfb.UnimplementedRouteMPLSServiceServer
	rules  []*routemplsfb.RuleT
	writes chan *routemplsfb.CreateConfigRequest
}

func (m *fakeRouteMPLS) ShowConfig(
	ctx context.Context,
	request *routemplsfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[routemplsfb.ShowConfigResponse], error) {
	builder := flatbuffers.NewBuilder(0)
	response := routemplsfb.ShowConfigResponseT{Name: string(request.Name()), Rules: m.rules}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[routemplsfb.ShowConfigResponse](builder), nil
}

func (m *fakeRouteMPLS) CreateConfig(
	ctx context.Context,
	request *routemplsfb.CreateConfigRequest,
) (*xgrpc.FlatBuffer[routemplsfb.CreateConfigResponse], error) {
	m.writes <- request
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.CreateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[routemplsfb.CreateConfigResponse](builder), nil
}

// fakePorts returns a port that binds no pipeline, whatever port is asked.
type fakePorts struct {
	plainfb.UnimplementedDevicePlainServiceServer
}

func (m *fakePorts) ShowDevice(
	ctx context.Context,
	request *plainfb.ShowDevicePlainRequest,
) (*xgrpc.FlatBuffer[plainfb.ShowDevicePlainResponse], error) {
	return xgrpc.WrapFlatBuffer[plainfb.ShowDevicePlainResponse](snaptest.Plain(&commonfb.DeviceT{})), nil
}

// fakeRegistries reports one service, one worker and its device.
type fakeRegistries struct {
	ynfb.UnimplementedDeviceServiceServer
	ynfb.UnimplementedGatewayServer
	ynfb.UnimplementedCountersServiceServer
}

func (m *fakeRegistries) List(
	ctx context.Context,
	request *ynfb.ListDevicesRequest,
) (*xgrpc.FlatBuffer[ynfb.ListDevicesResponse], error) {
	builder := flatbuffers.NewBuilder(128)
	response := ynfb.ListDevicesResponseT{Ids: []*ynfb.DeviceIdT{
		{Type: "plain", Name: "port0", Index: 7},
	}}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.ListDevicesResponse](builder), nil
}

func (m *fakeRegistries) ListServices(
	ctx context.Context,
	request *ynfb.ListServicesRequest,
) (*xgrpc.FlatBuffer[ynfb.ListServicesResponse], error) {
	builder := flatbuffers.NewBuilder(128)
	response := ynfb.ListServicesResponseT{Services: []*ynfb.RegisteredBackendT{
		{Backend: &ynfb.BackendDescT{Name: "test.Service"}},
	}}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.ListServicesResponse](builder), nil
}

func (m *fakeRegistries) Workers(
	ctx context.Context,
	request *ynfb.WorkerCountersRequest,
) (*xgrpc.FlatBuffer[ynfb.WorkerCountersResponse], error) {
	builder := flatbuffers.NewBuilder(128)
	response := ynfb.WorkerCountersResponseT{Workers: []*ynfb.WorkerCounterT{{
		Iterations:  1<<54 + 1,
		Assignments: []*ynfb.WorkerAssignmentT{{DeviceId: 7, QueueId: 2, Weight: 3}},
	}}}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.WorkerCountersResponse](builder), nil
}

// fakeMaps answers the listing with the maps the test gives or with the
// refusal the test gives, beside the trailer the test gives, and refuses
// to read a map with the refusal of its own.
type fakeMaps struct {
	fwstatemapfb.UnimplementedFWStateMapServiceServer
	listed  *fwstatemapfb.ListMapsResponseT
	refusal error
	unread  error
	trailer metadata.MD
}

func (m *fakeMaps) ListMaps(
	ctx context.Context,
	request *fwstatemapfb.ListMapsRequest,
) (*xgrpc.FlatBuffer[fwstatemapfb.ListMapsResponse], error) {
	if m.trailer != nil {
		grpc.SetTrailer(ctx, m.trailer)
	}
	if m.refusal != nil {
		return nil, m.refusal
	}
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(m.listed.Pack(builder))
	return xgrpc.TakeFlatBuffer[fwstatemapfb.ListMapsResponse](builder), nil
}

func (m *fakeMaps) GetMapStats(
	ctx context.Context,
	request *fwstatemapfb.GetMapStatsRequest,
) (*xgrpc.FlatBuffer[fwstatemapfb.GetMapStatsResponse], error) {
	return nil, m.unread
}

// fakeRings refuses to list the rings as the test says.
type fakeRings struct {
	ringfb.UnimplementedRingServiceServer
	refusal error
}

func (m *fakeRings) ListRings(
	ctx context.Context,
	request *ringfb.ListRingsRequest,
) (*xgrpc.FlatBuffer[ringfb.ListRingsResponse], error) {
	return nil, m.refusal
}

// dialFake starts a gRPC server that answers the reads a capture makes as
// far as the fake services go: the instance description given, a function
// for every function it names, a port that binds no pipeline for every
// plain device it names and the registry views, beside the services
// a test registers. Every other call fails the way a gateway fails a
// method it does not serve. It returns a connection to the server.
func dialFake(
	t *testing.T,
	inspected *ynfb.InspectResponseT,
	services ...func(*grpc.Server),
) *grpc.ClientConn {
	t.Helper()

	builtin := []func(*grpc.Server){
		func(server *grpc.Server) {
			ynfb.RegisterInspectServiceServer(server, &fakeInspect{response: inspected})
		},
		func(server *grpc.Server) { ynfb.RegisterFunctionServiceServer(server, &fakeFunctions{}) },
		func(server *grpc.Server) { plainfb.RegisterDevicePlainServiceServer(server, &fakePorts{}) },
		func(server *grpc.Server) {
			ynfb.RegisterDeviceServiceServer(server, &fakeRegistries{})
			ynfb.RegisterGatewayServer(server, &fakeRegistries{})
			ynfb.RegisterCountersServiceServer(server, &fakeRegistries{})
		},
	}
	return dialServices(t, nil, append(builtin, services...)...)
}

// dialServices starts a gRPC server with the services a test registers and
// returns a connection to it, tuned by the test where it says.
func dialServices(
	t *testing.T,
	tune func(*yanetsnap.Endpoint),
	services ...func(*grpc.Server),
) *grpc.ClientConn {
	t.Helper()

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	for _, register := range services {
		register(server)
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		<-served
	})
	endpoint := yanetsnap.Endpoint{
		Target: "passthrough:///fake",
		Dialer: func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		},
	}
	if tune != nil {
		tune(&endpoint)
	}
	connection, err := yanetsnap.Dial(endpoint)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	return connection
}

// captureFrom captures what the fake gateway serves and returns the
// snapshot and the problems the capture reported.
func captureFrom(
	t *testing.T,
	inspected *ynfb.InspectResponseT,
	services ...func(*grpc.Server),
) (*yanetsnap.Snapshot, []string) {
	t.Helper()

	connection := dialFake(t, inspected, services...)
	directory := filepath.Join(t.TempDir(), "snapshot")
	writer, err := yanetsnap.NewWriter(directory, "fake")
	require.NoError(t, err)
	problems := []string{}
	if err := yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}); err != nil {
		problem, recorded := errors.AsType[*yanetsnap.CaptureProblem](err)
		require.True(t, recorded, "the capture reports what it missed and nothing else: %v", err)
		problems = problem.Problems
	}
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	return snapshot, problems
}

// linesStartingWith returns the lines that open with the prefix.
func linesStartingWith(lines []string, prefix string) []string {
	var found []string
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			found = append(found, line)
		}
	}
	return found
}

// Test_Dump_RecordsWhatItCouldNotRead verifies that a read the gateway
// refuses costs its object alone: the manifest names the object and the
// reason in place of the file, the capture is marked incomplete, and the
// objects before it and after it are captured all the same.
func Test_Dump_RecordsWhatItCouldNotRead(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Functions: []*ynfb.FunctionInfoT{{Name: "fn:route"}},
		Pipelines: []*ynfb.PipelineInfoT{{Name: "in"}},
		Devices:   []*ynfb.DeviceInfoT{{Type: "plain", Name: "port0", Index: 0}},
	}}
	snapshot, problems := captureFrom(t, inspected)

	// The gateway serves no pipeline service, so that read is refused and
	// is the only object the capture missed.
	missed := linesStartingWith(problems, "pipeline in: ")
	require.Equal(t, missed, problems)
	require.Len(t, missed, 1)
	require.False(t, snapshot.Manifest.Complete)
	require.Equal(t, missed, linesStartingWith(snapshot.Issues, "pipeline in: "))

	var recorded []string
	for _, entry := range snapshot.Manifest.Files {
		if entry.Path == "pipelines/in.fb" {
			recorded = append(recorded, entry.Error)
		}
	}
	require.Equal(t, missed, recorded)
	_, err := os.Stat(filepath.Join(snapshot.Dir, "pipelines/in.fb"))
	require.ErrorIs(t, err, os.ErrNotExist)

	// What the gateway does serve is captured, before the refused read
	// and after it.
	require.Equal(t, "fn:route", string(snapshot.Functions[0].Function(nil).Id(nil).Name()))
	require.Len(t, snapshot.Devices, 1)
}

// Test_Dump_RecordsUnsupportedConfigs verifies that unknown modules and
// modules without a complete read leave explicit gaps in the snapshot.
func Test_Dump_RecordsUnsupportedConfigs(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{
			{Type: "unknown", Name: "edge"},
			{Type: "l3b", Name: "vip"},
		},
	}}
	snapshot, problems := captureFrom(t, inspected)
	require.False(t, snapshot.Manifest.Complete)
	require.Empty(t, snapshot.Configs)
	require.Len(t, problems, 2)
	require.Equal(t, problems, snapshot.Missed())
	var paths []string
	for _, entry := range snapshot.Manifest.Files {
		if entry.Error != "" {
			paths = append(paths, entry.Path)
			require.NoFileExists(t, filepath.Join(snapshot.Dir, entry.Path))
		}
	}
	require.ElementsMatch(t, []string{"configs/unknown/edge.fb", "configs/l3b/vip.fb"}, paths)
}

// Test_Dump_CapturesPipeline verifies that capture and load preserve the
// complete response, including the order of repeated functions.
func Test_Dump_CapturesPipeline(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Pipelines: []*ynfb.PipelineInfoT{{Name: "main"}},
	}}
	snapshot, problems := captureFrom(t, inspected, func(server *grpc.Server) {
		ynfb.RegisterPipelineServiceServer(server, &fakePipelines{})
	})
	require.Empty(t, problems)
	require.Len(t, snapshot.Pipelines, 1)
	require.Equal(t, snaptest.Pipeline("main", "route", "acl", "route"), snapshot.Pipelines[0].Table().Bytes)
}

// Test_Dump_CapturesInstance verifies that the complete wire response survives
// capture, including 64-bit counters outside the registry view used for replay.
func Test_Dump_CapturesInstance(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		InstanceIdx: 3,
		CpMemory:    &ynfb.CPMemoryInfoT{FreeBytes: 1<<60 + 7},
	}}
	snapshot, problems := captureFrom(t, inspected)
	require.Empty(t, problems)
	require.Equal(t, yanetsnap.Entry{
		Kind: yanetsnap.KindInstance, Path: "instance.fb",
		Service: ynfb.InspectService_ServiceDesc.ServiceName, Method: "Inspect",
	}, snapshot.Manifest.Files[0])
	require.Equal(t, uint32(3), snapshot.Instance.InstanceIdx())
	require.Equal(t, uint64(1<<60+7), snapshot.Instance.CpMemory(nil).FreeBytes())
	require.Equal(t, snaptest.Inspect(inspected), snapshot.Instance.Table().Bytes)
}

// Test_Dump_CapturesDeviceRegistry verifies that the binary listing records
// the device's registry index independently of its position in the vector.
func Test_Dump_CapturesDeviceRegistry(t *testing.T) {
	snapshot, problems := captureFrom(t, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}})
	require.Empty(t, problems)
	require.Contains(t, snapshot.Manifest.Files, yanetsnap.Entry{
		Kind: yanetsnap.KindDevices, Path: "devices.fb",
		Service: ynfb.DeviceService_ServiceDesc.ServiceName, Method: "List",
	})
	data, err := os.ReadFile(filepath.Join(snapshot.Dir, "devices.fb"))
	require.NoError(t, err)
	var listing ynfb.ListDevicesResponse
	require.True(t, listing.InitFlatBuffer(data))
	require.Equal(t, []*ynfb.DeviceIdT{
		{Type: "plain", Name: "port0", Index: 7},
	}, listing.UnPack().Ids)
}

// Test_Dump_CapturesServiceRegistry verifies that the manifest points to a
// binary listing with the backend the gateway returned.
func Test_Dump_CapturesServiceRegistry(t *testing.T) {
	snapshot, _ := captureFrom(t, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}})
	var services []yanetsnap.Entry
	for _, entry := range snapshot.Manifest.Files {
		if entry.Kind == yanetsnap.KindServices {
			services = append(services, entry)
		}
	}
	require.Len(t, services, 1)
	require.Equal(t, "services.fb", services[0].Path)
	require.Equal(t, ynfb.Gateway_ServiceDesc.ServiceName, services[0].Service)
	data, err := os.ReadFile(filepath.Join(snapshot.Dir, services[0].Path))
	require.NoError(t, err)
	var listing ynfb.ListServicesResponse
	require.True(t, listing.InitFlatBuffer(data))
	entries := listing.UnPack().Services
	require.Len(t, entries, 1)
	require.Equal(t, "test.Service", entries[0].Backend.Name)
}

// Test_Dump_CapturesWorkerCounters verifies that replay gets the full binary
// snapshot including the queue assignments and all bits of the counters.
func Test_Dump_CapturesWorkerCounters(t *testing.T) {
	snapshot, _ := captureFrom(t, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}})
	data, err := os.ReadFile(filepath.Join(snapshot.Dir, "workers.fb"))
	require.NoError(t, err)
	require.NotNil(t, snapshot.Workers)
	require.Equal(t, data, snapshot.Workers.Table().Bytes)
	var worker ynfb.WorkerCounter
	require.True(t, snapshot.Workers.Workers(&worker, 0))
	require.Equal(t, uint64(1<<54+1), worker.Iterations())
	var assignment ynfb.WorkerAssignment
	require.True(t, worker.Assignments(&assignment, 0))
	require.Equal(t, uint32(7), assignment.DeviceId())
}

// Test_Dump_CapturesAnUnboundDevice verifies that a port with no bindings
// still has a complete, replayable configuration.
func Test_Dump_CapturesAnUnboundDevice(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Devices: []*ynfb.DeviceInfoT{{Type: "plain", Name: "port0", Index: 0}},
	}}
	snapshot, _ := captureFrom(t, inspected)

	require.True(t, snapshot.Manifest.Complete)
	require.Len(t, snapshot.Devices, 1)
	require.NotNil(t, snapshot.Devices[0].Binary)
	path := filepath.Join(snapshot.Dir, "devices/plain/port0.fb")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, snaptest.Plain(&commonfb.DeviceT{}), data)
}

// Test_Dump_RecordsAClassItCouldNotList verifies that a class of objects
// whose listing fails is recorded in the manifest and marks the capture
// incomplete: a gateway that holds none and a gateway that could not be
// read must not load the same.
func Test_Dump_RecordsAClassItCouldNotList(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}}
	refusal := status.Error(codes.Unavailable, "away")
	cases := []struct {
		name     string
		register func(*grpc.Server)
		want     string
	}{
		{
			name: "fwstate maps",
			register: func(server *grpc.Server) {
				fwstatemapfb.RegisterFWStateMapServiceServer(server, &fakeMaps{refusal: refusal})
			},
			want: "fwstate maps: Unavailable: away",
		},
		{
			name: "rings",
			register: func(server *grpc.Server) {
				ringfb.RegisterRingServiceServer(server, &fakeRings{refusal: refusal})
			},
			want: "rings: Unavailable: away",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, _ := captureFrom(t, inspected, tc.register)

			require.False(t, snapshot.Manifest.Complete)
			var recorded []string
			for _, entry := range snapshot.Manifest.Files {
				if entry.Error != "" {
					recorded = append(recorded, entry.Error)
				}
			}
			require.Equal(t, []string{tc.want}, recorded)
			require.Equal(t, []string{tc.want}, snapshot.Issues)
			require.Equal(t, []string{tc.want}, snapshot.Missed())
			require.Equal(t, []yanetsnap.ListingMiss{{Class: tc.name, Reason: "Unavailable: away"}},
				snapshot.ListingMisses)
			empty := &yanetsnap.Snapshot{Instance: snaptest.Instance(&ynfb.InstanceInfoT{})}
			require.Equal(t, []string{tc.name + " were not captured: Unavailable: away"},
				yanetsnap.Compare(snapshot, empty, yanetsnap.CompareOptions{Messages: true}))
			require.Equal(t, []string{tc.name + " could not be listed on the target: Unavailable: away"},
				yanetsnap.Compare(empty, snapshot, yanetsnap.CompareOptions{Messages: true}))
		})
	}
}

// Test_Dump_KeepsTwoObjectsWhoseNamesEscapeAlike verifies that two
// objects whose names would make one file name, a name with a byte a file
// name does not take and the name that reads as its escape, are captured
// apart: each keeps its own file and its own message, where one file for
// both would replay one under the name of the other.
func Test_Dump_KeepsTwoObjectsWhoseNamesEscapeAlike(t *testing.T) {
	escaped := yanetsnap.ObjectPath(yanetsnap.KindConfig, "route-mpls", "a/b")
	literal := strings.TrimSuffix(strings.TrimPrefix(escaped, "configs/route-mpls/"), ".fb")
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "route-mpls", Name: "a/b"}, {Type: "route-mpls", Name: literal}},
	}}

	snapshot, problems := captureFrom(t, inspected, func(server *grpc.Server) {
		routemplsfb.RegisterRouteMPLSServiceServer(server, &fakeRouteMPLS{})
	})

	require.Empty(t, problems)
	require.True(t, snapshot.Manifest.Complete)
	require.Len(t, snapshot.Configs, 2)
	var names []string
	for _, config := range snapshot.Configs {
		names = append(names, config.Name)
		require.NotNil(t, config.Binary)
	}
	require.ElementsMatch(t, []string{"a/b", literal}, names)
	paths := map[string]bool{}
	for _, entry := range snapshot.Manifest.Files {
		if entry.Kind == yanetsnap.KindConfig {
			paths[entry.Path] = true
		}
	}
	require.Len(t, paths, 2)
}

// Test_Dump_RejectsIncompleteMapKinds verifies that a name without its kind
// cannot be replayed as a default IPv4 map.
func Test_Dump_RejectsIncompleteMapKinds(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}}
	snapshot, _ := captureFrom(t, inspected, func(server *grpc.Server) {
		fwstatemapfb.RegisterFWStateMapServiceServer(server, &fakeMaps{
			listed: &fwstatemapfb.ListMapsResponseT{Maps: []string{"fw9"}},
		})
	})
	require.Empty(t, snapshot.Maps)
	require.Len(t, snapshot.ListingMisses, 1)
	require.Equal(t, yanetsnap.ClassMaps, snapshot.ListingMisses[0].Class)
}

// Test_Dump_NamesAMapItCouldNotRead verifies that a map the gateway
// lists and then refuses to read is named in the manifest with the
// reason. The snapshot then says what it does not hold, so a replay
// refuses it and a comparison reports the map, where one left out would
// pass for a gateway that holds none.
func Test_Dump_NamesAMapItCouldNotRead(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}}
	snapshot, _ := captureFrom(t, inspected, func(server *grpc.Server) {
		fwstatemapfb.RegisterFWStateMapServiceServer(server, &fakeMaps{
			listed: &fwstatemapfb.ListMapsResponseT{
				Maps:  []string{"fw9"},
				Kinds: []fwstatemapfb.Kind{fwstatemapfb.KindV4},
			},
			unread: status.Error(codes.Unavailable, "away"),
		})
	})

	require.Empty(t, snapshot.Maps)
	require.Equal(t, []string{"fwstatemap fw9: Unavailable: away"}, snapshot.Missed())
	empty := &yanetsnap.Snapshot{Instance: snaptest.Instance(&ynfb.InstanceInfoT{})}
	// Nothing vouches for a map the capture could not read: a gateway that
	// holds none does not match the snapshot.
	require.Equal(t, []string{"fwstate map fw9 is missing"},
		yanetsnap.Compare(snapshot, empty, yanetsnap.CompareOptions{Messages: true}))
	require.Equal(t, []string{"fwstate map fw9 is not in the snapshot"},
		yanetsnap.Compare(empty, snapshot, yanetsnap.CompareOptions{Messages: true}))
}

// Test_Dump_TellsAnUnservedServiceFromARefusedRead verifies that a service
// the gateway does not serve is left out of the capture without a problem
// only when the gateway says so: by the trailer that marks an unknown
// service, by the text kept for older clients, or by serving no such
// service at all. Any other refusal is a problem of the capture and marks
// it incomplete.
func Test_Dump_TellsAnUnservedServiceFromARefusedRead(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}}
	unregistered := metadata.Pairs("x-yanet-error-reason", "service-unregistered")
	cases := []struct {
		name     string
		refusal  error
		trailer  metadata.MD
		unserved bool
	}{
		{
			name:     "trailer of an unknown service",
			refusal:  status.Error(codes.NotFound, "unknown service"),
			trailer:  unregistered,
			unserved: true,
		},
		{
			name:     "trailer of an unknown service, another text",
			refusal:  status.Error(codes.NotFound, "no such backend"),
			trailer:  unregistered,
			unserved: true,
		},
		{
			name:     "text alone, as an older proxy answers",
			refusal:  status.Error(codes.NotFound, "unknown service"),
			unserved: true,
		},
		{
			name:    "another not found",
			refusal: status.Error(codes.NotFound, "map not found"),
		},
		{
			name:    "another code",
			refusal: status.Error(codes.Unavailable, "unknown service"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, problems := captureFrom(t, inspected, func(server *grpc.Server) {
				fwstatemapfb.RegisterFWStateMapServiceServer(server,
					&fakeMaps{refusal: tc.refusal, trailer: tc.trailer})
			})

			require.Equal(t, !tc.unserved, len(linesStartingWith(problems, "fwstate maps: ")) > 0)
			require.Equal(t, tc.unserved, snapshot.Manifest.Complete)
		})
	}

	// A gateway that serves no map service at all is not held against the
	// capture.
	snapshot, problems := captureFrom(t, inspected)
	require.Empty(t, linesStartingWith(problems, "fwstate maps: "))
	require.True(t, snapshot.Manifest.Complete)
}
