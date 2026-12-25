package yanetsnap_test

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	plainpb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
	unrduppb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

type fakeUnrdup struct {
	unrduppb.UnimplementedUnrdupServiceServer
	current  *unrduppb.ShowConfigResponse
	readErr  error
	writeErr error
	write    atomic.Pointer[unrduppb.UpdateConfigRequest]
}

func (m *fakeUnrdup) ShowConfig(ctx context.Context, request *unrduppb.ShowConfigRequest) (*unrduppb.ShowConfigResponse, error) {
	if request.Name != "reverse" {
		return nil, status.Error(codes.InvalidArgument, "unexpected name")
	}
	return m.current, m.readErr
}

func (m *fakeUnrdup) UpdateConfig(ctx context.Context, request *unrduppb.UpdateConfigRequest) (*unrduppb.UpdateConfigResponse, error) {
	m.write.Store(request)
	return &unrduppb.UpdateConfigResponse{}, m.writeErr
}

// Test_Restore_UnrdupRevision verifies that replay creates a missing config
// and replaces it using the target revision rather than the captured one.
func Test_Restore_UnrdupRevision(t *testing.T) {
	instance := &ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{
		CpConfigs: []*ynpb.CPConfigInfo{{Type: "unrdup", Name: "reverse"}},
	}}
	retained := bytes.Repeat([]byte{3}, 32)
	removed := bytes.Repeat([]byte{4}, 32)
	captured := &unrduppb.Config{
		SourceV4: commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("203.0.113.2/32")),
		Services: []*unrduppb.Service{{Incarnation: retained}, {Incarnation: bytes.Repeat([]byte{5}, 32)}},
	}
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		require.NoError(t, writer.Capture(yanetsnap.Entry{
			Kind: yanetsnap.KindConfig, Type: "unrdup", Name: "reverse", Path: "configs/unrdup/reverse.json",
		}, &unrduppb.ShowConfigResponse{Config: captured, Revision: bytes.Repeat([]byte{2}, 32)}))
	})
	revision := bytes.Repeat([]byte{1}, 32)
	previous := &unrduppb.ShowConfigResponse{
		Config:   &unrduppb.Config{Services: []*unrduppb.Service{{Incarnation: removed}, {Incarnation: retained}}},
		Revision: revision,
	}
	for _, tc := range []struct {
		name     string
		current  *unrduppb.ShowConfigResponse
		readErr  error
		writeErr error
		retire   [][]byte
		write    bool
	}{
		{name: "create missing", readErr: status.Error(codes.NotFound, "missing"), write: true},
		{name: "replace different", current: &unrduppb.ShowConfigResponse{Config: &unrduppb.Config{}, Revision: revision}, write: true},
		{name: "retire only absent services", current: previous, write: true, retire: [][]byte{removed}},
		{name: "reject stale revision", current: previous, write: true, retire: [][]byte{removed}, writeErr: status.Error(codes.Aborted, "revision changed")},
		{name: "keep identical", current: &unrduppb.ShowConfigResponse{Config: captured, Revision: revision}},
		{name: "read failed", readErr: status.Error(codes.Unavailable, "revision unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &fakeUnrdup{current: tc.current, readErr: tc.readErr, writeErr: tc.writeErr}
			connection := dialFake(t, instance, func(server *grpc.Server) {
				unrduppb.RegisterUnrdupServiceServer(server, target)
			})
			report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
			failure := tc.writeErr
			if status.Code(tc.readErr) == codes.Unavailable {
				failure = tc.readErr
			}
			if failure != nil {
				require.Error(t, err)
				require.Zero(t, report.Applied)
				require.Len(t, report.Failures, 1)
				require.Equal(t, "unrdup/reverse", report.Failures[0].Object)
				require.Contains(t, report.Failures[0].Err, status.Convert(failure).Message())
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, report.Applied)
			}
			request := target.write.Load()
			if !tc.write {
				require.Nil(t, request)
				return
			}
			require.NotNil(t, request)
			require.Equal(t, "reverse", request.Name)
			require.Equal(t, tc.current.GetRevision(), request.ExpectedRevision)
			require.True(t, proto.Equal(captured, request.Config))
			require.Equal(t, tc.retire, request.Retire)
		})
	}
}

// Test_Restore_LeavesADeviceWithoutACapturedConfiguration verifies that a
// device the instance description names and the capture holds no
// configuration for is reported as not replayed and is not written: a
// device bound to nothing is another configuration than the one captured.
func Test_Restore_LeavesADeviceWithoutACapturedConfiguration(t *testing.T) {
	// The port is captured as binding a pipeline, but its configuration
	// was missed, so nothing says which one.
	instance := &ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{
		Devices: []*ynpb.DeviceInfo{{
			Type: "plain", Name: "port0", Index: 0,
			InputPipelines: []*ynpb.DevicePipelineInfo{{Name: "in", Weight: 1}},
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

// Test_Restore_LeavesAGeneratorWithoutCapturedFrames verifies that a
// traffic generator whose frames the capture missed is reported as not
// replayed with the reason and is not written: bound without its frames,
// it would run another traffic than the one captured.
func Test_Restore_LeavesAGeneratorWithoutCapturedFrames(t *testing.T) {
	instance := &ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{
		Devices: []*ynpb.DeviceInfo{{Type: "trafgen", Name: "tg0", Index: 0}},
	}}
	reason := "the gateway returns only the first frames of the generator"
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		require.NoError(t, writer.Capture(yanetsnap.Entry{
			Kind: yanetsnap.KindDevice, Type: "trafgen", Name: "tg0", Path: "devices/trafgen/tg0.json",
		}, &trafgenpb.ShowConfigResponse{RatePps: 1000}))
		writer.Fail(yanetsnap.Entry{
			Kind: yanetsnap.KindFrames, Type: "trafgen", Name: "tg0", Path: "frames/trafgen/tg0.json",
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
	trafgenpb.UnimplementedTrafgenServiceServer
	held    map[string][][]byte
	updated []string
	rates   map[string]uint64
}

func (m *fakeTrafgen) ShowPackets(
	ctx context.Context,
	request *trafgenpb.ShowPacketsRequest,
) (*trafgenpb.ShowPacketsResponse, error) {
	packets, loaded := m.held[request.GetName()]
	if !loaded {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return &trafgenpb.ShowPacketsResponse{Packets: packets}, nil
}

func (m *fakeTrafgen) UpdateDevice(
	ctx context.Context,
	request *trafgenpb.UpdateDeviceRequest,
) (*trafgenpb.UpdateDeviceResponse, error) {
	m.updated = append(m.updated, request.GetName())
	return &trafgenpb.UpdateDeviceResponse{}, nil
}

func (m *fakeTrafgen) SetRate(
	ctx context.Context,
	request *trafgenpb.SetRateRequest,
) (*trafgenpb.SetRateResponse, error) {
	m.rates[request.GetName()] = request.GetRatePps()
	return &trafgenpb.SetRateResponse{}, nil
}

// Test_Restore_ReplaysAGeneratorHoldingNoFrame verifies that a generator
// the capture read as holding no frame is written with its rate onto a
// fresh target: an empty read is a captured state, where a missed one
// leaves the generator out.
func Test_Restore_ReplaysAGeneratorHoldingNoFrame(t *testing.T) {
	instance := &ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{
		Devices: []*ynpb.DeviceInfo{{Type: "trafgen", Name: "tg0", Index: 0}},
	}}
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		require.NoError(t, writer.Capture(yanetsnap.Entry{
			Kind: yanetsnap.KindDevice, Type: "trafgen", Name: "tg0", Path: "devices/trafgen/tg0.json",
		}, &trafgenpb.ShowConfigResponse{RatePps: 1000}))
		require.NoError(t, writer.Capture(yanetsnap.Entry{
			Kind: yanetsnap.KindFrames, Type: "trafgen", Name: "tg0", Path: "frames/trafgen/tg0.json",
		}, &trafgenpb.ShowPacketsResponse{}))
	})
	generator := &fakeTrafgen{rates: map[string]uint64{}}
	connection := dialFake(t, instance, func(server *grpc.Server) {
		trafgenpb.RegisterTrafgenServiceServer(server, generator)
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
	instance := &ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{
		CpConfigs: []*ynpb.CPConfigInfo{{Type: "forward", Name: "a0"}, {Type: "forward", Name: "a1"}},
		Functions: []*ynpb.FunctionInfo{{Name: "fn:one"}, {Name: "fn:two"}},
		Pipelines: []*ynpb.PipelineInfo{{Name: "in"}, {Name: "out"}},
		Devices: []*ynpb.DeviceInfo{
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
				Kind: yanetsnap.KindConfig, Type: "forward", Name: name,
				Path: yanetsnap.ObjectPath(yanetsnap.KindConfig, "forward", name),
			}, &forwardpb.ShowConfigResponse{}))
		}
		for _, name := range []string{"fn:one", "fn:two"} {
			function := &ynpb.GetFunctionResponse{Function: &ynpb.Function{Id: &commonpb.FunctionId{Name: name}}}
			require.NoError(t, writer.Capture(yanetsnap.Entry{
				Kind: yanetsnap.KindFunction, Name: name, Path: yanetsnap.ObjectPath(yanetsnap.KindFunction, "", name),
			}, function))
		}
		for _, name := range []string{"in", "out"} {
			pipeline := &ynpb.GetPipelineResponse{Pipeline: &ynpb.Pipeline{Id: &commonpb.PipelineId{Name: name}}}
			require.NoError(t, writer.Capture(yanetsnap.Entry{
				Kind: yanetsnap.KindPipeline, Name: name, Path: yanetsnap.ObjectPath(yanetsnap.KindPipeline, "", name),
			}, pipeline))
		}
		for _, name := range []string{"port0", "port1"} {
			require.NoError(t, writer.Capture(yanetsnap.Entry{
				Kind: yanetsnap.KindDevice, Type: "plain", Name: name,
				Path: yanetsnap.ObjectPath(yanetsnap.KindDevice, "plain", name),
			}, &plainpb.ShowDevicePlainResponse{Device: &commonpb.Device{}}))
		}
		// The capture read both generators as holding no frame.
		for _, name := range []string{"tg0", "tg1"} {
			require.NoError(t, writer.Capture(yanetsnap.Entry{
				Kind: yanetsnap.KindDevice, Type: "trafgen", Name: name,
				Path: yanetsnap.ObjectPath(yanetsnap.KindDevice, "trafgen", name),
			}, &trafgenpb.ShowConfigResponse{RatePps: 1000}))
			require.NoError(t, writer.Capture(yanetsnap.Entry{
				Kind: yanetsnap.KindFrames, Type: "trafgen", Name: name,
				Path: yanetsnap.ObjectPath(yanetsnap.KindFrames, "trafgen", name),
			}, &trafgenpb.ShowPacketsResponse{}))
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
				trafgenpb.RegisterTrafgenServiceServer(server, generators)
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
	instance *ynpb.InspectResponse,
	add func(*yanetsnap.Writer),
) *yanetsnap.Snapshot {
	t.Helper()

	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	instanceEntry := yanetsnap.Entry{Kind: yanetsnap.KindInstance, Path: "instance.json"}
	require.NoError(t, writer.Capture(instanceEntry, instance))
	if add != nil {
		add(writer)
	}
	_, err = writer.Finish()
	require.NoError(t, err)
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	return snapshot
}
