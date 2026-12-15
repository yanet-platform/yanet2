package main

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"net"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// quietFlags is the flag set of a command that prints its usage nowhere.
func quietFlags(command string) *flag.FlagSet {
	flags := newFlags(command, &endpointFlags{}, "SNAPSHOT")
	flags.SetOutput(io.Discard)
	return flags
}

// Test_Parse_FlagsAfterThePath verifies that the flags of a command may
// follow the path as well as precede it: the flag parser stops at the
// first argument that is no flag, so the arguments after the path are
// parsed again.
func Test_Parse_FlagsAfterThePath(t *testing.T) {
	var settings endpointFlags
	flags := newFlags("restore", &settings, "SNAPSHOT")
	flags.SetOutput(io.Discard)

	path, err := parse(flags, []string{"--quiet", "snapshots/fw3", "--endpoint", "grpc://[::1]:8080"})

	require.NoError(t, err)
	require.Equal(t, "snapshots/fw3", path)
	require.Equal(t, "grpc://[::1]:8080", settings.Address)
	require.True(t, settings.Quiet)
	require.Zero(t, flags.NArg())
}

// Test_Parse_RefusesABrokenCommandLine verifies that a command line that
// names no path, two paths or a flag nobody knows is a usage error.
func Test_Parse_RefusesABrokenCommandLine(t *testing.T) {
	cases := []struct {
		name      string
		arguments []string
	}{
		{name: "no path", arguments: []string{"--quiet"}},
		{name: "two paths", arguments: []string{"one", "two"}},
		{name: "unknown flag", arguments: []string{"--nope", "snapshots/fw3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parse(quietFlags("restore"), tc.arguments)
			require.ErrorIs(t, err, errUsage)
		})
	}
}

// Test_RunRestore_FailsForWhatWasNotReplayed verifies that a restore
// names every object nothing in the tool writes and fails for it: the
// gateway then holds another configuration than the snapshot, which a
// script must not take for a success.
func Test_RunRestore_FailsForWhatWasNotReplayed(t *testing.T) {
	// The load balancer returns no configuration a read could capture, so
	// its config is the object nothing writes.
	snapshot := writeSnapshotOf(t, &ynpb.InstanceInfo{
		CpConfigs: []*ynpb.CPConfigInfo{{Type: "l3b", Name: "vip0"}},
	})

	var output bytes.Buffer
	err := runRestore([]string{"--quiet", "--endpoint", serveNothing(t), snapshot}, &output)

	require.ErrorContains(t, err, "1 objects were not replayed")
	require.Contains(t, output.String(),
		"not replayed: config l3b/vip0: the capture holds no configuration")
}

// Test_RunRestore_RefusesWhatWasNotCaptured verifies that a restore
// lists what the capture missed and refuses the snapshot before it writes
// anything: replayed in part, the snapshot would leave the gateway in a
// configuration that is neither its own nor the captured one. A registry
// view kept as a record is listed and is replayed past: no replay reads
// it. The view of the workers counts, as a replay reads the port it
// enters by from it.
func Test_RunRestore_RefusesWhatWasNotCaptured(t *testing.T) {
	cases := []struct {
		name   string
		missed yanetsnap.Entry
		want   string
	}{
		{
			name: "a class of objects",
			missed: yanetsnap.Entry{
				Kind:       yanetsnap.KindMap,
				Path:       "objects/fwstatemap",
				Attributes: map[string]string{"class": "fwstate maps"},
			},
			want: "1 objects of the configuration were not captured",
		},
		{
			name:   "a view kept as a record",
			missed: yanetsnap.Entry{Kind: yanetsnap.KindServices, Path: "services.json"},
		},
		{
			name:   "the view of the workers",
			missed: yanetsnap.Entry{Kind: yanetsnap.KindWorkers, Path: "workers.json"},
			want:   "1 objects of the configuration were not captured",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := filepath.Join(t.TempDir(), "snapshot")
			writer, err := yanetsnap.NewWriter(directory, "test")
			require.NoError(t, err)
			require.NoError(t, writer.Capture(
				yanetsnap.Entry{Kind: yanetsnap.KindInstance, Path: "instance.json"},
				&ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{}},
			))
			writer.Fail(tc.missed, errors.New(tc.missed.Path+": away"))
			_, err = writer.Finish()
			require.NoError(t, err)

			var output bytes.Buffer
			err = runRestore([]string{"--quiet", "--endpoint", serveNothing(t), directory}, &output)

			require.Contains(t, output.String(), "not captured: "+tc.missed.Path+": away")
			if tc.want == "" {
				require.NoError(t, err)
				require.Contains(t, output.String(), "replayed 0 objects onto", "a view kept as a record is replayed past")
				return
			}
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, output.String(), "replayed", "nothing is written onto the gateway")
		})
	}
}

// Test_RunRestore_SucceedsWithNothingToReplay verifies that a snapshot of
// an instance that holds nothing replays without a failure.
func Test_RunRestore_SucceedsWithNothingToReplay(t *testing.T) {
	snapshot := writeSnapshotOf(t, &ynpb.InstanceInfo{})

	var output bytes.Buffer
	err := runRestore([]string{"--quiet", "--endpoint", serveNothing(t), snapshot}, &output)

	require.NoError(t, err)
	require.Contains(t, output.String(), "replayed 0 objects onto")
}

// writeSnapshotOf writes the snapshot of an instance description and
// returns the directory it is in.
func writeSnapshotOf(t *testing.T, instance *ynpb.InstanceInfo) string {
	t.Helper()

	directory := filepath.Join(t.TempDir(), "snapshot")
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	instanceEntry := yanetsnap.Entry{Kind: yanetsnap.KindInstance, Path: "instance.json"}
	require.NoError(t, writer.Capture(instanceEntry, &ynpb.InspectResponse{InstanceInfo: instance}))
	_, err = writer.Finish()
	require.NoError(t, err)
	return directory
}

// serveNothing starts a gRPC server that serves no service on a local
// address, and returns the address.
func serveNothing(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		<-served
	})
	return listener.Addr().String()
}
