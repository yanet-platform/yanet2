package yanetsnap_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	trafgenfb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	fwstatemapfb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapfb/v1"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// Test_Load_RejectsTruncatedGeneratorFrames verifies that even a well-formed
// frame response cannot be replayed if it omits the end of the capture.
func Test_Load_RejectsTruncatedGeneratorFrames(t *testing.T) {
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	snaptest.CaptureInstance(t, writer, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Devices: []*ynfb.DeviceInfoT{{Name: "gen", Type: "trafgen"}},
	}})
	writeGenerator(t, writer, "gen", &trafgenfb.ShowConfigResponseT{}, &trafgenfb.ShowPacketsResponseT{Truncated: true})
	_, err = writer.Finish()
	require.NoError(t, err)
	_, err = yanetsnap.Load(directory)
	require.ErrorContains(t, err, "frames/trafgen/gen.fb: incomplete generator frames")
}

// Test_Load_RejectsInvalidInstance verifies that replay cannot proceed without
// a verified inspection and its instance description.
func Test_Load_RejectsInvalidInstance(t *testing.T) {
	response := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Devices: []*ynfb.DeviceInfoT{{Name: "port0"}},
	}}
	snapshot, _ := captureFrom(t, response)
	image := snaptest.Inspect(response)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated device", image[:len(image)-4]},
		{"missing instance", snaptest.Inspect(&ynfb.InspectResponseT{})},
		{"protobuf document", []byte(`{"instance_info":{}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(snapshot.Dir, "instance.fb"), tc.data, 0o600))
			loaded, err := yanetsnap.Load(snapshot.Dir)
			require.ErrorContains(t, err, "instance.fb")
			require.Nil(t, loaded)
		})
	}
}

// Test_Load_RejectsInvalidWorkers verifies that unreadable worker assignments
// cannot silently change the ingress port selected for replay.
func Test_Load_RejectsInvalidWorkers(t *testing.T) {
	snapshot, _ := captureFrom(t, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}})
	path := filepath.Join(snapshot.Dir, "workers.fb")
	image, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated assignments", image[:len(image)/2]},
		{"protobuf document", []byte(`{"workers":[]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			loaded, err := yanetsnap.Load(snapshot.Dir)
			require.ErrorContains(t, err, "workers.fb")
			require.Nil(t, loaded)
		})
	}
}

// Test_Load_RejectsInvalidFunction verifies that a corrupt or misnamed file
// cannot replace a different function during replay.
func Test_Load_RejectsInvalidFunction(t *testing.T) {
	snapshot, problems := captureFrom(t, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Functions: []*ynfb.FunctionInfoT{{Name: "edge"}},
	}})
	require.Empty(t, problems)
	path := filepath.Join(snapshot.Dir, "functions/edge.fb")
	image, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Len(t, snapshot.Functions, 1)
	require.Equal(t, image, snapshot.Functions[0].Table().Bytes)

	renamed := ynfb.NewFunctionUpdate(&ynfb.FunctionT{Id: &commonfb.FunctionIdT{Name: "other"}})
	for _, tc := range []struct {
		name    string
		data    []byte
		message string
	}{
		{"truncated response", image[:len(image)/2], "invalid function FlatBuffer"},
		{"protobuf document", []byte(`{"function":{"id":{"name":"edge"}}}`), "invalid function FlatBuffer"},
		{"missing function", ynfb.NewFunctionUpdate(nil).Table().Bytes, "function is required"},
		{"different name", renamed.Table().Bytes, `expected "edge"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			loaded, err := yanetsnap.Load(snapshot.Dir)
			require.ErrorContains(t, err, tc.message)
			require.Nil(t, loaded)
		})
	}
}

// Test_Load_RejectsInvalidPipeline verifies that a corrupt or misnamed file
// cannot replace a different pipeline during replay.
func Test_Load_RejectsInvalidPipeline(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		Pipelines: []*ynfb.PipelineInfoT{{Name: "main"}},
	}}
	snapshot, problems := captureFrom(t, inspected, func(server *grpc.Server) {
		ynfb.RegisterPipelineServiceServer(server, &fakePipelines{})
	})
	require.Empty(t, problems)
	path := filepath.Join(snapshot.Dir, "pipelines", "main.fb")
	image, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated functions", image[:len(image)/2]},
		{"protobuf document", []byte(`{"pipeline":{"id":{"name":"main"}}}`)},
		{"wrong pipeline", snaptest.Pipeline("other")},
		{"empty function name", snaptest.Pipeline("main", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			loaded, err := yanetsnap.Load(snapshot.Dir)
			require.ErrorContains(t, err, "main.fb")
			require.Nil(t, loaded)
		})
	}
}

// captureRing writes a named ring with one KiB per worker.
func captureRing(t *testing.T, writer *yanetsnap.Writer, name string) {
	t.Helper()
	require.NoError(t, writer.ReadFlatBuffer(t.Context(), yanetsnap.Entry{
		Kind: yanetsnap.KindRing, Name: name, Path: yanetsnap.ObjectPath(yanetsnap.KindRing, "ring", name),
		Service: ringfb.RingService_ServiceDesc.ServiceName, Method: "ShowRing",
	}, func(ctx context.Context) ([]byte, error) {
		return snaptest.Ring(name, 1024, 8).Table().Bytes, nil
	}))
}

// Test_Load_RejectsInvalidRing verifies that a corrupt or misnamed file
// cannot create a different ring during replay.
func Test_Load_RejectsInvalidRing(t *testing.T) {
	instance := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}}
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		captureRing(t, writer, "capture")
	})
	path := filepath.Join(snapshot.Dir, "objects/ring/capture.fb")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Len(t, snapshot.Rings, 1)
	require.Equal(t, data, snapshot.Rings[0].Table().Bytes)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated response", data[:len(data)/2]},
		{"protobuf document", []byte(`{"ring":{"name":"capture"}}`)},
		{"different name", snaptest.Ring("other", 1024, 8).Table().Bytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			loaded, err := yanetsnap.Load(snapshot.Dir)
			require.ErrorContains(t, err, "capture.fb")
			require.Nil(t, loaded)
		})
	}
}

// mapStats builds the head-layer sizing used to recreate a captured map.
func mapStats(indexSize, extraBucketCount uint32) *fwstatemapfb.GetMapStatsResponse {
	builder := flatbuffers.NewBuilder(128)
	response := fwstatemapfb.GetMapStatsResponseT{
		Stats: &fwstatemapfb.MapStatsT{IndexSize: indexSize, ExtraBucketCount: extraBucketCount},
	}
	builder.Finish(response.Pack(builder))
	return fwstatemapfb.GetRootAsGetMapStatsResponse(builder.FinishedBytes(), 0)
}

// captureMap writes one map with its kind in the manifest and sizing in the file.
func captureMap(t *testing.T, writer *yanetsnap.Writer, name, kind string) {
	t.Helper()
	require.NoError(t, writer.ReadFlatBuffer(t.Context(), yanetsnap.Entry{
		Kind: yanetsnap.KindMap, Name: name, Path: yanetsnap.ObjectPath(yanetsnap.KindMap, "fwstatemap", name),
		Attributes: map[string]string{"kind": kind},
		Service:    fwstatemapfb.FWStateMapService_ServiceDesc.ServiceName, Method: "GetMapStats",
	}, func(ctx context.Context) ([]byte, error) {
		return mapStats(1024, 64).Table().Bytes, nil
	}))
}

// loadMapSnapshot writes a snapshot of one map whose manifest entry names
// the kind given, and loads it back.
func loadMapSnapshot(t *testing.T, kind string) (*yanetsnap.Snapshot, error) {
	t.Helper()

	directory := filepath.Join(t.TempDir(), "snapshot")
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	// A snapshot is loaded by its instance description.
	snaptest.CaptureInstance(t, writer, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}})
	captureMap(t, writer, "state0", kind)
	_, err = writer.Finish()
	require.NoError(t, err)
	return yanetsnap.Load(directory)
}

// Test_Load_ReadsEveryDeclaredMapKind verifies that a map of every kind the
// enum declares loads with its kind, so a snapshot of a gateway that holds
// a kind of table this tool has no case for is still replayed as captured.
func Test_Load_ReadsEveryDeclaredMapKind(t *testing.T) {
	for name, kind := range fwstatemapfb.EnumValuesKind {
		t.Run(name, func(t *testing.T) {
			snapshot, err := loadMapSnapshot(t, name)
			require.NoError(t, err)
			require.Len(t, snapshot.Maps, 1)
			require.Equal(t, kind, snapshot.Maps[0].Kind)
		})
	}
}

// Test_Load_RejectsInvalidMapStats verifies that corrupt statistics cannot
// silently select the default table dimensions during replay.
func Test_Load_RejectsInvalidMapStats(t *testing.T) {
	snapshot, err := loadMapSnapshot(t, "V4")
	require.NoError(t, err)
	path := filepath.Join(snapshot.Dir, "objects/fwstatemap/state0.fb")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, snapshot.Maps[0].Stats.Table().Bytes)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"truncated statistics", data[:len(data)/2]},
		{"protobuf document", []byte(`{"stats":{"index_size":1024}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			loaded, err := yanetsnap.Load(snapshot.Dir)
			require.ErrorContains(t, err, "state0.fb")
			require.Nil(t, loaded)
		})
	}
}

// Test_Load_RefusesUndeclaredMapKind verifies that a map whose kind no
// build declares fails the load instead of reading as a table of another
// kind.
func Test_Load_RefusesUndeclaredMapKind(t *testing.T) {
	_, err := loadMapSnapshot(t, "IPX")
	require.ErrorContains(t, err, "the manifest names no kind of table")
}

// Test_Load_RejectsUnsupportedConfig verifies that an unknown module or
// a legacy JSON file prevents replay of the entire snapshot.
func Test_Load_RejectsUnsupportedConfig(t *testing.T) {
	for _, tc := range []struct {
		name       string
		moduleType string
		path       string
		data       []byte
		reason     string
	}{
		{
			name:       "unknown module with a valid ACL response",
			moduleType: "unknown",
			path:       "configs/unknown/edge.fb",
			data:       aclImage("edge", aclfb.ActionKindPass),
			reason:     "unsupported snapshot entry",
		},
		{
			name:       "legacy JSON file",
			moduleType: "acl",
			path:       "configs/acl/edge.json",
			data:       []byte(`{"name":"edge","rules":[]}`),
			reason:     "expected a .fb snapshot file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			writer, err := yanetsnap.NewWriter(directory, "test")
			require.NoError(t, err)
			snaptest.CaptureInstance(t, writer, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
				CpConfigs: []*ynfb.CPConfigInfoT{{Type: tc.moduleType, Name: "edge"}},
			}})
			entry := yanetsnap.Entry{
				Kind: yanetsnap.KindConfig, Type: tc.moduleType, Name: "edge", Path: tc.path,
				Service: aclfb.ACLService_ServiceDesc.ServiceName, Method: "ShowConfig",
			}
			require.NoError(t, writer.ReadFlatBuffer(t.Context(), entry, func(context.Context) ([]byte, error) {
				return tc.data, nil
			}))
			_, err = writer.Finish()
			require.NoError(t, err)

			snapshot, err := yanetsnap.Load(directory)
			require.ErrorContains(t, err, tc.path)
			require.ErrorContains(t, err, tc.reason)
			require.Nil(t, snapshot)
		})
	}
}

// Test_Writer_ReadFlatBuffer_RecordsAMiss verifies that a read failure
// leaves no file and remains visible when the incomplete snapshot loads.
func Test_Writer_ReadFlatBuffer_RecordsAMiss(t *testing.T) {
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	snaptest.CaptureInstance(t, writer, &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{}})
	entry := yanetsnap.Entry{Kind: yanetsnap.KindConfig, Type: "acl", Name: "edge", Path: "configs/acl/edge.fb"}
	missed := writer.ReadFlatBuffer(t.Context(), entry, func(context.Context) ([]byte, error) {
		return nil, errors.New("the control plane restarted")
	})
	require.ErrorContains(t, missed, "config acl/edge")
	require.ErrorContains(t, missed, "the control plane restarted")
	manifest, err := writer.Finish()
	require.NoError(t, err)
	require.False(t, manifest.Complete)
	require.Len(t, manifest.Files, 2)
	entry.Error = missed.Error()
	require.Equal(t, entry, manifest.Files[1])
	_, err = os.Stat(filepath.Join(directory, entry.Path))
	require.ErrorIs(t, err, os.ErrNotExist)

	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	require.Equal(t, []string{missed.Error()}, snapshot.Issues)
}

// Test_ObjectPath_KeepsEveryNameAFileOfItsOwn verifies that names a file
// name cannot tell apart still get a file each, and that every name stays
// one file below the directory of its section: two objects of one capture
// are never stored in one file, and none leaves the snapshot directory.
func Test_ObjectPath_KeepsEveryNameAFileOfItsOwn(t *testing.T) {
	// A space is replaced by an underscore, a slash and a lone dot are no
	// bytes of a file name, and an empty name is no file name.
	names := []string{"fn:a b", "fn:a_b", "fn:a/b", "..", "", "acl0"}
	paths := map[string]string{}
	for _, name := range names {
		path := yanetsnap.ObjectPath(yanetsnap.KindFunction, "", name)
		require.Equal(t, "functions", filepath.Dir(path), "name %q stays below the directory of its section", name)
		require.NotContains(t, paths, path, "name %q has a file of its own", name)
		paths[path] = name
		require.Equal(t, path, yanetsnap.ObjectPath(yanetsnap.KindFunction, "", name),
			"name %q always maps to one file", name)
	}
	// A name that is a file name already keeps its spelling.
	require.Equal(t, "functions/fn:a_b.fb", yanetsnap.ObjectPath(yanetsnap.KindFunction, "", "fn:a_b"))
	require.Equal(t, "functions/acl0.fb", yanetsnap.ObjectPath(yanetsnap.KindFunction, "", "acl0"))
}

// Test_ObjectPath_KeepsTheEscapeOfANameFromThatName verifies that a name
// and the name that reads as its escape make two file names: one file
// for both would hold one object under the name of the other.
func Test_ObjectPath_KeepsTheEscapeOfANameFromThatName(t *testing.T) {
	escaped := yanetsnap.ObjectPath(yanetsnap.KindConfig, "route-mpls", "a/b")
	literal := strings.TrimSuffix(strings.TrimPrefix(escaped, "configs/route-mpls/"), ".fb")
	require.NotEqual(t, "a/b", literal)

	// Every name of the list makes a file name of its own, whatever the
	// gateway allows in a name.
	names := []string{"a/b", "a b", "a_b", literal, "a-b-0123456789", "a_b-c14cddc0-01234567", "", ".", ".."}
	paths := map[string]string{}
	for _, name := range names {
		path := yanetsnap.ObjectPath(yanetsnap.KindConfig, "route-mpls", name)
		require.NotContains(t, path, " ", name)
		first, taken := paths[path]
		require.False(t, taken, "the names %q and %q make one file name", first, name)
		paths[path] = name
	}
}

// Test_Writer_ReadFlatBuffer_RejectsDuplicatePath verifies that a conflict
// marks the second object as missed and preserves the first object's bytes.
func Test_Writer_ReadFlatBuffer_RejectsDuplicatePath(t *testing.T) {
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	captureRing(t, writer, "one")
	second := yanetsnap.Entry{Kind: yanetsnap.KindRing, Name: "two", Path: "objects/ring/one.fb"}
	missed := writer.ReadFlatBuffer(t.Context(), second, func(context.Context) ([]byte, error) {
		return snaptest.Ring("two", 1024, 8).Table().Bytes, nil
	})

	require.ErrorContains(t, missed, second.Path)
	manifest, err := writer.Finish()
	require.NoError(t, err)
	require.False(t, manifest.Complete)
	require.Len(t, manifest.Files, 2)
	require.Equal(t, "one", manifest.Files[0].Name)
	require.Empty(t, manifest.Files[0].Error)
	second.Error = missed.Error()
	require.Equal(t, second, manifest.Files[1])
	stored, err := os.ReadFile(filepath.Join(directory, second.Path))
	require.NoError(t, err)
	require.Equal(t, snaptest.Ring("one", 1024, 8).Table().Bytes, stored)
}
