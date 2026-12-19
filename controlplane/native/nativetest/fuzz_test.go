//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
)

// killHelperEnv makes the test run as the child that kills its helper.
const killHelperEnv = "NATIVETEST_FUZZ_KILL_HELPER"

// Test_Dataplane_FuzzRound_SkipsFramesAfterTheHelperDies verifies that a
// fuzzed frame the helper dies on fails its test with the round's error,
// and that the next frame is skipped.
//
// The failing test fails its process, so a fresh copy of this test binary
// runs it.
func Test_Dataplane_FuzzRound_SkipsFramesAfterTheHelperDies(t *testing.T) {
	if os.Getenv(killHelperEnv) != "" {
		runFramesOnKilledHelper(t)
		return
	}

	const test = "Test_Dataplane_FuzzRound_SkipsFramesAfterTheHelperDies"
	command := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.count=1", "-test.v")
	command.Env = append(os.Environ(), killHelperEnv+"=1")
	output, err := command.CombinedOutput()
	_, failed := errors.AsType[*exec.ExitError](err)
	require.True(t, failed, "the child must fail, got %v:\n%s", err, output)
	require.Regexp(t, `--- FAIL: `+test+`/first `, string(output))
	require.Regexp(t, `fuzz_test\.go:\d+: dataplane helper: round: .*signal: killed`, string(output))
	require.Regexp(t, `--- SKIP: `+test+`/second `, string(output))
}

// runFramesOnKilledHelper kills the helper of a fresh harness and runs a
// fuzzed frame on it in each of two subtests.
func runFramesOnKilledHelper(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{})
	killChildren(t)
	frame := nativetest.FuzzSeeds()[0]
	t.Run("first", func(t *testing.T) {
		dataplane.FuzzRound(t, 0, 0, frame)
	})
	t.Run("second", func(t *testing.T) {
		dataplane.FuzzRound(t, 0, 0, frame)
	})
}

// killChildren kills every child process of this process: the helper of
// the one harness it started.
func killChildren(t *testing.T) {
	t.Helper()
	tasks, err := filepath.Glob("/proc/self/task/*/children")
	require.NoError(t, err)
	killed := 0
	for _, task := range tasks {
		children, err := os.ReadFile(task)
		require.NoError(t, err)
		for field := range strings.FieldsSeq(string(children)) {
			pid, err := strconv.Atoi(field)
			require.NoError(t, err)
			require.NoError(t, syscall.Kill(pid, syscall.SIGKILL))
			killed++
		}
	}
	require.Equal(t, 1, killed, "the harness must start one helper")
}
