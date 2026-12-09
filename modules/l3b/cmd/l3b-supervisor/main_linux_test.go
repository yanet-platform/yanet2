package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// supervisorChildEntry marks the test process that is to run as the supervisor.
const supervisorChildEntry = "YANET_L3B_SUPERVISOR_TEST_CHILD"

// pidRecord makes a stand-in record its process id next to its script.
const pidRecord = "printf '%s' \"$$\" > \"$0.pid\"\n"

// sleeperScript is a stand-in child: it records its process id, then becomes a
// sleep of one minute.
const sleeperScript = "#!/bin/sh\n" + pidRecord + "exec sleep 60\n"

// runAsSupervisor turns the test process into the supervisor when the parent
// test asks for it, and exits with the status of that run.
func runAsSupervisor() {
	marker := slices.Index(os.Args, "--")
	if os.Getenv(supervisorChildEntry) != "1" || marker < 0 {
		return
	}
	os.Args = append([]string{"l3b-supervisor"}, os.Args[marker+1:]...)
	// A returning entry point is a clean exit: the failure exit is taken inside it.
	main()
	os.Exit(0)
}

// Test_Main_StopRequestExitsCleanly verifies that a stop request ends the
// supervisor with status 0 and both children gone.
func Test_Main_StopRequestExitsCleanly(t *testing.T) {
	runAsSupervisor()

	children := newStandInChildren(t, sleeperScript)
	output, command := startSupervisor(t, children.arguments...)
	processIDs := children.waitForStart(t)
	require.NoError(t, command.Process.Signal(syscall.SIGTERM))
	err := command.Wait()
	require.NoError(t, err, "supervisor output:\n%s", output.String())
	for _, processID := range processIDs {
		require.ErrorIs(t, syscall.Kill(processID, 0), syscall.ESRCH, "a child survived the stop")
	}
}

// Test_Main_ChildExitIsFailure verifies that a child that leaves on its own
// makes the supervisor exit with status 1 and names that child and its status.
func Test_Main_ChildExitIsFailure(t *testing.T) {
	runAsSupervisor()

	children := newStandInChildren(t, "#!/bin/sh\nexit 3\n")
	output, command := startSupervisor(t, children.arguments...)
	err := command.Wait()
	var exitError *exec.ExitError
	require.ErrorAs(t, err, &exitError, "supervisor output:\n%s", output.String())
	require.Equal(t, 1, exitError.ExitCode())
	require.Contains(t, output.String(), children.controlplane)
	require.Contains(t, output.String(), "exit status 3")
}

// Test_Main_ChildStatusAfterStopIsFailure verifies that a child which handles
// the stop signal but leaves with a non-zero status is still a failure.
func Test_Main_ChildStatusAfterStopIsFailure(t *testing.T) {
	runAsSupervisor()

	// The shell leaves only after its current one-second wait, so the
	// supervisor sees a status and not the signal.
	children := newStandInChildren(t,
		"#!/bin/sh\n"+pidRecord+"trap 'exit 7' TERM\nwhile :; do sleep 1; done\n")
	output, command := startSupervisor(t, children.arguments...)
	children.waitForStart(t)
	require.NoError(t, command.Process.Signal(syscall.SIGTERM))
	err := command.Wait()
	var exitError *exec.ExitError
	require.ErrorAs(t, err, &exitError, "supervisor output:\n%s", output.String())
	require.Equal(t, 1, exitError.ExitCode())
	require.Contains(t, output.String(), "exit status 7")
}

// Test_Main_PublisherV2RefusedBeforeChildren verifies that the prepared mode is
// refused with its exit status and nothing but its message.
func Test_Main_PublisherV2RefusedBeforeChildren(t *testing.T) {
	runAsSupervisor()

	for _, tc := range []struct {
		name      string
		arguments []string
		status    int
		message   string
	}{
		{
			name: "complete command",
			arguments: []string{
				"publisher-v2", "dataplane", "dataplane.yaml", "controlplane", "controlplane.yaml",
			},
			status: 1,
			message: "l3b-supervisor: publisher-v2 is prepared but not enabled: " +
				"the v2 service registration and the publish path are still missing",
		},
		{
			name:      "missing arguments",
			arguments: []string{"publisher-v2", "dataplane"},
			status:    2,
			message:   "usage: l3b-supervisor publisher-v2 DATAPLANE DATAPLANE_CONFIG CONTROLPLANE CONTROLPLANE_CONFIG",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, command := startSupervisor(t, tc.arguments...)
			err := command.Wait()
			var exitError *exec.ExitError
			require.ErrorAs(t, err, &exitError)
			require.Equal(t, tc.status, exitError.ExitCode())
			require.Equal(t, tc.message, strings.TrimSpace(output.String()))
		})
	}
}

// standInChildren are two stand-in children of the supervisor, started with one
// empty configuration each.
type standInChildren struct {
	dataplane    string
	controlplane string
	arguments    []string
}

// newStandInChildren writes a sleeper as the dataplane stand-in and the given
// script as the control plane stand-in.
func newStandInChildren(t *testing.T, controlplane string) standInChildren {
	t.Helper()

	directory := t.TempDir()
	config := filepath.Join(directory, "config.yaml")
	require.NoError(t, os.WriteFile(config, nil, 0o600))
	children := standInChildren{
		dataplane:    writeStandIn(t, filepath.Join(directory, "dataplane"), sleeperScript),
		controlplane: writeStandIn(t, filepath.Join(directory, "controlplane"), controlplane),
	}
	children.arguments = []string{children.dataplane, config, children.controlplane, config}
	return children
}

// writeStandIn writes an executable script and returns its path.
func writeStandIn(t *testing.T, path, script string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path
}

// waitForStart returns the process ids of both stand-ins once each has recorded
// its own next to its script.
func (m standInChildren) waitForStart(t *testing.T) []int {
	t.Helper()

	scripts := []string{m.dataplane, m.controlplane}
	processIDs := make([]int, len(scripts))
	require.Eventually(t, func() bool {
		for idx, script := range scripts {
			processID, err := readProcessID(script + ".pid")
			if err != nil {
				return false
			}
			processIDs[idx] = processID
		}
		return true
	}, 10*time.Second, 20*time.Millisecond, "the stand-ins did not start")
	return processIDs
}

// readProcessID reads the process id a stand-in has recorded; it fails while
// the file is still missing or incomplete.
func readProcessID(path string) (int, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(content)))
}

// startSupervisor runs the test binary as the supervisor of the calling test
// and collects its output; the caller stops it and waits.
func startSupervisor(t *testing.T, arguments ...string) (*bytes.Buffer, *exec.Cmd) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	output := &bytes.Buffer{}
	marker := []string{"-test.run=^" + t.Name() + "$", "--"}
	command := exec.CommandContext(ctx, os.Args[0], append(marker, arguments...)...)
	command.Env = append(os.Environ(), supervisorChildEntry+"=1")
	command.Stdout = output
	command.Stderr = output
	require.NoError(t, command.Start())
	return output, command
}
