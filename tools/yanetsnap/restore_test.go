package yanetsnap_test

import (
	"context"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	fwstatemapfb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapfb/v1"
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
			InputPipelines: []*commonfb.DevicePipelineT{{Name: "in", Weight: 1}},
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

func captureMPLS(t *testing.T, writer *yanetsnap.Writer, name string, rules ...*routemplsfb.RuleT) {
	t.Helper()
	entry := yanetsnap.Entry{
		Kind: yanetsnap.KindConfig, Type: "route-mpls", Name: name,
		Path:    yanetsnap.ObjectPath(yanetsnap.KindConfig, "route-mpls", name),
		Service: routemplsfb.RouteMPLSService_ServiceDesc.ServiceName, Method: "ShowConfig",
	}
	require.NoError(t, writer.ReadFlatBuffer(t.Context(), entry, func(ctx context.Context) ([]byte, error) {
		builder := flatbuffers.NewBuilder(0)
		builder.Finish((&routemplsfb.ShowConfigResponseT{Name: name, Rules: rules}).Pack(builder))
		return builder.FinishedBytes(), nil
	}))
}

// Test_Restore_KeepGoing_AttemptsEveryObject verifies that a failed write
// ends the replay where it happened unless asked to keep going, and that
// keep-going reaches every object of every section (maps, rings, configs,
// functions, pipelines and devices),
// reporting each failure.
func Test_Restore_KeepGoing_AttemptsEveryObject(t *testing.T) {
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "route-mpls", Name: "a0"}, {Type: "route-mpls", Name: "a1"}},
		Functions: []*ynfb.FunctionInfoT{{Name: "fn:one"}, {Name: "fn:two"}},
		Pipelines: []*ynfb.PipelineInfoT{{Name: "in"}, {Name: "out"}},
		Devices: []*ynfb.DeviceInfoT{
			{Type: "plain", Name: "port0", Index: 0},
			{Type: "plain", Name: "port1", Index: 1},
		},
	}}
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		for _, name := range []string{"m0", "m1"} {
			captureMap(t, writer, name, fwstatemapfb.KindV4.String())
		}
		for _, name := range []string{"r0", "r1"} {
			captureRing(t, writer, name)
		}
		for _, name := range []string{"a0", "a1"} {
			captureMPLS(t, writer, name)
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
	})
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
			want:      12,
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

			report, err := snapshot.Restore(t.Context(), dialFake(t, instance), options)

			require.Error(t, err)
			require.Len(t, report.Failures, tc.want)
			require.Zero(t, report.Applied)
			seen := map[string]bool{}
			for _, failure := range report.Failures {
				seen[failure.Section] = true
			}
			require.Equal(t, tc.sections, seen)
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
