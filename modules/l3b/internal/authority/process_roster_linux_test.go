package authority_test

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_ProcessRoster_WaitsForLastHelper verifies that reaping the writer is
// insufficient when a separately started process can still resume.
func Test_ProcessRoster_WaitsForLastHelper(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first int
	}{
		{"writer exits first", 0},
		{"helper exits first", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roster := authority.NewProcessRoster(2)
			t.Cleanup(roster.Abandon)
			writer, stopWriter := startPipeReader(t, roster, 0)
			helper, stopHelper := startPipeReader(t, roster, 1)
			processes := [2]*os.Process{writer, helper}
			inputs := [2]*os.File{stopWriter, stopHelper}
			duplicate, err := roster.Start(0, "/bin/true", []string{"true"}, nil)
			require.Error(t, err)
			require.Nil(t, duplicate)
			require.ErrorIs(t, roster.ProveExit(), authority.ErrExitUnproved)
			require.NoError(t, inputs[tc.first].Close())
			firstExit, err := processes[tc.first].Wait()
			require.NoError(t, err)
			require.True(t, firstExit.Success(), firstExit.String())
			require.ErrorIs(t, roster.ProveExit(), authority.ErrExitUnproved)
			last := 1 - tc.first
			require.NoError(t, inputs[last].Close())
			require.Eventually(t, func() bool { return roster.ProveExit() == nil }, 5*time.Second, 10*time.Millisecond)
			lastExit, err := processes[last].Wait()
			require.NoError(t, err)
			require.True(t, lastExit.Success(), lastExit.String())
			require.NoError(t, roster.ProveExit())
			roster.Abandon()
			require.ErrorIs(t, roster.ProveExit(), authority.ErrExitUnproved)
		})
	}
}

// Test_ProcessRoster_SealsIncompleteRoster verifies that a missing launch
// record cannot be replaced with a different process after fencing begins.
func Test_ProcessRoster_SealsIncompleteRoster(t *testing.T) {
	roster := authority.NewProcessRoster(1)
	copyOfRoster := *roster
	require.ErrorIs(t, roster.ProveExit(), authority.ErrExitUnproved)
	process, err := copyOfRoster.Start(0, "/bin/true", []string{"true"}, nil)
	require.Error(t, err)
	require.Nil(t, process)
}

// Test_ProcessRoster_AbandonNeverProvesExit verifies that releasing evidence
// cannot substitute for proving exit, even once the known writer is gone.
func Test_ProcessRoster_AbandonNeverProvesExit(t *testing.T) {
	roster := authority.NewProcessRoster(2)
	t.Cleanup(roster.Abandon)
	process, stop := startPipeReader(t, roster, 0)
	roster.Abandon()
	require.NoError(t, stop.Close())
	_, err := process.Wait()
	require.NoError(t, err)
	require.ErrorIs(t, roster.ProveExit(), authority.ErrExitUnproved)
	replacement, err := roster.Start(1, "/bin/true", []string{"true"}, nil)
	require.Error(t, err)
	require.Nil(t, replacement)
}

// Test_ProcessRoster_RejectsInheritedBacking checks both pre-launch guards.
func Test_ProcessRoster_RejectsInheritedBacking(t *testing.T) {
	roster := authority.NewProcessRoster(1)
	t.Cleanup(roster.Abandon)
	file, err := os.CreateTemp(t.TempDir(), "backing")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	duplicate, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	require.NoError(t, err)
	alias := os.NewFile(uintptr(duplicate), "backing-alias")
	t.Cleanup(func() { require.NoError(t, alias.Close()) })
	// No process can start even if the validation regresses.
	executable := t.TempDir() + "/missing-executable"
	process, err := roster.StartWithBacking(0, executable, nil, [3]*os.File{nil, alias}, file)
	require.ErrorContains(t, err, "backing cannot be child stdio")
	require.Nil(t, process)
	_, err = unix.FcntlInt(alias.Fd(), unix.F_SETFD, 0)
	require.NoError(t, err)
	process, err = roster.StartWithBacking(0, executable, nil, [3]*os.File{}, alias)
	require.ErrorContains(t, err, "backing must be close-on-exec")
	require.Nil(t, process)
}

// startPipeReader starts a process that stays live until its input is closed.
func startPipeReader(t *testing.T, roster *authority.ProcessRoster, index int) (*os.Process, *os.File) {
	t.Helper()
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	output, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	process, err := roster.Start(index, "/bin/cat", []string{"cat"}, []*os.File{reader, output, output})
	t.Cleanup(func() {
		_ = writer.Close()
		if process != nil {
			_ = process.Kill()
			_, _ = process.Wait()
		}
	})
	require.NoError(t, reader.Close())
	require.NoError(t, output.Close())
	require.NoError(t, err)
	return process, writer
}
