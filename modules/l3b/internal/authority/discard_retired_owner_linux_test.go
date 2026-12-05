package authority_test

import (
	"bufio"
	"fmt"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func Test_DiscardRetiredOwner(t *testing.T) {
	// The supervisor creates the memfd after exec. The observer receives only text.
	if os.Args[len(os.Args)-1] == "--fresh-snapshot" {
		file, err := authority.ReceiveBacking(3)
		require.NoError(t, err)
		defer file.Close()
		st, err := file.Stat()
		require.NoError(t, err)
		location, phase, err := testutils.CatalogueSnapshot(file)
		require.NoError(t, err)
		fmt.Printf("fresh %d %d %d\n", st.Sys().(*syscall.Stat_t).Ino, location, phase)
		return
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	rd, wr, err := os.Pipe()
	require.NoError(t, err)
	defer rd.Close()
	defer wr.Close()
	cmd := exec.Command(exe, "-test.run=^Test_FencedPairWriter$/^after$", "--", "--owner-death")
	cmd.Stdout = wr
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	_ = wr.Close()
	require.NoError(t, rd.SetReadDeadline(time.Now().Add(30*time.Second)))
	line, err := bufio.NewReader(rd).ReadString('\n')
	require.NoError(t, err)
	var ino uint64
	_, err = fmt.Sscanf(line, "retired %d", &ino)
	require.NoError(t, err)
	require.NotZero(t, ino)
	// Writer consumed its FD3 message; sleep did not. Both were fenced and reaped.
	// Inspect links/maps without opening a backing descriptor in the observer.
	dir := fmt.Sprintf("/proc/%d", cmd.Process.Pid)
	fds, err := os.ReadDir(dir + "/fd")
	require.NoError(t, err)
	n := 0
	for _, fd := range fds {
		target, _ := os.Readlink(dir + "/fd/" + fd.Name())
		if strings.Contains(target, "memfd:yanet-l3b") {
			n++
		}
	}
	require.Equal(t, 1, n)
	maps, err := os.ReadFile(dir + "/maps")
	require.NoError(t, err)
	require.Contains(t, string(maps), "memfd:yanet-l3b")
	require.NoError(t, cmd.Process.Kill())
	require.Error(t, cmd.Wait())
	require.Equal(t, syscall.SIGKILL, cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
	p, err := authority.NewInstanceProfile(19, 2, 4, 14, []uint64{128, 256, 304, 304, 80, 176, 2048, 512, 304, 176, 2048, 128, 256, 256})
	require.NoError(t, err)
	fresh, err := authority.NewInstanceOwner(p)
	require.NoError(t, err)
	defer fresh.Close()
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()
	defer writer.Close()
	child, err := fresh.StartParticipant(0, exe, []string{exe, "-test.run=^Test_DiscardRetiredOwner$", "--", "--fresh-snapshot"}, [3]*os.File{nil, writer, os.Stderr})
	require.NoError(t, err)
	defer func() { _ = child.Kill(); _, _ = child.Wait() }()
	require.NoError(t, writer.Close())
	require.NoError(t, reader.SetReadDeadline(time.Now().Add(15*time.Second)))
	line, err = bufio.NewReader(reader).ReadString('\n')
	require.NoError(t, err)
	var inode, location, phase uint64
	_, err = fmt.Sscanf(line, "fresh %d %d %d", &inode, &location, &phase)
	require.NoError(t, err)
	require.NotEqual(t, ino, inode)
	require.Zero(t, location)
	require.Zero(t, phase)
	exit, err := child.Wait()
	require.NoError(t, err)
	require.True(t, exit.Success())
	require.False(t, fresh.RecoverFencedPair(1))
}
