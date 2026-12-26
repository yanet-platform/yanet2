package yanetsnap_test

import (
	"context"
	"errors"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	trafgenfb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenfb/v1"
	routemplspb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// Test_Restore_LeavesADeviceWithoutACapturedConfiguration verifies that a
// device the instance description names and the capture holds no
// configuration for is reported as not replayed and is not written: a
// device bound to nothing is another configuration than the one captured.
func Test_Restore_LeavesADeviceWithoutACapturedConfiguration(t *testing.T) {
	// The port is captured as binding a pipeline, but its configuration
	// was missed, so nothing says which one.
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Devices: []*ynfb.DeviceInfoT{{
			Type: "plain", Name: "port0", Index: 0,
			InputPipelines: []*ynfb.DevicePipelineInfoT{{Name: "in", Weight: 1}},
		}},
	}}
	snapshot := writeSnapshot(t, instance, nil)

	report, err := snapshot.Restore(t.Context(), dialFake(t, instance), yanetsnap.RestoreOptions{})

	require.NoError(t, err)
	require.Equal(t, []string{"device plain/port0: the capture holds no configuration"}, report.Unsupported)
	// The fake gateway writes nothing: a write would have failed.
	require.Empty(t, report.Failures)
	require.Zero(t, report.Applied)
}

// writeGenerator records the configuration and leaves a missed frame read to the caller.
func writeGenerator(
	t *testing.T,
	writer *yanetsnap.Writer,
	name string,
	config *trafgenfb.ShowConfigResponseT,
	frames *trafgenfb.ShowPacketsResponseT,
) {
	t.Helper()
	entry := func(kind, method string) yanetsnap.Entry {
		return yanetsnap.Entry{
			Kind: kind, Type: "trafgen", Name: name,
			Path:    yanetsnap.ObjectPath(kind, "trafgen", name),
			Service: trafgenfb.TrafgenService_ServiceDesc.ServiceName, Method: method,
		}
	}
	require.NoError(t, writer.ReadFlatBuffer(t.Context(), entry(yanetsnap.KindDevice, "ShowConfig"), func(context.Context) ([]byte, error) {
		builder := flatbuffers.NewBuilder(64)
		builder.Finish(config.Pack(builder))
		return builder.FinishedBytes(), nil
	}))
	if frames != nil {
		require.NoError(t, writer.ReadFlatBuffer(t.Context(), entry(yanetsnap.KindFrames, "ShowPackets"), func(context.Context) ([]byte, error) {
			builder := flatbuffers.NewBuilder(128)
			builder.Finish(frames.Pack(builder))
			return builder.FinishedBytes(), nil
		}))
	}
}

// Test_Restore_LeavesAGeneratorWithoutCapturedFrames verifies that a
// traffic generator whose frames the capture missed is reported as not
// replayed with the reason and is not written: bound without its frames,
// it would run another traffic than the one captured.
func Test_Restore_LeavesAGeneratorWithoutCapturedFrames(t *testing.T) {
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Devices: []*ynfb.DeviceInfoT{{Type: "trafgen", Name: "tg0", Index: 0}},
	}}
	reason := "the gateway returns only the first frames of the generator"
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		writeGenerator(t, writer, "tg0", &trafgenfb.ShowConfigResponseT{RatePps: 1000}, nil)
		writer.Fail(yanetsnap.Entry{
			Kind: yanetsnap.KindFrames, Type: "trafgen", Name: "tg0", Path: "frames/trafgen/tg0.fb",
		}, errors.New(reason))
	})

	report, err := snapshot.Restore(t.Context(), dialFake(t, instance), yanetsnap.RestoreOptions{})

	require.NoError(t, err)
	require.Equal(t, []string{"device trafgen/tg0: the capture holds no frames: " + reason}, report.Unsupported)
	require.Empty(t, report.Failures)
	require.Zero(t, report.Applied)
}

// fakeTrafgen is the generator service of a fake gateway: it serves the
// frames the test loaded and records the devices written and the rates
// set. A generator the test did not load is not found, as on a target
// that holds none of the name yet.
type fakeTrafgen struct {
	trafgenfb.UnimplementedTrafgenServiceServer
	held    map[string][][]byte
	updated []string
	rates   map[string]uint64
}

func (m *fakeTrafgen) ShowPackets(
	ctx context.Context,
	request *trafgenfb.ShowPacketsRequest,
) (*xgrpc.FlatBuffer[trafgenfb.ShowPacketsResponse], error) {
	packets, loaded := m.held[string(request.Name())]
	if !loaded {
		return nil, status.Error(codes.NotFound, "not found")
	}
	response := trafgenfb.ShowPacketsResponseT{}
	for _, frame := range packets {
		response.Packets = append(response.Packets, &trafgenfb.PacketT{Data: frame})
	}
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.ShowPacketsResponse](builder), nil
}

func (m *fakeTrafgen) UpdateDevice(
	ctx context.Context,
	request *trafgenfb.UpdateDeviceRequest,
) (*xgrpc.FlatBuffer[trafgenfb.UpdateDeviceResponse], error) {
	m.updated = append(m.updated, string(request.Name()))
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&trafgenfb.UpdateDeviceResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.UpdateDeviceResponse](builder), nil
}

func (m *fakeTrafgen) SetRate(
	ctx context.Context,
	request *trafgenfb.SetRateRequest,
) (*xgrpc.FlatBuffer[trafgenfb.SetRateResponse], error) {
	m.rates[string(request.Name())] = request.RatePps()
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&trafgenfb.SetRateResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[trafgenfb.SetRateResponse](builder), nil
}

// Test_Restore_ReplaysAGeneratorHoldingNoFrame verifies that a generator
// the capture read as holding no frame is written with its rate onto a
// fresh target: an empty read is a captured state, where a missed one
// leaves the generator out.
func Test_Restore_ReplaysAGeneratorHoldingNoFrame(t *testing.T) {
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Devices: []*ynfb.DeviceInfoT{{Type: "trafgen", Name: "tg0", Index: 0}},
	}}
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		writeGenerator(t, writer, "tg0", &trafgenfb.ShowConfigResponseT{RatePps: 1000}, &trafgenfb.ShowPacketsResponseT{})
	})
	generator := &fakeTrafgen{rates: map[string]uint64{}}
	connection := dialFake(t, instance, func(server *grpc.Server) {
		trafgenfb.RegisterTrafgenServiceServer(server, generator)
	})

	report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})

	require.NoError(t, err)
	require.Empty(t, report.Unsupported)
	require.Empty(t, report.Failures)
	require.Equal(t, 1, report.Applied)
	require.Equal(t, []string{"tg0"}, generator.updated)
	require.Equal(t, map[string]uint64{"tg0": 1000}, generator.rates)
}

// Test_Restore_KeepGoing_AttemptsEveryObject verifies that a failed write
// ends the replay where it happened unless asked to keep going, and that
// keep-going reaches every object of every section (maps, rings, configs,
// functions, pipelines and devices), a generator its guard refuses among
// them, reporting each failure.
func Test_Restore_KeepGoing_AttemptsEveryObject(t *testing.T) {
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "route-mpls", Name: "a0"}, {Type: "route-mpls", Name: "a1"}},
		Functions: []*ynfb.FunctionInfoT{{Name: "fn:one"}, {Name: "fn:two"}},
		Pipelines: []*ynfb.PipelineInfoT{{Name: "in"}, {Name: "out"}},
		Devices: []*ynfb.DeviceInfoT{
			{Type: "plain", Name: "port0", Index: 0},
			{Type: "plain", Name: "port1", Index: 1},
			{Type: "trafgen", Name: "tg0", Index: 2},
			{Type: "trafgen", Name: "tg1", Index: 3},
		},
	}}
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		for _, name := range []string{"m0", "m1"} {
			stats := &fwstatemappb.GetMapStatsResponse{
				Stats: &fwstatemappb.MapStats{IndexSize: 1024, ExtraBucketCount: 64},
			}
			require.NoError(t, writer.Capture(yanetsnap.Entry{
				Kind:       yanetsnap.KindMap,
				Name:       name,
				Path:       yanetsnap.ObjectPath(yanetsnap.KindMap, "", name),
				Attributes: map[string]string{"kind": fwstatemappb.Kind_V4.String()},
			}, stats))
		}
		for _, name := range []string{"r0", "r1"} {
			ring := &ringpb.ShowRingResponse{Ring: &ringpb.RingInfo{Name: name, Capacity: 1024}}
			require.NoError(t, writer.Capture(yanetsnap.Entry{
				Kind: yanetsnap.KindRing, Name: name, Path: yanetsnap.ObjectPath(yanetsnap.KindRing, "", name),
			}, ring))
		}
		for _, name := range []string{"a0", "a1"} {
			require.NoError(t, writer.Capture(yanetsnap.Entry{
				Kind: yanetsnap.KindConfig, Type: "route-mpls", Name: name,
				Path: yanetsnap.ObjectPath(yanetsnap.KindConfig, "route-mpls", name),
			}, &routemplspb.ShowConfigResponse{}))
		}
		for _, name := range []string{"fn:one", "fn:two"} {
			entry := yanetsnap.Entry{
				Kind: yanetsnap.KindFunction, Name: name, Path: yanetsnap.ObjectPath(yanetsnap.KindFunction, "", name),
				Service: ynfb.FunctionService_ServiceDesc.ServiceName, Method: "Get",
			}
			require.NoError(t, writer.ReadFlatBuffer(t.Context(), entry, func(ctx context.Context) ([]byte, error) {
				request := ynfb.NewFunctionUpdate(&ynfb.FunctionT{Id: &commonfb.FunctionIdT{Name: name}})
				return request.Table().Bytes, nil
			}))
		}
		for _, name := range []string{"in", "out"} {
			require.NoError(t, writer.ReadFlatBuffer(t.Context(), yanetsnap.Entry{
				Kind: yanetsnap.KindPipeline, Name: name, Path: yanetsnap.ObjectPath(yanetsnap.KindPipeline, "", name),
				Service: ynfb.PipelineService_ServiceDesc.ServiceName, Method: "Get",
			}, func(ctx context.Context) ([]byte, error) {
				return snaptest.Pipeline(name), nil
			}))
		}
		for _, name := range []string{"port0", "port1"} {
			require.NoError(t, writer.ReadFlatBuffer(t.Context(), yanetsnap.Entry{
				Kind: yanetsnap.KindDevice, Type: "plain", Name: name,
				Path:    yanetsnap.ObjectPath(yanetsnap.KindDevice, "plain", name),
				Service: plainfb.DevicePlainService_ServiceDesc.ServiceName, Method: "ShowDevice",
			}, func(ctx context.Context) ([]byte, error) {
				return snaptest.Plain(&commonfb.DeviceT{}), nil
			}))
		}
		// The capture read both generators as holding no frame.
		for _, name := range []string{"tg0", "tg1"} {
			writeGenerator(t, writer, name, &trafgenfb.ShowConfigResponseT{RatePps: 1000}, &trafgenfb.ShowPacketsResponseT{})
		}
	})
	// The fake gateway writes nothing, so every write of the snapshot
	// fails, and it holds frames of both generators, which the guard of a
	// generator refuses before its write.
	generators := &fakeTrafgen{
		held:  map[string][][]byte{"tg0": {{1}}, "tg1": {{1}}},
		rates: map[string]uint64{},
	}
	cases := []struct {
		name      string
		keepGoing bool
		want      int
		sections  map[string]bool
	}{
		{
			name:     "stops at the first failure",
			want:     1,
			sections: map[string]bool{yanetsnap.SectionMaps: true},
		},
		{
			name:      "keeps going",
			keepGoing: true,
			want:      14,
			sections: map[string]bool{
				yanetsnap.SectionMaps:      true,
				yanetsnap.SectionRings:     true,
				yanetsnap.SectionConfigs:   true,
				yanetsnap.SectionFunctions: true,
				yanetsnap.SectionPipelines: true,
				yanetsnap.SectionDevices:   true,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := yanetsnap.RestoreOptions{KeepGoing: tc.keepGoing}

			report, err := snapshot.Restore(t.Context(), dialFake(t, instance, func(server *grpc.Server) {
				trafgenfb.RegisterTrafgenServiceServer(server, generators)
			}), options)

			require.Error(t, err)
			require.Len(t, report.Failures, tc.want)
			require.Zero(t, report.Applied)
			seen := map[string]bool{}
			for _, failure := range report.Failures {
				seen[failure.Section] = true
			}
			require.Equal(t, tc.sections, seen)
			// A generator its guard refuses is left as the target held it.
			require.Empty(t, generators.updated)
			require.Empty(t, generators.rates)
		})
	}
}

// writeSnapshot writes the snapshot of an instance description into a
// fresh directory, lets the test add messages and misses, finishes the
// manifest and loads the snapshot.
func writeSnapshot(
	t *testing.T,
	instance *ynfb.InspectResponseT,
	add func(*yanetsnap.Writer),
) *yanetsnap.Snapshot {
	t.Helper()

	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	snaptest.CaptureInstance(t, writer, instance)
	if add != nil {
		add(writer)
	}
	_, err = writer.Finish()
	require.NoError(t, err)
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	return snapshot
}
