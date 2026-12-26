package yanetsnap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	vlanfb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanfb/v1"
	vxlanpb "github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanpb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
)

// DumpOptions tunes a capture.
type DumpOptions struct {
	// Progress is told about every object the capture reaches; nil stays
	// silent.
	Progress func(message string)
}

// Dump captures the configuration a gateway serves into a snapshot
// directory.
//
// The instance description read first names every module, config,
// function, pipeline and device; each is then read through the service of
// its type. The maps and the rings are listed by the services that own
// them, and a traffic generator is read for its frames beside its
// configuration. A read that fails, or a message no document holds, is
// recorded in the manifest in place of the file and the capture goes on:
// one object a control plane lost to a restart must not cost the rest. The
// manifest is written at the end, and the returned error lists every
// object that was missed.
func Dump(ctx context.Context, connection grpc.ClientConnInterface, writer *Writer, options DumpOptions) error {
	return moduleKinds.Dump(ctx, connection, writer, options)
}

// Dump captures each config using the module's registered format.
func (m Modules) Dump(ctx context.Context, connection grpc.ClientConnInterface, writer *Writer, options DumpOptions) error {
	progress := options.Progress
	if progress == nil {
		progress = func(string) {}
	}
	problems := []string{}

	captureBinary := func(entry Entry, read func(context.Context) ([]byte, error)) error {
		if err := writer.ReadFlatBuffer(ctx, entry, read); err != nil {
			progress("missed " + err.Error())
			return err
		}
		progress(fmt.Sprintf("captured %s %s", entry.Kind, entry.Path))
		return nil
	}

	var instance *ynfb.InstanceInfo
	if err := captureBinary(Entry{
		Kind:    KindInstance,
		Path:    "instance.fb",
		Service: ynfb.InspectService_ServiceDesc.ServiceName,
		Method:  "Inspect",
	}, func(ctx context.Context) ([]byte, error) {
		response, err := ynfb.NewInspectServiceClient(connection).Inspect(ctx, ynfb.NewInspectRequest())
		if err != nil {
			return nil, err
		}
		instance = response.InstanceInfo(nil)
		if instance == nil {
			return nil, errors.New("missing instance description")
		}
		return response.Table().Bytes, nil
	}); err != nil {
		return err
	}

	if err := captureBinary(Entry{
		Kind:    KindDevices,
		Path:    "devices.fb",
		Service: ynfb.DeviceService_ServiceDesc.ServiceName,
		Method:  "List",
	}, func(ctx context.Context) ([]byte, error) {
		listing, err := ynfb.NewDeviceServiceClient(connection).List(ctx, ynfb.NewListDevicesRequest())
		if err != nil {
			return nil, err
		}
		return listing.Table().Bytes, nil
	}); err != nil {
		problems = append(problems, err.Error())
	}

	if err := captureBinary(Entry{
		Kind:    KindWorkers,
		Path:    "workers.fb",
		Service: ynfb.CountersService_ServiceDesc.ServiceName,
		Method:  "Workers",
	}, func(ctx context.Context) ([]byte, error) {
		workers, err := ynfb.NewCountersServiceClient(connection).Workers(ctx, ynfb.NewWorkerCountersRequest())
		if err != nil {
			return nil, err
		}
		return workers.Table().Bytes, nil
	}); err != nil {
		problems = append(problems, err.Error())
	}

	if err := captureBinary(Entry{
		Kind:    KindServices,
		Path:    "services.fb",
		Service: ynfb.Gateway_ServiceDesc.ServiceName,
		Method:  "ListServices",
	}, func(ctx context.Context) ([]byte, error) {
		listing, err := ynfb.NewGatewayClient(connection).ListServices(ctx, ynfb.NewListServicesRequest())
		if err != nil {
			return nil, err
		}
		return listing.Table().Bytes, nil
	}); err != nil {
		problems = append(problems, err.Error())
	}

	for config := range instance.AllCpConfigs() {
		if err := writer.ReadConfig(ctx, connection, m, config); err != nil {
			progress("missed " + err.Error())
			problems = append(problems, err.Error())
			continue
		}
		progress(fmt.Sprintf("captured config %s/%s", config.Type(), config.Name()))
	}

	functions := ynfb.NewFunctionServiceClient(connection)
	for function := range instance.AllFunctions() {
		name := string(function.Name())
		if err := captureBinary(Entry{
			Kind:    KindFunction,
			Path:    ObjectPath(KindFunction, "", name),
			Name:    name,
			Service: ynfb.FunctionService_ServiceDesc.ServiceName,
			Method:  "Get",
		}, func(ctx context.Context) ([]byte, error) {
			response, err := functions.Get(ctx, ynfb.NewGetFunctionRequest(name))
			if err != nil {
				return nil, err
			}
			definition := response.Function(nil)
			if definition == nil || definition.Id(nil) == nil || string(definition.Id(nil).Name()) != name {
				return nil, fmt.Errorf("expected function %q", name)
			}
			return response.Table().Bytes, nil
		}); err != nil {
			problems = append(problems, err.Error())
		}
	}

	pipelines := ynfb.NewPipelineServiceClient(connection)
	for pipeline := range instance.AllPipelines() {
		name := string(pipeline.Name())
		if err := captureBinary(Entry{
			Kind:    KindPipeline,
			Path:    ObjectPath(KindPipeline, "", name),
			Name:    name,
			Service: ynfb.PipelineService_ServiceDesc.ServiceName,
			Method:  "Get",
		}, func(ctx context.Context) ([]byte, error) {
			response, err := pipelines.Get(ctx, ynfb.NewGetPipelineRequest(name))
			if err != nil {
				return nil, err
			}
			definition := response.Pipeline(nil)
			if definition == nil || definition.Id(nil) == nil || string(definition.Id(nil).Name()) != name {
				return nil, fmt.Errorf("expected pipeline %q", name)
			}
			return response.Table().Bytes, nil
		}); err != nil {
			problems = append(problems, err.Error())
		}
	}

	for device := range instance.AllDevices() {
		deviceType := string(device.Type())
		kind, known := deviceKinds[deviceType]
		// A device type this tool knows no service for is captured by its
		// bindings in the instance description alone.
		if !known {
			continue
		}
		name := string(device.Name())
		entry := Entry{
			Kind:    KindDevice,
			Path:    ObjectPath(KindDevice, deviceType, name),
			Type:    deviceType,
			Name:    name,
			Service: deviceServiceName(deviceType),
		}
		if kind.FlatBuffers != nil {
			entry.Method = "ShowDevice"
			if err := captureBinary(entry, func(ctx context.Context) ([]byte, error) {
				return kind.FlatBuffers.Show(ctx, connection, name)
			}); err != nil {
				problems = append(problems, err.Error())
			}
			continue
		}
		entry.Method = readMethod(kind.NewRead)
		if _, err := capture(ctx, writer, progress, entry, func(ctx context.Context) (proto.Message, error) {
			return kind.Read(ctx, connection, name)
		}); err != nil {
			problems = append(problems, err.Error())
		}
		if kind.ReadFrames == nil {
			continue
		}
		// The frames of a generator are read whole or not at all: a list
		// the gateway cut short would replay another generator.
		if _, err := capture(ctx, writer, progress, Entry{
			Kind:    KindFrames,
			Path:    ObjectPath(KindFrames, deviceType, name),
			Type:    deviceType,
			Name:    name,
			Service: deviceServiceName(deviceType),
			Method:  "ShowPackets",
		}, func(ctx context.Context) (proto.Message, error) {
			frames, err := kind.ReadFrames(ctx, connection, name)
			if err != nil {
				return nil, err
			}
			if frames.(*trafgenpb.ShowPacketsResponse).GetTruncated() {
				return nil, errors.New("the gateway returns only the first frames of the generator")
			}
			return frames, nil
		}); err != nil {
			problems = append(problems, err.Error())
		}
	}

	// The maps and the rings belong to the module types that link them,
	// so a gateway that loads none of those types serves neither service
	// and holds neither object.
	mapService := fwstatemappb.NewFWStateMapServiceClient(connection)
	var mapTrailer metadata.MD
	maps, err := mapService.ListMaps(ctx, &fwstatemappb.ListMapsRequest{}, grpc.Trailer(&mapTrailer))
	switch {
	case notServed(err, mapTrailer):
		progress("the gateway serves no fwstate map service")
	case err != nil:
		listingMissed(writer, &problems, Entry{Kind: KindMap, Path: "objects/fwstatemap"}, ClassMaps, err)
	default:
		names := append([]string{}, maps.GetMaps()...)
		sort.Strings(names)
		for _, name := range names {
			if _, err := capture(ctx, writer, progress, Entry{
				Kind: KindMap,
				Path: ObjectPath(KindMap, "fwstatemap", name),
				Name: name,
				// The kind of tables is no message of its own: it
				// rides as an attribute, which is what the create
				// needs.
				Attributes: map[string]string{"kind": maps.GetKinds()[name].String()},
				Service:    fwstatemappb.FWStateMapService_ServiceDesc.ServiceName,
				Method:     "GetMapStats",
			}, func(ctx context.Context) (proto.Message, error) {
				return mapService.GetMapStats(ctx, &fwstatemappb.GetMapStatsRequest{Name: name})
			}); err != nil {
				problems = append(problems, err.Error())
			}
		}
	}

	ringService := ringpb.NewRingServiceClient(connection)
	var ringTrailer metadata.MD
	rings, err := ringService.ListRings(ctx, &ringpb.ListRingsRequest{}, grpc.Trailer(&ringTrailer))
	switch {
	case notServed(err, ringTrailer):
		progress("the gateway serves no ring service")
	case err != nil:
		listingMissed(writer, &problems, Entry{Kind: KindRing, Path: "objects/ring"}, ClassRings, err)
	default:
		for _, info := range rings.GetRings() {
			name := info.GetName()
			if _, err := capture(ctx, writer, progress, Entry{
				Kind:    KindRing,
				Path:    ObjectPath(KindRing, "ring", name),
				Name:    name,
				Service: ringpb.RingService_ServiceDesc.ServiceName,
				Method:  "ShowRing",
			}, func(ctx context.Context) (proto.Message, error) {
				return ringService.ShowRing(ctx, &ringpb.ShowRingRequest{Name: name})
			}); err != nil {
				problems = append(problems, err.Error())
			}
		}
	}

	if _, err := writer.Finish(); err != nil {
		return err
	}
	if len(problems) > 0 {
		return &CaptureProblem{Problems: problems}
	}
	return nil
}

// ReadFlatBuffer stores a response already verified by the transport.
// A failed read or write leaves the reason in the manifest.
func (m *Writer) ReadFlatBuffer(
	ctx context.Context,
	entry Entry,
	read func(context.Context) ([]byte, error),
) error {
	data, err := read(ctx)
	if err == nil {
		err = m.store(entry, data)
	}
	if err != nil {
		err = fmt.Errorf("%s %s: %s", entry.Kind, describe(entry), describeError(err))
		m.Fail(entry, err)
	}
	return err
}

// ReadConfig records one module response in its registered format.
//
// The binary response goes to disk unchanged after verification by gRPC.
// Only JSON needs a round trip through an encoder.
func (m *Writer) ReadConfig(
	ctx context.Context,
	connection grpc.ClientConnInterface,
	modules Modules,
	config ynfb.CPConfigInfo,
) error {
	entry := Entry{Kind: KindConfig, Type: string(config.Type()), Name: string(config.Name())}
	entry.Path = modules.ObjectPath(entry.Kind, entry.Type, entry.Name)
	kind, known := modules[entry.Type]
	var err error
	switch {
	case !known:
		err = fmt.Errorf("this tool captures no module type %q", entry.Type)
	case kind.FlatBuffers != nil:
		entry.Service, entry.Method = kind.Service, "ShowConfig"
		return m.ReadFlatBuffer(ctx, entry, func(ctx context.Context) ([]byte, error) {
			return kind.FlatBuffers.Show(ctx, connection, entry.Name)
		})
	case kind.NewRead == nil || kind.Read == nil:
		err = fmt.Errorf("module type %s returns its configuration by no read", entry.Type)
	default:
		entry.Service, entry.Method = kind.Service, readMethod(kind.NewRead)
		_, err = m.Read(ctx, entry, func(ctx context.Context) (proto.Message, error) {
			return kind.Read(ctx, connection, entry.Name)
		})
		return err
	}
	err = fmt.Errorf("%s %s: %s", entry.Kind, describe(entry), describeError(err))
	m.Fail(entry, err)
	return err
}

// CaptureProblem reports the objects a capture missed. The snapshot
// directory still holds everything else, and its manifest names the gaps.
type CaptureProblem struct {
	Problems []string
}

func (m *CaptureProblem) Error() string {
	return fmt.Sprintf("%d objects were not captured:\n\t%s", len(m.Problems), strings.Join(m.Problems, "\n\t"))
}

// capture reads one message through the writer and tells the progress
// what became of the object.
func capture(
	ctx context.Context,
	writer *Writer,
	progress func(string),
	entry Entry,
	read func(context.Context) (proto.Message, error),
) (proto.Message, error) {
	message, err := writer.Read(ctx, entry, read)
	if err != nil {
		progress("missed " + err.Error())
		return nil, err
	}
	progress(fmt.Sprintf("captured %s %s", entry.Kind, describe(entry)))
	return message, nil
}

// listingMissed records that a class of objects could not be listed, under
// its name: none of them is in the snapshot and none of them is named, and
// a replay and a comparison say so instead of taking the gateway for one
// that holds none.
func listingMissed(writer *Writer, problems *[]string, entry Entry, class string, err error) {
	entry.Attributes = map[string]string{"class": class}
	err = fmt.Errorf("%s: %s", class, describeError(err))
	writer.Fail(entry, err)
	*problems = append(*problems, err.Error())
}

// The gateway marks its answer to a call for a service it does not know:
// a NotFound with this reason in this trailer. Both are a contract with
// the clients that classify by them, so the names are spelled out here as
// the Rust CLI spells them out.
const (
	errorReasonTrailer  = "x-yanet-error-reason"
	serviceUnregistered = "service-unregistered"
)

// notServed reports whether a gateway refused a call for serving no such
// service at all, by the refusal and by the trailer the call left.
//
// The proxy of the gateway answers a service it does not know with
// NotFound and marks it in the trailer a client classifies by. A proxy
// older than the trailer is told by the text it keeps for those clients,
// and a server without the proxy answers Unimplemented.
func notServed(err error, trailer metadata.MD) bool {
	if status.Code(err) == codes.Unimplemented {
		return true
	}
	if status.Code(err) != codes.NotFound {
		return false
	}
	if reasons := trailer.Get(errorReasonTrailer); len(reasons) > 0 {
		return slices.Contains(reasons, serviceUnregistered)
	}
	return status.Convert(err).Message() == "unknown service"
}

// describeError renders a gRPC status by its code, which is what a reader
// acts on, and its message.
func describeError(err error) string {
	if _, ok := status.FromError(err); ok {
		return fmt.Sprintf("%s: %s", status.Code(err), status.Convert(err).Message())
	}
	return err.Error()
}

// readMethod is the RPC a response type belongs to: the read of a config
// is named after the response it returns.
func readMethod(newRead func() proto.Message) string {
	name := string(newRead().ProtoReflect().Descriptor().Name())
	return strings.TrimSuffix(name, "Response")
}

// deviceServiceName is the service of a device type.
func deviceServiceName(deviceType string) string {
	switch deviceType {
	case "plain":
		return plainfb.DevicePlainService_ServiceDesc.ServiceName
	case "vlan":
		return vlanfb.DeviceVlanService_ServiceDesc.ServiceName
	case "vxlan":
		return vxlanpb.DeviceVxlanService_ServiceDesc.ServiceName
	case "trafgen":
		return trafgenpb.TrafgenService_ServiceDesc.ServiceName
	}
	return ""
}
