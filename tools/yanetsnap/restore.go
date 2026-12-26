package yanetsnap

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sort"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
)

// RestoreOptions tunes a replay.
type RestoreOptions struct {
	// Skip names the passes to leave out, by the section constants.
	Skip map[string]bool
	// ConfigTypes restricts the config pass to these module types; nil
	// replays every type.
	ConfigTypes map[string]bool
	// DeviceTypes restricts the device pass to these device types; nil
	// replays every type.
	DeviceTypes map[string]bool
	// KeepGoing replays on past a failure: every object is attempted and
	// every failure is reported at the end.
	KeepGoing bool
	// Progress is told about every object the replay reaches; nil stays
	// silent.
	Progress func(message string)
}

// RestoreFailure is one object a replay could not apply.
type RestoreFailure struct {
	// Section is the pass the object belongs to and Object names it.
	Section string
	Object  string
	Err     string
}

func (m RestoreFailure) String() string {
	return fmt.Sprintf("%s %s: %s", m.Section, m.Object, m.Err)
}

// RestoreReport is what a replay did.
type RestoreReport struct {
	// Applied counts the writes that succeeded.
	Applied int
	// Unsupported lists the objects no write of this tool recreates.
	Unsupported []string
	Failures    []RestoreFailure
}

// Restore replays a snapshot onto a gateway.
//
// The passes run in the order the objects depend on each other, and every
// write brings the object of that name to the captured state, so a replay
// onto a gateway that already serves the configuration changes nothing. An
// object the target holds and the snapshot does not is left alone. A write
// that fails ends the replay where it happened, unless asked to keep going.
func (m *Snapshot) Restore(ctx context.Context, connection grpc.ClientConnInterface, options RestoreOptions) (*RestoreReport, error) {
	progress := options.Progress
	if progress == nil {
		progress = func(string) {}
	}
	report := &RestoreReport{}
	for _, section := range Sections {
		if options.Skip[section] {
			progress("skipped " + section)
			continue
		}
		err := m.restoreSection(ctx, connection, section, options, report, progress)
		if err != nil && !options.KeepGoing {
			return report, err
		}
	}
	if len(report.Failures) > 0 {
		return report, fmt.Errorf("%d objects failed to replay", len(report.Failures))
	}
	return report, nil
}

func (m *Snapshot) restoreSection(
	ctx context.Context,
	connection grpc.ClientConnInterface,
	section string,
	options RestoreOptions,
	report *RestoreReport,
	progress func(string),
) error {
	switch section {
	case SectionMaps:
		for _, captured := range m.Maps {
			// The sizing of the table is what the statistics return; the
			// worker count and the stash size stay unset, which resolves
			// to the dataplane's own choice.
			statistics := captured.Stats.GetStats()
			request := &fwstatemappb.CreateMapRequest{
				Name:             captured.Name,
				Kind:             captured.Kind,
				IndexSize:        statistics.GetIndexSize(),
				ExtraBucketCount: statistics.GetExtraBucketCount(),
			}
			client := fwstatemappb.NewFWStateMapServiceClient(connection)
			err := m.apply(ctx, report, progress, section, captured.Name, func(ctx context.Context) error {
				return create(ctx,
					func(ctx context.Context) error {
						_, err := client.CreateMap(ctx, request)
						return err
					},
					func(ctx context.Context) (bool, error) { return sameMap(ctx, client, request) },
				)
			})
			if err != nil && !options.KeepGoing {
				return err
			}
		}
	case SectionRings:
		for _, captured := range m.Rings {
			request := &ringpb.CreateRingRequest{
				Name:         captured.GetName(),
				Capacity:     captured.GetCapacity(),
				PublishBatch: captured.GetPublishBatch(),
			}
			client := ringpb.NewRingServiceClient(connection)
			err := m.apply(ctx, report, progress, section, captured.GetName(), func(ctx context.Context) error {
				return create(ctx,
					func(ctx context.Context) error {
						_, err := client.CreateRing(ctx, request)
						return err
					},
					func(ctx context.Context) (bool, error) { return sameRing(ctx, client, request) },
				)
			})
			if err != nil && !options.KeepGoing {
				return err
			}
		}
	case SectionConfigs:
		return m.restoreConfigs(ctx, connection, options, report, progress)
	case SectionFunctions:
		client := ynfb.NewFunctionServiceClient(connection)
		for _, update := range m.Functions {
			name := string(update.Function(nil).Id(nil).Name())
			request := xgrpc.WrapFlatBuffer[ynfb.UpdateFunctionRequest](update.Table().Bytes)
			err := m.apply(ctx, report, progress, section, name, func(ctx context.Context) error {
				_, err := client.Update(ctx, request)
				return err
			})
			if err != nil && !options.KeepGoing {
				return err
			}
		}
	case SectionPipelines:
		client := ynfb.NewPipelineServiceClient(connection)
		for _, update := range m.Pipelines {
			name := string(update.Pipeline(nil).Id(nil).Name())
			request := xgrpc.WrapFlatBuffer[ynfb.UpdatePipelineRequest](update.Table().Bytes)
			err := m.apply(ctx, report, progress, section, name, func(ctx context.Context) error {
				_, err := client.Update(ctx, request)
				return err
			})
			if err != nil && !options.KeepGoing {
				return err
			}
		}
	case SectionDevices:
		return m.restoreDevices(ctx, connection, options, report, progress)
	}
	return nil
}

// restoreConfigs replays the module configurations, module type by module
// type in the order their links need.
//
// The instance description, not the capture, names what to replay: a
// configuration the capture missed is reported as unsupported rather than
// silently left out.
func (m *Snapshot) restoreConfigs(
	ctx context.Context,
	connection grpc.ClientConnInterface,
	options RestoreOptions,
	report *RestoreReport,
	progress func(string),
) error {
	modules := m.modules
	if modules == nil {
		modules = moduleKinds
	}
	captured := indexConfigs(m)
	configs := slices.Collect(m.Instance.AllCpConfigs())
	sort.SliceStable(configs, func(left, right int) bool {
		first, second := string(configs[left].Type()), string(configs[right].Type())
		if leftOrder, rightOrder := modules[first].Order, modules[second].Order; leftOrder != rightOrder {
			return leftOrder < rightOrder
		}
		return first < second
	})
	for _, published := range configs {
		moduleType, name := string(published.Type()), string(published.Name())
		object := moduleType + "/" + name
		if options.ConfigTypes != nil && !options.ConfigTypes[moduleType] {
			progress("skipped config " + object)
			continue
		}
		config := captured[object]
		if config == nil {
			report.Unsupported = append(report.Unsupported, fmt.Sprintf("config %s: the capture holds no configuration", object))
			continue
		}
		kind := modules[moduleType]
		if config.Binary == nil && (kind.NewWrite == nil || kind.Write == nil) {
			report.Unsupported = append(report.Unsupported, fmt.Sprintf(
				"config %s: this tool replays no configuration of module type %q", object, moduleType,
			))
			continue
		}
		if err := m.apply(ctx, report, progress, SectionConfigs, object, func(ctx context.Context) error {
			if config.Binary != nil {
				return config.Binary.Restore(ctx, connection)
			}
			request, err := WriteRequest(config.Response, kind.NewWrite(), kind.NameField, name)
			if err != nil {
				return err
			}
			return kind.Write(ctx, connection, request)
		}); err != nil && !options.KeepGoing {
			return err
		}
	}
	return nil
}

// restoreDevices replays the devices in the order of the registry: what
// the write of the device type carries, then what the write leaves out.
//
// The pipeline bindings come from the read of the device type wherever it
// returns them; a type whose read leaves them out, such as the traffic
// generator, takes them from the instance description. A generator then
// takes its frames and its rate, and is left alone when the capture holds
// no frames of it: without them it would run another traffic.
func (m *Snapshot) restoreDevices(
	ctx context.Context,
	connection grpc.ClientConnInterface,
	options RestoreOptions,
	report *RestoreReport,
	progress func(string),
) error {
	captured := indexDeviceMessages(m, nil)
	infos := slices.Collect(m.Instance.AllDevices())
	sort.SliceStable(infos, func(left, right int) bool {
		return infos[left].Index() < infos[right].Index()
	})
	for _, info := range infos {
		deviceType, name := string(info.Type()), string(info.Name())
		object := deviceType + "/" + name
		if options.DeviceTypes != nil && !options.DeviceTypes[deviceType] {
			progress("skipped device " + object)
			continue
		}
		kind, known := deviceKinds[deviceType]
		request := newDeviceWriteRequest(deviceType)
		if !known || kind.FlatBuffers == nil && (request == nil || kind.Write == nil) {
			report.Unsupported = append(report.Unsupported, fmt.Sprintf("device %s: this tool replays no device of type %q", object, deviceType))
			continue
		}
		config := captured[object]
		if config == nil {
			report.Unsupported = append(report.Unsupported, fmt.Sprintf("device %s: the capture holds no configuration", object))
			continue
		}
		frames, missed := m.FramesResponse(deviceType, name), m.FramesMissed(deviceType, name)
		if kind.Restore != nil && frames == nil {
			// A generator without its frames would run another traffic
			// than the one captured.
			reason := "the capture holds no frames"
			if missed != "" {
				reason += ": " + missed
			}
			report.Unsupported = append(report.Unsupported, fmt.Sprintf("device %s: %s", object, reason))
			continue
		}
		if err := m.apply(ctx, report, progress, SectionDevices, object, func(ctx context.Context) error {
			if config.Binary != nil {
				return config.Binary.Restore(ctx, connection)
			}
			write, err := m.deviceRequest(info, config.Response, request)
			if err != nil {
				return err
			}
			// The guard runs before the write, so a device it refuses
			// stays as the target held it.
			if kind.Guard != nil {
				if err := kind.Guard(ctx, connection, name, frames); err != nil {
					return err
				}
			}
			if err := kind.Write(ctx, connection, write); err != nil {
				return err
			}
			if kind.Restore == nil {
				return nil
			}
			return kind.Restore(ctx, connection, name, config.Response, frames)
		}); err != nil && !options.KeepGoing {
			return err
		}
	}
	return nil
}

// deviceRequest builds the write of one device from the configuration
// the capture holds for it.
//
// The pipeline bindings come from the read of the device type wherever it
// returns them; a type whose read leaves them out, such as the traffic
// generator, takes them from the instance description.
func (m *Snapshot) deviceRequest(info ynfb.DeviceInfo, config, request proto.Message) (proto.Message, error) {
	name := string(info.Name())
	request, err := WriteRequest(config, request, "name", name)
	if err != nil {
		return nil, err
	}
	bindings := request.ProtoReflect().Descriptor().Fields().ByName("device")
	if bindings != nil && !request.ProtoReflect().Has(bindings) {
		request.ProtoReflect().Set(bindings, protoreflect.ValueOfMessage(deviceBindings(info).ProtoReflect()))
	}
	return request, nil
}

// create applies a write that adds an object, which the target may hold
// already.
//
// A map and a ring are added, not replaced. A target that holds one of
// the name keeps it when it is the captured one, so a replay onto a
// gateway that already serves the configuration changes nothing. One
// that differs fails the write: configs link the object, and it is not
// replaced behind their back. A ring the ring service does not manage is
// the exception: the create replaces it, and nothing of it is compared.
func create(
	ctx context.Context,
	write func(context.Context) error,
	same func(context.Context) (bool, error),
) error {
	err := write(ctx)
	if status.Code(err) != codes.AlreadyExists {
		return err
	}
	identical, err := same(ctx)
	if err != nil {
		return fmt.Errorf("the target holds an object of that name which does not read back: %s", describeError(err))
	}
	if !identical {
		return errors.New("the target holds an object of that name that differs; delete it before the replay")
	}
	return nil
}

// sameMap reports whether the map of a request a target holds is the one
// the request creates: of the family and the sizing captured.
func sameMap(
	ctx context.Context,
	client fwstatemappb.FWStateMapServiceClient,
	request *fwstatemappb.CreateMapRequest,
) (bool, error) {
	maps, err := client.ListMaps(ctx, &fwstatemappb.ListMapsRequest{})
	if err != nil {
		return false, err
	}
	response, err := client.GetMapStats(ctx, &fwstatemappb.GetMapStatsRequest{Name: request.GetName()})
	if err != nil {
		return false, err
	}
	statistics := response.GetStats()
	return maps.GetKinds()[request.GetName()] == request.GetKind() &&
		statistics.GetIndexSize() == request.GetIndexSize() &&
		statistics.GetExtraBucketCount() == request.GetExtraBucketCount(), nil
}

// sameRing reports whether the ring of a request a target holds is the
// one the request creates.
func sameRing(
	ctx context.Context,
	client ringpb.RingServiceClient,
	request *ringpb.CreateRingRequest,
) (bool, error) {
	response, err := client.ShowRing(ctx, &ringpb.ShowRingRequest{Name: request.GetName()})
	if err != nil {
		return false, err
	}
	ring := response.GetRing()
	return ring.GetCapacity() == request.GetCapacity() &&
		ring.GetPublishBatch() == request.GetPublishBatch(), nil
}

// apply runs one write and accounts for its outcome.
func (m *Snapshot) apply(
	ctx context.Context,
	report *RestoreReport,
	progress func(string),
	section, object string,
	write func(context.Context) error,
) error {
	started := time.Now()
	err := write(ctx)
	if err != nil {
		return fail(report, progress, section, object, err)
	}
	report.Applied++
	progress(fmt.Sprintf("applied %s %s in %s", section, object, time.Since(started).Round(time.Millisecond)))
	return nil
}

// fail records a write that failed; the error returned carries the object.
func fail(report *RestoreReport, progress func(string), section, object string, err error) error {
	failure := RestoreFailure{Section: section, Object: object, Err: describeError(err)}
	report.Failures = append(report.Failures, failure)
	err = errors.New(failure.String())
	progress("failed " + err.Error())
	return err
}

// deviceBindings is the pipeline bindings of a device as the instance
// description lists them.
func deviceBindings(info ynfb.DeviceInfo) *commonpb.Device {
	convert := func(pipelines iter.Seq[ynfb.DevicePipelineInfo]) []*commonpb.DevicePipeline {
		var converted []*commonpb.DevicePipeline
		for pipeline := range pipelines {
			converted = append(converted, &commonpb.DevicePipeline{
				Name:   string(pipeline.Name()),
				Weight: pipeline.Weight(),
			})
		}
		return converted
	}
	return &commonpb.Device{
		Input:  convert(info.AllInputPipelines()),
		Output: convert(info.AllOutputPipelines()),
	}
}
